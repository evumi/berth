package previews_test

import (
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (w *world) worker() (*core.Service, *store.WorkerDocument) {
	w.t.Helper()
	os := w.db.Org(w.a.org.ID)
	svc := &core.Service{ProjectID: w.a.project.ID, Name: "aaa-worker", Slug: "aaa-worker", Source: core.Source{Type: core.SourceWorker}, Port: 3000, Public: true, Stateful: true}
	svc.Defaults()
	w.must(os.CreateService(w.ctx, svc))
	doc := &store.WorkerDocument{ProjectID: w.a.project.ID, ServiceID: svc.ID, Revision: "worker-release", Database: "sqlite", Files: []store.WorkerFile{{Path: "functions/index.ts", Content: "export function GET() { return 'release' }"}}}
	w.must(os.PutWorkerDocument(w.ctx, doc, ""))
	return svc, doc
}

func TestGitPreviewSkipsUnpublishedWorkerWithoutBlockingOtherServices(t *testing.T) {
	w := newWorld(t)
	os := w.db.Org(w.a.org.ID)
	worker, doc := w.worker()
	// Even a production release is not authorization to publish a Worker into a new PR environment.
	w.must(os.CreateDeployment(w.ctx, &core.Deployment{ServiceID: worker.ID, EnvironmentID: w.a.prod.ID, Status: core.DeployLive, CommitSHA: doc.Revision, Image: "ghcr.io/example/worker:production"}))
	next := *doc
	next.Revision = "worker-draft"
	next.Files = []store.WorkerFile{{Path: "functions/index.ts", Content: "export function GET() { return 'draft' }"}}
	w.must(os.PutWorkerDocument(w.ctx, &next, doc.Revision))
	w.send("pull_request", pr(w.a, "opened", 71, sha1, w.a.repo))
	env := w.previewEnv(w.a, 71)
	if got := w.deployments(w.a, worker, env.ID); len(got) != 0 {
		t.Fatalf("Worker implicitly published: %+v", got)
	}
	for _, svc := range []*core.Service{w.a.web, w.a.cache} {
		if got := w.deployments(w.a, svc, env.ID); len(got) != 1 {
			t.Fatalf("Worker blocked %s preview: %+v", svc.Name, got)
		}
	}
	domains, err := os.Domains(w.ctx, worker.ID, env.ID)
	w.must(err)
	if len(domains) != 0 {
		t.Fatal("domain created for unpublished Worker")
	}
	w.assertBUntouched()
}

func TestWorkerPreviewWakeUsesOnlyThatEnvironmentsPublishedImage(t *testing.T) {
	w := newWorld(t)
	os := w.db.Org(w.a.org.ID)
	worker, doc := w.worker()
	w.send("pull_request", pr(w.a, "opened", 72, sha1, w.a.repo))
	env := w.previewEnv(w.a, 72)
	previous := &core.Deployment{ServiceID: worker.ID, EnvironmentID: env.ID, Status: core.DeploySuperseded, CommitSHA: doc.Revision, Image: "ghcr.io/example/worker:preview"}
	w.must(os.CreateDeployment(w.ctx, previous))
	next := *doc
	next.Revision = "worker-production"
	w.must(os.PutWorkerDocument(w.ctx, &next, doc.Revision))
	w.must(os.CreateDeployment(w.ctx, &core.Deployment{ServiceID: worker.ID, EnvironmentID: w.a.prod.ID, Status: core.DeployLive, CommitSHA: next.Revision, Image: "ghcr.io/example/worker:production"}))
	draft := next
	draft.Revision = "worker-unpublished"
	w.must(os.PutWorkerDocument(w.ctx, &draft, next.Revision))
	env.Status = core.EnvSleeping
	w.must(os.UpdateEnvironment(w.ctx, env))
	_, err := w.m.Wake(w.ctx, w.a.org.ID, env.ID)
	w.must(err)
	deployments := w.deployments(w.a, worker, env.ID)
	if len(deployments) != 2 {
		t.Fatalf("wake deployments: %+v", deployments)
	}
	var wake *core.Deployment
	for i := range deployments {
		if deployments[i].ID != previous.ID {
			wake = &deployments[i]
		}
	}
	if wake == nil || wake.RollbackOf != previous.ID || wake.CommitSHA != doc.Revision || wake.EnvironmentID != env.ID || wake.Trigger != "wake" {
		t.Fatalf("wake changed version or environment: %+v", wake)
	}
	current, err := os.WorkerDocument(w.ctx, w.a.project.ID)
	w.must(err)
	if current.Revision != draft.Revision {
		t.Fatal("wake changed the editor draft")
	}
	w.assertBUntouched()
}

func TestManualWorkerPreviewUsesProjectIdleLimitButResourcesRemain(t *testing.T) {
	w := newWorld(t)
	os := w.db.Org(w.a.org.ID)
	worker, doc := w.worker()
	p, err := os.Project(w.ctx, w.a.project.ID)
	w.must(err)
	p.PreviewIdleHours = 1
	w.must(os.UpdateProject(w.ctx, p))
	preview := &core.Environment{ProjectID: p.ID, Kind: core.EnvPreview, Name: "preview", Status: core.EnvActive, CreatedAt: w.clk.Now(), LastActive: w.clk.Now()}
	w.must(os.CreateEnvironment(w.ctx, preview))
	scope := &core.Environment{ID: "env_resources_" + p.ID, ProjectID: p.ID, Kind: core.EnvPreview, Name: "shared-resources", Status: core.EnvActive, CapabilityScope: true, CreatedAt: w.clk.Now()}
	w.must(os.CreateEnvironment(w.ctx, scope))
	w.must(os.CreateQueue(w.ctx, &store.Queue{EnvironmentID: scope.ID, Name: "retained", Mode: "pull", BindingServiceIDs: []string{worker.ID}}, 20))
	w.must(os.CreateDeployment(w.ctx, &core.Deployment{ServiceID: worker.ID, EnvironmentID: preview.ID, Status: core.DeployLive, CommitSHA: doc.Revision, Image: "worker:preview", CreatedAt: w.clk.Now()}))
	w.clk.Add(59 * time.Minute)
	w.m.Sweep(w.ctx)
	got, err := os.Environment(w.ctx, preview.ID)
	w.must(err)
	if got.Status != core.EnvActive {
		t.Fatal("worker expired before project limit")
	}
	w.clk.Add(2 * time.Minute)
	w.m.Sweep(w.ctx)
	got, err = os.Environment(w.ctx, preview.ID)
	w.must(err)
	if got.Status != core.EnvArchived {
		t.Fatalf("manual worker not reclaimed: %s", got.Status)
	}
	kept, err := os.Environment(w.ctx, scope.ID)
	w.must(err)
	if kept.Status != core.EnvActive {
		t.Fatal("shared resources inherited runtime expiry")
	}
	_, err = os.Queue(w.ctx, scope.ID, "retained")
	w.must(err)
	prod, err := os.Environment(w.ctx, w.a.prod.ID)
	w.must(err)
	if prod.Status != core.EnvActive {
		t.Fatal("production expired")
	}
	_, err = w.m.Wake(w.ctx, w.a.org.ID, preview.ID)
	w.must(err)
	got, err = os.Environment(w.ctx, preview.ID)
	w.must(err)
	if got.Status != core.EnvActive {
		t.Fatal("manual worker did not resume")
	}
}
