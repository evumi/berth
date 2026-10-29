package agentsrv

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestNodeMetricsFlush(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	for i, id := range []string{"control", "worker", "old"} {
		if err := st.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, CreatedAt: base.Add(time.Duration(i) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.isControl = func(n core.Node) bool { return n.ID == "control" || n.ID == "worker" } // oldest wins
	m.panelMB = func() int { return 80 }

	detail := func(used, workloads int32) *agentpb.Heartbeat {
		return &agentpb.Heartbeat{MemoryUsedMb: used, Memory: &agentpb.MemoryBreakdown{
			TotalMb: 4000, AgentMb: 50, WorkloadsMb: workloads, BuildkitMb: 300, IngressMb: 40, ProxiesMb: 12, RegistryMb: 20, SystemOtherMb: 4}}
	}
	m.addNode("control", base, detail(3000, 1000))
	m.addNode("control", base.Add(10*time.Second), detail(3200, 1200))
	m.addNode("worker", base, detail(1000, 500))
	m.addNode("old", base, &agentpb.Heartbeat{MemoryUsedMb: 700}) // older agent: no breakdown
	m.addNode("old", base, &agentpb.Heartbeat{})                  // no host memory: ignored
	m.addNode("worker", base.Add(time.Minute), detail(1, 1))      // current minute: kept
	if err := m.flush(ctx, base.Add(time.Minute+5*time.Second), false); err != nil {
		t.Fatal(err)
	}

	at := base
	want := map[string]store.NodeMetricPoint{
		"control": {NodeID: "control", At: at, Detailed: true, TotalMB: 4000, UsedMB: 3100, WorkloadsMB: 1100, BuildkitMB: 300,
			IngressMB: 40, ProxiesMB: 12, RegistryMB: 20, AgentMB: 50, PanelMB: 80, SystemOtherMB: 4},
		"worker": {NodeID: "worker", At: at, Detailed: true, TotalMB: 4000, UsedMB: 1000, WorkloadsMB: 500, BuildkitMB: 300,
			IngressMB: 40, ProxiesMB: 12, RegistryMB: 20, AgentMB: 50, SystemOtherMB: 4},
		"old": {NodeID: "old", At: at, UsedMB: 700},
	}
	for id, w := range want {
		got, err := st.System().NodeMetrics(ctx, id, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0] != w {
			t.Errorf("%s: got %+v\nwant %+v", id, got, w)
		}
	}
	if len(m.nodes) != 1 {
		t.Fatalf("current minute flushed early: %d buckets left", len(m.nodes))
	}
}

func TestReadVmRSS(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(p, []byte("Name:\tberth-panel\nVmRSS:\t  204800 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if kib, ok := readVmRSS(p); !ok || kib != 204800 {
		t.Fatalf("%d %v", kib, ok)
	}
	if selfMemoryMB() <= 0 {
		t.Fatal("no panel memory")
	}
}
