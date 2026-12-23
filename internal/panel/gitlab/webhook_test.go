package gitlab_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/gitlab"
	"github.com/evumi/berth/internal/panel/gitprovider"
)

const (
	secret = "hook-secret"
	sha2   = "fedcba9876543210fedcba9876543210fedcba98"
	zero   = "0000000000000000000000000000000000000000"
)

func hdr(event string, kv ...string) http.Header {
	h := http.Header{}
	h.Set("X-Gitlab-Token", secret)
	h.Set("X-Gitlab-Event", event)
	h.Set("X-Gitlab-Event-UUID", "uuid-1")
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func j(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type m = map[string]any

func push(ref, after string, commits ...m) m {
	return m{"object_kind": "push", "ref": ref, "after": after, "project_id": 7, "commits": commits,
		"project": m{"id": 7, "path_with_namespace": "grp/app", "default_branch": "main"}}
}

func TestParsePush(t *testing.T) {
	long := strings.Repeat("a", 300)
	tests := []struct {
		name    string
		payload m
		want    *gitprovider.PushEvent // nil: ignored
		wantErr bool
	}{
		{"branch push", push("refs/heads/feature/x", sha, m{"id": sha2, "message": "old"}, m{"id": sha, "message": "Fix it\n\nbody"}),
			&gitprovider.PushEvent{ConnectionID: "c1", RepoID: 7, RepoFullName: "grp/app", DefaultBranch: "main", Branch: "feature/x", SHA: sha, Message: "Fix it"}, false},
		{"after not in commits: last commit", push("refs/heads/main", sha, m{"id": sha2, "message": "last"}),
			&gitprovider.PushEvent{ConnectionID: "c1", RepoID: 7, RepoFullName: "grp/app", DefaultBranch: "main", Branch: "main", SHA: sha, Message: "last"}, false},
		{"long message", push("refs/heads/main", sha, m{"id": sha, "message": long}),
			&gitprovider.PushEvent{ConnectionID: "c1", RepoID: 7, RepoFullName: "grp/app", DefaultBranch: "main", Branch: "main", SHA: sha, Message: long[:200]}, false},
		{"no commits", push("refs/heads/main", sha),
			&gitprovider.PushEvent{ConnectionID: "c1", RepoID: 7, RepoFullName: "grp/app", DefaultBranch: "main", Branch: "main", SHA: sha}, false},
		{"tag push ignored", push("refs/tags/v1", sha), nil, false},
		{"delete ignored", push("refs/heads/main", zero), nil, false},
		{"malformed sha", push("refs/heads/main", "xyz"), nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := gitlab.ParseWebhook(hdr("Push Hook"), j(t, tt.payload), secret, "c1")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if d.ID != "uuid-1" || d.Event != "Push Hook" || d.PullRequest != nil {
				t.Fatalf("delivery = %+v", d)
			}
			if (d.Push == nil) != (tt.want == nil) || (tt.want != nil && *d.Push != *tt.want) {
				t.Fatalf("push = %+v, want %+v", d.Push, tt.want)
			}
		})
	}
}

func TestParsePushProjectIDFallback(t *testing.T) {
	p := push("refs/heads/main", sha)
	delete(p, "project_id")
	d, err := gitlab.ParseWebhook(hdr("Push Hook"), j(t, p), secret, "c1")
	if err != nil || d.Push == nil || d.Push.RepoID != 7 {
		t.Fatalf("d = %+v, err = %v", d, err)
	}
}

func mr(action, oldrev string) m {
	oa := m{"action": action, "iid": 12, "title": "Add thing", "source_branch": "feat", "source_project_id": 7,
		"target_project_id": 7, "last_commit": m{"id": sha}, "updated_at": "2026-01-15 12:00:05 UTC"}
	if oldrev != "" {
		oa["oldrev"] = oldrev
	}
	return m{"object_kind": "merge_request", "project": m{"id": 7, "path_with_namespace": "grp/app"}, "object_attributes": oa}
}

func TestParseMergeRequest(t *testing.T) {
	tests := []struct {
		name    string
		payload m
		action  string // "": ignored
		merged  bool
	}{
		{"open", mr("open", ""), gitprovider.ActionOpened, false},
		{"reopen", mr("reopen", ""), gitprovider.ActionReopened, false},
		{"update with oldrev", mr("update", sha2), gitprovider.ActionSynchronize, false},
		{"update without oldrev", mr("update", ""), "", false},
		{"close", mr("close", ""), gitprovider.ActionClosed, false},
		{"merge", mr("merge", ""), gitprovider.ActionClosed, true},
		{"approved", mr("approved", ""), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := gitlab.ParseWebhook(hdr("Merge Request Hook"), j(t, tt.payload), secret, "c1")
			if err != nil {
				t.Fatal(err)
			}
			if tt.action == "" {
				if d.PullRequest != nil || d.Push != nil {
					t.Fatalf("want ignored, got %+v", d)
				}
				return
			}
			want := gitprovider.PullRequestEvent{Action: tt.action, ConnectionID: "c1", RepoID: 7, RepoFullName: "grp/app", Number: 12,
				Title: "Add thing", HeadSHA: sha, HeadRef: "feat", HeadRepoID: 7, Merged: tt.merged,
				UpdatedAt: time.Date(2026, 1, 15, 12, 0, 5, 0, time.UTC)}
			if d.PullRequest == nil || *d.PullRequest != want {
				t.Fatalf("pr = %+v, want %+v", d.PullRequest, want)
			}
			if d.PullRequest.FromFork() {
				t.Fatal("same project is not a fork")
			}
		})
	}
}

