package edge

import (
	"crypto/rand"
	"encoding/hex"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

// What the nodes tell each other about one client (core.WAFTally): a scan that goes through every
// ingress node a little at a time adds up on each of them. Once a minute at most per client, only
// for clients that gave evidence of an attack, and never across environments. What came from
// another node is not passed on, and does not judge by itself: the client's next signal here does.

const (
	maxWaitingTallies = 500
	maxTallySources   = 1024
)

// detShare is what a record gathered since the last tally.
type detShare struct {
	org, project, host string
	requests, refused  uint32
	counts             [detRoutes]uint16
}

type tallies struct {
	mu      sync.Mutex
	source  string
	seq     uint64
	waiting []core.WAFSighting
	// heard is the latest tally of every other node's run: one is counted once.
	heard map[string]heardTally
}

type heardTally struct {
	seq uint64
	at  time.Time
}

func (q *tallies) init() {
	var b [12]byte
	_, _ = rand.Read(b[:])
	q.source, q.heard = hex.EncodeToString(b[:]), map[string]heardTally{}
}

// note adds a signal to what the other nodes should hear. The caller holds the record's lock.
func (r *detRecord) note(h *hostDetect, sig detSignal) {
	spec := detSpecs[sig.kind]
	if r.share == nil {
		if !spec.Evidence || sig.host == "" {
			return
		}
		r.share = &detShare{org: h.org, project: h.ProjectID, requests: 1}
	}
	if sig.host != "" {
		r.share.host = sig.host
	}
	if core.WAFSharedSignal(spec.Kind) {
		r.share.refused++
		r.share.counts[sig.kind] = min(r.share.counts[sig.kind]+1, core.WAFMaxTally)
	}
}

// collect turns what the records of a shard gathered into tallies. Without room it stays where it
// is for the next minute. The caller holds sh's lock.
func (d *detector) collect(sh *detShard) {
	q := &d.tallies
	for k, rec := range sh.records {
		sr := rec.share
		if sr == nil || sr.refused == 0 {
			continue
		}
		t := core.WAFTally{Source: q.source, Requests: min(sr.requests, core.WAFMaxTally), Refused: min(sr.refused, core.WAFMaxTally), Counts: map[string]int{}}
		for i, n := range sr.counts {
			if n > 0 {
				t.Counts[detSpecs[i].Kind] = int(n)
			}
		}
		q.mu.Lock()
		if len(q.waiting) >= maxWaitingTallies {
			q.mu.Unlock()
			return
		}
		q.seq++
		t.Seq = q.seq
		q.waiting = append(q.waiting, core.WAFSighting{OrgID: sr.org, ProjectID: sr.project, EnvironmentID: k.scope.env, Host: sr.host, Class: core.WAFScanTally,
			Client: core.WAFClientText(core.WAFBanPrefix(k.client)), At: d.now().UTC(), Tally: &t})
		q.mu.Unlock()
		sr.requests, sr.refused, sr.counts = 0, 0, [detRoutes]uint16{}
	}
}

func (q *tallies) take(limit int) []core.WAFSighting {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := min(len(q.waiting), max(limit, 0))
	out := slices.Clone(q.waiting[:n])
	q.waiting = slices.Clone(q.waiting[n:])
	return out
}

// giveBack puts a tally that could not be sent in front: their numbers must rise.
func (q *tallies) giveBack(t core.WAFSighting) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting = slices.Insert(q.waiting, 0, t)
	q.waiting = q.waiting[:min(len(q.waiting), maxWaitingTallies+core.WAFMaxReportSightings)]
}

// first reports whether a tally was not counted here before.
func (q *tallies) first(t *core.WAFTally, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	last, known := q.heard[t.Source]
	if t.Source == q.source || known && t.Seq <= last.seq {
		return false
	}
	if !known && len(q.heard) >= maxTallySources {
		return false
	}
	q.heard[t.Source] = heardTally{t.Seq, now}
	return true
}

// sweep forgets the runs whose last tally is too old to be counted again.
func (q *tallies) sweep(now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for s, h := range q.heard {
		if now.Sub(h.at) > 2*core.WAFTallyMaxAge {
			delete(q.heard, s)
		}
	}
}

// addTally counts what another node saw of a client in this host's environment.
func (s *Server) addTally(e *hostEntry, r core.WAFSighting, now time.Time) {
	h, d := e.detect, s.detect
	if h.scope.env != r.EnvironmentID || !r.ValidTally(now) || !d.tallies.first(r.Tally, now) {
		return
	}
	p, err := core.ParseWAFClient(r.Client)
	if err != nil {
		return
	}
	client, ok := judgeable(h, e, p.Addr())
	if !ok || d.bans.covers(h, client, now) != nil {
		return
	}
	d.addTally(h, client, r)
}

func (d *detector) addTally(h *hostDetect, client netip.Addr, r core.WAFSighting) {
	now := d.now()
	at := now
	if r.At.Before(now) { // a clock that runs ahead does not write into the future
		at = r.At
	}
	m := minuteOf(at)
	k := detKey{h.scope, client}
	sh := d.shard(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	rec := sh.records[k]
	if rec == nil {
		// It takes free room only: what others saw pushes nobody out.
		if len(sh.records) >= d.perShard || h.scope.records.Load() >= int64(d.perEnv) {
			d.overflow.Add(1)
			return
		}
		rec = &detRecord{seen: m}
		sh.records[k] = rec
		sh.n.Add(1)
		h.scope.records.Add(1)
	}
	if now.Before(rec.quietUntil) {
		return
	}
	if rec.day == nil {
		rec.day = new([detDaySlots]detBucket)
	}
	add := func(bs []detBucket, slot uint32) {
		// A bucket that has moved on to a newer slot is not turned back.
		if bs[int(slot)%len(bs)].slot > slot {
			return
		}
		b := slotOf(bs, slot)
		b.requests += r.Tally.Requests
		b.refused += r.Tally.Refused
		for i := range b.counts {
			b.counts[i] = uint16(min(int(b.counts[i])+r.Tally.Counts[detSpecs[i].Kind], 1<<16-1))
		}
	}
	add(rec.wide[:], m/5)
	add(rec.day[:], m/detDayMinutes)
}
