package edge

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// The bans a node enforces. It adds one itself the moment it decides so, and the panel's stream
// (SetWAFBans) adds those of other nodes, corrects how long its own last and lifts them. Every
// ban has an absolute end on this node's clock: a node that loses the panel keeps what it has
// until then, and nothing it does alone can move an end further away.

type banKey struct {
	scope  string // environment, project or organization ID; the prefixes keep them apart
	client netip.Addr
}

type ban struct {
	id, org string
	until   atomic.Int64 // Unix nanoseconds on this node's clock; 0: permanent
	hits    atomic.Int64 // refused requests not reported yet
	// endMS is the end the panel gave (agentpb.WAFBan.end_unix_ms). Under banTable.mu.
	endMS int64
}

func newBan(org, id string, until time.Time, endMS int64) *ban {
	b := &ban{id: id, org: org, endMS: endMS}
	b.until.Store(unixNano(until))
	return b
}

func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func (b *ban) end() time.Time {
	if n := b.until.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// left is how many seconds the ban still holds, rounded up; 0 when it is over or permanent.
func (b *ban) left(now time.Time) int {
	return int(max(b.until.Load()-now.UnixNano()+int64(time.Second)-1, 0) / int64(time.Second))
}

// extend sets a new end, unless the panel only repeats the one this node has: what is measured
// from the arrival of a repeated message would move it further away each time.
func (b *ban) extend(until time.Time, endMS int64) {
	n := unixNano(until)
	if old := b.until.Load(); endMS != 0 && b.endMS == endMS && old != 0 && (n == 0 || n > old) {
		n = old
	}
	b.endMS = endMS
	b.until.Store(n)
}

type banTable struct {
	n    atomic.Int64
	mu   sync.Mutex // of the writers; a request takes no lock (banMap)
	bans banMap[banKey]
	// blocks are the addresses people blocked (ipblocks.go). until zero: permanent.
	blocks blockTable
	orgs   map[string]int
	epoch  string
	order  uint64 // agentpb.SetWAFBans.epoch_order of epoch
	seq    uint64
	full   atomic.Uint64 // bans that found no room
	dirty  atomic.Bool   // changed since the last save
	// leftover holds the hits of bans that ended before they were reported.
	leftover map[string]core.WAFBanHits
}

func (t *banTable) init() {
	t.bans.init()
	t.blocks.entries.init()
	t.orgs, t.leftover = map[string]int{}, map[string]core.WAFBanHits{}
}

// any is the fast path of a node that bans nobody.
func (t *banTable) any() bool { return t.n.Load() > 0 }

// check returns the seconds left of the ban that covers the client in h's environment, project
// or organization; 0 when there is none. It counts the refusal.
func (t *banTable) check(h *hostDetect, client netip.Addr, now time.Time) int {
	if b := t.covers(h, client, now); b != nil {
		b.hits.Add(1)
		return b.left(now)
	}
	return 0
}

func (t *banTable) covers(h *hostDetect, client netip.Addr, now time.Time) *ban {
	for _, scope := range [...]string{h.scope.env, h.ProjectID, h.org} {
		// The organization is compared as well: no scope ID from elsewhere can reach this host.
		if b := t.bans.get(banKey{scope, client}); b != nil && b.org == h.org && b.left(now) > 0 {
			return b
		}
	}
	return nil
}

func (t *banTable) add(h *hostDetect, client netip.Addr, id string, until time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := banKey{h.banScope, client}
	// A request that was under way when the panel's ban arrived must not cut that one short.
	if old := t.bans.get(k); old != nil && old.end().After(until) {
		return true
	}
	return t.set(k, h.org, id, until, 0)
}

// set stores a ban, in place of the one it replaces. The caller holds the lock.
func (t *banTable) set(k banKey, org, id string, until time.Time, endMS int64) bool {
	if old := t.bans.get(k); old != nil {
		if old.id == id {
			old.extend(until, endMS)
			t.dirty.Store(true)
			return true
		}
		t.drop(k, old)
	} else if t.bans.n.Load() >= core.WAFMaxNodeBans || t.orgs[org] >= core.WAFMaxOrgBans {
		t.full.Add(1)
		return false
	}
	t.bans.set(k, newBan(org, id, until, endMS))
	t.orgs[org]++
	t.n.Store(t.bans.n.Load())
	t.dirty.Store(true)
	return true
}

func (t *banTable) drop(k banKey, b *ban) {
	t.keepHits(b)
	t.bans.set(k, nil)
	if t.orgs[b.org]--; t.orgs[b.org] <= 0 {
		delete(t.orgs, b.org)
	}
	t.n.Store(t.bans.n.Load())
	t.dirty.Store(true)
}

// keepHits saves what an entry refused and nobody was told of yet.
func (t *banTable) keepHits(b *ban) {
	if n := b.hits.Load(); n > 0 && len(t.leftover) < core.WAFMaxReportHits {
		h := t.leftover[b.id]
		t.leftover[b.id] = core.WAFBanHits{OrgID: b.org, ID: b.id, Count: h.Count + n}
	}
}

func (t *banTable) expire(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, b := range t.bans.all() {
		if b.left(now) == 0 {
			t.drop(k, b)
		}
	}
	for k, b := range t.blocks.entries.all() {
		if b.until.Load() != 0 && b.left(now) == 0 {
			t.dropBlock(k, b)
		}
	}
}

// takeHits drains the unreported refusals, at most limit of them.
func (t *banTable) takeHits(limit int) []core.WAFBanHits {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []core.WAFBanHits
	for id, h := range t.leftover {
		if len(out) == limit {
			return out
		}
		out = append(out, h)
		delete(t.leftover, id)
	}
	take := func(b *ban) {
		if len(out) == limit {
			return
		}
		if n := b.hits.Swap(0); n > 0 {
			out = append(out, core.WAFBanHits{OrgID: b.org, ID: b.id, Count: n})
		}
	}
	for _, b := range t.blocks.entries.all() {
		take(b)
	}
	for _, b := range t.bans.all() {
		take(b)
	}
	return out
}

func (t *banTable) returnHits(hs []core.WAFBanHits) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, h := range hs {
		if old, ok := t.leftover[h.ID]; ok || len(t.leftover) < core.WAFMaxReportHits {
			h.Count += old.Count
			t.leftover[h.ID] = h
		}
	}
}

