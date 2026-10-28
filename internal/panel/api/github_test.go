package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/secrets"
)

func withGitHub(gh *githubtest.Server) harnessOpt {
	return func(d *Deps) {
		app := github.New(github.Config{AppID: gh.AppID, Slug: "berth", PrivateKey: gh.Key, WebhookSecret: "whsec",
			APIURL: gh.URL, WebURL: gh.URL,
			Sleep: func(context.Context, time.Duration) error { return nil }})
		m := previews.New(previews.Config{BaseDomain: "berth.test"}, previews.Deps{Store: d.Store, Secrets: nil})
		d.GitHub, d.Previews = app, m
		d.GitHubWebhook = &github.Webhook{App: app, Store: d.Store, Handler: m}
	}
}

type ghBoxSealer struct{ b *secrets.Box }

func (s ghBoxSealer) Seal(id string, p []byte) ([]byte, []byte, error) { return s.b.SealCertKey(id, p) }
func (s ghBoxSealer) Open(id string, c, n []byte) ([]byte, error)      { return s.b.OpenCertKey(id, c, n) }

// withGitHubUI is a panel started without GitHub flags: the app is created from the UI.
func withGitHubUI(gh *githubtest.Server, out **github.Settings) harnessOpt {
	return func(d *Deps) {
		app := github.New(github.Config{APIURL: gh.URL, WebURL: gh.URL, Sleep: func(context.Context, time.Duration) error { return nil }})
		m := previews.New(previews.Config{BaseDomain: "berth.test"}, previews.Deps{Store: d.Store, Secrets: nil})
		set := &github.Settings{App: app, Store: d.Store.System(), Sealer: ghBoxSealer{d.Secrets.(*secrets.Box)}}
		d.GitHub, d.Previews, d.GitHubSettings = app, m, set
		d.GitHubWebhook = &github.Webhook{App: app, Store: d.Store, Handler: m}
		*out = set
	}
}

