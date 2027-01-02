package waf

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Attack detection, the panel's half (docs/WAF.md "Attack detection"). The ingress nodes judge
// and ban on their own; the panel keeps the record, decides how long a repeated ban lasts, and
// passes every ban to the other nodes. The store is the truth: what a node is told is always the
// difference between the bans stored and the ones it was told before, so a lost, repeated or
// reordered message, a restart of either side and a second panel all end at the same set.

const (
	detectionTick = 30 * time.Second
	// detectionStrikes is how long a ban counts against its client once it is over.
	detectionStrikes = 24 * time.Hour
	detectionMerge   = 10 * time.Minute
	detectionPrune   = 20 // ticks
	banPushTimeout   = 10 * time.Second
	maxReportBytes   = 2 << 20
	releaseWait      = 5 * time.Second // for the nodes to confirm a lifted ban
	// banRetry is after how long a node that could not take or save everything gets it all again.
	banRetry = 2 * time.Minute
)

type banKey struct{ scopeID, client string }

type recentKey struct {
	banKey
	env    string
	shadow bool
}

type recentLevel struct {
	id string
	at time.Time
}

type sentBan struct {
	id    string
	until time.Time
}

// confirmation is a state of a detection that the panel has dealt with.
type confirmation struct {
	id  string
	rev uint32
}

// nodeBans is what one connection of a node was told.
type nodeBans struct {
	send       chan struct{} // holds one token: one push at a time; taken without detections.mu, guards warned
	pushing    bool          // pushSoon has a push under way, and another is wanted after it
	again      bool
	epoch      string
	order      uint64 // of the epoch; a node refuses one older than its own
	seq        uint64 // what the node confirmed
	last       uint64 // the last number given out: no two messages share one
	full       bool   // the next push replaces the node's set
	synced     bool
	warned     bool // that the node refuses the list; once, not every tick
	sent       map[banKey]sentBan
	confirmed  []confirmation
	redo       map[banKey]bool            // tell again: the node may have replaced what it was told
	sentBlocks map[string]core.WAFIPBlock // by ID
	sightings  []core.WAFSighting         // to tell it
	lift       map[banKey]string          // bans only this node made and the panel does not accept
	// What the node said of the list it holds. unverified: an older agent, which only says ok.
	refused             int
	unsaved, unverified bool
	omitted             int       // in force, but more than a node holds
	retryAt             time.Time // send everything again then
}

type detections struct {
	work   sync.Mutex // one writer of the store and the book at a time
	mu     sync.Mutex
	bans   map[banKey]core.WAFDetection // in force
	blocks map[string]core.WAFIPBlock   // the IP block list in force, by ID
	// blocksOmitted is how many entries in force do not fit on a node.
	blocksOmitted int
	order         uint64 // the last epoch's
	nodes         map[string]*nodeBans
	// The latest level below a ban by client, to keep one entry when several nodes see the same
	// thing: every node scores what an application reports. Guarded by work.
	recent map[recentKey]recentLevel

	ingest chan batch
	wake   chan struct{}
	now    func() time.Time
	events eventRelay
	groups map[groupKey]map[string]sighting // what the nodes saw within a day; guarded by mu
	swept  time.Time                        // when groups was last cleaned
}

func newDetections() detections {
	return detections{bans: map[banKey]core.WAFDetection{}, blocks: map[string]core.WAFIPBlock{}, recent: map[recentKey]recentLevel{}, nodes: map[string]*nodeBans{}, ingest: make(chan batch, 64), wake: make(chan struct{}, 1), now: time.Now}
}

// node returns the node's state. The caller holds mu.
func (d *detections) node(id string) *nodeBans {
	n := d.nodes[id]
	if n == nil {
		n = &nodeBans{send: make(chan struct{}, 1), lift: map[banKey]string{}}
		n.reset(d.nextOrder())
		d.nodes[id] = n
	}
	return n
}

// nextOrder numbers the epochs by the clock, so that those of a restarted panel come after the ones
// before it. Should the clock have gone back, pushList moves past what a node reports.
func (d *detections) nextOrder() uint64 {
	d.order = max(d.order+1, uint64(max(d.now().UnixNano(), 0)))
	return d.order
}

