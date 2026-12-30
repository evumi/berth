package agentsrv

import (
	"context"
	"runtime"
	"slices"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/procstat"
)

// ---------- node memory: heartbeats become 1-minute points per node ----------

// controlNodeTTL is how long the control node lookup is reused; nodes join and leave rarely.
const controlNodeTTL = 5 * time.Minute

type nodeKey struct {
	node   string
	minute int64
}

// nodeAgg sums one node's heartbeats of one minute. The breakdown, and the used memory it is
// set against, are averaged over the heartbeats that carried one (an agent upgraded mid-minute
// sends both kinds, and a heartbeat whose stats failed carries none).
type nodeAgg struct {
	used, n             int64
	total, usedDetailed int64
	detailed            int64
	b                   [7]int64 // workloads, buildkit, ingress, proxies, registry, agent, system other
	headscale           int64
	hasHeadscale        bool // some heartbeat reported it
}

func (m *metricsAgg) addNode(nodeID string, at time.Time, hb *agentpb.Heartbeat) {
	mb := hb.GetMemory()
	total, used := int64(mb.GetTotalMb()), int64(hb.GetMemoryUsedMb())
	if total == 0 && used == 0 {
		return // the agent could not read the host's memory
	}
	k := nodeKey{nodeID, at.Unix() / 60}
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.nodes[k]
	if a == nil {
		a = &nodeAgg{}
		m.nodes[k] = a
	}
	a.used += used
	a.n++
	if mb != nil {
		a.detailed++
		a.total += total
		a.usedDetailed += used
		for i, v := range []int32{mb.GetWorkloadsMb(), mb.GetBuildkitMb(), mb.GetIngressMb(), mb.GetProxiesMb(),
			mb.GetRegistryMb(), mb.GetAgentMb(), mb.GetSystemOtherMb()} {
			a.b[i] += int64(v)
		}
		if mb.HeadscaleMb != nil {
			a.headscale += int64(mb.GetHeadscaleMb())
			a.hasHeadscale = true
		}
	}
}

func (m *metricsAgg) flushNodes(ctx context.Context, now time.Time, ready map[nodeKey]*nodeAgg) error {
	if len(ready) == 0 {
		return nil
	}
	control, panelMB := m.controlNode(ctx, now), 0
	if control != "" {
		panelMB = m.panelMB()
	}
	pts := make([]store.NodeMetricPoint, 0, len(ready))
	for k, a := range ready {
		p := store.NodeMetricPoint{NodeID: k.node, At: time.Unix(k.minute*60, 0).UTC(), UsedMB: int(a.used / a.n)}
		if k.node == control {
			p.PanelMB = panelMB
		}
		if a.detailed > 0 {
			d := a.detailed
			p.Detailed = true
			// Older agents send no total; the breakdown does.
			p.TotalMB, p.UsedMB = int(a.total/d), int(a.usedDetailed/d)
			p.WorkloadsMB, p.BuildkitMB, p.IngressMB = int(a.b[0]/d), int(a.b[1]/d), int(a.b[2]/d)
			p.ProxiesMB, p.RegistryMB, p.AgentMB, p.SystemOtherMB = int(a.b[3]/d), int(a.b[4]/d), int(a.b[5]/d), int(a.b[6]/d)
			if a.hasHeadscale {
				mb := int(a.headscale / d)
				p.HeadscaleMB = &mb
			}
			fitParts(&p)
		}
		pts = append(pts, p)
	}
	if ts := m.telemetryStore(); ts != nil {
		// Drop points for nodes deleted since heartbeats were summed.
		nodes, err := m.st.System().ListNodes(ctx)
		if err != nil {
			return err
		}
		valid := make(map[string]bool, len(nodes))
		for _, n := range nodes {
			valid[n.ID] = true
		}
		filtered := pts[:0]
		for _, p := range pts {
			if valid[p.NodeID] {
				filtered = append(filtered, p)
			}
		}
		return ts.PutNodeMetrics(ctx, filtered)
	}
	return m.st.System().PutNodeMetrics(ctx, pts)
}

// fitParts scales the parts down when they add up to more than the host's used memory, so the
// stack never overshoots it. They can: a container's figure still counts active page cache,
// which the host's total minus available does not.
func fitParts(p *store.NodeMetricPoint) {
	parts := []*int{&p.WorkloadsMB, &p.BuildkitMB, &p.IngressMB, &p.ProxiesMB, &p.RegistryMB, &p.AgentMB, &p.PanelMB, &p.SystemOtherMB}
	if p.HeadscaleMB != nil {
		parts = append(parts, p.HeadscaleMB)
	}
	sum := 0
	for _, v := range parts {
		sum += *v
	}
	if sum <= p.UsedMB || sum == 0 {
		return
	}
	for _, v := range parts {
		*v = int(int64(*v) * int64(p.UsedMB) / int64(sum))
	}
}

// controlNode returns the node the panel runs on ("" when unknown), reusing the last answer for
// controlNodeTTL. With several matches (nodes that share the panel host) the oldest wins, so
// the panel is counted once.
func (m *metricsAgg) controlNode(ctx context.Context, now time.Time) string {
	if m.isControl == nil {
		return ""
	}
	m.ctlMu.Lock()
	defer m.ctlMu.Unlock()
	if !m.controlAt.IsZero() && now.Sub(m.controlAt) < controlNodeTTL {
		return m.controlID
	}
	nodes, err := m.st.System().ListNodes(ctx)
	if err != nil {
		m.log.Warn("node metrics: list nodes", "err", err)
		return m.controlID
	}
	slices.SortFunc(nodes, func(a, b core.Node) int { return a.CreatedAt.Compare(b.CreatedAt) })
	m.controlID, m.controlAt = "", now
	for _, n := range nodes {
		if m.isControl(n) {
			m.controlID = n.ID
			break
		}
	}
	return m.controlID
}

// selfMemoryMB is the panel's resident set; where procfs is missing (macOS development), the
// memory the Go runtime holds from the OS.
func selfMemoryMB() int {
	if kib, ok := procstat.VmRSS("/proc/self/status"); ok {
		return int(kib >> 10)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int(ms.Sys >> 20)
}
