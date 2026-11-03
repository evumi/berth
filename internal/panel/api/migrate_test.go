package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ingress"
)

// fakeIngress serves a fixed view for the node-level migrate endpoint.
type fakeIngress struct{ view *ingress.View }

func (f *fakeIngress) Start(context.Context, string) error { return nil }
func (f *fakeIngress) View(context.Context, string) (*ingress.View, error) {
	return f.view, nil
}
func (f *fakeIngress) CheckDNS(context.Context, string, ingress.Resolver) (*ingress.View, error) {
	return f.view, nil
}
func (f *fakeIngress) Recheck(context.Context, string) (*ingress.View, error) {
	return f.view, nil
}

// liveWith makes the world's first deployment live with routed instances on the given nodes.
func liveWith(t *testing.T, h *harness, w *world, svcID, depID string, addrs map[string]string) {
	t.Helper()
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	d, err := os.Deployment(ctx, depID)
	if err != nil {
		t.Fatal(err)
	}
	must(t, os.SetDeploymentImage(ctx, depID, "nginx:1.27", "", ""))
	must(t, os.UpdateDeploymentStatus(ctx, depID, d.Status, core.DeployLive, "", time.Now()))
	i := 0
	for node, addr := range addrs {
		i++
		must(t, os.CreateInstance(ctx, &core.Instance{ID: "ins_" + svcID + "_" + node, OrgID: w.orgA, DeploymentID: depID, ServiceID: svcID, EnvironmentID: w.prod,
			NodeID: node, ContainerID: "ctr" + node, BackendAddr: addr, State: core.InstanceHealthy, Weight: 100}))
	}
}

func TestMigrateBackendAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_ctl", Name: "tokyo-1", Worker: true, Ingress: true, Status: core.NodeOnline, BackendIP: "100.64.0.1"}))
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_local", Name: "lan-only", Worker: true, Status: core.NodeOnline, BackendIP: "127.0.0.1"}))
	c := w.owner
	base := "/orgs/" + w.orgA + "/services/" + w.svc
	// No live deployment yet: nothing to migrate.
	r := c.must(409, "POST", base+"/migrate-backend", map[string]any{"environment_id": w.prod}, nil)
	if r.errCode() != "conflict" {
		t.Fatalf("%s", r.body)
	}
	liveWith(t, h, w, w.svc, w.dep, map[string]string{"nod_ctl": "127.0.0.1:32001", "nod_local": "127.0.0.1:32002"})
	kicks := h.deploys.kickCount()
	var out migrateBackendResp
	c.must(201, "POST", base+"/migrate-backend", map[string]any{"environment_id": w.prod}, &out)
	if out.Deployment == nil || out.Deployment.Trigger != core.TriggerMigrate || out.Deployment.Image != "nginx:1.27" || out.Mode != core.MigrateRolling || len(out.Instances) != 1 || out.Instances[0].NodeID != "nod_ctl" || out.Total != 2 {
		t.Fatalf("%+v", out)
	}
	if h.deploys.kickCount() != kicks+1 {
		t.Fatal("the migration deployment was not queued")
	}
	if d, err := h.db.Org(w.orgA).Deployment(ctx, out.Deployment.ID); err != nil || d.Status != core.DeployQueued || d.Trigger != core.TriggerMigrate {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestMigrateBackendStatefulNeedsConfirm(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_ctl", Name: "tokyo-1", Worker: true, Ingress: true, Status: core.NodeOnline, BackendIP: "100.64.0.1"}))
	c := w.owner
	var svc core.Service
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{"name": "files", "port": 8080,
		"source": map[string]any{"type": "image", "image": "nginx:1.27"}, "volumes": []map[string]string{{"name": "data", "mount_path": "/data"}}}, &svc)
	var dep core.Deployment
	c.must(201, "POST", "/orgs/"+w.orgA+"/services/"+svc.ID+"/deployments", map[string]string{"environment_id": w.prod}, &dep)
	liveWith(t, h, w, svc.ID, dep.ID, map[string]string{"nod_ctl": "127.0.0.1:32001"})
	base := "/orgs/" + w.orgA + "/services/" + svc.ID + "/migrate-backend"
	var out migrateBackendResp
	r := c.must(409, "POST", base, map[string]any{"environment_id": w.prod}, &out)
	if !out.NeedsConfirm || out.Mode != core.MigrateRestart || out.Deployment != nil || len(out.Instances) != 1 || out.Message == "" {
		t.Fatalf("%s", r.body)
	}
	kicks := h.deploys.kickCount()
	c.must(201, "POST", base, map[string]any{"environment_id": w.prod, "confirm": true}, &out)
	if out.Deployment == nil || out.Deployment.Trigger != core.TriggerMigrate || h.deploys.kickCount() != kicks+1 {
		t.Fatalf("%+v", out)
	}
	// Already queued: a second request finds the same instances (the run has not replaced
	// them) and queues again, superseding the queued one; the API does not dedupe, the
	// orchestrator's queue does.
}

func TestMigrateIngressBackendsAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_ctl", Name: "tokyo-1", Worker: true, Ingress: true, Status: core.NodeOnline, BackendIP: "100.64.0.1"}))
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_new", Name: "tokyo-2", Worker: true, Ingress: true, Status: core.NodeOnline, BackendIP: "100.64.0.2"}))
	c := w.owner
	var files core.Service
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{"name": "files", "port": 8080,
		"source": map[string]any{"type": "image", "image": "nginx:1.27"}, "volumes": []map[string]string{{"name": "data", "mount_path": "/data"}}}, &files)
	var dep core.Deployment
	c.must(201, "POST", "/orgs/"+w.orgA+"/services/"+files.ID+"/deployments", map[string]string{"environment_id": w.prod}, &dep)
	liveWith(t, h, w, w.svc, w.dep, map[string]string{"nod_ctl": "127.0.0.1:32001"})
	liveWith(t, h, w, files.ID, dep.ID, map[string]string{"nod_ctl": "127.0.0.1:32002"})
	node, _ := h.db.System().Node(ctx, "nod_new")
	node.Ingress, node.IngressPhase = true, "ready"
	blocked := func(host, svc string) ingress.Record {
		return ingress.Record{Host: host, Backend: core.IngressUnserved, Instances: []core.IngressBackend{{OrgID: w.orgA, ServiceID: svc, EnvironmentID: w.prod, NodeID: "nod_ctl", Addr: "127.0.0.1:1", Reason: core.IngressLoopbackOnNode, Migrate: core.MigrateRolling}}}
	}
	view := &ingress.View{Node: *node, Records: []ingress.Record{}, Blocked: []ingress.Record{blocked("shop.example.com", w.svc), blocked("files.example.com", files.ID), blocked("shop-again.example.com", w.svc)}}
	h.s.d.IngressUpgrade = &fakeIngress{view: view}
	member := h.login("member@example.com", "member password")
	member.must(403, "POST", "/nodes/nod_new/ingress/migrate", nil, nil)
	view.Node.Ingress = false
	c.must(409, "POST", "/nodes/nod_new/ingress/migrate", nil, nil)
	view.Node.Ingress = true
	var out migrateIngressResp
	c.must(202, "POST", "/nodes/nod_new/ingress/migrate", nil, &out)
	if len(out.Queued) != 1 || out.Queued[0].ServiceID != w.svc || len(out.NeedsConfirm) != 1 || out.NeedsConfirm[0].ServiceID != files.ID || out.NeedsConfirm[0].Mode != core.MigrateRestart {
		b, _ := json.Marshal(out)
		t.Fatalf("%s", b)
	}
	c.must(202, "POST", "/nodes/nod_new/ingress/migrate", map[string]any{"confirm": true}, &out)
	if len(out.Queued) != 2 || len(out.NeedsConfirm) != 0 {
		b, _ := json.Marshal(out)
		t.Fatalf("%s", b)
	}
	// A plain recheck goes through the manager too.
	var v ingress.View
	c.must(200, "POST", "/nodes/nod_new/ingress/recheck", nil, &v)
	if v.Node.ID != "nod_new" {
		t.Fatalf("%+v", v)
	}
}

// TestMigrateBackendRefusesMidCanary: with a stable and a canary deployment live on different
// images, the migration would recreate the stable (loopback) copies with the newest live
// image, the canary's; the API refuses with 409 until the two images agree.
func TestMigrateBackendRefusesMidCanary(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_ctl", Name: "tokyo-1", Worker: true, Ingress: true, Status: core.NodeOnline, BackendIP: "100.64.0.1"}))
	c := w.owner
	os := h.db.Org(w.orgA)
	liveWith(t, h, w, w.svc, w.dep, map[string]string{"nod_ctl": "127.0.0.1:32001"})
	// A newer live deployment on another image, with a routed copy on the mesh address.
	var canary core.Deployment
	c.must(201, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/deployments", map[string]string{"environment_id": w.prod}, &canary)
	must(t, os.SetDeploymentImage(ctx, canary.ID, "nginx:1.28", "", ""))
	must(t, os.UpdateDeploymentStatus(ctx, canary.ID, core.DeployQueued, core.DeployLive, "", time.Now().Add(time.Second)))
	must(t, os.CreateInstance(ctx, &core.Instance{ID: "ins_canary", OrgID: w.orgA, DeploymentID: canary.ID, ServiceID: w.svc, EnvironmentID: w.prod,
		NodeID: "nod_ctl", ContainerID: "ctrc", BackendAddr: "100.64.0.1:32002", State: core.InstanceHealthy, Weight: 10}))
	base := "/orgs/" + w.orgA + "/services/" + w.svc + "/migrate-backend"
	kicks := h.deploys.kickCount()
	r := c.must(409, "POST", base, map[string]any{"environment_id": w.prod}, nil)
	if r.errCode() != "conflict" || h.deploys.kickCount() != kicks {
		t.Fatalf("%s", r.body)
	}
	// Same image on both: no version change, the migration is queued.
	must(t, os.SetDeploymentImage(ctx, canary.ID, "nginx:1.27", "", ""))
	var out migrateBackendResp
	c.must(201, "POST", base, map[string]any{"environment_id": w.prod}, &out)
	if out.Deployment == nil || out.Deployment.Image != "nginx:1.27" || len(out.Instances) != 1 {
		t.Fatalf("%+v", out)
	}
}