func (n *nodeBans) reset(order uint64) {
	n.epoch, n.order, n.seq, n.last, n.full, n.synced = ids.New("bep_"), order, 0, 0, true, false
	n.refused, n.unsaved, n.unverified, n.retryAt = 0, false, false, time.Time{}
	n.sentBlocks = map[string]core.WAFIPBlock{}
	n.sent, n.redo = map[banKey]sentBan{}, map[banKey]bool{}
	// lift stays, like confirmed: a node keeps a ban it has reported and not had confirmed, a full
	// set or not, and the confirmation alone would leave it there.
}

// hello: a new connection knows nothing of what the old one was told.
func (d *detections) hello(node string) {
	d.mu.Lock()
	nb := d.node(node)
	nb.reset(d.nextOrder())
	nb.sightings = d.sightings() // a restarted node remembers none
	d.mu.Unlock()
	d.kick()
}

func (d *detections) kick() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

type detectionCaps interface {
	SupportsAttackDetection(nodeID string) bool
}

func (m *Manager) supportsDetection(node string) bool {
	c, ok := m.c.Agents.(detectionCaps)
	return ok && c.SupportsAttackDetection(node)
}

// States of a node in DetectionNodes.
const (
	DetectionOK          = "ok"
	DetectionSyncing     = "syncing"     // connected, and has not confirmed the current bans
	DetectionOffline     = "offline"     // keeps the bans it has until they end
	DetectionUnsupported = "unsupported" // an older agent: detects and bans nothing
	DetectionPartial     = "partial"     // connected, and has no room for a part of the list
	DetectionUnsaved     = "unsaved"     // enforces the list, and would lose it with a restart
	DetectionUnverified  = "unverified"  // took the list, and is too old to say whether all of it
	// BlockNodes only: the node has the list, and has not confirmed the routes that send every
	// blocked host through its edge.
	DetectionRoutes = "routes"
)

type DetectionNode struct {
	Node  string `json:"node"`
	State string `json:"state"`
	// Missing is how many entries the node does not hold (partial).
	Missing int `json:"missing,omitempty"`
	// ListVersion is the version of the ban and block list the node confirmed on its connection,
	// RouteVersion that of the routes (BlockNodes only).
	ListVersion  uint64 `json:"list_version,omitempty"`
	RouteVersion string `json:"route_version,omitempty"`
}

// DetectionNodes says for every ingress node whether detection runs on it.
func (m *Manager) DetectionNodes(ctx context.Context) ([]DetectionNode, error) {
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	out := []DetectionNode{}
	for _, n := range nodes {
		if !n.Ingress {
			continue
		}
		st := DetectionNode{Node: n.ID, State: DetectionOffline}
		if m.c.Agents != nil && m.c.Agents.Connected(n.ID) {
			st.State = DetectionSyncing
			m.det.mu.Lock()
			if nb := m.det.nodes[n.ID]; nb != nil && nb.synced {
				st.Missing, st.ListVersion = nb.refused+nb.omitted, nb.seq
				switch {
				case st.Missing > 0:
					st.State = DetectionPartial
				case nb.unsaved:
					st.State = DetectionUnsaved
				case nb.unverified:
					st.State = DetectionUnverified
				default:
					st.State = DetectionOK
				}
			}
			m.det.mu.Unlock()
			if !m.supportsDetection(n.ID) {
				st = DetectionNode{Node: n.ID, State: DetectionUnsupported}
			}
		}
		out = append(out, st)
	}
	return out, nil
}

// KickDetections applies changed settings to the bans in force soon.
func (m *Manager) KickDetections() { m.det.kick() }

// ReceiveDetections takes a node's report. A full queue drops it: the node repeats what was not
// confirmed.
func (m *Manager) ReceiveDetections(node string, b []byte) {
	if len(b) > maxReportBytes {
		return
	}
	select {
	case m.det.ingest <- batch{node: node, data: slices.Clone(b)}:
	default:
	}
}

func (m *Manager) runDetections(ctx context.Context) {
	tick := time.NewTicker(detectionTick)
	defer tick.Stop()
	m.det.kick()
	for n := 0; ; {
		select {
		case <-ctx.Done():
			return
		case b := <-m.det.ingest:
			m.ingestDetections(ctx, b)
			m.pushSoon(ctx)
		case <-m.det.wake:
			m.reloadBans(ctx)
			m.pushSoon(ctx)
		case <-tick.C:
			if n++; n%detectionPrune == 0 {
				m.pruneDetections(ctx)
			}
			m.reloadBans(ctx)
			m.det.mu.Lock()
			m.det.sweepGroups()
			m.det.mu.Unlock()
			m.pushSoon(ctx)
		}
	}
}

