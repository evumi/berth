package agentsrv

import (
	"context"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// ---------- node memory: heartbeats become 1-minute points per node ----------

type nodeKey struct {
	node   string
	minute int64
}

// nodeAgg sums one node's heartbeats of one minute. The breakdown is averaged over the
// heartbeats that carried one (an agent upgraded mid-minute sends both kinds).
type nodeAgg struct {
	total, used, n int64
	detailed       int64
	b              [7]int64 // workloads, buildkit, ingress, proxies, registry, agent, system other
}

func (m *metricsAgg) addNode(nodeID string, at time.Time, hb *agentpb.Heartbeat) {
	mb := hb.GetMemory()
	total := int64(mb.GetTotalMb())
	if total == 0 && hb.GetMemoryUsedMb() == 0 {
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
	a.used += int64(hb.GetMemoryUsedMb())
	a.total += total
	a.n++
	if mb != nil {
		a.detailed++
		for i, v := range []int32{mb.GetWorkloadsMb(), mb.GetBuildkitMb(), mb.GetIngressMb(), mb.GetProxiesMb(),
			mb.GetRegistryMb(), mb.GetAgentMb(), mb.GetSystemOtherMb()} {
			a.b[i] += int64(v)
		}
	}
}

func (m *metricsAgg) flushNodes(ctx context.Context, ready map[nodeKey]*nodeAgg) error {
	if len(ready) == 0 {
		return nil
	}
	control, panelMB := m.controlNode(ctx), 0
	if control != "" {
		panelMB = m.panelMB()
	}
	pts := make([]store.NodeMetricPoint, 0, len(ready))
	for k, a := range ready {
		p := store.NodeMetricPoint{NodeID: k.node, At: time.Unix(k.minute*60, 0).UTC(), UsedMB: int(a.used / a.n)}
		if a.detailed > 0 {
			d := a.detailed
			p.Detailed = true
			// Older agents send no total; the breakdown does.
			p.TotalMB = int(a.total / d)
			p.WorkloadsMB, p.BuildkitMB, p.IngressMB = int(a.b[0]/d), int(a.b[1]/d), int(a.b[2]/d)
			p.ProxiesMB, p.RegistryMB, p.AgentMB, p.SystemOtherMB = int(a.b[3]/d), int(a.b[4]/d), int(a.b[5]/d), int(a.b[6]/d)
		}
		if k.node == control {
			p.PanelMB = panelMB
		}
		pts = append(pts, p)
	}
	return m.st.System().PutNodeMetrics(ctx, pts)
}

// controlNode returns the node the panel runs on ("" when unknown). With several matches
// (nodes that share the panel host) the oldest wins, so the panel is counted once.
func (m *metricsAgg) controlNode(ctx context.Context) string {
	if m.isControl == nil {
		return ""
	}
	nodes, err := m.st.System().ListNodes(ctx)
	if err != nil {
		m.log.Warn("node metrics: list nodes", "err", err)
		return ""
	}
	slices.SortFunc(nodes, func(a, b core.Node) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, n := range nodes {
		if m.isControl(n) {
			return n.ID
		}
	}
	return ""
}

// selfMemoryMB is the panel's resident set; where procfs is missing (macOS development), the
// memory the Go runtime holds from the OS.
func selfMemoryMB() int {
	if kib, ok := readVmRSS("/proc/self/status"); ok {
		return int(kib >> 10)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int(ms.Sys >> 20)
}

func readVmRSS(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}