// Reports wait here until the panel has confirmed them. Bounded for the node and for each
// organization; a full queue drops the oldest of the organization that has the most.
const (
	detMaxReports    = 1000
	detMaxOrgReports = 250
	detResendAfter   = 30 * time.Second
	detReportTTL     = 24 * time.Hour
)

type pendingReport struct {
	d    core.WAFDetection
	sent time.Time // zero: not since it changed
}

type detReports struct {
	mu      sync.Mutex
	items   map[string]*pendingReport
	orgs    map[string]int
	ready   chan struct{}
	dropped atomic.Uint64
}

func (q *detReports) init() {
	q.items, q.orgs, q.ready = map[string]*pendingReport{}, map[string]int{}, make(chan struct{}, 1)
}

// put queues a detection, or the new state of one that waits. Requests get here in any order, so
// the older of two states is dropped.
func (q *detReports) put(d core.WAFDetection, now time.Time) {
	q.mu.Lock()
	if p := q.items[d.ID]; p != nil {
		if d.Rev < p.d.Rev {
			q.mu.Unlock()
			return
		}
		p.d, p.sent = d, time.Time{}
	} else {
		if q.orgs[d.OrgID] >= detMaxOrgReports {
			q.dropOldest(d.OrgID)
		} else if len(q.items) >= detMaxReports {
			most := d.OrgID
			for org, n := range q.orgs {
				if n > q.orgs[most] {
					most = org
				}
			}
			q.dropOldest(most)
		}
		q.items[d.ID] = &pendingReport{d: d}
		q.orgs[d.OrgID]++
	}
	q.mu.Unlock()
	q.signal()
}

func (q *detReports) signal() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *detReports) dropOldest(org string) {
	oldest := ""
	for id, p := range q.items {
		// IDs start with the time the detection began.
		if p.d.OrgID == org && (oldest == "" || id < oldest) {
			oldest = id
		}
	}
	if oldest != "" {
		q.remove(oldest)
		q.dropped.Add(1)
	}
}

func (q *detReports) remove(id string) {
	p := q.items[id]
	if p == nil {
		return
	}
	delete(q.items, id)
	if q.orgs[p.d.OrgID]--; q.orgs[p.d.OrgID] <= 0 {
		delete(q.orgs, p.d.OrgID)
	}
}

