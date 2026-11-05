package api

import (
	"context"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"strings"
	"testing"
)

func TestWorkerEditorSnapshotsPublishAndIsolation(t *testing.T) {
	h := newHarness(t)
	world := setupWorld(t, h)
	c := world.owner
	var project struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	c.must(201, "POST", "/orgs/"+world.orgA+"/projects", map[string]string{"name": "Functions"}, &project)
	root := "/orgs/" + world.orgA + "/projects/" + project.Project.ID + "/worker"
	var doc workerView
	c.must(201, "POST", root, map[string]string{}, &doc)
	if doc.Database != "none" || len(doc.Revision) != 64 || doc.Service.Source.Type != core.SourceWorker || doc.Service.Replicas != 1 || doc.Service.Stateful || len(doc.Service.Volumes) != 0 {
		t.Fatalf("bad Worker %+v", doc)
	}
	old := doc.Revision
	var preview string
	for _, e := range doc.Service.Environments {
		if e.Name == "preview" {
			preview = e.EnvironmentID
		}
	}
	if preview == "" {
		t.Fatal("missing manual preview")
	}
	c.must(409, "POST", root, map[string]string{}, nil)
	req := workerWrite{Revision: old, Files: doc.Files, Dependencies: doc.Dependencies, Database: doc.Database}
	req.Files = append(req.Files, store.WorkerFile{Path: "functions/users/[id].ts", Content: "export function GET(ctx) { return ctx.params }"})
	c.must(200, "PUT", root, req, &doc)
	if doc.Revision == old {
		t.Fatal("revision unchanged")
	}
	c.must(409, "PUT", root, req, nil)
	req.Revision = doc.Revision
	req.Files = append(req.Files, store.WorkerFile{Path: "../escape.ts", Content: "bad"})
	c.must(422, "PUT", root, req, nil)
	var dep core.Deployment
	c.must(201, "POST", root+"/deploy", map[string]string{"environment_id": preview, "revision": old}, &dep)
	if dep.CommitSHA != old {
		t.Fatal("queued deployment not pinned")
	}
	var generic core.Deployment
	c.must(201, "POST", "/orgs/"+world.orgA+"/services/"+doc.Service.ID+"/deployments", map[string]string{"environment_id": preview}, &generic)
	if generic.CommitSHA != doc.Revision {
		t.Fatal("generic deployment missing revision")
	}
	c.must(200, "PATCH", "/orgs/"+world.orgA+"/services/"+doc.Service.ID, map[string]any{"replicas": 2}, nil)
	c.must(422, "PATCH", "/orgs/"+world.orgA+"/services/"+doc.Service.ID, map[string]any{"stateful": true, "volumes": []core.Volume{{Name: "data", MountPath: "/data"}}}, nil)
	c.must(422, "PUT", root, workerWrite{Revision: doc.Revision, Database: "sqlite"}, nil)
	c.must(422, "PATCH", "/orgs/"+world.orgA+"/services/"+doc.Service.ID, map[string]any{"source": map[string]string{"type": "image", "image": "nginx:alpine"}}, nil)
	// Neither an arbitrary URL nor the platform event endpoint is a debug target.
	for _, path := range []string{"https://elsewhere.test/", "//elsewhere.test/", "/__berth/events"} {
		c.must(422, "POST", root+"/invoke", map[string]string{"environment_id": preview, "method": "GET", "path": path}, nil)
	}
	h.createUser("worker-other@example.com", "worker other long password")
	outsider := h.login("worker-other@example.com", "worker other long password")
	outsider.must(404, "GET", root, nil, nil)
}
func TestWorkerCanonicalSnapshotAndRejectCollision(t *testing.T) {
	a := starterWorker("libsql")
	b := starterWorker("libsql")
	b.Files[0], b.Files[1] = b.Files[1], b.Files[0]
	da, e := workerSnapshot(a)
	if e != nil {
		t.Fatal(e)
	}
	db, e := workerSnapshot(b)
	if e != nil || da.Revision != db.Revision {
		t.Fatal("hash depends on order", e)
	}
	a.Files = append(a.Files, store.WorkerFile{Path: "functions/index.js", Content: "export function GET(){}"})
	if _, e = workerSnapshot(a); e == nil || !strings.Contains(e.Error(), "collision") {
		t.Fatalf("collision %v", e)
	}
}

