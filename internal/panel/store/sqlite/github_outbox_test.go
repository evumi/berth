package sqlite

import (
	"context"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"testing"
	"time"
)

func githubOutboxCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	task := &store.GitHubTask{Key: "github-cross", Kind: "deployment", TargetID: a.deployment.ID}
	must(t, sa.EnqueueGitHubTask(ctx, task))
	now := time.Now()
	claimed, err := sa.ClaimGitHubTask(ctx, task.Key, "owner", now, now.Add(time.Minute))
	must(t, err)
	mapping := &store.GitHubDeployment{DeploymentID: a.deployment.ID, InstallationID: 1, RepoID: 2, Repo: "a/b", GitHubID: 3}
	must(t, sa.PutGitHubDeployment(ctx, mapping))
	nf := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want not found: %v", err)
		}
	}
	return map[string]func(*testing.T){
		"EnqueueGitHubTask": func(t *testing.T) { nf(t, sb.EnqueueGitHubTask(ctx, task)) },
		"ClaimGitHubTask": func(t *testing.T) {
			_, err := sb.ClaimGitHubTask(ctx, task.Key, "intruder", now, now.Add(time.Minute))
			nf(t, err)
		},
		"FinishGitHubTask": func(t *testing.T) {
			must(t, sb.FinishGitHubTask(ctx, task.Key, claimed.Claim, claimed.Version, time.Time{}))
			_, err := sa.ClaimGitHubTask(ctx, task.Key, "later", now.Add(2*time.Minute), now.Add(3*time.Minute))
			must(t, err)
		},
		"PostponeGitHubTask": func(t *testing.T) {
			must(t, sb.PostponeGitHubTask(ctx, task.Key, claimed.Claim, claimed.Version, time.Time{}))
			_, err := sa.ClaimGitHubTask(ctx, task.Key, "early", now, now.Add(time.Minute)) // A's claim still holds
			nf(t, err)
		},
		"GitHubDeployment": func(t *testing.T) { _, err := sb.GitHubDeployment(ctx, a.deployment.ID); nf(t, err) },
		"PutGitHubDeployment": func(t *testing.T) {
			nf(t, sb.PutGitHubDeployment(ctx, mapping))
			got, err := sa.GitHubDeployment(ctx, a.deployment.ID)
			must(t, err)
			if got.GitHubID != 3 {
				t.Fatal(got)
			}
		},
	}
}
func TestGitHubOutboxClaimsAndVersions(t *testing.T) {
	db := openTest(t)
	g := buildGraph(t, db, "outbox", 111)
	os := db.Org(g.org.ID)
	ctx := context.Background()
	at := time.Now()
	task := &store.GitHubTask{Key: "dep", Kind: "deployment", TargetID: g.deployment.ID}
	must(t, os.EnqueueGitHubTask(ctx, task))
	first, err := os.ClaimGitHubTask(ctx, task.Key, "one", at, at.Add(time.Minute))
	must(t, err)
	// New events during a send must survive that send's acknowledgement.
	must(t, os.EnqueueGitHubTask(ctx, task))
	must(t, os.FinishGitHubTask(ctx, task.Key, first.Claim, first.Version, time.Time{}))
	second, err := os.ClaimGitHubTask(ctx, task.Key, "two", at, at.Add(time.Minute))
	must(t, err)
	if second.Version != first.Version+1 {
		t.Fatal(second)
	}
	// A crashed worker's lease can be reclaimed, but its late ack cannot remove the retry.
	third, err := os.ClaimGitHubTask(ctx, task.Key, "three", at.Add(2*time.Minute), at.Add(3*time.Minute))
	must(t, err)
	must(t, os.FinishGitHubTask(ctx, task.Key, second.Claim, second.Version, time.Time{}))
	retry := at.Add(5 * time.Minute)
	must(t, os.FinishGitHubTask(ctx, task.Key, third.Claim, third.Version, retry))
	rows, err := db.System().DueGitHubTasks(ctx, at.Add(4*time.Minute), 100)
	must(t, err)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	rows, err = db.System().DueGitHubTasks(ctx, at.Add(6*time.Minute), 100)
	must(t, err)
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	last, err := os.ClaimGitHubTask(ctx, task.Key, "four", at.Add(6*time.Minute), at.Add(7*time.Minute))
	must(t, err)
	must(t, os.FinishGitHubTask(ctx, task.Key, last.Claim, last.Version, time.Time{}))
	rows, err = db.System().DueGitHubTasks(ctx, at.Add(8*time.Minute), 100)
	must(t, err)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
}

func TestGitHubOutboxPostponeIsNoAttempt(t *testing.T) {
	db := openTest(t)
	g := buildGraph(t, db, "outbox", 111)
	os, ctx, at := db.Org(g.org.ID), context.Background(), time.Now()
	task := &store.GitHubTask{Key: "dep", Kind: "deployment", TargetID: g.deployment.ID}
	must(t, os.EnqueueGitHubTask(ctx, task))
	claim := func(name string, after time.Duration) *store.GitHubTask {
		t.Helper()
		c, err := os.ClaimGitHubTask(ctx, task.Key, name, at.Add(after), at.Add(after+time.Minute))
		must(t, err)
		return c
	}
	first := claim("one", 0)
	must(t, os.PostponeGitHubTask(ctx, task.Key, "another", first.Version, time.Time{}))
	must(t, os.PostponeGitHubTask(ctx, task.Key, first.Claim, first.Version, at.Add(5*time.Minute)))
	if rows, err := db.System().DueGitHubTasks(ctx, at.Add(4*time.Minute), 100); err != nil || len(rows) != 0 {
		t.Fatalf("due before its time: %v %v", rows, err)
	}
	second := claim("two", 6*time.Minute)
	if first.Attempts != 1 || second.Attempts != 1 {
		t.Fatalf("attempts %d, then %d", first.Attempts, second.Attempts)
	}
	// A newer version does not wait for the time the older one was given.
	must(t, os.EnqueueGitHubTask(ctx, task))
	must(t, os.PostponeGitHubTask(ctx, task.Key, second.Claim, second.Version, at.Add(time.Hour)))
	claim("three", 6*time.Minute)
}

func TestGitHubOutboxSurvivesReopen(t *testing.T) {
	path := t.TempDir() + "/outbox.db"
	db, err := Open(path)
	must(t, err)
	g := buildGraph(t, db, "restart", 111)
	ctx := context.Background()
	must(t, db.Org(g.org.ID).EnqueueGitHubTask(ctx, &store.GitHubTask{Key: "pending", Kind: "deployment", TargetID: g.deployment.ID}))
	must(t, db.Close())
	db, err = Open(path)
	must(t, err)
	defer db.Close()
	rows, err := db.System().DueGitHubTasks(ctx, time.Now(), 100)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != g.org.ID || rows[0][1] != "pending" {
		t.Fatal(rows)
	}
	claim, err := db.Org(g.org.ID).ClaimGitHubTask(ctx, "pending", "restart", time.Now(), time.Now().Add(time.Minute))
	must(t, err)
	if claim.TargetID != g.deployment.ID {
		t.Fatal(claim)
	}
}
