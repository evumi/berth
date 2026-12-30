package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestNodeMetrics(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	now := time.Now().UTC().Truncate(time.Minute)
	for _, id := range []string{"n1", "n2"} {
		must(t, sys.UpsertNode(ctx, &core.Node{ID: id, Name: id, Status: core.NodeOnline, CreatedAt: now}))
	}
	pts := []store.NodeMetricPoint{
		{NodeID: "n1", At: now.Add(-8 * 24 * time.Hour), TotalMB: 1},
		{NodeID: "n1", At: now.Add(-2 * time.Minute), Detailed: true, TotalMB: 4000, UsedMB: 3000, WorkloadsMB: 1000},
		{NodeID: "n1", At: now.Add(-time.Minute), Detailed: true, TotalMB: 4000, UsedMB: 3100, WorkloadsMB: 1100, BuildkitMB: 300,
			IngressMB: 40, ProxiesMB: 12, RegistryMB: 20, AgentMB: 50, PanelMB: 80, SystemOtherMB: 5},
		{NodeID: "n2", At: now.Add(-time.Minute), TotalMB: 2000, UsedMB: 500},
	}
	must(t, sys.PutNodeMetrics(ctx, pts))
	// same node and minute: replaces
	must(t, sys.PutNodeMetrics(ctx, []store.NodeMetricPoint{{NodeID: "n1", At: now.Add(-2 * time.Minute), Detailed: true, TotalMB: 4000, UsedMB: 2900}}))

	got, err := sys.NodeMetrics(ctx, "n1", now.Add(-time.Hour))
	must(t, err)
	if len(got) != 2 || got[0].UsedMB != 2900 || got[0].WorkloadsMB != 0 || got[1] != pts[2] {
		t.Fatalf("n1 %+v", got)
	}
	if o := got[1].OtherMB(); o != 3100-1100-300-40-12-20-50-80-5 {
		t.Fatalf("other %d", o)
	}

	latest, err := sys.LatestNodeMetrics(ctx, now.Add(-10*time.Minute))
	must(t, err)
	if len(latest) != 2 || latest["n1"] != pts[2] || latest["n2"].Detailed || latest["n2"].UsedMB != 500 {
		t.Fatalf("latest %+v", latest)
	}

	must(t, sys.PruneMetrics(ctx, now.Add(-7*24*time.Hour)))
	if all, _ := sys.NodeMetrics(ctx, "n1", time.Time{}); len(all) != 2 {
		t.Fatalf("after prune %+v", all)
	}
	must(t, sys.DeleteNode(ctx, "n1"))
	if all, _ := sys.NodeMetrics(ctx, "n1", time.Time{}); len(all) != 0 {
		t.Fatalf("after delete %+v", all)
	}
	// a flush racing the delete does not bring the node's points back
	must(t, sys.PutNodeMetrics(ctx, []store.NodeMetricPoint{{NodeID: "n1", At: now, UsedMB: 1}}))
	if all, _ := sys.NodeMetrics(ctx, "n1", time.Time{}); len(all) != 0 {
		t.Fatalf("deleted node written %+v", all)
	}
}

func TestNodeMetricOtherClamped(t *testing.T) {
	if o := (store.NodeMetricPoint{UsedMB: 100, WorkloadsMB: 150}).OtherMB(); o != 0 {
		t.Fatalf("other %d", o)
	}
}

func TestNodeMetricsHeadscaleRoundtrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	now := time.Now().UTC().Truncate(time.Minute)
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "n1", Name: "n1", CreatedAt: now}))
	mb := 40
	must(t, sys.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "n1", At: now.Add(-2 * time.Minute), Detailed: true, UsedMB: 1000},
		{NodeID: "n1", At: now.Add(-time.Minute), Detailed: true, UsedMB: 1000, HeadscaleMB: &mb},
	}))
	got, err := sys.NodeMetrics(ctx, "n1", now.Add(-time.Hour))
	must(t, err)
	if len(got) != 2 || got[0].HeadscaleMB != nil || got[0].OtherMB() != 1000 ||
		got[1].HeadscaleMB == nil || *got[1].HeadscaleMB != 40 || got[1].OtherMB() != 960 {
		t.Fatalf("got %+v", got)
	}
	latest, err := sys.LatestNodeMetrics(ctx, now.Add(-time.Hour))
	must(t, err)
	if p := latest["n1"]; p.HeadscaleMB == nil || *p.HeadscaleMB != 40 {
		t.Fatalf("latest %+v", p)
	}
}
