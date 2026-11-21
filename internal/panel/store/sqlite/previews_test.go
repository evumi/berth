package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestWebhookDeliveries(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	now := time.Now()
	stale := func(at time.Time) time.Time { return at.Add(-10 * time.Minute) }
	claim := func(id, body string, at time.Time) bool {
		t.Helper()
		fresh, err := sys.ClaimWebhookDelivery(ctx, id, body, at, stale(at))
		must(t, err)
		return fresh
	}
	finish := func(id string, ok bool, at time.Time) {
		t.Helper()
		must(t, sys.FinishWebhookDelivery(ctx, id, ok, at))
	}
	for i, c := range []struct {
		id, body string
		at       time.Time
		fresh    bool
		ok       bool // finish result when fresh
	}{
		{"d1", "h1", now, true, true},
		{"d1", "h1", now.Add(time.Hour), false, false},                // replay of the delivery id
		{"d1-new", "h1", now.Add(time.Hour), false, false},            // same signed body, new delivery id
		{"d2", "h2", now.Add(time.Hour), true, false},                 // processing failed: forgotten
		{"d2", "h2", now.Add(2 * time.Hour), true, true},              // GitHub's redelivery runs again
		{"d2", "h2", now.Add(3 * time.Hour), false, false},            // then it is done
		{"d1", "h1", now.Add(25 * time.Hour), true, true},             // older than 24 h: forgotten
		{"d3", "h2", now.Add(26*time.Hour + time.Minute), true, true}, // h2 done at +2h: expired
	} {
		if got := claim(c.id, c.body, c.at); got != c.fresh {
			t.Fatalf("step %d (%s): fresh = %v", i, c.id, got)
		}
		if c.fresh {
			finish(c.id, c.ok, c.at)
		}
	}
	// A claim still processing blocks a replay until it is stale (panel restart mid-processing).
	at := now.Add(30 * time.Hour)
	if !claim("p1", "hp", at) {
		t.Fatal("first claim")
	}
	// A redelivery while the first is still processing is neither fresh nor a duplicate: the
	// webhook answers 503 so GitHub retries it.
	for _, id := range []string{"p1", "p2"} {
		fresh, err := sys.ClaimWebhookDelivery(ctx, id, "hp", at.Add(time.Minute), stale(at.Add(time.Minute)))
		if fresh || !errors.Is(err, store.ErrDeliveryInProgress) || !errors.Is(err, core.ErrConflict) {
			t.Fatalf("claim %s while processing: fresh=%v err=%v", id, fresh, err)
		}
	}
	if !claim("p1", "hp", at.Add(11*time.Minute)) {
		t.Fatal("stale processing claim not reclaimable")
	}
}

func TestPushHeads(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)
	if _, err := os.PushHead(ctx, core.RepoRef{ID: 9}, "main"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("empty: %v", err)
	}
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	must(t, os.SetPushHead(ctx, &store.PushHead{RepoID: 9, Branch: "main", SHA: "b", PushedAt: t0.Add(time.Hour)}))
	must(t, os.SetPushHead(ctx, &store.PushHead{RepoID: 9, Branch: "main", SHA: "a", PushedAt: t0})) // older: ignored
	h, err := os.PushHead(ctx, core.RepoRef{ID: 9}, "main")
	must(t, err)
	if h.SHA != "b" || !h.PushedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("head %+v", h)
	}
}

func TestPreviewEnvironmentKey(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)
	mk := func(name string, repo int64, n int) error {
		return os.CreateEnvironment(ctx, &core.Environment{ProjectID: a.project.ID, Kind: core.EnvPreview, Name: name, PRNumber: n, PRRepoID: repo})
	}
	must(t, mk("pr-5-web", 11, 5))
	must(t, mk("pr-5-api", 12, 5)) // PR #5 of another repository is another preview
	if err := mk("pr-5-other", 11, 5); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second preview for (repo 11, #5): %v", err)
	}
	e11, err := os.EnvironmentForPR(ctx, a.project.ID, core.RepoRef{ID: 11}, 5)
	must(t, err)
	e12, err := os.EnvironmentForPR(ctx, a.project.ID, core.RepoRef{ID: 12}, 5)
	must(t, err)
	if e11.Name != "pr-5-web" || e12.Name != "pr-5-api" || e11.PRRepoID != 11 {
		t.Fatalf("lookup by repo: %+v %+v", e11, e12)
	}
	if _, err := os.EnvironmentForPR(ctx, a.project.ID, core.RepoRef{ID: 13}, 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown repo: %v", err)
	}
}

