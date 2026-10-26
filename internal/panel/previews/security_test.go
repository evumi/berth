package previews_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github/githubtest"
)

// Regression tests for the preview/webhook security review.

// addRepo gives org A a second repository (alpha/api, id 12) on the same installation and a
// service "api" built from it in the same project.
func (w *world) addRepo() (orgFix, *core.Service) {
	w.t.Helper()
	w.gh.AddInstallation(w.a.inst, "alpha", w.clk.Now(),
		githubtest.Repo{ID: w.a.repo, FullName: w.a.repoName, DefaultBranch: "main"},
		githubtest.Repo{ID: 12, FullName: "alpha/api", DefaultBranch: "main"})
	w.app.Forget(w.a.inst)
	api := &core.Service{ProjectID: w.a.project.ID, Slug: "api", Name: "api", Port: 8080, Public: true,
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/alpha/api.git", Branch: "main", GitHubRepoID: 12}}
	api.Defaults()
	w.must(w.db.Org(w.a.org.ID).CreateService(w.ctx, api))
	f := w.a
	f.repo, f.repoName = 12, "alpha/api"
	return f, api
}

// A signed body replayed with a fresh (unsigned) X-GitHub-Delivery id is ignored.
func TestWebhookReplayWithNewDeliveryIDIgnored(t *testing.T) {
	w := newWorld(t)
	p := push(w.a, "main", sha1)
	if st := w.sendAs("push", "d-1", p, secret); st != http.StatusAccepted {
		t.Fatalf("first: %d", st)
	}
	if st := w.sendAs("push", "d-2-forged", p, secret); st != http.StatusOK {
		t.Fatalf("replay with a new delivery id: %d", st)
	}
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 1 {
		t.Fatalf("deployments = %d, want 1", n)
	}
}

// A push older than the latest processed one for the branch (an old signed body replayed after
// its 24 h dedupe window, or delivered late) is ignored, and so is a different body for the
// commit the service already runs.
func TestOldOrAlreadyDeployedPushIgnored(t *testing.T) {
	w := newWorld(t)
	at := func(p map[string]any, unix int64) map[string]any {
		p["repository"].(map[string]any)["pushed_at"] = unix
		return p
	}
	old := at(push(w.a, "main", sha1), 1000)
	newer := at(push(w.a, "main", sha2), 2000)
	w.send("push", old)
	w.send("push", newer)
	w.clk.Add(25 * time.Hour) // past the delivery dedupe window
	w.send("push", old)
	ds := w.deployments(w.a, w.a.web, w.a.prod.ID)
	if len(ds) != 2 || ds[0].CommitSHA != sha2 {
		t.Fatalf("old push replayed: %+v", ds)
	}
	// Same commit, another body (no pushed_at, another message): already what the service is
	// deploying.
	again := push(w.a, "main", sha2)
	again["head_commit"] = map[string]any{"id": sha2, "message": "other"}
	w.send("push", again)
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 2 {
		t.Fatalf("push of the deployed commit queued again: %d", n)
	}
}

// Deliveries are recorded before processing: one whose processing failed is processed again
// when GitHub redelivers it (same id, same body).
func TestFailedDeliveryIsRetriedOnRedelivery(t *testing.T) {
	w := newWorld(t)
	p := push(w.a, "main", sha1)
	w.quota.deny = true
	if st := w.sendAs("push", "d-1", p, secret); st != http.StatusAccepted {
		t.Fatalf("first: %d", st)
	}
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 0 {
		t.Fatalf("deployed over quota: %d", n)
	}
	w.quota.deny = false
	if st := w.sendAs("push", "d-1", p, secret); st != http.StatusAccepted {
		t.Fatalf("redelivery of a failed delivery: %d", st)
	}
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 1 {
		t.Fatalf("deployments after redelivery = %d, want 1", n)
	}
	if st := w.sendAs("push", "d-1", p, secret); st != http.StatusOK {
		t.Fatalf("redelivery of a processed delivery: %d", st)
	}
}

// PR #5 of a second repository of the project is its own preview: it neither takes over nor
// tears down PR #5 of the first.
func TestPRNumbersOfTwoRepositoriesDoNotCollide(t *testing.T) {
	w := newWorld(t)
	apiRepo, _ := w.addRepo()
	w.send("pull_request", pr(w.a, "opened", 5, sha1, w.a.repo))
	web5 := w.previewEnv(w.a, 5)
	if web5.Status != core.EnvActive || web5.Name != "pr-5-web" || web5.PRRepoID != w.a.repo {
		t.Fatalf("web#5 %+v", web5)
	}
	w.send("pull_request", pr(apiRepo, "opened", 5, sha2, 999)) // outsider's fork PR on alpha/api
	api5 := w.previewEnv(apiRepo, 5)
	if api5.ID == web5.ID || api5.Status != core.EnvPending || api5.Name != "pr-5-api" {
		t.Fatalf("api#5 %+v (web#5 %s)", api5, web5.ID)
	}
	if e := w.previewEnv(w.a, 5); e.Status != core.EnvActive || e.HeadSHA != sha1 || e.FromFork {
		t.Fatalf("web#5 changed by api#5: %+v", e)
	}
	if l, err := w.db.Org(w.a.org.ID).PreviewLink(w.ctx, web5.ID); err != nil || l.RepoID != w.a.repo {
		t.Fatalf("web#5 link: %+v %v", l, err)
	}
	ds, _ := w.db.Org(w.a.org.ID).Domains(w.ctx, w.a.web.ID, web5.ID)
	if len(ds) != 1 || ds[0].Hostname != "web-pr-5-web.alpha.preview.example.com" {
		t.Fatalf("web#5 domains %+v", ds)
	}
	w.send("pull_request", pr(apiRepo, "closed", 5, sha2, 999))
	if e := w.previewEnv(w.a, 5); e.Status != core.EnvActive {
		t.Fatalf("closing api#5 tore down web#5: %+v", e)
	}
	if e := w.previewEnv(apiRepo, 5); e.Status != core.EnvDeleted {
		t.Fatalf("api#5 after close: %+v", e)
	}
}

// Every deployment of a preview is queued with its commit: the pull request's services with
// the approved head, others with their branch head at queue time.
func TestPreviewDeploymentsArePinned(t *testing.T) {
	w := newWorld(t)
	_, api := w.addRepo()
	w.gh.SetBranch("alpha/api", "main", sha3)
	w.send("pull_request", pr(w.a, "opened", 5, sha1, w.a.repo))
	env := w.previewEnv(w.a, 5)
	if d := w.deployments(w.a, w.a.web, env.ID); len(d) != 1 || d[0].CommitSHA != sha1 {
		t.Fatalf("web %+v", d)
	}
	if d := w.deployments(w.a, api, env.ID); len(d) != 1 || d[0].CommitSHA != sha3 {
		t.Fatalf("api (other repository) %+v", d)
	}
}

// A fork push moves an approved preview back to pending and cancels what was queued or
// building for the approved commit, so the orchestrator cannot pick it up with the new head.
func TestForkPushCancelsActiveDeployments(t *testing.T) {
	w := newWorld(t)
	const forkRepo = 999
	w.send("pull_request", pr(w.a, "opened", 9, sha1, forkRepo))
	env := w.previewEnv(w.a, 9)
	if _, err := w.m.Approve(w.ctx, w.a.org.ID, env.ID, "usr_x", sha1); err != nil {
		t.Fatal(err)
	}
	web := w.deployments(w.a, w.a.web, env.ID)
	if len(web) != 1 || web[0].Status != core.DeployQueued || web[0].CommitSHA != sha1 {
		t.Fatalf("approved %+v", web)
	}
	// The orchestrator has started building it.
	w.must(w.db.Org(w.a.org.ID).UpdateDeploymentStatus(w.ctx, web[0].ID, core.DeployQueued, core.DeployBuilding, "", w.clk.Now()))
	w.send("pull_request", pr(w.a, "synchronize", 9, sha2, forkRepo))
	if e := w.previewEnv(w.a, 9); e.Status != core.EnvPending || e.HeadSHA != sha2 {
		t.Fatalf("env %+v", e)
	}
	for _, s := range []*core.Service{w.a.web, w.a.cache} {
		for _, d := range w.deployments(w.a, s, env.ID) {
			if d.Status != core.DeployCancelled {
				t.Fatalf("%s deployment %s still %s after the fork push", s.Slug, d.ID, d.Status)
			}
		}
	}
}
