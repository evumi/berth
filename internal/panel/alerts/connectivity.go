package alerts

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// recoveryHold keeps a node_offline or edge_no_backend incident open this long after the
// condition ended. These conditions are over in under a minute as often as not, and the
// evaluator looks every half minute: without the hold a drop that began and ended between two
// rounds would never open an incident, and a link that comes and goes would send a notice pair
// per blip.
const recoveryHold = 2 * time.Minute

// EdgeOutage is one period during which an ingress node had no usable backend for a host: it
// answered the platform 503 page while the service's containers may have been healthy on their
// own node. Until is zero while it lasts.
type EdgeOutage struct {
	NodeID, NodeName               string
	ServiceID, EnvironmentID, Host string
	Since, Until                   time.Time
	Responses                      int64  // 503 pages answered
	Reason                         string // why the backends were out: connect, timeout, status
}

func (o EdgeOutage) lasted(now time.Time) time.Duration {
	if o.Until.IsZero() {
		return now.Sub(o.Since)
	}
	return o.Until.Sub(o.Since)
}

// recent reports whether a period of length d that ended at until (zero: it has not) still
// counts: it lasted the window and is ongoing or inside the hold.
func recent(d, w time.Duration, until, now time.Time) bool {
	return d >= w && (until.IsZero() || now.Sub(until) < recoveryHold)
}

// observeEdge fires while an ingress node cannot reach any backend of a service the panel
// itself sees as healthy. That is the case nothing else catches: health checks run on the
// container's own node and stay green, and the 5xx rule needs enough requests.
//
// Only the part of an outage during which the panel saw the service healthy counts. The rest is
// the service's own (a crash and its restart, a deployment swapping containers): every ingress
// loses its backends then too, and the crash, health and deployment signals speak. While the
// panel sees the service down, and while an ingress node that reported the open incident is
// not reporting, nothing is known either way: the incident is neither opened nor resolved.
func (m *Manager) observeEdge(r *store.AlertRule, t *target, in roundInput) observation {
	o := observation{kind: KindEdgeNoBackend, t: t, rule: r}
	if r == nil || !r.Enabled {
		return o
	}
	if in.edge == nil {
		o.unknown = true
		return o
	}
	healthy := slices.ContainsFunc(t.instances, func(i core.Instance) bool {
		_, failing := in.unhealthy[i.ID]
		return i.State == core.InstanceHealthy && i.HealthReason == "" && !failing
	})
	healthySince, fired, episode := m.edgeHealth(t.key, healthy, in.now)
	if !healthy {
		o.unknown = true
		return o
	}
	w := window(r)
	outages := in.edge[t.serviceID+"|"+t.envID]
	pending := false
	// What the incident keeps: only the outages it is about. The notice below also names
	// outages that were the service's own; kept as the record of which link it was, those
	// would name ingress nodes that were fine.
	var det store.AlertIncidentDetail
	var detWorst time.Duration
	var began time.Time // the earliest start of an outage this round fires on
	for _, out := range outages {
		// Counted from when the service was last seen healthy again: an outage that began
		// before then has to last the window anew, and one that ended with the service's own
		// recovery never does.
		from, end := out.Since, in.now
		if healthySince.After(from) {
			from = healthySince
		}
		if !out.Until.IsZero() {
			end = out.Until
		}
		if counted := end.Sub(from); counted >= w {
			if recent(counted, w, out.Until, in.now) {
				o.firing = true
				i := slices.IndexFunc(det.IngressNodes, func(n store.AlertIncidentNode) bool { return n.ID == out.NodeID })
				if i < 0 {
					det.IngressNodes = append(det.IngressNodes, store.AlertIncidentNode{ID: out.NodeID, Name: out.NodeName})
					i = len(det.IngressNodes) - 1
				}
				det.IngressNodes[i].Responses += out.Responses // a service with several hostnames
				if counted > detWorst || det.Host == "" {
					det.Host, det.Reason, detWorst = out.Host, out.Reason, counted
				}
				if began.IsZero() || out.Since.Before(began) {
					began = out.Since
				}
			}
		} else if out.Until.IsZero() {
			pending = true // still without a backend, not yet for the window
		}
	}
	// The incident is about the outages from its first one on. An ingress reports an ended
	// outage for ten minutes, so when a link drops twice in that time the first drop is still
	// listed: it belongs to the previous incident and must not lend this one its length,
	// hostname, 503 count or ingress nodes.
	if o.firing && (episode.IsZero() || began.Before(episode)) {
		episode = began
	}
	var nodes, ids []string
	var worst time.Duration
	host, count := "", int64(0)
	for _, out := range outages {
		if !episode.IsZero() && !out.Until.IsZero() && out.Until.Before(episode) {
			continue
		}
		// What the ingress saw, whoever's outage it was: the notices name it.
		d := out.lasted(in.now)
		if d < w {
			continue
		}
		name := out.NodeName
		if name == "" {
			name = out.NodeID
		}
		if !slices.Contains(nodes, name) {
			nodes = append(nodes, name)
		}
		if !slices.Contains(ids, out.NodeID) {
			ids = append(ids, out.NodeID)
		}
		if d > worst || host == "" {
			host = out.Host
		}
		worst = max(worst, d)
		count += out.Responses
	}
	switch {
	case o.firing:
		m.edgeFired(t.key, ids, episode)
	case pending:
		// Neither news nor a recovery: an open incident (the service was restarted while the
		// ingress still cannot reach it) stays as it is until the window has passed again.
		o.unknown = true
		return o
	case len(fired) > 0:
		// The nodes that reported the outage say nothing now. A node that left (its own
		// connection to the panel dropped, often with the same link) has not seen the
		// service come back.
		if in.edgeReporting != nil && slices.ContainsFunc(fired, func(id string) bool { return !in.edgeReporting[id] }) {
			o.unknown = true
			return o
		}
		m.edgeFired(t.key, nil, time.Time{})
	}
	if len(nodes) == 0 {
		return o
	}
	slices.Sort(nodes)
	cp := *t
	cp.nodeName, cp.host, cp.count = strings.Join(nodes, ", "), host, int(count)
	if len(det.IngressNodes) > 0 {
		cp.detail = &det
	}
	o.t, o.value = &cp, worst.Truncate(time.Second).Seconds()
	return o
}