func (m *Manager) pruneDetections(ctx context.Context) {
	p, err := m.Settings(ctx)
	if err != nil {
		return
	}
	orgs, err := m.c.Store.System().ListOrgs(ctx)
	if err != nil {
		return
	}
	before := m.det.now().Add(-time.Duration(p.RetentionDays) * 24 * time.Hour)
	for _, o := range orgs {
		_ = m.c.Store.Org(o.ID).PruneWAFDetections(ctx, before)
		_ = m.c.Store.Org(o.ID).PruneWAFIPBlocks(ctx, before)
	}
	_ = m.c.Store.System().PlatformIPBlocks().PruneWAFIPBlocks(ctx, before)
}

func detectionPolicy(s *core.WAFSettings, kind core.EnvKind) core.WAFDetectionPolicy {
	return core.WAFDetectionFor(*s, kind)
}

func allowed(list []string, client netip.Prefix) bool {
	return slices.ContainsFunc(list, func(s string) bool {
		p, err := core.ParseIPOrPrefix(s)
		return err == nil && p.Overlaps(client)
	})
}

// reloadBans reads the bans in force, and ends those their own settings no longer allow: an
// environment that went back to observing must not show bans nobody enforces.
func (m *Manager) reloadBans(ctx context.Context) {
	m.det.work.Lock()
	defer m.det.work.Unlock()
	orgs, err := m.c.Store.System().ListOrgs(ctx)
	if err != nil {
		return
	}
	trusted, err := m.trustedProxies(ctx)
	if err != nil {
		return
	}
	now := m.det.now()
	blocks, omitted, err := m.readBlocks(ctx, orgs, trusted, now)
	if err != nil {
		slog.Warn("waf: read IP blocks; the nodes keep what they have", "err", err)
		return
	}
	next := map[banKey]core.WAFDetection{}
	for _, o := range orgs {
		os := m.c.Store.Org(o.ID)
		bans, err := os.WAFBans(ctx, now, core.WAFMaxOrgBans)
		if err != nil {
			slog.Warn("waf: read bans; the nodes keep what they have", "err", err)
			return
		}
		settings := map[string]*core.WAFSettings{}
		envs := map[string]*core.Environment{}
		for _, d := range bans {
			client, err := core.ParseWAFClient(d.Client)
			if err != nil {
				continue
			}
			s, env := settings[d.ProjectID], envs[d.EnvironmentID]
			if s == nil {
				if s, err = os.WAFSettings(ctx, d.ProjectID); err != nil {
					return
				}
				settings[d.ProjectID] = s
			}
			if env == nil {
				if env, err = os.Environment(ctx, d.EnvironmentID); err != nil {
					return
				}
				envs[d.EnvironmentID] = env
			}
			p := detectionPolicy(s, env.Kind)
			if env.Status == core.EnvDeleted || p.Mode != core.WAFDetectEnforce || p.BanScope != d.Scope || allowed(p.AllowIPs, client) || allowed(trusted, client) {
				if _, err := os.ReleaseWAFDetection(ctx, d.ID, "", now); err != nil && !errors.Is(err, core.ErrConflict) {
					slog.Warn("waf: end a ban after a settings change", "err", err)
				}
				continue
			}
			k := banKey{d.ScopeID, d.Client}
			// Two panels may have stored one each for the same client: the later end holds.
			if old, ok := next[k]; !ok || d.ExpiresAt.After(*old.ExpiresAt) {
				next[k] = d
			}
		}
	}
	m.det.mu.Lock()
	m.det.bans, m.det.blocks, m.det.blocksOmitted = next, blocks, omitted
	m.det.mu.Unlock()
}

