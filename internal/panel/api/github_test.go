package api

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
	"github.com/evumi/berth/internal/panel/previews"
)

func withGitHub(gh *githubtest.Server) harnessOpt {
	return func(d *Deps) {
		app := github.New(github.Config{AppID: gh.AppID, Slug: "berth", PrivateKey: gh.Key, WebhookSecret: "whsec",
			StateKey: []byte("0123456789abcdef0123456789abcdef"), APIURL: gh.URL,
			Sleep: func(context.Context, time.Duration) error { return nil }})
		m := previews.New(previews.Config{BaseDomain: "berth.test"}, previews.Deps{Store: d.Store, Secrets: nil})
		d.GitHub, d.Previews = app, m
		d.GitHubWebhook = &github.Webhook{App: app, Store: d.Store, Handler: m}
	}
}

func TestGitHubRoutesUnconfigured(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	var app struct {
		Configured bool   `json:"configured"`
		InstallURL string `json:"install_url"`
	}
	c.must(200, "GET", "/github/app", nil, &app)
	if app.Configured || app.InstallURL != "" {
		t.Fatalf("%+v", app)
	}
	for _, r := range []struct{ method, path string }{
		{"POST", "/github/webhook"},
		{"POST", "/orgs/" + w.orgA + "/github/installations"},
		{"GET", "/orgs/" + w.orgA + "/github/repos"},
		{"POST", "/orgs/" + w.orgA + "/environments/" + w.preview + "/wake"},
	} {
		if res := c.do(r.method, r.path, `{"installation_id":1,"state":"x"}`); res.status != 503 || res.errCode() != "unavailable" {
			t.Errorf("%s %s: %d %s", r.method, r.path, res.status, res.body)
		}
	}
	res := c.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{
		"name": "gh", "source": map[string]any{"type": "git", "repo_url": "https://github.com/a/b.git", "github_repo_id": 11}})
	if res.status != 422 || !strings.Contains(string(res.body), "github_repo_id") {
		t.Fatalf("github_repo_id without the app: %d %s", res.status, res.body)
	}
}

func TestGitHubConnectAndRepos(t *testing.T) {
	gh := githubtest.New(t)
	h := newHarness(t, withGitHub(gh))
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA

	var app struct {
		Configured bool   `json:"configured"`
		InstallURL string `json:"install_url"`
	}
	c.must(200, "GET", "/github/app?org="+w.orgA, nil, &app)
	u, err := url.Parse(app.InstallURL)
	if err != nil || !app.Configured || !strings.HasSuffix(u.Path, "/apps/berth/installations/new") || u.Query().Get("state") == "" {
		t.Fatalf("app %+v", app)
	}
	state := u.Query().Get("state")
	if r := c.do("GET", "/github/app?org=org_nope", nil); r.status != 404 {
		t.Fatalf("install link for a foreign org: %d", r.status)
	}

	gh.AddInstallation(100, "acme", time.Now().Add(time.Second), githubtest.Repo{ID: 11, FullName: "acme/web", DefaultBranch: "trunk"})
	if r := c.do("POST", base+"/github/installations", map[string]any{"installation_id": 100, "state": "forged.state"}); r.status != 422 {
		t.Fatalf("forged state: %d %s", r.status, r.body)
	}
	var inst core.GitHubInstallation
	c.must(201, "POST", base+"/github/installations", map[string]any{"installation_id": 100, "state": state}, &inst)
	if inst.AccountLogin != "acme" || inst.InstallationID != 100 {
		t.Fatalf("installation %+v", inst)
	}

	var repos list[github.Repo]
	c.must(200, "GET", base+"/github/repos", nil, &repos)
	if len(repos.Items) != 1 || repos.Items[0].FullName != "acme/web" {
		t.Fatalf("repos %+v", repos)
	}

	// Services may only connect repositories of the org's installations; the clone URL then
	// comes from GitHub.
	var svc core.Service
	c.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "gh-web", "source": map[string]any{"type": "git", "repo_url": "https://evil.example.com/x.git", "github_repo_id": 11}}, &svc)
	if svc.Source.GitHubRepoID != 11 || svc.Source.RepoURL != "https://github.com/acme/web.git" || svc.Source.Branch != "trunk" {
		t.Fatalf("connected service %+v", svc.Source)
	}
	if r := c.do("POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "gh-other", "source": map[string]any{"type": "git", "repo_url": "https://github.com/x/y.git", "github_repo_id": 99}}); r.status != 422 {
		t.Fatalf("foreign repo: %d %s", r.status, r.body)
	}

	// The webhook route is public and verifies signatures.
	nc := h.client()
	if r := nc.do("POST", "/github/webhook", `{}`); r.status != 401 {
		t.Fatalf("unsigned webhook: %d %s", r.status, r.body)
	}
}

func TestPreviewCopyKeysAndPreviewActions(t *testing.T) {
	gh := githubtest.New(t)
	h := newHarness(t, withGitHub(gh))
	w := setupWorld(t, h)
	c := w.owner
	p := "/orgs/" + w.orgA + "/projects/" + w.project

	var got struct {
		core.Project
		Keys []string `json:"preview_copy_keys"`
	}
	c.must(200, "GET", p, nil, &got)
	if got.Keys == nil || len(got.Keys) != 0 {
		t.Fatalf("default keys %v", got.Keys)
	}
	c.must(200, "PATCH", p, map[string]any{"previews_enabled": true, "preview_copy_keys": []string{"STRIPE_KEY", "API_URL", "STRIPE_KEY"}}, &got)
	if !got.PreviewsEnabled || strings.Join(got.Keys, ",") != "API_URL,STRIPE_KEY" {
		t.Fatalf("patched %+v", got)
	}
	if r := c.do("PATCH", p, map[string]any{"name": "Renamed", "preview_copy_keys": []string{"bad key"}}); r.status != 422 {
		t.Fatalf("invalid key: %d %s", r.status, r.body)
	}
	c.must(200, "PATCH", p, map[string]any{"name": "Shop 2"}, &got)
	if got.Name != "Shop 2" || len(got.Keys) != 2 {
		t.Fatalf("keys lost on an unrelated patch: %+v", got)
	}
	if r := c.do("PATCH", "/orgs/"+w.orgA+"/projects/prj_aaaaaaaaaaaaaaaaaaaa", map[string]any{"preview_copy_keys": []string{"A"}}); r.status != 404 {
		t.Fatalf("unknown project: %d", r.status)
	}

	// Approve/wake check the environment state.
	if r := c.do("POST", "/orgs/"+w.orgA+"/environments/"+w.prod+"/wake", nil); r.status != 409 {
		t.Fatalf("wake production: %d %s", r.status, r.body)
	}
	if r := c.do("POST", "/orgs/"+w.orgA+"/environments/"+w.preview+"/approve", nil); r.status != 409 {
		t.Fatalf("approve an active preview: %d %s", r.status, r.body)
	}
	var envs list[envView]
	c.must(200, "GET", p+"/environments", nil, &envs)
	if len(envs.Items) != 2 {
		t.Fatalf("environments %+v", envs)
	}
}
