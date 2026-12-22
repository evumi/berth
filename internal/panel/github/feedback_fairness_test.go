package github

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/store"
)

// stuckForge answers every organization but the stuck one, whose server never does.
type stuckForge struct {
	release chan struct{}
	mu      sync.Mutex
	sent    []string
	fail    error
}

func (f *stuckForge) SetStatus(context.Context, string, core.RepoRef, string, gitprovider.CommitStatus) error {
	return nil
}

func (f *stuckForge) UpsertComment(ctx context.Context, org string, _ core.RepoRef, _ int, _ int64, body string) (int64, error) {
	if org == "org_stuck" {
		select {
		case <-f.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, org)
	return 1, f.fail
}

func (f *stuckForge) count(org string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(f.sent), func(o string) bool { return o != org }))
}

func enqueueRefused(t *testing.T, st store.Store, org string, keys ...string) {
	t.Helper()
	payload, err := json.Marshal(refusedPayload{ConnectionID: "gcn_1", RepoID: 1, Number: 1, Message: "limit"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if err := st.Org(org).EnqueueGitHubTask(context.Background(), &store.GitHubTask{Key: key, Kind: "refused", Payload: string(payload)}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFeedbackOfOneOrgDoesNotWaitForAnother(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	for _, id := range []string{"org_stuck", "org_b"} {
		if err := st.System().CreateOrg(ctx, &core.Org{ID: id, Name: id}, "usr_"+id, nil); err != nil {
			t.Fatal(err)
		}
	}
	enqueueRefused(t, st, "org_stuck", "a1", "a2", "a3")
	enqueueRefused(t, st, "org_b", "b1", "b2", "b3")
	forge := &stuckForge{release: make(chan struct{})}
	f := NewFeedback(New(Config{}), st, nil)
	f.Forge = forge
	f.drain(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for forge.count("org_b") < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := forge.count("org_b"); n != 3 {
		t.Errorf("%d of 3 reports sent while another organization's server hangs", n)
	}
	close(forge.release)
	f.Wait()
	if n := forge.count("org_stuck"); n != 3 {
		t.Fatalf("%d of 3 reports sent after the server came back", n)
	}
	if rows, err := st.System().DueGitHubTasks(ctx, time.Now(), 100); err != nil || len(rows) != 0 {
		t.Fatalf("left over: %v %v", rows, err)
	}
}

func TestFeedbackGivesUpEventually(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_b", Name: "b"}, "usr_b", nil); err != nil {
		t.Fatal(err)
	}
	enqueueRefused(t, st, "org_b", "b1")
	os, at := st.Org("org_b"), time.Now()
	for range maxFeedbackAttempts - 1 {
		task, err := os.ClaimGitHubTask(ctx, "b1", "c", at, at.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.FinishGitHubTask(ctx, "b1", "c", task.Version, at.Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	f := NewFeedback(New(Config{}), st, nil)
	f.Forge = &stuckForge{fail: errors.New("403 Forbidden")}
	f.drain(ctx)
	f.Wait()
	if rows, err := st.System().DueGitHubTasks(ctx, at.Add(48*time.Hour), 100); err != nil || len(rows) != 0 {
		t.Fatalf("still queued: %v %v", rows, err)
	}
}

// Waiting for the GitHub App to be configured again is no failed attempt: a report must survive
// it however long it takes.
func TestFeedbackWaitsForTheApp(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_b", Name: "b"}, "usr_b", nil); err != nil {
		t.Fatal(err)
	}
	os := st.Org("org_b")
	if err := os.EnqueueGitHubTask(ctx, &store.GitHubTask{Key: "b1", Kind: "refused", Payload: `{"InstallationID":1,"RepoID":1,"Number":1}`}); err != nil {
		t.Fatal(err)
	}
	f := NewFeedback(New(Config{}), st, nil)
	f.Forge = &stuckForge{} // GitLab and Gitea reports go on
	f.drain(ctx)
	f.Wait()
	if rows, err := st.System().DueGitHubTasks(ctx, time.Now(), 100); err != nil || len(rows) != 0 {
		t.Fatalf("asked for again at once: %v %v", rows, err)
	}
	at := time.Now().Add(2 * time.Minute)
	task, err := os.ClaimGitHubTask(ctx, "b1", "c", at, at.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if task.Attempts != 1 {
		t.Fatalf("%d attempts, want this first one", task.Attempts)
	}
}