func (q *detReports) pending(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.items[id] != nil
}

// due returns the reports to send now, oldest first: the new and the unconfirmed.
func (q *detReports) due(now time.Time, limit int) []core.WAFDetection {
	q.mu.Lock()
	defer q.mu.Unlock()
	var ids []string
	for id, p := range q.items {
		if now.Sub(p.d.UpdatedAt) > detReportTTL {
			q.remove(id)
			q.dropped.Add(1)
		} else if p.sent.IsZero() || now.Sub(p.sent) >= detResendAfter {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	out := make([]core.WAFDetection, 0, min(len(ids), limit))
	for _, id := range ids[:min(len(ids), limit)] {
		q.items[id].sent = now
		out = append(out, q.items[id].d)
	}
	return out
}

func newDetectionID(now time.Time) string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%020d-wfd_%s", now.UnixNano(), hex.EncodeToString(b[:]))
}

// DetectionsReady is signalled when a detection should go to the panel without waiting for the
// next heartbeat: the other ingress nodes learn of a ban from there.
func (s *Server) DetectionsReady() <-chan struct{} { return s.detect.reports.ready }

// DetectionReport collects what to tell the panel; nil when there is nothing. If it cannot be
// sent, ReturnDetectionReport takes it back.
func (s *Server) DetectionReport() *core.WAFDetectionReport {
	r := &core.WAFDetectionReport{SentAt: s.cfg.Now().UTC(), Detections: s.detect.reports.due(s.cfg.Now(), core.WAFMaxReportDetections), Hits: s.detect.bans.takeHits(core.WAFMaxReportHits),
		Events: s.detect.events.take(s.cfg.Now(), core.WAFMaxReportEvents), Sightings: s.detect.groups.take(core.WAFMaxReportSightings)}
	r.Sightings = append(r.Sightings, s.detect.tallies.take(core.WAFMaxReportSightings-len(r.Sightings))...)
	if len(r.Detections) == 0 && len(r.Hits) == 0 && len(r.Events) == 0 && len(r.Sightings) == 0 {
		return nil
	}
	return r
}

func (s *Server) ReturnDetectionReport(r *core.WAFDetectionReport) {
	if r == nil {
		return
	}
	s.detect.bans.returnHits(r.Hits)
	s.detect.events.giveBack(r.Events)
	for i := len(r.Sightings) - 1; i >= 0; i-- {
		if t := r.Sightings[i]; t.Class == core.WAFScanTally {
			s.detect.tallies.giveBack(t)
		} else {
			s.detect.groups.tell(t)
		}
	}
	q := &s.detect.reports
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, d := range r.Detections {
		if p := q.items[d.ID]; p != nil {
			p.sent = time.Time{}
		}
	}
}

// ErrBansOutOfSync: the changes do not follow what this node holds; the panel sends the full set.
var ErrBansOutOfSync = errors.New("ban list out of sync")

// ApplyBans applies the panel's changes (see agentpb.SetWAFBans). Repeating one changes nothing.
// The result says what the node holds now, also next to ErrBansOutOfSync.
func (s *Server) ApplyBans(m *agentpb.SetWAFBans) (*agentpb.WAFBansResult, error) {
	d := s.detect
	t := &d.bans
	now := s.cfg.Now()
	type lifted struct {
		id, scope string
		client    netip.Addr
	}
	var lift, banned []lifted
	refused := 0
	held := func() *agentpb.WAFBansResult {
		return &agentpb.WAFBansResult{Epoch: t.epoch, Seq: t.seq, EpochOrder: t.order, Refused: uint32(refused)}
	}
	t.mu.Lock()
	same := m.GetEpoch() == t.epoch && m.GetEpochOrder() == t.order
	switch {
	// An older panel (no order) gives the full set after a lost answer the number of what was lost.
	case same && m.GetSeq() <= t.seq && !(m.GetFull() && m.GetEpochOrder() == 0 && m.GetSeq() == t.seq):
		// Also a full set: it is as old as its number, and would bring back what was lifted since.
		res := held()
		t.mu.Unlock()
		s.confirm(m.GetConfirmed(), m.GetConfirmedRevs()...)
		res.Persisted = s.saveBans()
		return res, nil
	case !same && m.GetEpochOrder() != 0 && m.GetEpochOrder() <= t.order, !m.GetFull() && (!same || m.GetBase() != t.seq):
		res := held()
		t.mu.Unlock()
		return res, ErrBansOutOfSync
	case m.GetFull():
		// A ban this node made and the panel has not answered for is not in the set yet.
		keep := map[string]bool{}
		for _, b := range m.GetBans() {
			keep[b.GetId()] = b.GetTtlSeconds() > 0 || b.GetPermanent()
		}
		for k, b := range t.bans.all() {
			if !keep[b.id] && !d.reports.pending(b.id) {
				t.drop(k, b)
			}
		}
		for k, b := range t.blocks.entries.all() {
			if !keep[b.id] {
				t.dropBlock(k, b)
			}
		}
	}
	t.epoch, t.order, t.seq = m.GetEpoch(), m.GetEpochOrder(), m.GetSeq()
	for _, b := range m.GetBans() {
		if b.GetBlock() {
			if !t.applyBlock(b, now) {
				refused++
			}
			continue
		}
		p, err := core.ParseWAFClient(b.GetClient())
		if err != nil || b.GetScopeId() == "" || b.GetOrgId() == "" || b.GetId() == "" {
			refused++
			continue
		}
		k := banKey{b.GetScopeId(), p.Addr()}
		if b.GetTtlSeconds() == 0 {
			// A newer ban of the same client that the panel has not seen yet stays.
			if old := t.bans.get(k); old != nil && (old.id == b.GetId() || !d.reports.pending(old.id)) {
				t.drop(k, old)
			}
			lift = append(lift, lifted{b.GetId(), b.GetScopeId(), p.Addr()})
			continue
		}
		ttl := time.Duration(min(b.GetTtlSeconds(), core.WAFMaxBanMinutes*60)) * time.Second
		old := t.bans.get(k)
		if !t.set(k, b.GetOrgId(), b.GetId(), now.Add(ttl), b.GetEndUnixMs()) {
			refused++
		} else if old == nil {
			banned = append(banned, lifted{b.GetId(), b.GetScopeId(), p.Addr()})
		}
	}
	res := held()
	t.mu.Unlock()
	// Lifted: not banned again for what it did before. Banned by another node: the same, once the
	// ban is over.
	if all := append(lift, banned...); len(all) > 0 {
		envs := s.detectEnvs()
		for _, l := range all {
			for sc, p := range envs {
				if sc.env == l.scope || p[0] == l.scope || p[1] == l.scope {
					d.forget(sc, l.client)
				}
			}
		}
	}
	s.confirm(m.GetConfirmed(), m.GetConfirmedRevs()...)
	res.Persisted = s.saveBans()
	return res, nil
}

// applyBlock sets or lifts an entry of the block list, and reports whether it could. The caller
// holds the lock.
func (t *banTable) applyBlock(b *agentpb.WAFBan, now time.Time) bool {
	p, err := core.ParseWAFBlock(b.GetClient())
	if err != nil || b.GetScopeId() == "" || b.GetOrgId() == "" || b.GetId() == "" {
		return false
	}
	k := blockKey{b.GetScopeId(), p}
	switch {
	case b.GetPermanent():
		return t.setBlock(k, b.GetOrgId(), b.GetId(), time.Time{}, 0)
	case b.GetTtlSeconds() > 0:
		ttl := time.Duration(min(b.GetTtlSeconds(), core.WAFMaxBlockMinutes*60)) * time.Second
		return t.setBlock(k, b.GetOrgId(), b.GetId(), now.Add(ttl), b.GetEndUnixMs())
	}
	if old := t.blocks.entries.get(k); old != nil && old.id == b.GetId() {
		t.dropBlock(k, old)
	}
	return true
}

// detectEnvs maps every environment in the table to its project and organization.
func (s *Server) detectEnvs() map[*detScope][2]string {
	out := map[*detScope][2]string{}
	for _, e := range s.tab.Load().hosts {
		if h := e.detect; h != nil {
			out[h.scope] = [2]string{h.ProjectID, h.org}
		}
	}
	return out
}

// confirm takes the reports off the queue that the panel has dealt with. revs says which state of
// each; a panel that does not (0) is believed unless the detection changed since it was sent.
func (s *Server) confirm(ids []string, revs ...uint32) {
	q := &s.detect.reports
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, id := range ids {
		p := q.items[id]
		if p == nil {
			continue
		}
		if i < len(revs) && revs[i] != 0 {
			if p.d.Rev <= revs[i] {
				q.remove(id)
			}
		} else if !p.sent.IsZero() {
			q.remove(id)
		}
	}
}

// savedBans is the ban file: what a restarted agent enforces before the panel is back.
type savedBans struct {
	Bans    []savedBan          `json:"bans"`
	Pending []core.WAFDetection `json:"pending"`
}
type savedBan struct {
	ID     string    `json:"id"`
	OrgID  string    `json:"org_id"`
	Scope  string    `json:"scope_id"`
	Client string    `json:"client"`
	Until  time.Time `json:"until"`           // zero: a permanent block
	Block  bool      `json:"block,omitempty"` // an entry of the block list
	EndMS  int64     `json:"end_ms,omitempty"`
}

func (s *Server) banFile() string {
	if s.cfg.StateFile == "" {
		return ""
	}
	return s.cfg.StateFile + ".bans"
}

// saveBans writes the table when it changed. Never on a request's path: the upkeep loop and
// ApplyBans call it. It reports whether the file holds what the table does.
func (s *Server) saveBans() bool {
	d := s.detect
	path := s.banFile()
	if path == "" {
		return false
	}
	s.banSave.Lock()
	defer s.banSave.Unlock()
	if !d.bans.dirty.Swap(false) {
		return true
	}
	var out savedBans
	d.bans.mu.Lock()
	for k, b := range d.bans.bans.all() {
		out.Bans = append(out.Bans, savedBan{ID: b.id, OrgID: b.org, Scope: k.scope, Client: core.WAFClientText(core.WAFBanPrefix(k.client)), Until: b.end().UTC(), EndMS: b.endMS})
	}
	for k, b := range d.bans.blocks.entries.all() {
		out.Bans = append(out.Bans, savedBan{ID: b.id, OrgID: b.org, Scope: k.scope, Client: core.WAFClientText(k.prefix), Until: b.end().UTC(), Block: true, EndMS: b.endMS})
	}
	d.bans.mu.Unlock()
	d.reports.mu.Lock()
	for _, p := range d.reports.items {
		if p.d.Level == core.WAFLevelBan && !p.d.Shadow {
			out.Pending = append(out.Pending, p.d)
		}
	}
	d.reports.mu.Unlock()
	b, err := json.Marshal(out)
	if err == nil {
		err = atomicfile.Write(path, b, 0o600)
	}
	if err != nil {
		d.bans.dirty.Store(true)
		s.log.Warn("edge: save bans", "err", err)
	}
	return err == nil
}

func (s *Server) loadBans() {
	path := s.banFile()
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("edge: read bans", "err", err)
		}
		return
	}
	defer f.Close()
	var in savedBans
	if err := json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&in); err != nil {
		s.log.Warn("edge: the saved bans are corrupt; waiting for the panel", "err", err)
		return
	}
	now := s.cfg.Now()
	latest := now.Add(core.WAFMaxBanMinutes * time.Minute)
	t := &s.detect.bans
	t.mu.Lock()
	for _, b := range in.Bans {
		if b.Block {
			p, err := core.ParseWAFBlock(b.Client)
			if err == nil && b.ID != "" && b.OrgID != "" && b.Scope != "" && (b.Until.IsZero() || b.Until.After(now) && !b.Until.After(now.Add(core.WAFMaxBlockMinutes*time.Minute))) {
				t.setBlock(blockKey{b.Scope, p}, b.OrgID, b.ID, b.Until, b.EndMS)
			}
			continue
		}
		p, err := core.ParseWAFClient(b.Client)
		// An end further away than any ban lasts means the clock went back: drop it.
		if err != nil || b.ID == "" || b.OrgID == "" || b.Scope == "" || !b.Until.After(now) || b.Until.After(latest) {
			continue
		}
		t.set(banKey{b.Scope, p.Addr()}, b.OrgID, b.ID, b.Until, b.EndMS)
	}
	t.mu.Unlock()
	for _, d := range in.Pending {
		if d.ID != "" && d.OrgID != "" {
			s.detect.reports.put(d, now)
		}
	}
}
