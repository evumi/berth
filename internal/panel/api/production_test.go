package api

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestProductionPendingAndRedeploy(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	svc, err := os.Service(ctx, w.svc)
	if err != nil {
		t.Fatal(err)
	}
	svc.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/owner/app", GitHubRepoID: 123, Branch: "main"}
	svc.ProductionDeploy = core.ProductionDeployManual
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := os.SetPushHead(ctx, &store.PushHead{RepoID: 123, Branch: "main", SHA: "2222222222222222222222222222222222222222", PushedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	image := "ghcr.io/owner/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := os.SetDeploymentImage(ctx, w.dep, image, "1111111111111111111111111111111111111111", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateDeploymentStatus(ctx, w.dep, core.DeployQueued, core.DeployLive, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	base := "/orgs/" + w.orgA + "/services/" + w.svc
	var status struct {
		Mode    string `json:"mode"`
		Live    string `json:"live_sha"`
		Pending string `json:"pending_sha"`
	}
	w.owner.must(200, "GET", base+"/production", nil, &status)
	if status.Mode != "manual" || status.Live != "1111111111111111111111111111111111111111" || status.Pending != "2222222222222222222222222222222222222222" {
		t.Fatalf("status %+v", status)
	}
	var dep core.Deployment
	w.owner.must(201, "POST", base+"/deployments", map[string]string{"mode": "redeploy", "environment_id": w.prod}, &dep)
	if dep.Image != image || dep.CommitSHA != status.Live || dep.BuildExecutor != "" {
		t.Fatalf("redeploy %+v", dep)
	}
	w.owner.must(422, "POST", base+"/deployments", map[string]string{"mode": "redeploy", "environment_id": w.prod, "ref": status.Pending}, nil)
	w.owner.must(422, "POST", base+"/deployments", map[string]string{"mode": "unknown", "environment_id": w.prod}, nil)
}

func TestWorkerRedeployKeepsLiveRevision(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	var project struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Worker redeploy"}, &project)
	var doc workerView
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+project.Project.ID+"/worker", map[string]string{}, &doc)
	os := h.db.Org(w.orgA)
	ctx := context.Background()
	live := &core.Deployment{ServiceID: doc.Service.ID, EnvironmentID: project.Env.ID, Trigger: "manual", CommitSHA: doc.Revision, Image: "berth/worker:old"}
	if err := os.CreateDeployment(ctx, live); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateDeploymentStatus(ctx, live.ID, core.DeployQueued, core.DeployLive, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	req := workerWrite{Revision: doc.Revision, Files: append(doc.Files, store.WorkerFile{Path: "functions/new.ts", Content: "export function GET() { return 42 }"}), Dependencies: doc.Dependencies, Database: doc.Database}
	w.owner.must(200, "PUT", "/orgs/"+w.orgA+"/projects/"+project.Project.ID+"/worker", req, &doc)
	if doc.Revision == live.CommitSHA {
		t.Fatal("fixture must have unpublished changes")
	}
	var dep core.Deployment
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/services/"+doc.Service.ID+"/deployments", map[string]string{"mode": "redeploy", "environment_id": project.Env.ID}, &dep)
	if dep.Image != live.Image || dep.CommitSHA != live.CommitSHA {
		t.Fatalf("redeploy changed artifact identity: %+v", dep)
	}
}