func TestParseMergeRequestFork(t *testing.T) {
	p := mr("open", "")
	p["object_attributes"].(m)["source_project_id"] = 99
	d, err := gitlab.ParseWebhook(hdr("Merge Request Hook"), j(t, p), secret, "c1")
	if err != nil || d.PullRequest == nil {
		t.Fatalf("d = %+v, err = %v", d, err)
	}
	if d.PullRequest.RepoID != 7 || d.PullRequest.HeadRepoID != 99 || !d.PullRequest.FromFork() {
		t.Fatalf("pr = %+v", d.PullRequest)
	}
	p = mr("open", "")
	p["object_attributes"].(m)["last_commit"] = m{"id": "short"}
	if _, err := gitlab.ParseWebhook(hdr("Merge Request Hook"), j(t, p), secret, "c1"); err == nil {
		t.Fatal("malformed head sha must be an error")
	}
}

func TestParseToken(t *testing.T) {
	body := j(t, push("refs/heads/main", sha))
	tests := []struct {
		name   string
		token  string
		secret string
	}{
		{"mismatch", "other", secret},
		{"missing", "", secret},
		{"empty secret", "", ""},
		{"prefix", secret[:5], secret},
	}
	for _, tt := range tests {
		h := hdr("Push Hook")
		h.Set("X-Gitlab-Token", tt.token)
		if _, err := gitlab.ParseWebhook(h, body, tt.secret, "c1"); !errors.Is(err, gitprovider.ErrBadSignature) {
			t.Errorf("%s: err = %v, want ErrBadSignature", tt.name, err)
		}
	}
	if _, err := gitlab.ParseWebhook(hdr("Push Hook"), body, secret, "c1"); err != nil {
		t.Fatal(err)
	}
}

func TestParseDeliveryID(t *testing.T) {
	body := j(t, push("refs/heads/main", sha))
	tests := []struct {
		name    string
		h       http.Header
		want    string
		wantErr bool
	}{
		{"uuid", hdr("Push Hook"), "uuid-1", false},
		{"idempotency key wins", hdr("Push Hook", "Idempotency-Key", "idem-9"), "idem-9", false},
		{"missing", func() http.Header { h := hdr("Push Hook"); h.Del("X-Gitlab-Event-UUID"); return h }(), "", true},
		{"too long", hdr("Push Hook", "Idempotency-Key", strings.Repeat("k", 129)), "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := gitlab.ParseWebhook(tt.h, body, secret, "c1")
			if (err != nil) != tt.wantErr || (err == nil && d.ID != tt.want) {
				t.Fatalf("d = %+v, err = %v", d, err)
			}
		})
	}
}

func TestParseOtherEventsAndMalformed(t *testing.T) {
	d, err := gitlab.ParseWebhook(hdr("Tag Push Hook"), []byte(`{"object_kind":"tag_push"}`), secret, "c1")
	if err != nil || d.Push != nil || d.PullRequest != nil || d.Event != "Tag Push Hook" {
		t.Fatalf("d = %+v, err = %v", d, err)
	}
	for _, ev := range []string{"Push Hook", "Merge Request Hook"} {
		if _, err := gitlab.ParseWebhook(hdr(ev), []byte(`{`), secret, "c1"); err == nil {
			t.Errorf("%s: malformed JSON must be an error", ev)
		}
	}
}
