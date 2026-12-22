package gitea_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitea"
	"github.com/evumi/berth/internal/panel/gitea/giteatest"
	"github.com/evumi/berth/internal/panel/gitprovider"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

func setup(t *testing.T) (*giteatest.Server, gitprovider.Client, *gitprovider.Repo) {
	t.Helper()
	srv := giteatest.New(t, "tok")
	srv.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/web", DefaultBranch: "main", Admin: true,
		Branches: map[string]string{"main": sha, "feature/x": strings.Repeat("a", 40)}})
	c := gitea.New(srv.URL+"/", "tok", srv.Client())
	repo, err := c.Repo(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	return srv, c, repo
}

func TestValidateAndRepos(t *testing.T) {
	srv, c, _ := setup(t)
	ctx := context.Background()
	info, err := c.Validate(ctx)
	if err != nil || info.Account != "berth-bot" || len(info.Missing) != 0 || !info.ExpiresAt.IsZero() {
		t.Fatalf("Validate = %+v, %v", info, err)
	}
	repos, err := c.Repos(ctx)
	if err != nil || len(repos) != 1 {
		t.Fatalf("Repos = %v, %v", repos, err)
	}
	want := gitprovider.Repo{ID: 7, FullName: "acme/web", CloneURL: "https://git.example/acme/web.git",
		WebURL: "https://git.example/acme/web", DefaultBranch: "main", CanAdmin: true}
	if repos[0] != want {
		t.Fatalf("repo = %+v, want %+v", repos[0], want)
	}
	if _, err := c.Repo(ctx, 99); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("Repo(99) err = %v, want ErrNotFound", err)
	}
	_ = srv
}

func TestReposPagination(t *testing.T) {
	for _, tc := range []struct{ n, want int }{{0, 0}, {50, 50}, {120, 120}, {1100, 1000}} {
		t.Run(fmt.Sprint(tc.n), func(t *testing.T) {
			srv := giteatest.New(t, "tok")
			for i := 1; i <= tc.n; i++ {
				srv.AddRepo(giteatest.Repo{ID: int64(i), FullName: fmt.Sprintf("o/r%d", i)})
			}
			got, err := gitea.New(srv.URL, "tok", srv.Client()).Repos(context.Background())
			if err != nil || len(got) != tc.want {
				t.Fatalf("got %d repos, err %v; want %d", len(got), err, tc.want)
			}
			if tc.want > 0 && got[tc.want-1].ID != int64(tc.want) {
				t.Fatalf("last id = %d", got[tc.want-1].ID)
			}
		})
	}
}

func TestBranchHead(t *testing.T) {
	_, c, repo := setup(t)
	ctx := context.Background()
	for _, tc := range []struct {
		branch  string
		want    string
		wantErr error
	}{
		{"main", sha, nil},
		{"feature/x", strings.Repeat("a", 40), nil}, // slash is path-escaped
		{"gone", "", core.ErrNotFound},
	} {
		got, err := c.BranchHead(ctx, repo, tc.branch)
		if got != tc.want || !errors.Is(err, tc.wantErr) {
			t.Errorf("BranchHead(%q) = %q, %v", tc.branch, got, err)
		}
	}
}

func TestBadFullNameRejected(t *testing.T) {
	_, c, _ := setup(t)
	for _, name := range []string{"", "web", "a/b/c", "a/../b", "../x", "a/ b", "a/b?x=1", "./x", "a/.."} {
		if _, err := c.BranchHead(context.Background(), &gitprovider.Repo{FullName: name}, "main"); err == nil {
			t.Errorf("full name %q accepted", name)
		}
	}
	if _, err := c.CreateHook(context.Background(), nil, "u", "s"); err == nil {
		t.Error("nil repo accepted")
	}
}

func TestHooks(t *testing.T) {
	srv, c, repo := setup(t)
	ctx := context.Background()
	id, err := c.CreateHook(ctx, repo, "https://panel/hook", "s3cret")
	if err != nil || id == 0 {
		t.Fatalf("CreateHook = %d, %v", id, err)
	}
	hooks := srv.Hooks()
	if len(hooks) != 1 || hooks[0].URL != "https://panel/hook" || hooks[0].Secret != "s3cret" ||
		strings.Join(hooks[0].Events, ",") != "push,pull_request" {
		t.Fatalf("hooks = %+v", hooks)
	}
	if err := c.DeleteHook(ctx, repo, id); err != nil || len(srv.Hooks()) != 0 {
		t.Fatalf("DeleteHook err %v, hooks %+v", err, srv.Hooks())
	}
	if err := c.DeleteHook(ctx, repo, id); err != nil {
		t.Fatalf("deleting a gone hook: %v", err)
	}
}

func TestSetStatus(t *testing.T) {
	srv, c, repo := setup(t)
	ctx := context.Background()
	long := strings.Repeat("é", 300)
	for _, state := range []string{"pending", "success", "failure", "error"} {
		st := gitprovider.CommitStatus{State: state, Description: long, Context: "berth/web/production", TargetURL: "https://panel/x"}
		if err := c.SetStatus(ctx, repo, sha, st); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
	}
	got := srv.Statuses()
	if len(got) != 4 || got[3].State != "error" || got[0].SHA != sha || got[0].Context != "berth/web/production" ||
		got[0].TargetURL != "https://panel/x" || len([]rune(got[0].Description)) != 140 {
		t.Fatalf("statuses = %+v", got)
	}
	if err := c.SetStatus(ctx, repo, sha, gitprovider.CommitStatus{State: "weird"}); err == nil {
		t.Error("unknown state accepted")
	}
	if err := c.SetStatus(ctx, repo, "main", gitprovider.CommitStatus{State: "success"}); err == nil {
		t.Error("non-SHA accepted")
	}
}