func TestPreviewTables(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)

	keys, err := os.PreviewCopyKeys(ctx, a.project.ID)
	must(t, err)
	if len(keys) != 1 {
		t.Fatalf("keys %v", keys)
	}
	must(t, os.SetPreviewCopyKeys(ctx, a.project.ID, nil))
	if keys, _ = os.PreviewCopyKeys(ctx, a.project.ID); len(keys) != 0 {
		t.Fatalf("cleared keys %v", keys)
	}
	l, err := os.PreviewLink(ctx, a.preview.ID)
	must(t, err)
	l.CommentID = 4242
	must(t, os.SetPreviewLink(ctx, l))
	if l2, _ := os.PreviewLink(ctx, a.preview.ID); l2.CommentID != 4242 || l2.RepoFullName != "alpha/app" {
		t.Fatalf("link %+v", l2)
	}
	if err := os.SetPreviewLink(ctx, &store.PreviewLink{EnvironmentID: a.prod.ID}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("link on production: %v", err)
	}

	envs, err := db.System().PreviewEnvironments(ctx)
	must(t, err)
	if len(envs) != 1 || envs[0].ID != a.preview.ID {
		t.Fatalf("preview environments %+v", envs)
	}
	e := *a.preview
	e.Status = core.EnvDeleted
	must(t, os.UpdateEnvironment(ctx, &e))
	if envs, _ = db.System().PreviewEnvironments(ctx); len(envs) != 0 {
		t.Fatalf("deleted preview listed: %+v", envs)
	}

	must(t, os.DeleteInstallation(ctx, a.install.InstallationID))
	if _, err := db.System().InstallationByGitHubID(ctx, a.install.InstallationID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("installation still there: %v", err)
	}
}

// Traffic accounting and status transitions write only their columns, so neither undoes the
// other (a sweep's stale copy used to put a sleeping preview back to active).
func TestEnvironmentFieldWrites(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)
	e := *a.preview
	e.HeadSHA, e.Status = "aaaa", core.EnvPending
	must(t, os.UpdateEnvironment(ctx, &e))
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	must(t, os.UpdateEnvironmentLastActive(ctx, e.ID, t0))
	must(t, os.UpdateEnvironmentLastActive(ctx, e.ID, t0.Add(-time.Hour))) // never back
	isErr(t, os.UpdateEnvironmentStatus(ctx, e.ID, core.EnvActive, core.EnvSleeping, "", time.Time{}), core.ErrConflict)
	isErr(t, os.UpdateEnvironmentStatus(ctx, e.ID, core.EnvPending, core.EnvActive, "bbbb", time.Time{}), core.ErrConflict)
	got, err := os.Environment(ctx, e.ID)
	must(t, err)
	if got.Status != core.EnvPending || !got.LastActive.Equal(t0) || got.HeadSHA != "aaaa" {
		t.Fatalf("after refused writes: %+v", got)
	}
	must(t, os.UpdateEnvironmentStatus(ctx, e.ID, core.EnvPending, core.EnvActive, "aaaa", t0.Add(time.Minute)))
	must(t, os.UpdateEnvironmentStatus(ctx, e.ID, core.EnvActive, core.EnvSleeping, "", time.Time{}))
	got, _ = os.Environment(ctx, e.ID)
	if got.Status != core.EnvSleeping || !got.LastActive.Equal(t0.Add(time.Minute)) {
		t.Fatalf("after transitions: %+v", got)
	}
	isErr(t, os.UpdateEnvironmentStatus(ctx, "env_missing", core.EnvActive, core.EnvSleeping, "", time.Time{}), core.ErrNotFound)
	isErr(t, os.UpdateEnvironmentLastActive(ctx, "env_missing", t0), core.ErrNotFound)
}
