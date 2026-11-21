package previews_test

import (
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
)

func TestManualProductionRecordsPushWithoutDeploying(t *testing.T) {
	w := newWorld(t)
	os := w.db.Org(w.a.org.ID)
	svc, err := os.Service(w.ctx, w.a.web.ID)
	if err != nil {
		t.Fatal(err)
	}
	svc.ProductionDeploy = core.ProductionDeployManual
	if err := os.UpdateService(w.ctx, svc); err != nil {
		t.Fatal(err)
	}
	// Use the manager directly to give the push a deterministic timestamp.
	ev := github.PushEvent{RepoID: w.a.repo, Branch: "main", DefaultBranch: "main", SHA: sha2, PushedAt: time.Now()}
	if err := w.m.Push(w.ctx, w.a.org.ID, ev); err != nil {
		t.Fatal(err)
	}
	head, err := os.PushHead(w.ctx, core.RepoRef{ID: w.a.repo}, "main")
	if err != nil || head.SHA != sha2 {
		t.Fatalf("pending head: %+v %v", head, err)
	}
	if ds := w.deployments(w.a, w.a.web, w.a.prod.ID); len(ds) != 0 {
		t.Fatalf("manual push queued deployments: %+v", ds)
	}
	// Production mode must not disable same-repository previews.
	w.send("pull_request", pr(w.a, "opened", 7, sha1, w.a.repo))
	env := w.previewEnv(w.a, 7)
	if ds := w.deployments(w.a, w.a.web, env.ID); len(ds) != 1 || ds[0].CommitSHA != sha1 {
		t.Fatalf("preview deployments: %+v", ds)
	}
	w.assertBUntouched()
}
