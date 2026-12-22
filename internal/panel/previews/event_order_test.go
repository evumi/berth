package previews_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Webhook deliveries arrive in any order, and again when someone presses "Redeliver". The
// pull request's own clock says which one is news.
func TestPullRequestEventsOutOfOrder(t *testing.T) {
	type event struct {
		action, sha string
		at          int // minutes; 0: the provider sent no time
	}
	for _, tt := range []struct {
		name   string
		events []event
		status core.EnvStatus // "": no preview
		head   string
		queued []string // commits that got a deployment, oldest first
	}{
		{"in order", []event{{"opened", sha1, 1}, {"synchronize", sha2, 2}}, core.EnvActive, sha2, []string{sha1, sha2}},
		{"an older commit comes late", []event{{"opened", sha1, 1}, {"synchronize", sha3, 3}, {"synchronize", sha2, 2}}, core.EnvActive, sha3, []string{sha1, sha3}},
		{"a commit comes after the close", []event{{"opened", sha1, 1}, {"closed", sha2, 3}, {"synchronize", sha2, 2}}, core.EnvDeleted, sha1, []string{sha1}},
		{"same-second synchronize comes after the close", []event{{"opened", sha1, 1}, {"closed", sha2, 2}, {"synchronize", sha2, 2}}, core.EnvDeleted, sha1, []string{sha1}},
		{"same-second synchronize then close then stale synchronize", []event{{"opened", sha1, 1}, {"synchronize", sha2, 2}, {"closed", sha2, 2}, {"synchronize", sha2, 2}}, core.EnvDeleted, sha2, []string{sha1, sha2}},
		{"same-second opened comes after the close", []event{{"closed", sha1, 2}, {"opened", sha1, 2}}, "", "", nil},
		{"same-second reopened comes after the close", []event{{"opened", sha1, 1}, {"closed", sha1, 2}, {"reopened", sha2, 2}}, core.EnvActive, sha2, []string{sha1, sha2}},
		{"the opening comes after the close", []event{{"closed", sha1, 3}, {"opened", sha1, 1}}, "", "", nil},
		{"the close comes after a reopening", []event{{"opened", sha1, 1}, {"reopened", sha2, 4}, {"closed", sha1, 3}}, core.EnvActive, sha2, []string{sha1, sha2}},
		{"reopened", []event{{"opened", sha1, 1}, {"closed", sha1, 2}, {"reopened", sha1, 3}}, core.EnvActive, sha1, []string{sha1, sha1}},
		{"no times", []event{{"opened", sha1, 0}, {"synchronize", sha2, 0}, {"synchronize", sha1, 0}}, core.EnvActive, sha1, []string{sha1, sha2, sha1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			for _, ev := range tt.events {
				p := pr(w.a, ev.action, 7, ev.sha, w.a.repo)
				if ev.at > 0 {
					p["pull_request"].(map[string]any)["updated_at"] = time.Date(2026, 1, 1, 12, ev.at, 0, 0, time.UTC).Format(time.RFC3339)
				}
				w.send("pull_request", p)
				w.clk.Add(time.Second)
			}
			env, err := w.db.Org(w.a.org.ID).EnvironmentForPR(w.ctx, w.a.project.ID, core.RepoRef{ID: w.a.repo}, 7)
			if tt.status == "" {
				if !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("a preview for a closed pull request: %+v %v", env, err)
				}
				return
			}
			if err != nil || env.Status != tt.status || env.HeadSHA != tt.head {
				t.Fatalf("preview %+v (%v), want %s at %s", env, err, tt.status, tt.head)
			}
			var queued []string
			for _, d := range w.deployments(w.a, w.a.web, env.ID) {
				queued = append(queued, d.CommitSHA)
			}
			slices.Reverse(queued) // newest first
			if !slices.Equal(queued, tt.queued) {
				t.Fatalf("deployed %v, want %v", queued, tt.queued)
			}
		})
	}
}
