package previews_test

import (
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// A close tears the preview down through the orchestrator (containers, volumes, network) and
// revokes its share links, so a reopened pull request never brings an old link back.
func TestCloseTearsDownAndRevokesShareLinks(t *testing.T) {
	w := newWorld(t)
	w.send("pull_request", pr(w.a, "opened", 5, sha1, w.a.repo))
	env := w.previewEnv(w.a, 5)
	os := w.db.Org(w.a.org.ID)
	link := &core.ShareLink{ID: "shl_one", EnvironmentID: env.ID, Host: "web-pr-5.alpha.preview.example.com", CreatedBy: "usr_x",
		CreatedAt: w.clk.Now(), ExpiresAt: w.clk.Now().Add(24 * time.Hour)}
	w.must(os.CreateShareLink(w.ctx, link))

	w.send("pull_request", pr(w.a, "closed", 5, sha1, w.a.repo))
	if td := w.orch.teardowns(); len(td) != 1 || td[0] != w.a.org.ID+"/"+env.ID {
		t.Fatalf("TeardownEnvironment calls %v", td)
	}
	if e := w.previewEnv(w.a, 5); e.Status != core.EnvDeleted {
		t.Fatalf("status %s", e.Status)
	}
	got, err := os.ShareLink(w.ctx, link.ID)
	w.must(err)
	if got.RevokedAt == nil {
		t.Fatal("share link of a closed preview not revoked")
	}
	w.assertBUntouched()
}

// Previews turned off: a close still tears the preview down (GitHub keeps sending closes), and
// CloseAll tears down every preview left.
func TestPreviewsOffStillTearDown(t *testing.T) {
	w := newWorld(t)
	w.send("pull_request", pr(w.a, "opened", 6, sha1, w.a.repo))
	w.send("pull_request", pr(w.a, "opened", 8, sha1, w.a.repo))
	p := *w.a.project
	p.PreviewsEnabled = false
	w.must(w.db.Org(w.a.org.ID).UpdateProject(w.ctx, &p))

	w.send("pull_request", pr(w.a, "closed", 6, sha1, w.a.repo))
	if e := w.previewEnv(w.a, 6); e.Status != core.EnvDeleted {
		t.Fatalf("closed preview of a project with previews off: %s", e.Status)
	}
	n, err := w.m.CloseAll(w.ctx, w.a.org.ID, w.a.project.ID)
	w.must(err)
	if n != 1 {
		t.Fatalf("CloseAll closed %d, want the one left", n)
	}
	if e := w.previewEnv(w.a, 8); e.Status != core.EnvDeleted {
		t.Fatalf("preview left after CloseAll: %s", e.Status)
	}
	// Another org's project id closes nothing of A.
	if n, _ := w.m.CloseAll(w.ctx, w.b.org.ID, w.a.project.ID); n != 0 {
		t.Fatal("cross-org CloseAll")
	}
	// A new pull request does not create a preview while they are off.
	w.send("pull_request", pr(w.a, "opened", 9, sha1, w.a.repo))
	if td := w.orch.teardowns(); len(td) != 2 {
		t.Fatalf("teardowns %v", td)
	}
}