// browse is a browser GET that does not follow redirects; it returns the status and Location.
func (c *client) browse(path string) (int, string) {
	c.h.t.Helper()
	hc := *c.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	u := path
	if strings.HasPrefix(path, "/") {
		u = c.h.srv.URL + "/api/v1" + path
	}
	res, err := hc.Get(u)
	if err != nil {
		c.h.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode, res.Header.Get("Location")
}

func query(t *testing.T, raw, key string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get(key)
}

func signBody(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func (h *harness) webhook(secret, event string, body []byte) int {
	h.t.Helper()
	req, _ := http.NewRequest("POST", h.srv.URL+"/api/v1/github/webhook", strings.NewReader(string(body)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", "d-"+hex.EncodeToString([]byte(time.Now().String()))[:20])
	req.Header.Set("X-Hub-Signature-256", signBody(secret, body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestGitHubRoutesUnconfigured(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	var app struct {
		Configured bool `json:"configured"`
		CanCreate  bool `json:"can_create"`
	}
	c.must(200, "GET", "/github/app", nil, &app)
	if app.Configured || app.CanCreate {
		t.Fatalf("%+v", app)
	}
	for _, r := range []struct{ method, path string }{
		{"POST", "/github/webhook"},
		{"POST", "/orgs/" + w.orgA + "/github/connect"},
		{"GET", "/orgs/" + w.orgA + "/github/repos"},
		{"GET", "/orgs/" + w.orgA + "/github/installations"},
		{"GET", "/platform/github-app"},
		{"POST", "/orgs/" + w.orgA + "/environments/" + w.preview + "/wake"},
	} {
		if res := c.do(r.method, r.path, `{}`); res.status != 503 || res.errCode() != "unavailable" {
			t.Errorf("%s %s: %d %s", r.method, r.path, res.status, res.body)
		}
	}
	res := c.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{
		"name": "gh", "source": map[string]any{"type": "git", "repo_url": "https://github.com/a/b.git", "github_repo_id": 11}})
	if res.status != 422 || !strings.Contains(string(res.body), "github_repo_id") {
		t.Fatalf("github_repo_id without the app: %d %s", res.status, res.body)
	}
}

// The whole UI flow against the fake GitHub: an admin creates the app (manifest), the panel
// uses it at once, a member connects an installation (install + user authorization), lists
// repositories, and an owner unlinks it; the app is then disconnected.
func TestGitHubAppFromUIAndConnect(t *testing.T) {
	gh := githubtest.New(t)
	var set *github.Settings
	h := newHarness(t, withGitHubUI(gh, &set))
	w := setupWorld(t, h)
	c := w.owner
	member := h.login("member@example.com", "member password")

	var app struct {
		Configured bool   `json:"configured"`
		CanCreate  bool   `json:"can_create"`
		Source     string `json:"source"`
		Slug       string `json:"slug"`
	}
	c.must(200, "GET", "/github/app", nil, &app)
	if app.Configured || !app.CanCreate || app.Source != "none" {
		t.Fatalf("before %+v", app)
	}
	member.must(200, "GET", "/github/app", nil, &app)
	if app.CanCreate {
		t.Fatal("a non-admin may create the app")
	}
	if r := member.do("GET", "/platform/github-app", nil); r.status != 403 {
		t.Fatalf("non-admin settings: %d", r.status)
	}
	if r := member.do("POST", "/platform/github-app/manifest", map[string]any{"name": "x"}); r.status != 403 {
		t.Fatalf("non-admin manifest: %d", r.status)
	}
	if r := c.do("POST", "/platform/github-app/manifest", map[string]any{"name": "bad/name"}); r.status != 422 || !strings.Contains(string(r.body), `"field":"name"`) {
		t.Fatalf("bad name: %d %s", r.status, r.body)
	}
	var start github.ManifestStart
	c.must(200, "POST", "/platform/github-app/manifest", map[string]any{"name": "berth-test-panel", "owner": "user", "org": w.orgA}, &start)
	if !strings.HasPrefix(start.ActionURL, gh.URL+"/settings/apps/new?state=") {
		t.Fatalf("action %s", start.ActionURL)
	}
	var m githubtest.Manifest
	if err := json.Unmarshal(start.Manifest, &m); err != nil {
		t.Fatal(err)
	}
	if m.RedirectURL != h.srv.URL+"/api/v1/github/manifest/callback" || m.HookAttributes.URL != h.srv.URL+"/api/v1/github/webhook" {
		t.Fatalf("manifest urls %+v", m)
	}
	// The page that posts the manifest: only for the admin's session, with a CSP that lets its
	// form go to GitHub only.
	if !strings.HasPrefix(start.FormURL, "/api/v1/github/manifest/form?state=") {
		t.Fatalf("form url %s", start.FormURL)
	}
	res, err := c.hc.Get(h.srv.URL + start.FormURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	csp := res.Header.Get("Content-Security-Policy")
	if res.StatusCode != 200 || !strings.Contains(csp, "form-action "+gh.URL+";") || !strings.Contains(string(body), `action="`+html.EscapeString(start.ActionURL)+`"`) ||
		!strings.Contains(string(body), "hook_attributes") {
		t.Fatalf("form page %d %q %s", res.StatusCode, csp, body)
	}
	if st, loc := member.browse(strings.TrimPrefix(start.FormURL, "/api/v1")); st != 303 || strings.Contains(loc, "manifest") {
		t.Fatalf("form for a non-admin: %d %s", st, loc)
	}
	code := gh.ManifestCode(m)
	// Another signed-in user cannot finish the admin's flow.
	if st, loc := member.browse("/github/manifest/callback?code=" + code + "&state=" + start.State); st != 303 || !strings.Contains(loc, "github_app=error") {
		t.Fatalf("stolen state: %d %s", st, loc)
	}
	// No session: sign in first.
	if st, loc := h.client().browse("/github/manifest/callback?code=" + code + "&state=" + start.State); st != 303 || !strings.HasPrefix(loc, "/login") {
		t.Fatalf("no session: %d %s", st, loc)
	}
	st, loc := c.browse("/github/manifest/callback?code=" + code + "&state=" + start.State)
	if st != 303 || loc != "/o/"+w.orgA+"/settings/platform?github_app=created" {
		t.Fatalf("created: %d %s", st, loc)
	}
	if st, loc := c.browse("/github/manifest/callback?code=" + code + "&state=" + start.State); st != 303 || !strings.Contains(loc, "github_app=error") {
		t.Fatalf("replay: %d %s", st, loc)
	}
	r := c.must(200, "GET", "/platform/github-app", nil, nil)
	for _, secret := range []string{gh.WebhookSecret(), "fake-client-secret", "PRIVATE KEY"} {
		if strings.Contains(string(r.body), secret) {
			t.Fatalf("settings leak %q: %s", secret, r.body)
		}
	}
	if raw := h.rawDB(); strings.Contains(string(raw), gh.WebhookSecret()) || strings.Contains(string(raw), "PRIVATE KEY") {
		t.Fatal("secrets stored in clear")
	}
	c.must(200, "GET", "/github/app", nil, &app)
	if !app.Configured || app.Source != "ui" || app.Slug != "berth-test" {
		t.Fatalf("after %+v", app)
	}
	// Hot reload: webhooks verify with the new secret at once.
	if s := h.webhook(gh.WebhookSecret(), "ping", []byte(`{"zen":"x"}`)); s != 202 {
		t.Fatalf("webhook with the new secret: %d", s)
	}
	if s := h.webhook("wrong", "ping", []byte(`{"zen":"y"}`)); s != 401 {
		t.Fatalf("webhook with a wrong secret: %d", s)
	}

	// Connect from the new-service page of a project.
	ret := "/o/" + w.orgA + "/projects/" + w.project + "/new"
	var conn struct{ URL string }
	member.must(200, "POST", "/orgs/"+w.orgA+"/github/connect", map[string]string{"return_to": ret}, &conn)
	if !strings.HasPrefix(conn.URL, gh.URL+"/apps/berth-test/installations/new?state=") {
		t.Fatalf("connect url %s", conn.URL)
	}
	state := query(t, conn.URL, "state")
	gh.AddInstallation(100, "acme", time.Now(), githubtest.Repo{ID: 11, FullName: "acme/web", DefaultBranch: "trunk"})
	gh.GrantUser("octocat", 100)
	// The owner cannot use the member's state.
	if st, loc := c.browse("/github/setup?installation_id=100&setup_action=install&state=" + state); st != 303 || !strings.Contains(loc, "github=error") {
		t.Fatalf("other user's state: %d %s", st, loc)
	}
	st, loc = member.browse("/github/setup?installation_id=100&setup_action=install&state=" + state)
	if st != 303 || !strings.HasPrefix(loc, gh.URL+"/login/oauth/authorize?") {
		t.Fatalf("setup: %d %s", st, loc)
	}
	cb := query(t, loc, "redirect_uri")
	if cb != h.srv.URL+"/api/v1/github/oauth/callback" {
		t.Fatalf("redirect_uri %s", cb)
	}
	ocode := gh.OAuthCode("octocat", cb)
	st, loc = member.browse("/github/oauth/callback?code=" + ocode + "&state=" + query(t, loc, "state"))
	if st != 303 || loc != ret+"?github=connected" {
		t.Fatalf("callback: %d %s", st, loc)
	}
	var insts list[github.InstallationView]
	member.must(200, "GET", "/orgs/"+w.orgA+"/github/installations", nil, &insts)
	if len(insts.Items) != 1 || insts.Items[0].Status != "active" || insts.Items[0].AccountLogin != "acme" {
		t.Fatalf("installations %+v", insts)
	}
	var repos list[github.Repo]
	member.must(200, "GET", "/orgs/"+w.orgA+"/github/repos", nil, &repos)
	if len(repos.Items) != 1 || repos.Items[0].FullName != "acme/web" {
		t.Fatalf("repos %+v", repos)
	}
	var svc core.Service
	member.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{
		"name": "gh-web", "source": map[string]any{"type": "git", "repo_url": "https://evil.example.com/x.git", "github_repo_id": 11}}, &svc)
	if svc.Source.RepoURL != "https://github.com/acme/web.git" || svc.Source.Branch != "trunk" {
		t.Fatalf("service %+v", svc.Source)
	}

	// Git Workers can select an authorized repository by ID alone, just like Git services.
	var worker workerView
	var workerProject struct {
		Project core.Project `json:"project"`
	}
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "GitHub Worker"}, &workerProject)
	member.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+workerProject.Project.ID+"/worker", map[string]any{
		"source": map[string]any{"github_repo_id": 11}}, &worker)
	if worker.Mode != "git" || worker.Service.Source.RepoURL != "https://github.com/acme/web.git" || worker.Service.Source.Branch != "trunk" || worker.Service.Source.GitHubRepoID != 11 {
		t.Fatalf("worker repository %+v", worker.Service.Source)
	}

	// A second org of the same owner cannot take the installation.
	var orgB core.Org
	c.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	c.must(200, "POST", "/orgs/"+orgB.ID+"/github/connect", nil, &conn)
	st, loc = c.browse("/github/setup?installation_id=100&setup_action=install&state=" + query(t, conn.URL, "state"))
	gh.GrantUser("octocat", 100)
	st, loc = c.browse("/github/oauth/callback?code=" + gh.OAuthCode("octocat", cb) + "&state=" + query(t, loc, "state"))
	if st != 303 || loc != "/o/"+orgB.ID+"/settings?github=error&reason=conflict" {
		t.Fatalf("cross-org: %d %s", st, loc)
	}
	var none list[github.InstallationView]
	c.must(200, "GET", "/orgs/"+orgB.ID+"/github/installations", nil, &none)
	if len(none.Items) != 0 {
		t.Fatalf("org B got it: %+v", none)
	}
	// Outsiders and viewers.
	if r := c.do("POST", "/orgs/org_nope/github/connect", nil); r.status != 404 {
		t.Fatalf("foreign org: %d", r.status)
	}
	if r := member.do("DELETE", "/orgs/"+w.orgA+"/github/installations/100", nil); r.status != 403 {
		t.Fatalf("member unlink: %d", r.status)
	}
	if r := c.do("DELETE", "/orgs/"+orgB.ID+"/github/installations/100", nil); r.status != 404 {
		t.Fatalf("unlink from the wrong org: %d %s", r.status, r.body)
	}
	c.must(204, "DELETE", "/orgs/"+w.orgA+"/github/installations/100", nil, nil)
	got, _ := h.db.Org(w.orgA).Service(context.Background(), svc.ID)
	if got.Source.GitHubRepoID != 0 {
		t.Fatal("service still connected")
	}

	// The panel moved: the webhook URL is updated through GitHub's API.
	var status github.Status
	c.must(200, "POST", "/platform/github-app/urls", map[string]bool{"confirm_manual": true}, &status)
	if status.NeedsURLUpdate {
		t.Fatalf("status %+v", status)
	}
	// Disconnect the app: everything GitHub is off again, without a restart.
	c.must(204, "DELETE", "/platform/github-app", nil, nil)
	c.must(200, "GET", "/github/app", nil, &app)
	if app.Configured || !app.CanCreate {
		t.Fatalf("after delete %+v", app)
	}
	if s := h.webhook(gh.WebhookSecret(), "ping", []byte(`{"zen":"z"}`)); s != 503 {
		t.Fatalf("webhook after delete: %d", s)
	}
	_ = set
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