func (m *Manager) trustedProxies(ctx context.Context) ([]string, error) {
	c, err := m.ClientIP(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append(slices.Clone(c.TrustedCIDRs), m.ranges.CIDRs...), nil
}

var detectionID = regexp.MustCompile(`^[0-9]{20}-wfd_[0-9a-f]{20}$`)

// cleanDetection bounds what a node reported and keeps nothing it does not know. skew is how far
// the node's clock is behind.
func cleanDetection(d *core.WAFDetection, now time.Time, skew time.Duration) bool {
	if !detectionID.MatchString(d.ID) || core.WAFLevelRank(d.Level) == 0 || len(d.Host) > 253 {
		return false
	}
	client, err := core.ParseWAFClient(d.Client)
	if err != nil {
		return false
	}
	d.Client = core.WAFClientText(client)
	if len(d.Signals) > len(core.WAFSignals()) {
		return false
	}
	for i := range d.Signals {
		sig := &d.Signals[i]
		if !slices.ContainsFunc(core.WAFSignals(), func(s core.WAFSignalSpec) bool { return s.Kind == sig.Kind }) {
			return false
		}
		if sig.Kind != core.WAFSignalApp {
			sig.Types = nil
		} else if slices.ContainsFunc(sig.Types, func(t string) bool { return !slices.Contains(core.WAFAppEventTypes(), t) }) || len(sig.Types) > len(core.WAFAppEventTypes()) {
			return false
		}
		sig.Count, sig.Points = min(max(sig.Count, 0), maxEventCount), min(max(sig.Points, 0), 1000)
	}
	d.Score, d.Requests = min(max(d.Score, 0), 1000), min(max(d.Requests, 0), maxEventCount)
	d.WindowMinutes = min(max(d.WindowMinutes, 1), core.WAFMaxWindowMinutes)
	// An episode may be long and its news old: a time out of bounds goes to the nearer bound, never
	// from the past to now, which would bring back a ban that is over.
	at := func(t time.Time, oldest time.Duration) time.Time {
		t = t.Add(skew)
		if t.After(now) {
			t = now
		} else if limit := now.Add(-oldest); t.Before(limit) {
			t = limit
		}
		return t.UTC()
	}
	d.UpdatedAt = at(d.UpdatedAt, 2*24*time.Hour)
	if d.StartedAt = at(d.StartedAt, 31*24*time.Hour); d.StartedAt.After(d.UpdatedAt) {
		d.StartedAt = d.UpdatedAt
	}
	if d.ExpiresAt != nil {
		// Only to know whether the node's ban is over already; the length is the panel's.
		end := d.ExpiresAt.Add(skew).UTC()
		d.ExpiresAt = &end
	}
	d.Strike, d.Blocked, d.ReleasedAt, d.ReleasedBy = 0, 0, nil, ""
	return true
}

// banLength is how long the strike-th ban within a day lasts.
func banLength(p core.WAFDetectionPolicy, strike int) time.Duration {
	n := p.BanMinutes
	if strike >= 2 {
		n = p.RepeatBanMinutes
	}
	if strike >= 3 {
		n = p.MaxBanMinutes
	}
	return time.Duration(min(n, p.MaxBanMinutes, core.WAFMaxBanMinutes)) * time.Minute
}

func (m *Manager) ingestDetections(ctx context.Context, b batch) {
	var rep core.WAFDetectionReport
	if json.Unmarshal(b.data, &rep) != nil || len(rep.Detections) > core.WAFMaxReportDetections || len(rep.Hits) > core.WAFMaxReportHits || len(rep.Events) > core.WAFMaxReportEvents || len(rep.Sightings) > core.WAFMaxReportSightings {
		return
	}
	n, err := m.c.Store.System().Node(ctx, b.node)
	if err != nil || !n.Ingress {
		return
	}
	m.relayEvents(ctx, b.node, rep.Events)
	now := m.det.now()
	var skew time.Duration
	// Under a few seconds it is the way here, not the clock.
	if d := now.Sub(rep.SentAt); !rep.SentAt.IsZero() && d.Abs() > 5*time.Second {
		skew = d
	}
	m.takeSightings(ctx, b.node, rep.Sightings, skew)
	trusted, err := m.trustedProxies(ctx)
	if err != nil {
		return
	}
	m.det.work.Lock()
	defer m.det.work.Unlock()
	for _, d := range rep.Detections {
		scope := banKey{d.ScopeID, d.Client}
		holds := d.Level == core.WAFLevelBan && !d.Shadow // the node enforces a ban of its own
		out := outcome{}
		if cleanDetection(&d, now, skew) {
			if out, err = m.storeDetection(ctx, b.node, &d, trusted, now); err != nil {
				// Not confirmed: the node keeps its ban and says it again.
				slog.Warn("waf: store a detection", "node", b.node, "err", err)
				continue
			}
		}
		m.det.mu.Lock()
		nb := m.det.node(b.node)
		if c := (confirmation{d.ID, d.Rev}); d.ID != "" && !slices.Contains(nb.confirmed, c) {
			nb.confirmed = append(nb.confirmed, c)
		}
		// Only for a ban: lifting also makes the node forget the client, which would keep one
		// that is merely being watched from ever climbing.
		if holds && (!out.inForce || out.key != scope) {
			nb.lift[scope] = d.ID
		}
		if out.inForce {
			nb.redo[out.key] = true
			m.det.bans[out.key] = out.ban
		}
		m.det.mu.Unlock()
	}
	for _, h := range rep.Hits {
		if h.OrgID == "" || h.ID == "" || h.Count < 1 {
			continue
		}
		add := m.c.Store.Org(h.OrgID).AddWAFDetectionHits
		if isBlockID(h.ID) {
			add = m.blockHits(h.OrgID)
		}
		if err := add(ctx, h.ID, min(h.Count, maxEventCount)); err != nil && !errors.Is(err, core.ErrNotFound) {
			slog.Warn("waf: count refused requests", "err", err)
		}
	}
}

// outcome is what became of a reported detection. inForce: key is banned by ban.
type outcome struct {
	inForce bool
	key     banKey
	ban     core.WAFDetection
}

// storeDetection checks a report against the organization's own data and settings, and stores it.
// An error means it should be tried again; a report that is refused is no error.
func (m *Manager) storeDetection(ctx context.Context, node string, d *core.WAFDetection, trusted []string, now time.Time) (outcome, error) {
	none := outcome{}
	refuse := func(err error) (outcome, error) {
		if errors.Is(err, core.ErrNotFound) {
			return none, nil
		}
		return none, err
	}
	os := m.c.Store.Org(d.OrgID)
	env, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil {
		return refuse(err)
	}
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return refuse(err)
	}
	if env.ProjectID != svc.ProjectID || env.Status == core.EnvDeleted {
		return none, nil
	}
	domains, err := os.Domains(ctx, d.ServiceID, d.EnvironmentID)
	if err != nil {
		return refuse(err)
	}
	if !slices.ContainsFunc(domains, func(x core.Domain) bool { return strings.EqualFold(x.Hostname, d.Host) }) {
		return none, nil
	}
	settings, err := os.WAFSettings(ctx, env.ProjectID)
	if err != nil {
		return refuse(err)
	}
	p := detectionPolicy(settings, env.Kind)
	client, _ := core.ParseWAFClient(d.Client)
	if p.Mode == core.WAFDetectOff || allowed(p.AllowIPs, client) || allowed(trusted, client) {
		return none, nil
	}
	d.ProjectID, d.Nodes = env.ProjectID, []string{node}
	d.Shadow = d.Shadow || p.Mode != core.WAFDetectEnforce
	d.Scope = p.BanScope
	switch p.BanScope {
	case core.WAFBanEnvironment:
		d.ScopeID = env.ID
	case core.WAFBanProject:
		d.ScopeID = env.ProjectID
	case core.WAFBanOrganization:
		d.ScopeID = d.OrgID
	}
	key := banKey{d.ScopeID, d.Client}

	prev, err := os.WAFDetection(ctx, d.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return none, err
	}
	if prev != nil && (core.WAFLevelRank(prev.Level) >= core.WAFLevelRank(d.Level) || d.Rev < prev.Rev) {
		// Said before, or older than what was said. What was decided then stands.
		if prev.BanActive(now) {
			return outcome{inForce: true, key: banKey{prev.ScopeID, prev.Client}, ban: *prev}, nil
		}
		return none, nil
	}
	ended := d.ExpiresAt
	d.ExpiresAt = nil
	if d.Level != core.WAFLevelBan {
		if err := m.putLevel(ctx, os, key, d, prev == nil, now); err != nil {
			return refuse(err)
		}
		// Another node may have the client banned already.
		return m.inForce(key, now), nil
	}
	if d.Shadow {
		until := d.UpdatedAt.Add(banLength(p, 1))
		d.ExpiresAt, d.Strike = &until, 1
		_, err := refuse(os.PutWAFDetection(ctx, *d))
		return none, err
	}
	if cur := m.inForce(key, now); cur.inForce && cur.ban.ID != d.ID {
		// Two nodes caught the client at the same time: one ban, both as its source.
		if !slices.Contains(cur.ban.Nodes, node) && len(cur.ban.Nodes) < 64 {
			cur.ban.Nodes = append(slices.Clone(cur.ban.Nodes), node)
			cur.ban.Score, cur.ban.UpdatedAt = max(cur.ban.Score, d.Score), now.UTC()
			if err := os.PutWAFDetection(ctx, cur.ban); err != nil {
				return refuse(err)
			}
		}
		return cur, nil
	}
	past, err := os.WAFClientBans(ctx, d.ScopeID, d.Client, now.Add(-detectionStrikes-core.WAFMaxBanMinutes*time.Minute))
	if err != nil {
		return none, err
	}
	d.Strike = 1
	for _, b := range past {
		switch {
		case b.ReleasedAt != nil && !d.UpdatedAt.After(*b.ReleasedAt):
			return none, nil // decided before someone lifted the client's ban: it was on its way here
		case b.ReleasedAt == nil && b.ID != d.ID && b.ExpiresAt != nil && now.Sub(*b.ExpiresAt) < detectionStrikes:
			d.Strike++
		}
	}
	if m.orgBans(d.OrgID) >= core.WAFMaxOrgBans {
		d.Level, d.Strike = core.WAFLevelLimit, 0
		_, err := refuse(os.PutWAFDetection(ctx, *d))
		return none, err
	}
	until := d.UpdatedAt.Add(banLength(p, d.Strike))
	if ended != nil && !ended.After(now) && ended.Before(until) {
		// The node was cut off and its ban has run out. A repeat would last longer, but a ban
		// that is over is never brought back.
		until = *ended
	}
	d.ExpiresAt = &until
	if err := os.PutWAFDetection(ctx, *d); err != nil {
		return refuse(err)
	}
	if !d.BanActive(now) {
		return none, nil // over before the panel heard of it; kept as history
	}
	return outcome{inForce: true, key: key, ban: *d}, nil
}