// edgeHealth notes whether the panel sees the target as healthy this round. It returns since
// when it has been (zero: as far back as this process knows), the ingress nodes whose
// outages the target's incident was last firing on and when the first of those outages began.
// A target that was not evaluated for a while (it had no live instance, so it was no target
// at all) was down until now. Right after a panel start nothing is known: an outage that spans
// the restart counts in full.
func (m *Manager) edgeHealth(key string, healthy bool, now time.Time) (healthySince time.Time, fired []string, episode time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, seen := m.edgeSeen[key]
	gap := seen && now.Sub(st.at) > 3*m.cfg.Interval
	fresh := !seen && now.Sub(m.started.UTC()) > 3*m.cfg.Interval
	switch {
	case !healthy:
		st.down = true
	case st.down || gap || fresh:
		st.down, st.healthySince = false, now
	}
	st.at = now
	m.edgeSeen[key] = st
	if len(m.edgeSeen) > 4096 { // targets that are gone; the map is rebuilt as they are seen
		for k, v := range m.edgeSeen {
			if now.Sub(v.at) > time.Hour {
				delete(m.edgeSeen, k)
			}
		}
	}
	return st.healthySince, st.fired, st.episode
}

// edgeFired remembers the ingress nodes the target's incident is firing on (nil: none) and
// when its first outage began (zero: no incident).
func (m *Manager) edgeFired(key string, ids []string, episode time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.edgeSeen[key]
	st.fired, st.episode = ids, episode
	m.edgeSeen[key] = st
}

// edgeTarget is what the evaluator remembers of a service target between rounds
// (Manager.edgeSeen): when it was last evaluated, whether the panel saw it down then, since
// when it has been healthy, the ingress nodes its incident was last firing on and when the
// first outage of that incident began.
type edgeTarget struct {
	at, healthySince time.Time
	down             bool
	fired            []string
	episode          time.Time
}

