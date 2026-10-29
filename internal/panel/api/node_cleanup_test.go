package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/nodecleanup"
	"github.com/evumi/berth/internal/panel/store"
)

type cleanupAgents struct {
	entered chan struct{}
	release chan struct{}
	refuse  bool
}

func (a *cleanupAgents) Connected(string) bool { return true }
func (a *cleanupAgents) Send(ctx context.Context, _ string, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if p.GetRemoveOrphanVolume() != nil {
		return &agentpb.CommandResult{Ok: !a.refuse}, nil
	}
	if a.entered != nil {
		close(a.entered)
		select {
		case <-a.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: &agentpb.NodeCleanupResult{}}}, nil
}
func cleanupHarness(t *testing.T) (*harness, *world, *nodecleanup.Manager, *cleanupAgents) {
	t.Helper()
	a := &cleanupAgents{}
	var m *nodecleanup.Manager
	h := newHarness(t, func(d *Deps) {
		m = nodecleanup.New(context.Background(), nodecleanup.Config{Store: d.Store.System(), Agents: a, Location: time.UTC})
		d.NodeCleanup = m
	})
	t.Cleanup(m.Close)
	w := setupWorld(t, h)
	must(t, h.db.System().UpsertNode(context.Background(), &core.Node{ID: "nod_clean", Name: "clean", Status: core.NodeOnline}))
	return h, w, m, a
}
func TestNodeCleanupAdminAndSettings(t *testing.T) {
	h, w, _, _ := cleanupHarness(t)
	member := h.login("member@example.com", "member password")
	h.createUser("other@example.com", "other password")
	other := h.login("other@example.com", "other password")
	other.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, nil)
	for _, c := range []*client{member, other} {
		for _, route := range []struct{ method, path string }{{"GET", "/platform/node-cleanup"}, {"PUT", "/platform/node-cleanup"}, {"POST", "/platform/node-cleanup/run"}, {"DELETE", "/platform/node-cleanup/nodes/nod_clean/volumes/anything"}} {
			c.must(403, route.method, route.path, map[string]string{}, nil)
		}
	}
	h.client().must(401, "GET", "/platform/node-cleanup", nil, nil)
	var v nodecleanup.View
	w.owner.must(200, "GET", "/platform/node-cleanup", nil, &v)
	if v.Settings.Hour != 3 || v.Results == nil || v.Settings.Weekdays == nil {
		t.Fatalf("%+v", v)
	}
	bad := nodecleanup.Defaults()
	bad.Hour = 24
	r := w.owner.do("PUT", "/platform/node-cleanup", bad)
	if r.status != 422 || !strings.Contains(string(r.body), `"field":"hour"`) {
		t.Fatalf("%d %s", r.status, r.body)
	}
	good := nodecleanup.Defaults()
	good.Weekdays = []int{1, 3}
	w.owner.must(200, "PUT", "/platform/node-cleanup", good, &v)
	if len(v.Settings.Weekdays) != 2 {
		t.Fatal(v.Settings)
	}
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range entries {
		if e.Action == "platform.node_cleanup.settings" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing settings audit")
	}
}
func TestNodeCleanupRunDetachedAndConflict(t *testing.T) {
	h, w, m, a := cleanupHarness(t)
	a.entered = make(chan struct{})
	a.release = make(chan struct{})
	w.owner.must(202, "POST", "/platform/node-cleanup/run", nil, nil)
	select {
	case <-a.entered:
	case <-time.After(time.Second):
		t.Fatal("run never reached agent")
	}
	w.owner.must(409, "POST", "/platform/node-cleanup/run", nil, nil)
	close(a.release)
	deadline := time.Now().Add(time.Second)
	for {
		v, err := m.Get(context.Background())
		must(t, err)
		if !v.Running {
			if len(v.Results) != 1 || v.Results[0].Status != "ok" {
				t.Fatal(v)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request completion cancelled cleanup")
		}
		time.Sleep(time.Millisecond)
	}
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range entries {
		if e.Action == "platform.node_cleanup.run" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing run audit")
	}
}
func TestNodeCleanupManualDelete(t *testing.T) {
	h, w, _, a := cleanupHarness(t)
	const name = "berth-org_gone-svc_gone-env_gone-data"
	path := "/platform/node-cleanup/nodes/nod_clean/volumes/" + name
	r := nodecleanup.Result{NodeID: "nod_clean", Status: "ok", OrphanVolumes: []nodecleanup.OrphanVolume{{Name: name, SizeBytes: 123}}, Warnings: []string{}}
	b, err := json.Marshal(r)
	must(t, err)
	must(t, h.db.System().PutSystemSetting(context.Background(), "node_cleanup.last.nod_clean", b))
	w.owner.must(422, "DELETE", path, map[string]string{"confirm": "wrong"}, nil)
	w.owner.must(404, "DELETE", path+"-other", map[string]string{"confirm": name + "-other"}, nil)
	a.refuse = true
	w.owner.must(409, "DELETE", path, map[string]string{"confirm": name}, nil)
	a.refuse = false
	w.owner.must(204, "DELETE", path, map[string]string{"confirm": name}, nil)
	var v nodecleanup.View
	w.owner.must(200, "GET", "/platform/node-cleanup", nil, &v)
	if len(v.Results[0].OrphanVolumes) != 0 {
		t.Fatal("orphan remains")
	}
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range entries {
		if e.Action == "platform.node_cleanup.volume_delete" {
			found = true
			if !strings.Contains(e.Meta, name) {
				t.Fatal("audit missing name")
			}
		}
	}
	if !found {
		t.Fatal("missing delete audit")
	}
}