// putLevel stores a level below a ban, on the entry another node made for the same client within
// detectionMerge if there is one.
func (m *Manager) putLevel(ctx context.Context, os store.OrgStore, key banKey, d *core.WAFDetection, fresh bool, now time.Time) error {
	rk := recentKey{key, d.EnvironmentID, d.Shadow}
	if r, ok := m.det.recent[rk]; ok && fresh && r.id != d.ID && now.Sub(r.at) < detectionMerge {
		old, err := os.WAFDetection(ctx, r.id)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		if err == nil && old.Level != core.WAFLevelBan {
			if !slices.Contains(old.Nodes, d.Nodes[0]) && len(old.Nodes) < 64 {
				old.Nodes = append(slices.Clone(old.Nodes), d.Nodes[0])
			}
			if d.Score > old.Score {
				old.Score, old.WindowMinutes, old.Requests, old.Signals = d.Score, d.WindowMinutes, d.Requests, d.Signals
			}
			if core.WAFLevelRank(d.Level) > core.WAFLevelRank(old.Level) {
				old.Level = d.Level
			}
			if d.UpdatedAt.After(old.UpdatedAt) {
				old.UpdatedAt = d.UpdatedAt
			}
			return os.PutWAFDetection(ctx, *old)
		}
	}
	if err := os.PutWAFDetection(ctx, *d); err != nil {
		return err
	}
	if len(m.det.recent) >= 4096 {
		maps.DeleteFunc(m.det.recent, func(_ recentKey, r recentLevel) bool { return now.Sub(r.at) >= detectionMerge })
	}
	if len(m.det.recent) < 4096 {
		m.det.recent[rk] = recentLevel{d.ID, now}
	}
	return nil
}

