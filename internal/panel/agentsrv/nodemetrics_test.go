package agentsrv

import (
	"context"
	"io"
	"log/slog"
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

// A minute where some heartbeats carry no breakdown sets the breakdown against the used memory
// of the heartbeats that did.
func TestNodeMetricsMixedMinute(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "n", Name: "n", CreatedAt: base}); err != nil {
		t.Fatal(err)
	}
	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.addNode("n", base, &agentpb.Heartbeat{MemoryUsedMb: 3000, Memory: &agentpb.MemoryBreakdown{TotalMb: 4000, WorkloadsMb: 2000}})
	m.addNode("n", base.Add(10*time.Second), &agentpb.Heartbeat{MemoryUsedMb: 1000})
	if err := m.flush(ctx, base.Add(time.Minute), false); err != nil {
		t.Fatal(err)
	}
	got, err := st.System().NodeMetrics(ctx, "n", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].UsedMB != 3000 || got[0].WorkloadsMB != 2000 || got[0].OtherMB() != 1000 {
		t.Fatalf("got %+v", got)
	}
}

// Headscale is averaged over the minute like the other parts, and stays unset (never 0) while
// no heartbeat reported it.
func TestNodeMetricsHeadscale(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	for _, id := range []string{"mesh", "plain"} {
		if err := st.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, CreatedAt: base}); err != nil {
			t.Fatal(err)
		}
	}
	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mb := int32(40)
	m.addNode("mesh", base, &agentpb.Heartbeat{MemoryUsedMb: 1000, Memory: &agentpb.MemoryBreakdown{TotalMb: 4000, HeadscaleMb: &mb}})
	m.addNode("mesh", base.Add(10*time.Second), &agentpb.Heartbeat{MemoryUsedMb: 1000, Memory: &agentpb.MemoryBreakdown{TotalMb: 4000}})
	m.addNode("plain", base, &agentpb.Heartbeat{MemoryUsedMb: 1000, Memory: &agentpb.MemoryBreakdown{TotalMb: 4000}})
	if err := m.flush(ctx, base.Add(time.Minute), false); err != nil {
		t.Fatal(err)
	}
	latest, err := st.System().LatestNodeMetrics(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if p := latest["mesh"]; p.HeadscaleMB == nil || *p.HeadscaleMB != 20 || p.OtherMB() != 980 {
		t.Fatalf("mesh %+v", p)
	}
	if p := latest["plain"]; p.HeadscaleMB != nil || p.OtherMB() != 1000 {
		t.Fatalf("plain %+v", p)
	}
}

func TestFitParts(t *testing.T) {
	p := store.NodeMetricPoint{UsedMB: 1000, WorkloadsMB: 900, BuildkitMB: 300, PanelMB: 0, AgentMB: 0}
	fitParts(&p)
	if p.WorkloadsMB != 750 || p.BuildkitMB != 250 {
		t.Fatalf("got %+v", p)
	}
	hs := 300
	p = store.NodeMetricPoint{UsedMB: 1000, WorkloadsMB: 900, HeadscaleMB: &hs}
	fitParts(&p)
	if p.WorkloadsMB != 750 || *p.HeadscaleMB != 250 {
		t.Fatalf("with Headscale: %d %d", p.WorkloadsMB, *p.HeadscaleMB)
	}
	q := store.NodeMetricPoint{UsedMB: 1000, WorkloadsMB: 400}
	fitParts(&q)
	if q.WorkloadsMB != 400 {
		t.Fatalf("parts under used changed: %+v", q)
	}
}

func TestControlNodeCached(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	calls := 0
	m.isControl = func(core.Node) bool { calls++; return true }
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "a", Name: "a", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if m.controlNode(ctx, now) != "a" || m.controlNode(ctx, now.Add(time.Minute)) != "a" || calls != 1 {
		t.Fatalf("lookup not reused: %d calls", calls)
	}
	if m.controlNode(ctx, now.Add(controlNodeTTL)) != "a" || calls != 2 {
		t.Fatalf("lookup not refreshed: %d calls", calls)
	}
}

func TestSelfMemoryMB(t *testing.T) {
	if selfMemoryMB() <= 0 {
		t.Fatal("no panel memory")
	}
}
