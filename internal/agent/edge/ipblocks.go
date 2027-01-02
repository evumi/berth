package edge

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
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
	entries map[blockKey]*ban
	// How many entries have each prefix length, so a lookup only tries those in use.
	bits4 [33]int
	bits6 [129]int
}

func (t *blockTable) lengths(a netip.Addr) []int {
	if a.Is4() {
		return t.bits4[:]
	}
	return t.bits6[:]
}

// hostGuard is whose blocks count for a host, and who they never stop.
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
	t.mu.RLock()
	defer t.mu.RUnlock()
	scopes := [...]string{core.WAFBlockPlatformID, g.env, g.project, g.org}
	use := scopes[:]
	if g.allowed(a) {
		use = scopes[:1] // a project's allow list does not open what the platform closed
	}
	lengths := t.blocks.lengths(a)
	for bits := len(lengths) - 1; bits > 0; bits-- {
		if lengths[bits] == 0 {
			continue
		}
		p, err := a.Prefix(bits)
		if err != nil {
			continue
		}
		for _, scope := range use {
			b := t.blocks.entries[blockKey{scope, p}]
			// The organization is compared as well: no scope ID from elsewhere can reach this host.
			if b == nil || scope == "" || scope != core.WAFBlockPlatformID && b.org != g.org {
				continue
			}
			if b.until.IsZero() {
				b.hits.Add(1)
				return 0, true
			}
			if d := b.until.Sub(now); d > 0 {
				b.hits.Add(1)
				return int((d + time.Second - 1) / time.Second), true
			}
		}
	}
	return 0, false
}

// setBlock stores an entry. The caller holds the lock.
func (t *banTable) setBlock(k blockKey, org, id string, until time.Time) {
	if old := t.blocks.entries[k]; old != nil {
		if old.id == id {
			old.until = until
			t.dirty.Store(true)
			return
		}
		t.dropBlock(k, old)
	} else if len(t.blocks.entries) >= core.WAFMaxNodeBlocks {
		t.full.Add(1)
		return
	}
	t.blocks.entries[k] = &ban{id: id, org: org, until: until}
	t.blocks.lengths(k.prefix.Addr())[k.prefix.Bits()]++
	t.blocks.n.Store(int64(len(t.blocks.entries)))
	t.dirty.Store(true)
}

func (t *banTable) dropBlock(k blockKey, b *ban) {
	t.keepHits(b)
	delete(t.blocks.entries, k)
	t.blocks.lengths(k.prefix.Addr())[k.prefix.Bits()]--
	t.blocks.n.Store(int64(len(t.blocks.entries)))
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
	errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFBlocked, RequestID: rid})
	return false
}