func (m *Manager) inForce(k banKey, now time.Time) outcome {
	m.det.mu.Lock()
	defer m.det.mu.Unlock()
	b, ok := m.det.bans[k]
	return outcome{inForce: ok && b.BanActive(now), key: k, ban: b}
}

func (m *Manager) orgBans(org string) (n int) {
	m.det.mu.Lock()
	defer m.det.mu.Unlock()
	for _, b := range m.det.bans {
		if b.OrgID == org {
			n++
		}
	}
	return n
}

// ReleaseBan lifts a ban and tells the nodes. pending lists the ingress nodes that have not
// confirmed yet: an offline node keeps the ban until it reconnects or the ban ends.
func (m *Manager) ReleaseBan(ctx context.Context, os store.OrgStore, id, by string) (d *core.WAFDetection, pending []string, err error) {
	m.det.work.Lock()
	d, err = os.ReleaseWAFDetection(ctx, id, by, m.det.now())
	if err == nil {
		m.det.mu.Lock()
		if b, ok := m.det.bans[banKey{d.ScopeID, d.Client}]; ok && b.ID == d.ID {
			delete(m.det.bans, banKey{d.ScopeID, d.Client})
		}
		m.det.mu.Unlock()
	}
	m.det.work.Unlock()
	if err != nil {
		return nil, nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, releaseWait)
	m.pushBans(cctx)
	cancel()
	nodes, err := m.DetectionNodes(ctx)
	if err != nil {
		return d, nil, nil // lifted all the same
	}
	for _, n := range nodes {
		if n.State == DetectionSyncing || n.State == DetectionOffline || n.State == DetectionUnverified {
			pending = append(pending, n.Node)
		}
	}
	return d, pending, nil
}

