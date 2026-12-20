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
	Responses                      int64 // 503 pages answered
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
// container's own node and stay green, and the 5xx rule needs enough requests. A service with
// no healthy instance is left to the crash, health and deployment signals, so a restart or a
// stop-first deploy does not raise it.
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
	downAt := m.edgeHealth(t.key, healthy, in.now)
	if !healthy {
		return o
	}
	w := window(r)
	var nodes []string
	var worst time.Duration
	host, count := "", int64(0)
	for _, out := range in.edge[t.serviceID+"|"+t.envID] {
		d := out.lasted(in.now)
		if d < w {
			continue
		}
		// An outage during which the panel saw the service down as well is the service's own
		// (a crash, a restart, a deployment swapping containers), also once it is healthy
		// again and the outage, now ended, is still inside the hold. Neither that one nor one
		// past the hold fires; both still name the nodes and the host for a resolved notice.
		own := !downAt.Before(out.Since)
		o.firing = o.firing || (!own && recent(d, w, out.Until, in.now))
		name := out.NodeName
		if name == "" {
			name = out.NodeID
		}
		if !slices.Contains(nodes, name) {
			nodes = append(nodes, name)
		}
		if d > worst || host == "" {
			host = out.Host
		}
		worst = max(worst, d)
		count += out.Responses
	}
	if len(nodes) == 0 {
		return o
	}
	slices.Sort(nodes)
	cp := *t
	cp.nodeName, cp.host, cp.count = strings.Join(nodes, ", "), host, int(count)
	o.t, o.value = &cp, worst.Truncate(time.Second).Seconds()
	return o
}

// edgeHealth notes whether the panel sees the target as healthy this round and returns when it
// last did not. A target that was not evaluated for a while (it had no live instance, so it
// was no target at all) counts as down until now. Right after a panel start nothing is known:
// an outage that spans the restart is not explained away.
func (m *Manager) edgeHealth(key string, healthy bool, now time.Time) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, seen := m.edgeSeen[key]
	gap := seen && now.Sub(st.at) > 3*m.cfg.Interval
	fresh := !seen && now.Sub(m.started.UTC()) > 3*m.cfg.Interval
	if !healthy || gap || fresh {
		st.downAt = now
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
	return st.downAt
}

// edgeTarget is when a service target was last evaluated and last seen down (Manager.edgeSeen).
type edgeTarget struct{ at, downAt time.Time }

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
			lookback = max(lookback, window(wt.offline)+recoveryHold)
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
					}
				}
				flap.value, flap.firing = float64(drops), float64(drops) >= r.Threshold
			}
		}
		out = append(out, off, flap)
	}
	return out
}

// nodeAway is how long the node has been away, or was the last time, in seconds, and whether
// that reaches the window: away now for at least w, or back for less than the hold after
// having been away that long.
func (m *Manager) nodeAway(n core.Node, rows []store.NodeDisconnect, w time.Duration, now time.Time) (float64, bool) {
	if n.Status == core.NodeOffline {
		// Without a stored row the node went away with a previous panel process, which marked
		// nothing: count from this process's start, so the nodes that reconnect after a panel
		// restart are not reported as gone.
		since := n.LastSeen
		if since.Before(m.started.UTC()) {
			since = m.started.UTC()
		}
		for _, d := range rows {
			if d.BackAt.IsZero() {
				since = d.LeftAt
			}
		}
		away := now.Sub(since)
		return away.Truncate(time.Second).Seconds(), away >= w
	}
	var longest time.Duration
	for _, d := range rows {
		if !d.BackAt.IsZero() && recent(d.Away(now), w, d.BackAt, now) {
			longest = max(longest, d.Away(now))
		}
	}
	return longest.Truncate(time.Second).Seconds(), longest > 0
}
