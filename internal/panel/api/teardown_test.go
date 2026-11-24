package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// teardownAgents answers every command; it records them.
type teardownAgents struct {
	mu   sync.Mutex
	cmds []*agentpb.PanelMessage
}

func (a *teardownAgents) Send(_ context.Context, _ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.mu.Lock()
	a.cmds = append(a.cmds, m)
	a.mu.Unlock()
	res := &agentpb.CommandResult{RequestId: m.RequestId, Ok: true}
	switch c := m.Cmd.(type) {
	case *agentpb.PanelMessage_Routes:
		res.Result = &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: c.Routes.Version, Confirmed: true}}
	case *agentpb.PanelMessage_RemoveVolumes:
		res.Result = &agentpb.CommandResult_RemoveVolumes{RemoveVolumes: &agentpb.RemoveVolumesResult{
			Removed: []string{"berth-" + c.RemoveVolumes.OrgId + "-" + c.RemoveVolumes.ServiceId + "-x-data"}}}
	}
	return res, nil
}

func (a *teardownAgents) Subscribe(string) (<-chan *agentpb.LogChunk, func()) {
	return make(chan *agentpb.LogChunk), func() {}
}

func (a *teardownAgents) find(pred func(*agentpb.PanelMessage) bool) []*agentpb.PanelMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*agentpb.PanelMessage
	for _, m := range a.cmds {
		if pred(m) {
			out = append(out, m)
		}
	}
	return out
}

// teardownHarness is the P2 harness with a real orchestrator behind DELETE.
func teardownHarness(t *testing.T) (*harness, *world, *teardownAgents) {
	h, w, _ := p2Harness(t)
	ag := &teardownAgents{}
	sched := scheduler.New(h.db.System(), nil)
	router := routing.NewRefresher(h.db, ag, sched, h.box, routing.Options{}, nil)
	o, err := deploy.New(deploy.Config{DataDir: t.TempDir()}, deploy.Deps{Store: h.db, Agents: ag, Placer: sched, Router: router,
		Secrets: h.box, Hooks: deploy.Hooks{ServiceDeleting: h.s.d.P2.Databases.ServiceDeleting}})
	if err != nil {
		t.Fatal(err)
	}
	h.s.d.Teardown = o
	if err := h.db.System().UpsertNode(context.Background(), &core.Node{ID: "nod_one", Name: "one", Status: core.NodeOnline, Worker: true, Ingress: true, MemoryMB: 4000}); err != nil {
		t.Fatal(err)
	}
	return h, w, ag
}

// running seeds a live deployment with one healthy instance of the service in env.
func running(t *testing.T, h *harness, org, svc, env string) core.Instance {
	t.Helper()
	ctx := context.Background()
	os := h.db.Org(org)
	d := &core.Deployment{ServiceID: svc, EnvironmentID: env, Trigger: "manual", Image: "nginx:1.27"}
	if err := os.CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployLive, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	i := &core.Instance{DeploymentID: d.ID, NodeID: "nod_one", ContainerID: "ctr-" + svc, BackendAddr: "127.0.0.1:40001", State: core.InstanceHealthy, Weight: 100}
	if err := os.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	return *i
}