func TestWorkerPromotionUsesExactImageAndRecreationReusesPreview(t *testing.T) {
	h := newHarness(t)
	world := setupWorld(t, h)
	c := world.owner
	ctx := context.Background()
	var p struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	c.must(201, "POST", "/orgs/"+world.orgA+"/projects", map[string]string{"name": "Promote"}, &p)
	root := "/orgs/" + world.orgA + "/projects/" + p.Project.ID + "/worker"
	var doc workerView
	c.must(201, "POST", root, map[string]string{}, &doc)
	var preview string
	for _, e := range doc.Service.Environments {
		if e.Name == "preview" {
			preview = e.EnvironmentID
		}
	}
	os := h.db.Org(world.orgA)
	source := &core.Deployment{ServiceID: doc.Service.ID, EnvironmentID: preview, Status: core.DeployLive, CommitSHA: doc.Revision, Image: "registry.test/worker:tested"}
	must(t, os.CreateDeployment(ctx, source))
	var promoted core.Deployment
	c.must(201, "POST", root+"/deploy", map[string]string{"environment_id": p.Env.ID, "source_deployment_id": source.ID, "revision": doc.Revision}, &promoted)
	if promoted.Image != source.Image || promoted.RollbackOf != source.ID || promoted.CommitSHA != source.CommitSHA {
		t.Fatal("promotion rebuilt or changed source")
	}
	c.must(409, "POST", root+"/deploy", map[string]string{"environment_id": preview, "source_deployment_id": source.ID}, nil)
	req := workerWrite{Revision: doc.Revision, Database: doc.Database, Files: append(doc.Files, store.WorkerFile{Path: "functions/new.ts", Content: "export function GET(){ return 1 }"}), Dependencies: doc.Dependencies}
	c.must(200, "PUT", root, req, &doc)
	c.must(409, "POST", root+"/deploy", map[string]string{"environment_id": p.Env.ID, "source_deployment_id": source.ID}, nil)
	// Deleting just the Worker leaves the project environments; initialization must work again.
	must(t, os.DeleteService(ctx, doc.Service.ID))
	c.must(201, "POST", root, map[string]string{}, &doc)
	found := 0
	for _, e := range doc.Service.Environments {
		if e.Kind == core.EnvPreview {
			found++
			if e.EnvironmentID != preview {
				t.Fatal("duplicated manual preview")
			}
		}
	}
	if found != 1 {
		t.Fatal("wrong previews", found)
	}
}

type workerInvoker struct {
	request        *agentpb.InvokeHTTP
	wrongContainer bool
}

func (a *workerInvoker) Send(_ context.Context, _ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.request = m.GetInvokeWorkerHttp()
	if a.request == nil {
		return &agentpb.CommandResult{}, nil
	}
	cid := a.request.ExpectedContainerId
	if a.wrongContainer {
		cid = "old-agent-or-wrong-container"
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTPResult{Status: 200, ContainerId: cid, BodySnippet: []byte("ok")}}}, nil
}
func TestWorkerTesterBindsContainerAndEnvironment(t *testing.T) {
	h := newHarness(t)
	world := setupWorld(t, h)
	c := world.owner
	ctx := context.Background()
	var p struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	c.must(201, "POST", "/orgs/"+world.orgA+"/projects", map[string]string{"name": "Invoke"}, &p)
	root := "/orgs/" + world.orgA + "/projects/" + p.Project.ID + "/worker"
	var doc workerView
	c.must(201, "POST", root, map[string]string{}, &doc)
	os := h.db.Org(world.orgA)
	dep := &core.Deployment{ServiceID: doc.Service.ID, EnvironmentID: p.Env.ID, Status: core.DeployLive, CommitSHA: doc.Revision, Image: "tested"}
	must(t, os.CreateDeployment(ctx, dep))
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "node-worker", Status: core.NodeOnline}))
	in := &core.Instance{DeploymentID: dep.ID, NodeID: "node-worker", ContainerID: "container-worker", State: core.InstanceHealthy, BackendAddr: "127.0.0.1:12345"}
	must(t, os.CreateInstance(ctx, in))
	agent := &workerInvoker{}
	h.s.d.DatabaseAgent = agent
	r := c.must(200, "POST", root+"/invoke", map[string]string{"environment_id": p.Env.ID, "method": "PATCH", "path": "/users/1", "body": "{}"}, nil)
	if r.header.Get("Cache-Control") != "no-store" || agent.request.ExpectedContainerId != in.ContainerID || agent.request.BackendAddr != in.BackendAddr {
		t.Fatal("lost target identity")
	}
	c.must(404, "POST", root+"/invoke", map[string]string{"environment_id": world.prod, "method": "GET", "path": "/"}, nil)
	agent.wrongContainer = true
	c.must(503, "POST", root+"/invoke", map[string]string{"environment_id": p.Env.ID, "method": "GET", "path": "/"}, nil)
}

