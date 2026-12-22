package previews_test

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
)

// Two pushes of a branch are processed at the same time (one goroutine per delivery). The
// older one must never queue its commit after, and so in place of, the newer one.
func TestConcurrentPushesKeepTheNewerCommit(t *testing.T) {
	w := newWorld(t)
	ev := func(sha string, at time.Time) github.PushEvent {
		return github.PushEvent{InstallationID: w.a.inst, RepoID: w.a.repo, RepoFullName: w.a.repoName,
			DefaultBranch: "main", Branch: "main", SHA: sha, PushedAt: at}
	}
	newer := make(chan error, 1)
	hs := &hookStore{Store: w.db}
	m := w.managerWith(hs, w.quota)
	// The newer push arrives after the older one has passed the "is it the latest" check.
	hs.afterServices = func() {
		done := make(chan error, 1)
		go func() { done <- m.Push(context.Background(), w.a.org.ID, ev(sha2, w.clk.Now())) }()
		select {
		case err := <-done:
			newer <- err
		case <-time.After(300 * time.Millisecond): // it waits for the older one
			go func() { newer <- <-done }()
		}
	}
	if err := m.Push(w.ctx, w.a.org.ID, ev(sha1, w.clk.Now().Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := <-newer; err != nil {
		t.Fatal(err)
	}
	ds := w.deployments(w.a, w.a.web, w.a.prod.ID)
	var queued []string
	for _, d := range ds {
		if d.Status == core.DeployQueued {
			queued = append(queued, d.CommitSHA)
		}
	}
	if len(queued) != 1 || queued[0] != sha2 {
		t.Fatalf("queued commits %v, want the newer %s", queued, sha2)
	}
}
