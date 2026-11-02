package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeEdgeLogs struct {
	calls int
	node  string
}

func (f *fakeEdgeLogs) NodeEdgeLogHistory(ctx context.Context, id string, filter store.EdgeLogFilter) (core.EdgeLogPage, error) {
	f.calls++
	f.node = id
	if _, ok := ctx.Deadline(); !ok {
		panic("missing request deadline")
	}
	return core.EdgeLogPage{State: "offline", Entries: []core.StoredEdgeLog{{EdgeLogEntry: core.EdgeLogEntry{Level: "INFO", Message: "edge: listener started"}}}, RetentionDays: 30}, nil
}

func TestNodeEdgeLogsAdminAndIngress(t *testing.T) {
	f := &fakeEdgeLogs{}
	h := newHarness(t, func(d *Deps) { d.EdgeLogs = f })
	w := setupWorld(t, h)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "ingress", Name: "ingress", Ingress: true}))
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "worker", Name: "worker", Worker: true}))
	member := h.login("member@example.com", "member password")
	member.must(403, "GET", "/nodes/ingress/edge-logs", nil, nil)
	w.owner.must(404, "GET", "/nodes/missing/edge-logs", nil, nil)
	w.owner.must(422, "GET", "/nodes/worker/edge-logs", nil, nil)
	w.owner.must(422, "GET", "/nodes/ingress/edge-logs?level=garbage", nil, nil)
	w.owner.must(422, "GET", "/nodes/ingress/edge-logs?before=-1", nil, nil)
	if f.calls != 0 {
		t.Fatal("unauthorized or invalid read reached agent")
	}
	var out core.EdgeLogPage
	r := w.owner.must(200, "GET", "/nodes/ingress/edge-logs", nil, &out)
	if out.State != "offline" || len(out.Entries) != 1 || f.node != "ingress" {
		t.Fatalf("bad result: %+v", out)
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("logs cacheable")
	}
}
