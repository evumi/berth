package gitlab_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitlab"
	"github.com/evumi/berth/internal/panel/gitlab/gitlabtest"
	"github.com/evumi/berth/internal/panel/gitprovider"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

func setup(t *testing.T) (*gitlabtest.Server, gitprovider.Client) {
	t.Helper()
	s := gitlabtest.New(t)
	return s, gitlab.New(s.URL+"/", s.Token, s.Client())
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*gitlabtest.Server)
		missing []string
		expires time.Time
	}{
		{"complete", func(*gitlabtest.Server) {}, nil, time.Time{}},
		{"read-only scope", func(s *gitlabtest.Server) { s.Scopes = []string{"read_api", "read_repository"} }, []string{"api"}, time.Time{}},
		{"expiry", func(s *gitlabtest.Server) { s.ExpiresAt = "2027-03-04" }, nil, time.Date(2027, 3, 4, 0, 0, 0, 0, time.UTC)},
		{"old gitlab", func(s *gitlabtest.Server) { s.NoSelfEndpoint, s.Scopes = true, nil }, nil, time.Time{}},
		{"self forbidden", func(s *gitlabtest.Server) { s.FailNext("GET /personal_access_tokens/self", 403, "no", 1) }, nil, time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := setup(t)
			tt.setup(s)
			info, err := c.Validate(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if info.Account != "root" || !equal(info.Missing, tt.missing) || !info.ExpiresAt.Equal(tt.expires) {
				t.Fatalf("info = %+v, want missing %v expires %v", info, tt.missing, tt.expires)
			}
		})
	}
}