func TestDeleteDatabaseAPI(t *testing.T) {
	h, w, ag := teardownHarness(t)
	ctx := context.Background()
	c := w.owner
	o := "/orgs/" + w.orgA
	var db databaseView
	c.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "main-db",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}, "link_to": []string{w.svc}}, &db)
	inst := running(t, h, w.orgA, db.ID, w.prod)
	appVars := func() map[string]bool {
		vs, _ := h.db.Org(w.orgA).Variables(ctx, w.prod)
		m := map[string]bool{}
		for _, v := range vs {
			if v.ServiceID == w.svc {
				m[v.Key] = true
			}
		}
		return m
	}
	if !appVars()["POSTGRES_URL"] {
		t.Fatal("link variable missing before the delete")
	}

	// Viewers cannot, other orgs' ids are 404 and nothing of theirs is touched.
	other := &core.Org{Slug: "other", Name: "Other"}
	u2 := h.createUser("other@example.com", "other password")
	if err := h.db.System().CreateOrg(ctx, other, u2.ID, &core.OrgKey{WrappedDEK: []byte("x"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	op := &core.Project{Slug: "p", Name: "p"}
	oenv, _ := h.db.Org(other.ID).CreateProject(ctx, op)
	osvc := &core.Service{ProjectID: op.ID, Slug: "s", Name: "s", Source: core.Source{Type: core.SourceImage, Image: "nginx:1"}}
	osvc.Defaults()
	if err := h.db.Org(other.ID).CreateService(ctx, osvc); err != nil {
		t.Fatal(err)
	}
	running(t, h, other.ID, osvc.ID, oenv.ID)
	c.must(404, "DELETE", o+"/services/"+osvc.ID, nil, nil)
	if _, err := h.db.Org(other.ID).Service(ctx, osvc.ID); err != nil {
		t.Fatal("another org's service was deleted")
	}

	var rep core.TeardownReport
	r := c.must(200, "DELETE", o+"/services/"+db.ID, nil, &rep)
	if rep.ContainersStopped != 1 || len(rep.VolumesRemoved) != 1 || rep.VolumesQueued != 0 ||
		len(rep.UnlinkedVariables) != 4 || !strings.HasSuffix(rep.UnlinkedVariables[0], "/POSTGRES_READ_URL") || !strings.HasSuffix(rep.UnlinkedVariables[1], "/POSTGRES_URL") { // production and the preview, the read URL too
		t.Fatalf("report %s", r.body)
	}
	if strings.Contains(string(r.body), "postgres://") {
		t.Fatal("a variable value in the response")
	}
	if appVars()["POSTGRES_URL"] || appVars()["POSTGRES_READ_URL"] {
		t.Fatal("the deleted database's link variable is still set on the linked service")
	}
	if !appVars()["DATABASE_URL"] {
		t.Fatal("an unrelated variable of the linked service was removed")
	}
	stops := ag.find(func(m *agentpb.PanelMessage) bool { return m.GetStop().GetContainerId() == inst.ContainerID })
	vols := ag.find(func(m *agentpb.PanelMessage) bool {
		return m.GetRemoveVolumes().GetServiceId() == strings.ToLower(db.ID)
	})
	if len(stops) != 1 || len(vols) != 1 {
		t.Fatalf("stops %d volume removals %d", len(stops), len(vols))
	}
	if ag.find(func(m *agentpb.PanelMessage) bool { return m.GetStop().GetContainerId() == "ctr-"+osvc.ID }) != nil {
		t.Fatal("another org's container was stopped")
	}
	// The audit says what was done, never a value.
	entries, _ := h.db.Org(w.orgA).AuditLog(ctx, 20, store.AuditCursor{})
	var meta string
	for _, e := range entries {
		if e.Action == "service.delete" && e.Target == "service:"+db.ID {
			meta = e.Meta
		}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(meta), &m); err != nil || m["containers_stopped"] != float64(1) || m["name"] != "main-db" {
		t.Fatalf("audit meta %q", meta)
	}
	if !strings.Contains(meta, "POSTGRES_URL") || strings.Contains(meta, "postgres://") {
		t.Fatalf("audit meta %q", meta)
	}
	c.must(404, "GET", o+"/services/"+db.ID, nil, nil)
}

func TestDeleteProjectAPI(t *testing.T) {
	h, w, ag := teardownHarness(t)
	ctx := context.Background()
	c := w.owner
	running(t, h, w.orgA, w.svc, w.prod)
	running(t, h, w.orgA, w.svc, w.preview)
	member := h.login("member@example.com", "member password")
	member.must(403, "DELETE", "/orgs/"+w.orgA+"/projects/"+w.project, nil, nil)
	var rep core.TeardownReport
	c.must(200, "DELETE", "/orgs/"+w.orgA+"/projects/"+w.project, nil, &rep)
	if rep.ContainersStopped != 2 || len(rep.Services) != 2 || !strings.Contains(strings.Join(rep.Domains, ","), "shop.example.com") {
		t.Fatalf("report %+v", rep)
	}
	if _, err := h.db.Org(w.orgA).Project(ctx, w.project); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("project kept")
	}
	nets := ag.find(func(m *agentpb.PanelMessage) bool { return m.GetRemoveNetwork() != nil })
	if len(nets) != 2 {
		t.Fatalf("network removals %d, want production and the preview", len(nets))
	}
}

// fakePreviewCloser counts CloseAll calls (previews turned off).
type fakePreviewCloser struct {
	Previews
	mu     sync.Mutex
	closed []string
}

func (f *fakePreviewCloser) CloseAll(_ context.Context, orgID, projectID string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, orgID+"/"+projectID)
	return 1, nil
}

func TestPreviewsOffClosesPreviews(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	pc := &fakePreviewCloser{}
	h.s.d.Previews = pc
	p := "/orgs/" + w.orgA + "/projects/" + w.project
	w.owner.must(200, "PATCH", p, map[string]any{"previews_enabled": true}, nil)
	if len(pc.closed) != 0 {
		t.Fatal("turning previews on closed them")
	}
	w.owner.must(200, "PATCH", p, map[string]any{"previews_enabled": false}, nil)
	w.owner.must(200, "PATCH", p, map[string]any{"previews_enabled": false}, nil) // already off: nothing more
	if len(pc.closed) != 1 || pc.closed[0] != w.orgA+"/"+w.project {
		t.Fatalf("CloseAll calls %v", pc.closed)
	}
}

// Connected: every node of this fake is connected (what an Agents without the method meant before).
func (*teardownAgents) Connected(string) bool { return true }
