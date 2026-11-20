package previews_test

import (
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
)

func (w *world) pushAt(f orgFix, sha string, at time.Time) {
	w.t.Helper()
	w.must(w.m.Push(w.ctx, f.org.ID, github.PushEvent{InstallationID: f.inst, RepoID: f.repo, RepoFullName: f.repoName,
		DefaultBranch: "main", Branch: "main", SHA: sha, Message: "Fix the checkout", PushedAt: at}))
}

func (w *world) setPaused(f orgFix, svc *core.Service, at time.Time) {
	w.t.Helper()
	w.must(w.db.Org(f.org.ID).SetServicePaused(w.ctx, svc.ID, at))
}

// A push made while the service is paused is not deployed then; resuming deploys it, once.
func TestServiceResumedDeploysThePushMadeDuringThePause(t *testing.T) {
	w := newWorld(t)
	os := w.db.Org(w.a.org.ID)
	// The service follows a named branch, as one connected through the API does.
	w.a.web.Source.Branch = "main"
	w.must(os.UpdateService(w.ctx, w.a.web))

	t0 := w.clk.Now()
	w.pushAt(w.a, sha1, t0)
	if ds := w.deployments(w.a, w.a.web, w.a.prod.ID); len(ds) != 1 || ds[0].CommitSHA != sha1 {
		t.Fatalf("push before the pause: %+v", ds)
	}

	pausedAt := t0.Add(time.Hour)
	w.setPaused(w.a, w.a.web, pausedAt)
	w.pushAt(w.a, sha2, pausedAt.Add(time.Hour))
	if ds := w.deployments(w.a, w.a.web, w.a.prod.ID); len(ds) != 1 {
		t.Fatalf("a push deployed a paused service: %+v", ds)
	}

	// Still paused: nothing to follow up on.
	if n, err := w.m.ServiceResumed(w.ctx, w.a.org.ID, w.a.web.ID, pausedAt, "usr"); err != nil || n != 0 {
		t.Fatalf("follow-up while paused = %d, %v", n, err)
	}
	w.setPaused(w.a, w.a.web, time.Time{})
	n, err := w.m.ServiceResumed(w.ctx, w.a.org.ID, w.a.web.ID, pausedAt, "usr")
	if err != nil || n != 1 {
		t.Fatalf("follow-up after the resume = %d, %v", n, err)
	}
	ds := w.deployments(w.a, w.a.web, w.a.prod.ID)
	if len(ds) != 2 || ds[0].Trigger != "push" || ds[0].CommitSHA != sha2 || ds[0].Status != core.DeployQueued {
		t.Fatalf("missed push not queued: %+v", ds)
	}
	// Idempotent: the commit now has its deployment.
	if n, err := w.m.ServiceResumed(w.ctx, w.a.org.ID, w.a.web.ID, pausedAt, "usr"); err != nil || n != 0 {
		t.Fatalf("second follow-up = %d, %v", n, err)
	}
	// Another organization's service id is not found.
	if _, err := w.m.ServiceResumed(w.ctx, w.b.org.ID, w.a.web.ID, pausedAt, "usr"); err == nil {
		t.Fatal("follow-up reached a service of another organization")
	}
	w.assertBUntouched()
}

// A push from before the pause is not deployed again by a resume: what production ran then
// (a rollback, a failed build left alone) is what it runs afterwards.
func TestServiceResumedLeavesEarlierPushesAlone(t *testing.T) {
	w := newWorld(t)
	os := w.db.Org(w.a.org.ID)
	w.a.web.Source.Branch = "main"
	w.must(os.UpdateService(w.ctx, w.a.web))

	t0 := w.clk.Now()
	w.pushAt(w.a, sha1, t0)
	// The push's deployment did not survive (cancelled), so the commit is not "already deployed".
	d := w.deployments(w.a, w.a.web, w.a.prod.ID)[0]
	w.must(os.UpdateDeploymentStatus(w.ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", w.clk.Now()))

	pausedAt := t0.Add(time.Hour)
	w.setPaused(w.a, w.a.web, pausedAt)
	w.setPaused(w.a, w.a.web, time.Time{})
	if n, err := w.m.ServiceResumed(w.ctx, w.a.org.ID, w.a.web.ID, pausedAt, "usr"); err != nil || n != 0 {
		t.Fatalf("follow-up = %d, %v", n, err)
	}
	if ds := w.deployments(w.a, w.a.web, w.a.prod.ID); len(ds) != 1 {
		t.Fatalf("an earlier push was deployed by the resume: %+v", ds)
	}
}

// A preview opened while a service is paused does not get it; resuming starts it there, from
// the pull request's commit.
func TestServiceResumedStartsItInPreviewsOpenedDuringThePause(t *testing.T) {
	w := newWorld(t)
	pausedAt := w.clk.Now()
	w.setPaused(w.a, w.a.web, pausedAt)
	w.send("pull_request", pr(w.a, "opened", 7, sha1, w.a.repo))
	env := w.previewEnv(w.a, 7)
	if ds := w.deployments(w.a, w.a.web, env.ID); len(ds) != 0 {
		t.Fatalf("a paused service was deployed to a new preview: %+v", ds)
	}
	if ds := w.deployments(w.a, w.a.cache, env.ID); len(ds) != 1 {
		t.Fatalf("the other service of the preview: %+v", ds)
	}

	w.setPaused(w.a, w.a.web, time.Time{})
	n, err := w.m.ServiceResumed(w.ctx, w.a.org.ID, w.a.web.ID, pausedAt, "usr")
	if err != nil || n != 1 {
		t.Fatalf("follow-up = %d, %v", n, err)
	}
	ds := w.deployments(w.a, w.a.web, env.ID)
	if len(ds) != 1 || ds[0].Trigger != "pr" || ds[0].CommitSHA != sha1 || ds[0].CreatedBy != "usr" {
		t.Fatalf("preview deployment: %+v", ds)
	}
	// The service that was not paused is left alone, and a second call queues nothing more.
	if ds := w.deployments(w.a, w.a.cache, env.ID); len(ds) != 1 {
		t.Fatalf("the follow-up redeployed another service: %+v", ds)
	}
	if n, err := w.m.ServiceResumed(w.ctx, w.a.org.ID, w.a.web.ID, pausedAt, "usr"); err != nil || n != 0 {
		t.Fatalf("second follow-up = %d, %v", n, err)
	}
}