func TestUpsertComment(t *testing.T) {
	srv, c, repo := setup(t)
	ctx := context.Background()
	id, err := c.UpsertComment(ctx, repo, 5, 0, "one")
	if err != nil || id == 0 {
		t.Fatalf("create = %d, %v", id, err)
	}
	id2, err := c.UpsertComment(ctx, repo, 5, id, "two")
	if err != nil || id2 != id {
		t.Fatalf("edit = %d, %v", id2, err)
	}
	if cs := srv.Comments(); len(cs) != 1 || cs[0].Body != "two" || cs[0].Edits != 1 || cs[0].Number != 5 {
		t.Fatalf("comments = %+v", cs)
	}
	srv.DeleteComment(id)
	id3, err := c.UpsertComment(ctx, repo, 5, id, "three")
	if err != nil || id3 == id || id3 == 0 {
		t.Fatalf("recreate = %d, %v", id3, err)
	}
	if cs := srv.Comments(); len(cs) != 1 || cs[0].Body != "three" {
		t.Fatalf("comments = %+v", cs)
	}
}

func TestPullHeadRef(t *testing.T) {
	_, c, _ := setup(t)
	if got := c.PullHeadRef(12); got != "refs/pull/12/head" {
		t.Fatal(got)
	}
}

func TestErrorMapping(t *testing.T) {
	srv, c, repo := setup(t)
	ctx := context.Background()
	for _, tc := range []struct {
		code    int
		wantErr error
	}{
		{404, core.ErrNotFound},
		{401, gitprovider.ErrUnauthorized},
		{403, gitprovider.ErrForbidden},
	} {
		srv.ForceStatus = tc.code
		if _, err := c.Validate(ctx); !errors.Is(err, tc.wantErr) {
			t.Errorf("%d: Validate err = %v", tc.code, err)
		}
		if err := c.SetStatus(ctx, repo, sha, gitprovider.CommitStatus{State: "success"}); !errors.Is(err, tc.wantErr) {
			t.Errorf("%d: SetStatus err = %v", tc.code, err)
		}
	}
	srv.ForceStatus = 0

	wrong := gitea.New(srv.URL, "other", srv.Client())
	if _, err := wrong.Validate(ctx); !errors.Is(err, gitprovider.ErrUnauthorized) {
		t.Errorf("wrong token err = %v", err)
	}
}

func TestOtherStatusErrorIsBoundedAndTokenFree(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, strings.Repeat("x", 5000))
	}))
	defer ts.Close()
	_, err := gitea.New(ts.URL, "super-secret-token", ts.Client()).Validate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "super-secret-token") || len(err.Error()) > 400 {
		t.Fatalf("error leaks or is unbounded: %d bytes", len(err.Error()))
	}
}

func TestPullRequest(t *testing.T) {
	srv, c, repo := setup(t)
	ctx := context.Background()
	t1 := time.Date(2026, 5, 10, 14, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		pr   giteatest.Pull
		want gitprovider.PullRequestInfo
	}{
		{"open from a fork", giteatest.Pull{Number: 1, HeadSHA: sha, HeadRef: "topic", HeadRepoID: 8, UpdatedAt: "2026-05-10T14:30:00Z"},
			gitprovider.PullRequestInfo{HeadSHA: sha, HeadRef: "topic", HeadRepoID: 8, BaseRepoID: 7, Open: true, UpdatedAt: t1}},
		{"deleted head repository", giteatest.Pull{Number: 2, HeadSHA: sha, HeadRef: "topic"},
			gitprovider.PullRequestInfo{HeadSHA: sha, HeadRef: "topic", BaseRepoID: 7, Open: true}},
		{"merged", giteatest.Pull{Number: 3, HeadSHA: sha, HeadRef: "t", HeadRepoID: 7, State: "closed", Merged: true},
			gitprovider.PullRequestInfo{HeadSHA: sha, HeadRef: "t", HeadRepoID: 7, BaseRepoID: 7, Merged: true}},
		{"closed unmerged", giteatest.Pull{Number: 4, HeadSHA: sha, HeadRef: "t", HeadRepoID: 7, State: "closed"},
			gitprovider.PullRequestInfo{HeadSHA: sha, HeadRef: "t", HeadRepoID: 7, BaseRepoID: 7}},
	} {
		srv.SetPull("acme/web", tc.pr)
		got, err := c.PullRequest(ctx, repo, tc.pr.Number)
		if err != nil || got == nil || *got != tc.want {
			t.Errorf("%s: got %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	if _, err := c.PullRequest(ctx, repo, 99); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("unknown pull request: err = %v, want ErrNotFound", err)
	}
	srv.SetPull("acme/web", giteatest.Pull{Number: 5, HeadSHA: "nope", HeadRef: "t", HeadRepoID: 7})
	if _, err := c.PullRequest(ctx, repo, 5); err == nil {
		t.Error("a malformed head sha was accepted")
	}
}
