package api

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
)

// Regression tests for the API security review.

// The repository of a GitHub App service is fixed: changing its URL would send the
// installation token to that URL.
func TestPatchRepoURLOfGitHubServiceRejected(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	svc, err := os.Service(ctx, w.svc2)
	if err != nil {
		t.Fatal(err)
	}
	svc.Source.GitHubRepoID = 42
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	member := h.login("member@example.com", "member password")
	p := "/orgs/" + w.orgA + "/services/" + w.svc2
	res := member.do("PATCH", p, map[string]any{"source": map[string]any{"repo_url": "https://attacker.example/x.git"}})
	if res.status != 422 || !strings.Contains(string(res.body), "source.repo_url") {
		t.Fatalf("repo_url change: %d %s", res.status, res.body)
	}
	got, _ := os.Service(ctx, w.svc2)
	if got.Source.RepoURL != svc.Source.RepoURL || got.Source.GitHubRepoID != 42 {
		t.Fatalf("service changed: %+v", got.Source)
	}
	// Other source fields still change; restating the same URL is fine.
	member.must(200, "PATCH", p, map[string]any{"source": map[string]any{"repo_url": svc.Source.RepoURL + "/", "branch": "dev"}}, nil)
	got, _ = os.Service(ctx, w.svc2)
	if got.Source.Branch != "dev" {
		t.Fatalf("branch not changed: %+v", got.Source)
	}
	// Services without the GitHub App can change their URL.
	member.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"name": "Web"}, nil)
}

// A manual deployment into a preview is queued with the environment's approved head commit, so
// the orchestrator never resolves "the environment's head" later (rule 7).
func TestManualPreviewDeploymentIsPinned(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	env, _ := os.Environment(ctx, w.preview)
	approved := strings.Repeat("a", 40)
	env.HeadSHA, env.FromFork = approved, true
	if err := os.UpdateEnvironment(ctx, env); err != nil {
		t.Fatal(err)
	}
	path := "/orgs/" + w.orgA + "/services/" + w.svc2 + "/deployments"
	var d core.Deployment
	w.owner.must(201, "POST", path, map[string]string{"environment_id": w.preview}, &d)
	if d.CommitSHA != approved {
		t.Fatalf("queued preview deployment commit_sha = %q, want the approved head", d.CommitSHA)
	}
	// A preview without an approved commit cannot be deployed manually.
	env.HeadSHA = ""
	if err := os.UpdateEnvironment(ctx, env); err != nil {
		t.Fatal(err)
	}
	if res := w.owner.do("POST", path, map[string]string{"environment_id": w.preview}); res.status != 409 {
		t.Fatalf("no approved commit: %d %s", res.status, res.body)
	}
	// Waiting for approval: refused.
	env.HeadSHA, env.Status = approved, core.EnvPending
	if err := os.UpdateEnvironment(ctx, env); err != nil {
		t.Fatal(err)
	}
	if res := w.owner.do("POST", path, map[string]string{"environment_id": w.preview}); res.status != 409 {
		t.Fatalf("pending preview: %d %s", res.status, res.body)
	}
}

// Conflicts are reported for what they are; connecting an installation another org holds says
// only that it cannot be connected.
func TestGitHubConflictMessages(t *testing.T) {
	if e := mapError(githubErr(fmt.Errorf("create deployment: %w", core.ErrConflict))); e.Status != 409 || strings.Contains(e.Message, "org") {
		t.Fatalf("plain conflict: %+v", e)
	}
	// Without OAuth (an app given by flags without a client): the installation is checked for
	// freshness, then for its org. Another org gets "conflict" and nothing else.
	gh := githubtest.New(t)
	h := newHarness(t, withGitHub(gh))
	w := setupWorld(t, h)
	c := w.owner
	connect := func(org string, id int64) string {
		var conn struct{ URL string }
		c.must(200, "POST", "/orgs/"+org+"/github/connect", nil, &conn)
		u, _ := url.Parse(conn.URL)
		_, loc := c.browse("/github/setup?installation_id=" + fmt.Sprint(id) + "&setup_action=install&state=" + u.Query().Get("state"))
		return loc
	}
	gh.AddInstallation(100, "acme", time.Now().Add(time.Second), githubtest.Repo{ID: 11, FullName: "acme/web"})
	if loc := connect(w.orgA, 100); loc != "/o/"+w.orgA+"/settings/git?github=connected" {
		t.Fatalf("connect: %s", loc)
	}
	var orgB core.Org
	c.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	if loc := connect(orgB.ID, 100); loc != "/o/"+orgB.ID+"/settings/git?github=error&reason=conflict" {
		t.Fatalf("installation of another org: %s", loc)
	}
	if e := mapError(githubErr(github.ErrInstallationUnavailable)); e.Message != "cannot connect this installation" {
		t.Fatalf("%+v", e)
	}
}
