package edge

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
)

// IP blocks (docs/WAF.md "IP blocks"): addresses a person decided to keep out. They live in the
// ban table next to the automatic bans and come over the same stream, but hold for every host,
// whatever its detection mode, its exempt paths and the WAF plugin are.

type blockKey struct {
	scope  string
	prefix netip.Prefix
}

type blockTable struct {
	n       atomic.Int64 // len(entries), readable without the lock
	entries banMap[blockKey]
	// How many entries have each prefix length, so a lookup only tries those in use.
	bits4 [33]atomic.Int32
	bits6 [129]atomic.Int32
}

func (t *blockTable) lengths(a netip.Addr) []atomic.Int32 {
	if a.Is4() {
		return t.bits4[:]
	}
	return t.bits6[:]
}

// hostGuard is whose blocks count for a host, and who those of its project never stop.
type hostGuard struct {
	org, project, env string
	allow             []netip.Prefix
}

// guardOf reads the parts of a detection profile that count in any mode. A profile that cannot be
// read leaves the organization's and the environment's blocks in force.
func guardOf(raw []byte, org, env string) *hostGuard {
	g := &hostGuard{org: org, env: env}
	var p struct {
		ProjectID string   `json:"project_id"`
		AllowIPs  []string `json:"allow_ips"`
	}
	if len(raw) == 0 || len(raw) > core.WAFMaxDetectionProfileBytes || json.Unmarshal(raw, &p) != nil {
		return g
	}
	g.project = p.ProjectID
	for _, s := range p.AllowIPs {
		if p, err := core.ParseIPOrPrefix(s); err == nil {
			g.allow = append(g.allow, p)
		}
	}
	return g
}

func (g *hostGuard) allowed(a netip.Addr) bool {
	for i := range g.allow {
		if g.allow[i].Contains(a) {
			return true
		}
	}
	return false
}

// checkBlock returns the entry that keeps a out of the host, and the seconds left of it (0:
// permanent). It counts the refusal.
func (t *banTable) checkBlock(g *hostGuard, a netip.Addr, now time.Time) (left int, blocked bool) {
	scopes := [...]string{core.WAFBlockPlatformID, g.org, g.project, g.env}
	use := scopes[:]
	if g.allowed(a) {
		use = scopes[:2] // a project's allow list does not open what the platform or the organization closed
	}
	lengths := t.blocks.lengths(a)
	for bits := len(lengths) - 1; bits > 0; bits-- {
		if lengths[bits].Load() == 0 {
			continue
		}
		p, err := a.Prefix(bits)
		if err != nil {
			continue
		}
		for _, scope := range use {
			b := t.blocks.entries.get(blockKey{scope, p})
			// The organization is compared as well: no scope ID from elsewhere can reach this host.
			if b == nil || scope == "" || scope != core.WAFBlockPlatformID && b.org != g.org {
				continue
			}
			if left := b.left(now); left > 0 || b.until.Load() == 0 {
				b.hits.Add(1)
				return left, true
			}
		}
	}
	return 0, false
}

// setBlock stores an entry and reports whether it fits. It has room of its own: automatic bans
// take none of it, and nothing is ever pushed out. The caller holds the lock.
func (t *banTable) setBlock(k blockKey, org, id string, until time.Time, endMS int64) bool {
	if old := t.blocks.entries.get(k); old != nil {
		if old.id == id {
			old.extend(until, endMS)
			t.dirty.Store(true)
			return true
		}
		t.dropBlock(k, old)
	} else if t.blocks.entries.n.Load() >= core.WAFMaxNodeBlocks {
		t.full.Add(1)
		return false
	}
	t.blocks.lengths(k.prefix.Addr())[k.prefix.Bits()].Add(1)
	t.blocks.entries.set(k, newBan(org, id, until, endMS))
	t.blocks.n.Store(t.blocks.entries.n.Load())
	t.dirty.Store(true)
	return true
}

func (t *banTable) dropBlock(k blockKey, b *ban) {
	t.keepHits(b)
	t.blocks.entries.set(k, nil)
	t.blocks.lengths(k.prefix.Addr())[k.prefix.Bits()].Add(-1)
	t.blocks.n.Store(t.blocks.entries.n.Load())
	t.dirty.Store(true)
}

// admitAddress refuses an address on the block list. It is the first thing a request meets, so a
// blocked client costs nothing else.
func (s *Server) admitAddress(w http.ResponseWriter, r *http.Request, e *hostEntry, rid string) bool {
	d := s.detect
	if e.guard == nil || d.bans.blocks.n.Load() == 0 {
		return true
	}
	addr, _, ok := s.clientIP(r, e)
	if !ok {
		return true
	}
	addr = addr.Unmap().WithZone("")
	// A proxy's own address stands for everyone behind it (its visitor header was missing).
	if !core.WAFBannable(addr) || cloudflarePolicy.trusts(addr) || e.clientPolicy().trusts(addr) {
		return true
	}
	left, blocked := d.bans.checkBlock(e.guard, addr, s.cfg.Now())
	if !blocked {
		return true
	}
	d.blocked.Add(1)
	if left > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(left))
	}
	refuse(w, r, &pageBlocked, rid)
	return false
}
