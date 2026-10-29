package api

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestNodeMetricsAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	sys := h.db.System()
	for _, id := range []string{"n_new", "n_old", "n_idle"} {
		if err := sys.UpsertNode(ctx, &core.Node{ID: id, Name: id, Status: core.NodeOnline}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Minute)
	if err := sys.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "n_new", At: now.Add(-3 * time.Hour), Detailed: true, TotalMB: 4000, UsedMB: 2000},
		{NodeID: "n_new", At: now.Add(-time.Minute), Detailed: true, TotalMB: 4000, UsedMB: 3000, WorkloadsMB: 1000,
			BuildkitMB: 300, IngressMB: 40, ProxiesMB: 12, RegistryMB: 20, AgentMB: 50, PanelMB: 80, SystemOtherMB: 8},
		{NodeID: "n_old", At: now.Add(-time.Minute), UsedMB: 700},
		{NodeID: "n_idle", At: now.Add(-time.Hour), Detailed: true, UsedMB: 700}, // stale: not current
	}); err != nil {
		t.Fatal(err)
	}

	var list struct {
		Items []struct {
			ID     string      `json:"id"`
			Memory *nodeMemory `json:"memory"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/nodes", nil, &list)
	mem := map[string]*nodeMemory{}
	for _, n := range list.Items {
		mem[n.ID] = n.Memory
	}
	if m := mem["n_new"]; m == nil || !m.Detailed || m.WorkloadsMB != 1000 || m.PanelMB != 80 ||
		m.OtherMB != 3000-1000-300-40-12-20-50-80 {
		t.Fatalf("n_new %+v", m)
	}
	if m := mem["n_old"]; m == nil || m.Detailed || m.UsedMB != 700 || m.OtherMB != 700 {
		t.Fatalf("n_old %+v", m)
	}
	if mem["n_idle"] != nil {
		t.Fatalf("stale point shown as current: %+v", mem["n_idle"])
	}

	var pts struct {
		Points []nodeMemory `json:"points"`
	}
	w.owner.must(200, "GET", "/nodes/n_new/metrics", nil, &pts)
	if len(pts.Points) != 1 {
		t.Fatalf("default hour: %+v", pts.Points)
	}
	w.owner.must(200, "GET", "/nodes/n_new/metrics?since="+url.QueryEscape(now.Add(-30*24*time.Hour).Format(time.RFC3339)), nil, &pts)
	if len(pts.Points) != 2 || !pts.Points[0].At.Before(pts.Points[1].At) {
		t.Fatalf("clamped to retention, oldest first: %+v", pts.Points)
	}
	w.owner.must(422, "GET", "/nodes/n_new/metrics?since=yesterday", nil, nil)
	w.owner.must(404, "GET", "/nodes/nope/metrics", nil, nil)

	m := h.login("member@example.com", "member password")
	m.must(403, "GET", "/nodes/n_new/metrics", nil, nil)
	h.client().must(401, "GET", "/nodes/n_new/metrics", nil, nil)
}