func TestGitWorkerCreationStorageDeployAndPromotion(t *testing.T) {
	for _, database := range []string{"none", "libsql"} {
		t.Run(database, func(t *testing.T) {
			h := newHarness(t)
			world := setupWorld(t, h)
			c := world.owner
			ctx := context.Background()
			var p struct {
				Project core.Project     `json:"project"`
				Env     core.Environment `json:"production_environment"`
			}
			c.must(201, "POST", "/orgs/"+world.orgA+"/projects", map[string]string{"name": "Git Worker"}, &p)
			root := "/orgs/" + world.orgA + "/projects/" + p.Project.ID + "/worker"
			var doc workerView
			c.must(201, "POST", root, map[string]any{"database": database, "source": map[string]string{"repo_url": "https://github.com/example/app.git", "branch": "main"}}, &doc)
			if doc.Mode != store.WorkerModeGit || !doc.Service.Source.WorkerApp() || len(doc.Files) != 0 || doc.Service.Stateful {
				t.Fatalf("unexpected Git Worker: %+v", doc)
			}
			if len(doc.Service.Volumes) != 0 {
				t.Fatal("incorrect storage")
			}
			c.must(409, "PUT", root, workerWrite{Revision: doc.Revision, Database: database}, nil)
			serviceURL := "/orgs/" + world.orgA + "/services/" + doc.Service.ID
			for _, patch := range []any{
				map[string]any{"source": map[string]string{"repo_url": ""}},
				map[string]any{"source": map[string]string{"repo_url": "https://github.com/example/other.git"}},
				map[string]any{"stateful": true, "volumes": []core.Volume{{Name: "data", MountPath: "/data"}}},
			} {
				c.must(422, "PATCH", serviceURL, patch, nil)
			}
			c.must(200, "PATCH", serviceURL, map[string]any{"source": map[string]string{"branch": "release"}}, nil)
			var preview string
			for _, e := range doc.Service.Environments {
				if e.Kind == core.EnvPreview {
					preview = e.EnvironmentID
				}
			}
			var dep core.Deployment
			c.must(201, "POST", root+"/deploy", map[string]string{"environment_id": preview}, &dep)
			if dep.CommitSHA != "" {
				t.Fatal("branch-head build pinned settings hash")
			}
			sha := strings.Repeat("a", 40)
			c.must(201, "POST", root+"/deploy", map[string]string{"environment_id": preview, "ref": sha}, &dep)
			if dep.CommitSHA != sha {
				t.Fatal("commit not retained")
			}
			c.must(422, "POST", root+"/deploy", map[string]string{"environment_id": preview, "revision": doc.Revision}, nil)
			os := h.db.Org(world.orgA)
			if err := os.CreateDeployment(ctx, &core.Deployment{ServiceID: doc.Service.ID, EnvironmentID: p.Env.ID, Trigger: "restart"}); err == nil {
				t.Fatal("automatic first deployment must not build branch head")
			}
			live := &core.Deployment{ServiceID: doc.Service.ID, EnvironmentID: preview, CommitSHA: sha, Image: "registry.test/worker:verified", Status: core.DeployLive, Trigger: "manual"}
			must(t, os.CreateDeployment(ctx, live))
			restarted := &core.Deployment{ServiceID: doc.Service.ID, EnvironmentID: preview, Trigger: "restart"}
			must(t, os.CreateDeployment(ctx, restarted))
			if restarted.CommitSHA != sha {
				t.Fatal("restart lost live commit")
			}
			c.must(201, "POST", root+"/deploy", map[string]string{"environment_id": p.Env.ID, "source_deployment_id": live.ID}, &dep)
			if dep.CommitSHA != sha || dep.Image != live.Image || dep.RollbackOf != live.ID {
				t.Fatal("promotion lost tested image or commit")
			}
		})
	}
}

func TestWorkerWithoutDatabase(t *testing.T) {
	h := newHarness(t)
	world := setupWorld(t, h)
	var project struct {
		Project core.Project `json:"project"`
	}
	world.owner.must(201, "POST", "/orgs/"+world.orgA+"/projects", map[string]string{"name": "No database"}, &project)
	root := "/orgs/" + world.orgA + "/projects/" + project.Project.ID + "/worker"
	var doc workerView
	world.owner.must(201, "POST", root, map[string]string{"database": "none"}, &doc)
	if doc.Database != "none" || doc.Service.Stateful || len(doc.Service.Volumes) != 0 {
		t.Fatalf("unexpected database configuration: %+v", doc.Service)
	}
	for _, f := range doc.Files {
		if f.Path == "lib/db.ts" || strings.Contains(f.Content, "worker.sqlite") {
			t.Fatalf("database initialized: %s", f.Path)
		}
	}
	world.owner.must(200, "PUT", root, workerWrite{Revision: doc.Revision, Files: doc.Files, Dependencies: doc.Dependencies, Database: "none"}, &doc)
	if doc.Database != "none" {
		t.Fatal("save changed database mode")
	}
	world.owner.must(200, "PATCH", "/orgs/"+world.orgA+"/services/"+doc.Service.ID, map[string]any{"replicas": 2}, nil)
}