func equal(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

func TestValidateBadToken(t *testing.T) {
	s, _ := setup(t)
	c := gitlab.New(s.URL, "wrong-token-value", s.Client())
	_, err := c.Validate(context.Background())
	if !errors.Is(err, gitprovider.ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
	if strings.Contains(err.Error(), "wrong-token-value") {
		t.Fatalf("token leaked into error: %v", err)
	}
}

func TestErrorMapping(t *testing.T) {
	long := strings.Repeat("x", 1000)
	tests := []struct {
		status int
		body   string
		is     error
	}{
		{404, "gone", core.ErrNotFound},
		{401, "no", gitprovider.ErrUnauthorized},
		{403, "no", gitprovider.ErrForbidden},
	}
	for _, tt := range tests {
		s, c := setup(t)
		s.FailNext("GET /projects/1", tt.status, tt.body, 1)
		if _, err := c.Repo(context.Background(), 1); !errors.Is(err, tt.is) {
			t.Errorf("status %d: err = %v, want %v", tt.status, err, tt.is)
		}
	}
	s, c := setup(t)
	s.FailNext("GET /projects/1", 500, long, 1)
	_, err := c.Repo(context.Background(), 1)
	if err == nil || !strings.Contains(err.Error(), "500") || strings.Count(err.Error(), "x") > 200 {
		t.Fatalf("err = %v, want status 500 and at most 200 body bytes", err)
	}
}

func TestRepos(t *testing.T) {
	s, c := setup(t)
	for i := int64(1); i <= 250; i++ {
		s.AddProject(gitlabtest.Project{ID: i, FullName: "g/p", AccessLevel: 30})
	}
	s.AddProject(gitlabtest.Project{ID: 900, FullName: "g/reporter", AccessLevel: 20})
	repos, err := c.Repos(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 250 {
		t.Fatalf("got %d repos, want 250 (reporter excluded)", len(repos))
	}
	pages := 0
	for _, r := range s.Requests() {
		if strings.HasPrefix(r, "GET /projects?") {
			pages++
			for _, want := range []string{"membership=true", "min_access_level=30", "per_page=100"} {
				if !strings.Contains(r, want) {
					t.Errorf("request %q lacks %s", r, want)
				}
			}
		}
	}
	if pages != 3 {
		t.Fatalf("%d pages requested, want 3", pages)
	}
}

func TestReposCap(t *testing.T) {
	s, c := setup(t)
	for i := int64(1); i <= 1100; i++ {
		s.AddProject(gitlabtest.Project{ID: i, FullName: "g/p", AccessLevel: 30})
	}
	repos, err := c.Repos(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1000 {
		t.Fatalf("got %d repos, want 1000", len(repos))
	}
}

func TestRepoMapping(t *testing.T) {
	tests := []struct {
		name  string
		p     gitlabtest.Project
		admin bool
		priv  bool
	}{
		{"developer", gitlabtest.Project{AccessLevel: 30}, false, true},
		{"project maintainer", gitlabtest.Project{AccessLevel: 40}, true, true},
		{"group owner, public", gitlabtest.Project{GroupAccessLevel: 50, Public: true}, true, false},
		{"group developer", gitlabtest.Project{GroupAccessLevel: 30, AccessLevel: 30}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := setup(t)
			tt.p.ID, tt.p.FullName, tt.p.DefaultBranch = 7, "grp/sub/app", "trunk"
			s.AddProject(tt.p)
			r, err := c.Repo(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if r.ID != 7 || r.FullName != "grp/sub/app" || r.DefaultBranch != "trunk" || r.CanAdmin != tt.admin || r.Private != tt.priv ||
				r.CloneURL != "https://gitlab.example/grp/sub/app.git" || r.WebURL != "https://gitlab.example/grp/sub/app" {
				t.Fatalf("repo = %+v", r)
			}
		})
	}
	_, c := setup(t)
	if _, err := c.Repo(context.Background(), 99); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestBranchHead(t *testing.T) {
	s, c := setup(t)
	s.SetBranch(7, "main", sha)
	s.SetBranch(7, "feature/x y", sha)
	s.SetBranch(7, "bad", "short")
	repo := &gitprovider.Repo{ID: 7}
	s.AddProject(gitlabtest.Project{ID: 7, FullName: "g/a", AccessLevel: 30})
	tests := []struct {
		branch string
		want   string
		err    error
		any    bool
	}{
		{"main", sha, nil, false},
		{"feature/x y", sha, nil, false},
		{"missing", "", core.ErrNotFound, false},
		{"bad", "", nil, true},
	}
	for _, tt := range tests {
		got, err := c.BranchHead(context.Background(), repo, tt.branch)
		switch {
		case tt.err != nil && !errors.Is(err, tt.err):
			t.Errorf("%q: err = %v, want %v", tt.branch, err, tt.err)
		case tt.any && err == nil:
			t.Errorf("%q: want an error", tt.branch)
		case tt.err == nil && !tt.any && (err != nil || got != tt.want):
			t.Errorf("%q: got %q, %v", tt.branch, got, err)
		}
	}
}

func TestHooks(t *testing.T) {
	s, c := setup(t)
	s.AddProject(gitlabtest.Project{ID: 7, FullName: "g/a", AccessLevel: 40})
	repo := &gitprovider.Repo{ID: 7}
	id, err := c.CreateHook(context.Background(), repo, "https://panel.example/hooks/gitlab/1", "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	hs := s.Hooks()
	if len(hs) != 1 || hs[0].ID != id || hs[0].URL != "https://panel.example/hooks/gitlab/1" || hs[0].Token != "s3cret" ||
		!hs[0].Push || !hs[0].MergeRequests || hs[0].TagPush || !hs[0].SSLVerified {
		t.Fatalf("hooks = %+v", hs)
	}
	if err := c.DeleteHook(context.Background(), repo, id); err != nil {
		t.Fatal(err)
	}
	if len(s.Hooks()) != 0 {
		t.Fatal("hook still installed")
	}
	if err := c.DeleteHook(context.Background(), repo, id); err != nil {
		t.Fatalf("deleting a gone hook: %v", err)
	}
	s.FailNext("DELETE /projects/7/hooks", 403, "no", 1)
	if err := c.DeleteHook(context.Background(), repo, id); !errors.Is(err, gitprovider.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

func TestSetStatus(t *testing.T) {
	tests := []struct{ in, want string }{
		{"pending", "pending"}, {"success", "success"}, {"failure", "failed"}, {"error", "canceled"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			s, c := setup(t)
			s.AddProject(gitlabtest.Project{ID: 7, FullName: "g/a", AccessLevel: 30})
			desc := strings.Repeat("é", 300)
			err := c.SetStatus(context.Background(), &gitprovider.Repo{ID: 7}, sha, gitprovider.CommitStatus{
				State: tt.in, Description: desc, Context: "berth/web/production", TargetURL: "https://panel.example/d/1"})
			if err != nil {
				t.Fatal(err)
			}
			st := s.Statuses()
			if len(st) != 1 || st[0].State != tt.want || st[0].Name != "berth/web/production" || st[0].SHA != sha ||
				st[0].TargetURL != "https://panel.example/d/1" || st[0].Description != strings.Repeat("é", 255) {
				t.Fatalf("statuses = %+v", st)
			}
		})
	}
}

func TestSetStatusSameStateAndErrors(t *testing.T) {
	s, c := setup(t)
	s.AddProject(gitlabtest.Project{ID: 7, FullName: "g/a", AccessLevel: 30})
	repo := &gitprovider.Repo{ID: 7}
	st := gitprovider.CommitStatus{State: "pending", Context: "berth/x"}
	for i := 0; i < 2; i++ { // the second is GitLab's "Cannot transition status" 400
		if err := c.SetStatus(context.Background(), repo, sha, st); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if len(s.Statuses()) != 1 {
		t.Fatalf("statuses = %+v", s.Statuses())
	}
	s.FailNext("POST /projects/7/statuses", 400, "something else", 1)
	if err := c.SetStatus(context.Background(), repo, sha, gitprovider.CommitStatus{State: "success", Context: "berth/x"}); err == nil {
		t.Fatal("other 400 must be an error")
	}
	if err := c.SetStatus(context.Background(), repo, "nothex", st); err == nil {
		t.Fatal("malformed sha must be refused")
	}
}

func TestUpsertComment(t *testing.T) {
	s, c := setup(t)
	s.AddProject(gitlabtest.Project{ID: 7, FullName: "g/a", AccessLevel: 30})
	repo := &gitprovider.Repo{ID: 7}
	ctx := context.Background()
	id, err := c.UpsertComment(ctx, repo, 5, 0, "one")
	if err != nil || id == 0 {
		t.Fatalf("create: %d, %v", id, err)
	}
	id2, err := c.UpsertComment(ctx, repo, 5, id, "two")
	if err != nil || id2 != id {
		t.Fatalf("edit: %d, %v", id2, err)
	}
	if n := s.Notes(); len(n) != 1 || n[0].Body != "two" || n[0].Edits != 1 || n[0].IID != 5 {
		t.Fatalf("notes = %+v", n)
	}
	s.DeleteNote(id)
	id3, err := c.UpsertComment(ctx, repo, 5, id, "three")
	if err != nil || id3 == id || id3 == 0 {
		t.Fatalf("recreate: %d, %v", id3, err)
	}
	if n := s.Notes(); len(n) != 1 || n[0].Body != "three" {
		t.Fatalf("notes = %+v", n)
	}
	s.FailNext("PUT /projects/7/merge_requests/5/notes", 403, "no", 1)
	if _, err := c.UpsertComment(ctx, repo, 5, id3, "x"); !errors.Is(err, gitprovider.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

func TestPullHeadRef(t *testing.T) {
	_, c := setup(t)
	if got := c.PullHeadRef(12); got != "refs/merge-requests/12/head" {
		t.Fatalf("got %q", got)
	}
}

func TestUsesCallerClient(t *testing.T) {
	s := gitlabtest.New(t)
	var used bool
	hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		used = true
		return http.DefaultTransport.RoundTrip(r)
	})}
	if _, err := gitlab.New(s.URL, s.Token, hc).Validate(context.Background()); err != nil || !used {
		t.Fatalf("used = %v, err = %v", used, err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPullRequest(t *testing.T) {
	s, c := setup(t)
	s.AddProject(gitlabtest.Project{ID: 7, FullName: "g/a", AccessLevel: 30})
	repo := &gitprovider.Repo{ID: 7}
	t1 := time.Date(2026, 5, 10, 14, 30, 0, 0, time.UTC)
	t2 := time.Date(2026, 5, 10, 15, 45, 12, 0, time.UTC)
	for _, tc := range []struct {
		name string
		mr   gitlabtest.MergeRequest
		want gitprovider.PullRequestInfo
	}{
		{"opened from a fork", gitlabtest.MergeRequest{Project: 7, IID: 1, SHA: sha, SourceBranch: "feat/x", SourceProject: 9, UpdatedAt: "2026-05-10T14:30:00Z"},
			gitprovider.PullRequestInfo{HeadSHA: sha, HeadRef: "feat/x", HeadRepoID: 9, BaseRepoID: 7, Open: true, UpdatedAt: t1}},
		{"merged", gitlabtest.MergeRequest{Project: 7, IID: 2, SHA: sha, SourceBranch: "b", SourceProject: 7, State: "merged", UpdatedAt: "2026-05-10 15:45:12 UTC"},
			gitprovider.PullRequestInfo{HeadSHA: sha, HeadRef: "b", HeadRepoID: 7, BaseRepoID: 7, Merged: true, UpdatedAt: t2}},
		{"closed", gitlabtest.MergeRequest{Project: 7, IID: 3, SHA: sha, SourceBranch: "b", SourceProject: 7, State: "closed"},
			gitprovider.PullRequestInfo{HeadSHA: sha, HeadRef: "b", HeadRepoID: 7, BaseRepoID: 7}},
	} {
		s.SetMergeRequest(tc.mr)
		got, err := c.PullRequest(context.Background(), repo, tc.mr.IID)
		if err != nil || got == nil || *got != tc.want {
			t.Errorf("%s: got %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	if _, err := c.PullRequest(context.Background(), repo, 99); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("unknown merge request: err = %v, want ErrNotFound", err)
	}
	s.SetMergeRequest(gitlabtest.MergeRequest{Project: 7, IID: 4, SHA: "not-a-sha", SourceBranch: "b", SourceProject: 7})
	if _, err := c.PullRequest(context.Background(), repo, 4); err == nil {
		t.Error("a malformed head sha was accepted")
	}
}