// pushTargets are the connected ingress nodes that take bans.
func (m *Manager) pushTargets(ctx context.Context) (out []string) {
	if m.c.Agents == nil {
		return nil
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil
	}
	for _, n := range nodes {
		if n.Ingress && m.c.Agents.Connected(n.ID) && m.supportsDetection(n.ID) {
			out = append(out, n.ID)
		}
	}
	return out
}

// pushBans brings every connected node up to date and waits for it, until ctx ends at the latest.
func (m *Manager) pushBans(ctx context.Context) {
	var wg sync.WaitGroup
	for _, node := range m.pushTargets(ctx) {
		wg.Go(func() { m.pushNode(ctx, node) })
	}
	wg.Wait()
}

// pushSoon does the same without waiting: a node that does not answer delays neither the reports
// of the others nor what they are told. A node has one push under way and at most one after it.
func (m *Manager) pushSoon(ctx context.Context) {
	for _, node := range m.pushTargets(ctx) {
		m.det.mu.Lock()
		nb := m.det.node(node)
		start := !nb.pushing
		nb.pushing, nb.again = true, !start
		m.det.mu.Unlock()
		if !start {
			continue
		}
		go func() {
			for {
				m.pushNode(ctx, node)
				m.det.mu.Lock()
				more := nb.again && ctx.Err() == nil
				nb.again = false
				nb.pushing = more
				m.det.mu.Unlock()
				if !more {
					return
				}
			}
		}()
	}
}

func (m *Manager) pushNode(ctx context.Context, node string) {
	m.det.mu.Lock()
	nb := m.det.node(node)
	m.det.mu.Unlock()
	select {
	case nb.send <- struct{}{}:
	case <-ctx.Done():
		// Another push is stuck on this node: what it has not been told is not in force there.
		m.det.mu.Lock()
		nb.synced = false
		m.det.mu.Unlock()
		return
	}
	defer func() { <-nb.send }()
	if m.pushList(ctx, node, nb) {
		m.pushSightings(ctx, node, nb)
	}
}

// pushList sends the bans and reports whether the node answers.
func (m *Manager) pushList(ctx context.Context, node string, nb *nodeBans) bool {
	reason := ""
	// Once more when the node says it is out of step: that push is the full set.
	for range 2 {
		msg, commit := m.nextPush(nb, m.supportsBlocks(node))
		if msg == nil {
			return true
		}
		cctx, cancel := context.WithTimeout(ctx, banPushTimeout)
		res, err := m.c.Agents.Send(cctx, node, &agentpb.PanelMessage{RequestId: ids.New("req_"), Cmd: &agentpb.PanelMessage_WafBans{WafBans: msg}})
		cancel()
		held := res.GetWafBans()
		if err == nil && res.GetOk() && (held == nil || held.Epoch == msg.Epoch && held.Seq == msg.Seq) {
			commit(held)
			nb.warned = false
			return true
		}
		m.det.mu.Lock()
		if nb.epoch == msg.Epoch && held.GetEpochOrder() >= msg.EpochOrder && held.GetEpoch() != msg.Epoch {
			// It holds the list of a panel whose clock was ahead of this one's.
			m.det.order = max(m.det.order, held.EpochOrder)
			nb.reset(m.det.nextOrder())
		} else if nb.epoch == msg.Epoch {
			// It may or may not have applied this. A full set settles it either way.
			nb.full, nb.synced = true, false
		}
		m.det.mu.Unlock()
		if err != nil {
			return false // the next tick tries again
		}
		reason = res.GetError()
	}
	if !nb.warned {
		nb.warned = true
		slog.Warn("waf: the node did not take the ban list", "node", node, "err", reason)
	}
	return true
}