func TestWorkerCreatesVisibleSharedD2(t *testing.T) {
	h := newHarness(t)
	world := setupWorld(t, h)
	var project struct {
		Project core.Project `json:"project"`
	}
	world.owner.must(201, "POST", "/orgs/"+world.orgA+"/projects", map[string]string{"name": "D2 owned"}, &project)
	root := "/orgs/" + world.orgA + "/projects/" + project.Project.ID
	var doc workerView
	world.owner.must(201, "POST", root+"/worker", map[string]any{"d2": true}, &doc)
	var services struct {
		Items []core.Service `json:"items"`
	}
	world.owner.must(200, "GET", root+"/services", nil, &services)
	var db core.Service
	for _, s := range services.Items {
		if s.Source.DatabaseKind == "libsql" {
			db = s
		}
	}
	if db.ID == "" || db.Source.DatabaseKind != "libsql" {
		t.Fatalf("shared D2 not visible: %+v", services.Items)
	}
	// A D2 Worker keeps no local data: no volume, and the service's own replicas and strategy.
	if doc.Service.Stateful || len(doc.Service.Volumes) != 0 || doc.Service.Strategy == core.StrategyRecreate {
		t.Fatalf("D2 Worker shape %+v", doc.Service)
	}
	serviceURL := "/orgs/" + world.orgA + "/services/" + doc.Service.ID
	var svc core.Service
	world.owner.must(200, "PATCH", serviceURL, map[string]any{"replicas": 3, "strategy": "rolling"}, &svc)
	if svc.Replicas != 3 || svc.Strategy != core.StrategyRolling {
		t.Fatalf("replicas %d strategy %s", svc.Replicas, svc.Strategy)
	}
	world.owner.must(422, "PATCH", serviceURL, map[string]any{"stateful": true, "volumes": []core.Volume{{Name: "data", MountPath: "/data"}}}, nil)
	// A D2 Worker created before keeps the unused /data volume until it is dropped, one way.
	ctx := context.Background()
	os := h.db.Org(world.orgA)
	legacy, err := os.Service(ctx, doc.Service.ID)
	must(t, err)
	legacy.Replicas, legacy.Strategy, legacy.Stateful, legacy.Volumes = 1, core.StrategyRecreate, true, []core.Volume{{Name: "data", MountPath: "/data"}}
	must(t, os.UpdateService(ctx, legacy))
	world.owner.must(422, "PATCH", serviceURL, map[string]any{"replicas": 2}, nil)
	world.owner.must(200, "PATCH", serviceURL, map[string]any{"stateful": false, "volumes": []core.Volume{}, "replicas": 2, "strategy": "rolling"}, &svc)
	if svc.Stateful || len(svc.Volumes) != 0 || svc.Replicas != 2 {
		t.Fatalf("dropped volume %+v", svc)
	}
	// The D2 database itself takes replicas through the same API, and never goes back to one.
	dbURL := "/orgs/" + world.orgA + "/services/" + db.ID
	world.owner.must(422, "GET", dbURL+"/members", nil, nil)
	var dbSvc struct {
		core.Service
		D2 bool `json:"d2"`
	}
	world.owner.must(200, "PATCH", dbURL, map[string]any{"replicas": 3}, &dbSvc)
	if dbSvc.Replicas != 3 || dbSvc.Strategy != core.StrategyRolling || !dbSvc.D2 {
		t.Fatalf("D2 replicas %d strategy %s d2 %t", dbSvc.Replicas, dbSvc.Strategy, dbSvc.D2)
	}
	world.owner.must(200, "GET", dbURL+"/members", nil, nil)
	world.owner.must(422, "PATCH", dbURL, map[string]any{"replicas": 1}, nil)
	world.owner.must(422, "PATCH", dbURL, map[string]any{"replicas": 9}, nil)
	world.owner.must(409, "DELETE", root+"/d2/bindings/"+doc.Service.ID, nil, nil)
	// A Worker cannot lose its fixed D2 binding, including through generic service APIs.
	world.owner.must(409, "PUT", root+"/d2", map[string]bool{"enabled": false}, nil)
	world.owner.must(409, "DELETE", "/orgs/"+world.orgA+"/services/"+db.ID, nil, nil)
}