// observeNodeLinks evaluates node_offline and node_flapping from the stored disconnect history
// (agentsrv), so neither a panel restart nor a drop that fell between two rounds is lost.
// Nodes that leave by design are skipped: never connected, taken out of service, ephemeral.
func (m *Manager) observeNodeLinks(ctx context.Context, rules []store.AlertRule, nodes []core.Node, now time.Time) []observation {
	type watch struct {
		n       core.Node
		t       *target
		offline *store.AlertRule
		flap    *store.AlertRule
	}
	var watched []watch
	lookback := recoveryHold
	for _, n := range nodes {
		name := n.Name
		if name == "" {
			name = n.ID
		}
		t := &target{key: "node:" + n.ID, name: name, nodeID: n.ID}
		wt := watch{n: n, t: t, offline: resolve(rules, KindNodeOffline, t), flap: resolve(rules, KindNodeFlapping, t)}
		if wt.offline != nil && wt.offline.Enabled {
			lookback = max(lookback, window(wt.offline)+recoveryHold+briefReturn)
		}
		if wt.flap != nil && wt.flap.Enabled {
			lookback = max(lookback, window(wt.flap))
		}
		watched = append(watched, wt)
	}
	// A node away for longer than the lookback has no row here; nodeAway then counts from when
	// it was last seen, which is when it left.
	rows, err := m.cfg.Store.System().NodeDisconnects(ctx, now.Add(-lookback))
	if err != nil {
		m.cfg.Log.Warn("alert node disconnects", "err", err)
	}
	byNode := map[string][]store.NodeDisconnect{}
	for _, d := range rows {
		byNode[d.NodeID] = append(byNode[d.NodeID], d)
	}
	var out []observation
	for _, wt := range watched {
		skip := wt.n.Ephemeral || wt.n.Status == core.NodePending || wt.n.LastSeen.IsZero()
		off := observation{kind: KindNodeOffline, t: wt.t, rule: wt.offline}
		if r := wt.offline; r != nil && r.Enabled && !skip {
			switch {
			case err != nil:
				off.unknown = true
			case wt.n.OfflineState != core.NodeInService:
				// The operator took it out: being away is the point.
			default:
				off.value, off.firing = m.nodeAway(wt.n, byNode[wt.n.ID], window(r), now)
			}
		}
		flap := observation{kind: KindNodeFlapping, t: wt.t, rule: wt.flap}
		if r := wt.flap; r != nil && r.Enabled && !skip {
			if err != nil {
				flap.unknown = true
			} else {
				drops := 0
				for _, d := range byNode[wt.n.ID] {
					if !d.Clean && !d.LeftAt.Before(now.Add(-window(r))) {
						drops++
						if d.LeftAt.After(flap.evidence) {
							flap.evidence = d.LeftAt
						}
					}
				}
				flap.value, flap.firing = float64(drops), float64(drops) >= r.Threshold
			}
		}
		out = append(out, off, flap)
	}
	return out
}

// briefReturn: a node that was back for less than this and then dropped again was not back.
// On a lossy link the TLS handshake and the Hello of a new stream can get through while
// nothing reaches the agent afterwards: the panel registers the stream, the kernel aborts it
// about ten seconds later (TCP_USER_TIMEOUT, from the gRPC keepalive timeout), and one
// absence would otherwise be stored as two short ones, neither reaching the window. The agent
// ends its own outage the same way: not on a stream the panel never adopted, and not on one
// shorter than a minute (internal/agent/agent.go).
const briefReturn = time.Minute

// absences joins a node's disconnect rows (in any order) into periods away: a drop that
// follows a return shorter than briefReturn extends the previous period. An orderly close
// (an agent restart) after a short return stays a period of its own.
func absences(rows []store.NodeDisconnect) []store.NodeDisconnect {
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b store.NodeDisconnect) int { return a.LeftAt.Compare(b.LeftAt) })
	var out []store.NodeDisconnect
	for _, d := range rows {
		if n := len(out); n > 0 {
			prev := &out[n-1]
			if !prev.BackAt.IsZero() && !d.Clean && d.LeftAt.Sub(prev.BackAt) < briefReturn {
				if d.BackAt.IsZero() || d.BackAt.After(prev.BackAt) {
					prev.BackAt = d.BackAt
				}
				continue
			}
		}
		out = append(out, d)
	}
	return out
}

// nodeAway is how long the node has been away, or was the last time, in seconds, and whether
// that reaches the window: away now for at least w, or back for less than the hold after
// having been away that long. Clean rows count like the others, unlike for node_flapping: a
// node that was stopped in order is as absent as one whose link dropped, and this rule is
// about the absence. A return shorter than briefReturn does not end an absence (absences).
func (m *Manager) nodeAway(n core.Node, rows []store.NodeDisconnect, w time.Duration, now time.Time) (float64, bool) {
	started := m.started.UTC()
	if n.Status == core.NodeOffline {
		// Without a stored row the node went away with a previous panel process, which marked
		// nothing: count from this process's start, so the nodes that reconnect after a panel
		// restart are not reported as gone.
		since := n.LastSeen
		for _, d := range absences(rows) {
			if d.BackAt.IsZero() {
				since = d.LeftAt
			}
		}
		// Also with a stored row: a panel that stops cleanly ends every stream first and
		// records each, and how long it then took to come back is not the nodes' absence.
		if since.Before(started) {
			since = started
		}
		away := now.Sub(since)
		return away.Truncate(time.Second).Seconds(), away >= w
	}
	// A drop that began before this process did spans a panel restart: the node could not
	// have come back sooner, whatever it was doing.
	rows = slices.DeleteFunc(slices.Clone(rows), func(d store.NodeDisconnect) bool { return d.LeftAt.Before(started) })
	var longest time.Duration
	for _, d := range absences(rows) {
		if d.BackAt.IsZero() {
			continue
		}
		if recent(d.Away(now), w, d.BackAt, now) {
			longest = max(longest, d.Away(now))
		}
	}
	return longest.Truncate(time.Second).Seconds(), longest > 0
}