// nodeList is the bans a node should have: all in force, or when there are more than it holds the
// same ones every time, those it has first, and how many are left out. The caller holds mu.
func (d *detections) nodeList(nb *nodeBans, now time.Time) (list []banKey, omitted int) {
	out := make([]banKey, 0, len(d.bans))
	for k, b := range d.bans {
		if b.BanActive(now) {
			out = append(out, k)
		}
	}
	if len(out) <= core.WAFMaxNodeBans {
		return out, 0
	}
	slices.SortFunc(out, func(a, b banKey) int {
		_, x := nb.sent[a]
		_, y := nb.sent[b]
		if x != y {
			if x {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(a.scopeID, b.scopeID), strings.Compare(a.client, b.client))
	})
	return out[:core.WAFMaxNodeBans], len(out) - core.WAFMaxNodeBans
}

// nextPush builds the message that brings a node up to date, and the function that records that
// it did. Nil: it is up to date.
func (m *Manager) nextPush(nb *nodeBans, blocks bool) (*agentpb.SetWAFBans, func(*agentpb.WAFBansResult)) {
	d := &m.det
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if !nb.retryAt.IsZero() && !now.Before(nb.retryAt) {
		nb.full = true
	}
	msg := &agentpb.SetWAFBans{Epoch: nb.epoch, EpochOrder: nb.order, Base: nb.seq, Seq: nb.last + 1, Full: nb.full}
	confirmed := map[confirmation]bool{}
	for _, c := range nb.confirmed {
		msg.Confirmed, msg.ConfirmedRevs = append(msg.Confirmed, c.id), append(msg.ConfirmedRevs, c.rev)
		confirmed[c] = true
	}
	sent := map[banKey]sentBan{}
	list, omitted := d.nodeList(nb, now)
	if nb.omitted = omitted; blocks {
		nb.omitted += d.blocksOmitted
	}
	for _, k := range list {
		b := d.bans[k]
		s := sentBan{b.ID, *b.ExpiresAt}
		sent[k] = s
		if old, ok := nb.sent[k]; nb.full || !ok || old != s || nb.redo[k] {
			left := b.ExpiresAt.Sub(now)
			msg.Bans = append(msg.Bans, &agentpb.WAFBan{Id: b.ID, OrgId: b.OrgID, ScopeId: k.scopeID, Client: k.client, TtlSeconds: uint32((left + time.Second - 1) / time.Second), EndUnixMs: b.ExpiresAt.UnixMilli()})
		}
	}
	lift := maps.Clone(nb.lift)
	for k, s := range nb.sent {
		// One that ran out needs no message: the node knows its end.
		if _, still := sent[k]; !still && s.until.After(now) {
			lift[k] = s.id
		}
	}
	for k, id := range lift {
		if _, banned := sent[k]; banned || id == "" || k.scopeID == "" {
			continue
		}
		msg.Bans = append(msg.Bans, &agentpb.WAFBan{Id: id, OrgId: "-", ScopeId: k.scopeID, Client: k.client})
	}
	sentBlocks := map[string]core.WAFIPBlock{}
	if blocks {
		sentBlocks = d.blockPush(nb, msg, now)
	}
	if !nb.full && len(msg.Bans) == 0 && len(msg.Confirmed) == 0 {
		nb.synced = true
		return nil, nil
	}
	nb.last++
	nb.redo = map[banKey]bool{} // if this push fails the next one is the full set
	return msg, func(held *agentpb.WAFBansResult) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if nb.epoch != msg.Epoch {
			return // it reconnected meanwhile
		}
		nb.seq, nb.full, nb.synced, nb.sent, nb.sentBlocks = msg.Seq, false, true, sent, sentBlocks
		nb.confirmed = slices.DeleteFunc(nb.confirmed, func(c confirmation) bool { return confirmed[c] })
		if msg.Full {
			nb.refused = 0 // what was missing was in this one again
		}
		nb.refused += int(held.GetRefused())
		nb.unverified, nb.unsaved, nb.retryAt = held == nil, held != nil && !held.Persisted, time.Time{}
		if nb.refused > 0 || nb.unsaved {
			nb.retryAt = now.Add(banRetry)
		}
		for k, id := range lift {
			if nb.lift[k] == id {
				delete(nb.lift, k)
			}
		}
	}
}

// DetectionUnsupported lists the connected ingress nodes whose agent has no attack detection.
func (m *Manager) DetectionUnsupported(ctx context.Context) ([]string, error) {
	nodes, err := m.DetectionNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var out []string
	for _, n := range nodes {
		if n.State == DetectionUnsupported {
			out = append(out, n.Node)
		}
	}
	return out, nil
}
