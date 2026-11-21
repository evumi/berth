package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitconn"
	"github.com/evumi/berth/internal/panel/gitea"
	"github.com/evumi/berth/internal/panel/gitea/giteatest"
	"github.com/evumi/berth/internal/panel/gitlab"
	"github.com/evumi/berth/internal/panel/gitlab/gitlabtest"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/secrets"
)

const (
	gitGLBase = "https://gitlab.example" // the fakes' clone URLs are on these hosts
	gitGTBase = "https://git.example"
	gitGLTok  = "glpat-test"
	gitGTTok  = "gitea-token-4321"
	gitSHA1   = "1111111111111111111111111111111111111111"
	gitSHA2   = "2222222222222222222222222222222222222222"
	gitSHA3   = "3333333333333333333333333333333333333333"
)

type gitParts struct {
	gl  *gitlabtest.Server
	gt  *giteatest.Server
	mgr *gitconn.Manager
	wh  *gitconn.Webhook
}

// withGitConn wires Deps.GitConnections (a real gitconn.Manager reaching the fakes) and
// Deps.GitWebhook (feeding a real previews.Manager, as the GitHub tests do).
func withGitConn(p *gitParts) harnessOpt {
	return func(d *Deps) {
		p.mgr = gitconn.New(gitconn.Config{
			Store: d.Store, Box: d.Secrets.(*secrets.Box), PanelURL: func() string { return "https://panel.test" },
			AllowPrivate: true, Timeout: 5 * time.Second,
			NewClient: func(prov core.GitProvider, _, token string, _ *http.Client) (gitprovider.Client, error) {
				if prov == core.GitProviderGitea {
					return gitea.New(p.gt.URL, token, p.gt.Client()), nil
				}
				return gitlab.New(p.gl.URL, token, p.gl.Client()), nil
			},
		})
		m := previews.New(previews.Config{BaseDomain: "berth.test"}, previews.Deps{Store: d.Store, Secrets: nil})
		p.wh = &gitconn.Webhook{M: p.mgr, Handler: m, Timeout: 10 * time.Second}
		d.GitConnections, d.Previews, d.GitWebhook = p.mgr, m, p.wh
	}
}

func newGitParts(t *testing.T) *gitParts {
	p := &gitParts{gl: gitlabtest.New(t), gt: giteatest.New(t, gitGTTok)}
	p.gl.AddProject(gitlabtest.Project{ID: 55, FullName: "acme/web", DefaultBranch: "trunk", AccessLevel: 40})
	p.gl.AddProject(gitlabtest.Project{ID: 56, FullName: "acme/api", DefaultBranch: "main", AccessLevel: 40})
	p.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/tool", DefaultBranch: "develop", Admin: true})
	return p
}

// eventually polls cond for the async work the API starts after a response (webhook creation).
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 400 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type gitConnView struct {
	core.GitConnection
	WebhookURL string `json:"webhook_url"`
	Services   int    `json:"services"`
}

func (g *gitParts) connectGL(t *testing.T, c *client, org string) gitConnView {
	t.Helper()
	var out gitConnView
	c.must(201, "POST", "/orgs/"+org+"/git/connections", map[string]any{"provider": "gitlab", "base_url": gitGLBase, "token": gitGLTok, "name": "GitLab"}, &out)
	return out
}

// hook posts a delivery to the public webhook route, without any session.
func (g *gitParts) hook(t *testing.T, h *harness, connID string, hdr map[string]string, body any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", h.srv.URL+"/api/v1/git/webhook/"+connID, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func glHeaders(event, secret, delivery string) map[string]string {
	return map[string]string{"X-Gitlab-Event": event, "X-Gitlab-Token": secret, "Idempotency-Key": delivery}
}

func gitPush(branch, sha string, project int64) map[string]any {
	return map[string]any{"ref": "refs/heads/" + branch, "after": sha, "project_id": project,
		"project": map[string]any{"id": project, "path_with_namespace": "acme/web", "default_branch": "trunk"},
		"commits": []map[string]any{{"id": sha, "message": "Ship it"}}}
}

func gitMR(action string, iid int, source, target int64, sha string) map[string]any {
	return map[string]any{
		"project": map[string]any{"id": target, "path_with_namespace": "acme/web", "default_branch": "trunk"},
		"object_attributes": map[string]any{"action": action, "iid": iid, "title": "Add things", "source_branch": "feature",
			"source_project_id": source, "target_project_id": target, "last_commit": map[string]any{"id": sha}},
	}
}

func (w *world) gitService(t *testing.T, c *client, name string, src map[string]any) (core.Service, resp) {
	t.Helper()
	var svc core.Service
	r := c.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{"name": name, "source": src})
	if r.status == 201 {
		r.json(t, &svc)
	}
	return svc, r
}

func TestGitConnectionsUnconfigured(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	for _, r := range []struct{ method, path string }{
		{"GET", "/orgs/" + w.orgA + "/git/connections"},
		{"POST", "/orgs/" + w.orgA + "/git/connections"},
		{"GET", "/platform/git-trusted-hosts"},
		{"PUT", "/platform/git-trusted-hosts"},
	} {
		if res := w.owner.do(r.method, r.path, `{}`); res.status != 503 || res.errCode() != "unavailable" {
			t.Errorf("%s %s: %d %s", r.method, r.path, res.status, res.body)
		}
	}
	req, _ := http.NewRequest("POST", h.srv.URL+"/api/v1/git/webhook/gcn_aaaaaaaaaaaaaaaaaaaa", strings.NewReader(`{}`))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 503 {
		t.Fatalf("webhook without the feature: %d", res.StatusCode)
	}
	// A service cannot name a connection when the panel has none.
	svc, r := w.gitService(t, w.owner, "x", map[string]any{"type": "git", "git_connection_id": "gcn_aaaaaaaaaaaaaaaaaaaa", "git_repo_id": 55})
	if r.status != 422 || svc.ID != "" {
		t.Fatalf("service with a connection and no feature: %d %s", r.status, r.body)
	}
}

func TestGitConnectionLifecycleAndRoles(t *testing.T) {
	p := newGitParts(t)
	h := newHarness(t, withGitConn(p))
	w := setupWorld(t, h)
	owner := w.owner
	member := h.login("member@example.com", "member password")
	base := "/orgs/" + w.orgA + "/git/connections"

	// Refusals come back as field errors that never echo the token.
	for name, body := range map[string]map[string]any{
		"bad token":    {"provider": "gitlab", "base_url": gitGLBase, "token": "glpat-wrong"},
		"http base":    {"provider": "gitlab", "base_url": "http://gitlab.example", "token": gitGLTok},
		"unknown prov": {"provider": "github", "base_url": gitGLBase, "token": gitGLTok},
	} {
		r := owner.do("POST", base, body)
		if r.status != 422 || strings.Contains(string(r.body), gitGLTok) {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := owner.do("POST", base, map[string]any{"provider": "gitlab", "base_url": gitGLBase, "token": "glpat-wrong"}); !strings.Contains(string(r.body), `"field":"token"`) {
		t.Errorf("bad token field: %s", r.body)
	}

	// Members may not change connections; they may list.
	for _, r := range []struct{ method, path string }{
		{"POST", base}, {"PATCH", base + "/gcn_aaaaaaaaaaaaaaaaaaaa"}, {"DELETE", base + "/gcn_aaaaaaaaaaaaaaaaaaaa"},
	} {
		if res := member.do(r.method, r.path, map[string]any{"provider": "gitlab", "base_url": gitGLBase, "token": gitGLTok}); res.status != 403 {
			t.Errorf("member %s %s: %d %s", r.method, r.path, res.status, res.body)
		}
	}
	if cs := owner.do("GET", base, nil); cs.status != 200 || !strings.Contains(string(cs.body), `"connections":[]`) {
		t.Fatalf("empty list: %d %s", cs.status, cs.body)
	}

	conn := p.connectGL(t, owner, w.orgA)
	if !strings.HasPrefix(conn.ID, "gcn_") || conn.Provider != core.GitProviderGitLab || conn.BaseURL != gitGLBase || conn.Name != "GitLab" ||
		conn.Account != "root" || conn.TokenLast4 != "test" || conn.Status != "ok" || conn.Services != 0 ||
		conn.WebhookURL != "https://panel.test/api/v1/git/webhook/"+conn.ID {
		t.Fatalf("connection %+v", conn)
	}
	// The member PATCH/DELETE of a real connection is refused too (not only unknown ids).
	if r := member.do("PATCH", base+"/"+conn.ID, map[string]any{"name": "mine"}); r.status != 403 {
		t.Fatalf("member patch: %d", r.status)
	}
	if r := member.do("DELETE", base+"/"+conn.ID, nil); r.status != 403 {
		t.Fatalf("member delete: %d", r.status)
	}
	var listed struct {
		Connections []gitConnView `json:"connections"`
	}
	member.must(200, "GET", base, nil, &listed)
	if len(listed.Connections) != 1 || listed.Connections[0].ID != conn.ID || listed.Connections[0].WebhookURL == "" {
		t.Fatalf("member list %+v", listed)
	}
	// Repositories of the connection.
	var repos struct {
		Repos []gitprovider.Repo `json:"repos"`
	}
	member.must(200, "GET", base+"/"+conn.ID+"/repos", nil, &repos)
	if len(repos.Repos) != 2 || repos.Repos[0].ID != 55 || repos.Repos[0].DefaultBranch != "trunk" || !repos.Repos[0].CanAdmin {
		t.Fatalf("repos %+v", repos)
	}

	// Rename; a refused token changes nothing; a good one rotates.
	var up gitConnView
	owner.must(200, "PATCH", base+"/"+conn.ID, map[string]any{"name": "Renamed"}, &up)
	if up.Name != "Renamed" || up.TokenLast4 != "test" {
		t.Fatalf("rename %+v", up)
	}
	if r := owner.do("PATCH", base+"/"+conn.ID, map[string]any{"token": "glpat-wrong"}); r.status != 422 || !strings.Contains(string(r.body), `"field":"token"`) {
		t.Fatalf("refused rotation: %d %s", r.status, r.body)
	}
	p.gl.Token = "glpat-rotated-0042"
	owner.must(200, "PATCH", base+"/"+conn.ID, map[string]any{"token": "glpat-rotated-0042"}, &up)
	if up.TokenLast4 != "0042" || up.Name != "Renamed" {
		t.Fatalf("rotation %+v", up)
	}
	owner.must(200, "GET", base+"/"+conn.ID+"/repos", nil, nil)

	// No response ever held the token, and the database holds it only sealed.
	for _, secret := range []string{gitGLTok, "glpat-rotated-0042"} {
		if h.rec.contains(secret) {
			t.Errorf("a response contained the token %q", secret)
		}
		if bytes.Contains(h.rawDB(), []byte(secret)) {
			t.Errorf("token %q stored in clear", secret)
		}
	}
	if r := owner.do("GET", base, nil); strings.Contains(string(r.body), "token_cipher") || strings.Contains(string(r.body), "webhook_cipher") {
		t.Fatalf("sealed material in a response: %s", r.body)
	}

	// Delete.
	owner.must(204, "DELETE", base+"/"+conn.ID, nil, nil)
	owner.must(404, "GET", base+"/"+conn.ID+"/repos", nil, nil)
	owner.must(404, "DELETE", base+"/"+conn.ID, nil, nil)
	owner.must(404, "PATCH", base+"/"+conn.ID, map[string]any{"name": "x"}, nil)
}

func TestGitConnectionIsolatedBetweenOrgs(t *testing.T) {
	p := newGitParts(t)
	h := newHarness(t, withGitConn(p))
	w := setupWorld(t, h)
	a := w.owner
	conn := p.connectGL(t, a, w.orgA)

	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	var projB struct {
		Project core.Project `json:"project"`
	}
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &projB)
	ob := "/orgs/" + orgB.ID + "/git/connections"

	var none struct {
		Connections []gitConnView `json:"connections"`
	}
	b.must(200, "GET", ob, nil, &none)
	if len(none.Connections) != 0 {
		t.Fatalf("B lists A's connections: %+v", none)
	}
	// A's id under B's org, and under A's org (B is not a member there).
	b.must(404, "GET", ob+"/"+conn.ID+"/repos", nil, nil)
	b.must(404, "PATCH", ob+"/"+conn.ID, map[string]any{"name": "pwned"}, nil)
	b.must(404, "DELETE", ob+"/"+conn.ID, nil, nil)
	if r := b.do("GET", "/orgs/"+w.orgA+"/git/connections", nil); r.status != 403 && r.status != 404 {
		t.Fatalf("B reads A's connections: %d", r.status)
	}
	var still struct {
		Connections []gitConnView `json:"connections"`
	}
	a.must(200, "GET", "/orgs/"+w.orgA+"/git/connections", nil, &still)
	if len(still.Connections) != 1 || still.Connections[0].Name != "GitLab" {
		t.Fatalf("A's connection changed: %+v", still)
	}

	// B's service cannot ride A's connection: "no such connection", with the field named.
	r := b.do("POST", "/orgs/"+orgB.ID+"/projects/"+projB.Project.ID+"/services", map[string]any{"name": "steal",
		"source": map[string]any{"type": "git", "git_connection_id": conn.ID, "git_repo_id": 55}})
	if r.status != 422 || !strings.Contains(string(r.body), `"field":"source.git_connection_id"`) {
		t.Fatalf("B creating a service on A's connection: %d %s", r.status, r.body)
	}
	if len(p.gl.Hooks()) != 0 {
		t.Fatalf("a hook was created for B's attempt: %+v", p.gl.Hooks())
	}
	// B has its own connection with the same instance; A's webhook secret does not open B's.
	var connB gitConnView
	b.must(201, "POST", ob, map[string]any{"provider": "gitlab", "base_url": gitGLBase, "token": gitGLTok}, &connB)
	if connB.ID == conn.ID || connB.OrgID != orgB.ID {
		t.Fatalf("B's connection %+v", connB)
	}
	b.must(200, "GET", ob+"/"+connB.ID+"/repos", nil, nil)
	a.must(404, "GET", "/orgs/"+w.orgA+"/git/connections/"+connB.ID+"/repos", nil, nil)
}

func TestGitServiceFromConnection(t *testing.T) {
	p := newGitParts(t)
	h := newHarness(t, withGitConn(p))
	w := setupWorld(t, h)
	c := w.owner
	conn := p.connectGL(t, c, w.orgA)

	// The repository comes from the instance; the client's repo_url is not trusted, and the
	// branch follows the repository's default.
	svc, r := w.gitService(t, c, "web", map[string]any{"type": "git", "repo_url": "https://evil.example/x.git",
		"git_connection_id": conn.ID, "git_repo_id": 55})
	if r.status != 201 {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	if svc.Source.RepoURL != "https://gitlab.example/acme/web.git" || svc.Source.Branch != "trunk" ||
		svc.Source.GitConnectionID != conn.ID || svc.Source.GitRepoID != 55 || svc.Source.GitHubRepoID != 0 {
		t.Fatalf("source %+v", svc.Source)
	}
	// The hook is created after the response.
	eventually(t, "the repository webhook", func() bool { return len(p.gl.Hooks()) == 1 })
	hooks := p.gl.Hooks()
	if hooks[0].Project != 55 || hooks[0].URL != "https://panel.test/api/v1/git/webhook/"+conn.ID || !hooks[0].Push || !hooks[0].MergeRequests || hooks[0].Token == "" {
		t.Fatalf("hook %+v", hooks[0])
	}
	if h.rec.contains(hooks[0].Token) || bytes.Contains(h.rawDB(), []byte(hooks[0].Token)) {
		t.Fatal("the webhook secret leaked or is stored in clear")
	}
	var listed struct {
		Connections []gitConnView `json:"connections"`
	}
	c.must(200, "GET", "/orgs/"+w.orgA+"/git/connections", nil, &listed)
	if listed.Connections[0].Services != 1 {
		t.Fatalf("services count %+v", listed.Connections[0])
	}

	// An explicit branch is kept.
	svc2, r := w.gitService(t, c, "web2", map[string]any{"type": "git", "git_connection_id": conn.ID, "git_repo_id": 55, "branch": "release"})
	if r.status != 201 || svc2.Source.Branch != "release" {
		t.Fatalf("explicit branch: %d %s", r.status, r.body)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(p.gl.Hooks()); n != 1 {
		t.Fatalf("a second service on the repository made %d hooks", n)
	}

	// Refusals.
	for name, tc := range map[string]struct {
		src   map[string]any
		field string
	}{
		"github and gitlab ids":    {map[string]any{"type": "git", "repo_url": "https://github.com/a/b.git", "github_repo_id": 11, "git_connection_id": conn.ID, "git_repo_id": 55}, ""},
		"connection without repo":  {map[string]any{"type": "git", "git_connection_id": conn.ID}, "source.git_repo_id"},
		"repo without connection":  {map[string]any{"type": "git", "repo_url": "https://gitlab.example/acme/web.git", "git_repo_id": 55}, "source.git_repo_id"},
		"unknown connection":       {map[string]any{"type": "git", "git_connection_id": "gcn_aaaaaaaaaaaaaaaaaaaa", "git_repo_id": 55}, "source.git_connection_id"},
		"repo the token can't see": {map[string]any{"type": "git", "git_connection_id": conn.ID, "git_repo_id": 999}, "source.git_repo_id"},
		"image source":             {map[string]any{"type": "image", "image": "nginx:1.27", "git_connection_id": conn.ID, "git_repo_id": 55}, "source.git_connection_id"},
	} {
		s, r := w.gitService(t, c, "bad", tc.src)
		if r.status != 422 || s.ID != "" || (tc.field != "" && !strings.Contains(string(r.body), `"field":"`+tc.field+`"`)) {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}

	// PATCH: the same repository keeps the stored URL whatever the client sends; another
	// repository of the connection is resolved again and gets its own hook, and the old one
	// goes once no service uses it.
	var patched core.Service
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+svc.ID, map[string]any{"source": map[string]any{"type": "git", "repo_url": "https://evil.example/y.git",
		"git_connection_id": conn.ID, "git_repo_id": 55, "branch": "trunk"}}, &patched)
	if patched.Source.RepoURL != "https://gitlab.example/acme/web.git" || patched.Source.GitConnectionID != conn.ID {
		t.Fatalf("patched source %+v", patched.Source)
	}
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+svc2.ID, map[string]any{"source": map[string]any{"type": "git",
		"git_connection_id": conn.ID, "git_repo_id": 56, "branch": "main"}}, &patched)
	if patched.Source.RepoURL != "https://gitlab.example/acme/api.git" || patched.Source.GitRepoID != 56 {
		t.Fatalf("moved source %+v", patched.Source)
	}
	eventually(t, "the second repository's webhook", func() bool { return len(p.gl.Hooks()) == 2 })
	// Service svc still uses repository 55: its hook stays.
	for _, hk := range p.gl.Hooks() {
		if hk.Project != 55 && hk.Project != 56 {
			t.Fatalf("hook %+v", hk)
		}
	}

	// Deleting the last service of a repository removes its hook.
	c.must(204, "DELETE", "/orgs/"+w.orgA+"/services/"+svc.ID, nil, nil)
	eventually(t, "the hook of the last service's repository to go", func() bool {
		hs := p.gl.Hooks()
		_, err := h.db.Org(w.orgA).GitRepoHook(context.Background(), conn.ID, 55)
		return len(hs) == 1 && hs[0].Project == 56 && errors.Is(err, core.ErrNotFound)
	})
}

func TestGitServiceFromGiteaConnection(t *testing.T) {
	p := newGitParts(t)
	h := newHarness(t, withGitConn(p))
	w := setupWorld(t, h)
	c := w.owner
	var conn gitConnView
	c.must(201, "POST", "/orgs/"+w.orgA+"/git/connections", map[string]any{"provider": "gitea", "base_url": gitGTBase, "token": gitGTTok}, &conn)
	if conn.Account != "berth-bot" || conn.Name != "git.example" || conn.TokenLast4 != "4321" {
		t.Fatalf("gitea connection %+v", conn)
	}
	svc, r := w.gitService(t, c, "tool", map[string]any{"type": "git", "git_connection_id": conn.ID, "git_repo_id": 7})
	if r.status != 201 || svc.Source.RepoURL != "https://git.example/acme/tool.git" || svc.Source.Branch != "develop" {
		t.Fatalf("gitea service: %d %s", r.status, r.body)
	}
	eventually(t, "the gitea webhook", func() bool { return len(p.gt.Hooks()) == 1 })
	if hk := p.gt.Hooks()[0]; hk.Repo != "acme/tool" || hk.URL != "https://panel.test/api/v1/git/webhook/"+conn.ID || hk.Secret == "" {
		t.Fatalf("gitea hook %+v", hk)
	}
	if h.rec.contains(gitGTTok) {
		t.Fatal("a response contained the gitea token")
	}
}

// gitWorld is org A with a project that has previews on and one GitLab service on repository 55.
type gitWorld struct {
	*world
	h      *harness
	p      *gitParts
	conn   gitConnView
	svc    core.Service
	secret string
}

func newGitWorld(t *testing.T) *gitWorld {
	t.Helper()
	p := newGitParts(t)
	h := newHarness(t, withGitConn(p))
	w := setupWorld(t, h)
	g := &gitWorld{world: w, h: h, p: p}
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/projects/"+w.project, map[string]any{"previews_enabled": true}, nil)
	g.conn = p.connectGL(t, w.owner, w.orgA)
	var r resp
	g.svc, r = w.gitService(t, w.owner, "web", map[string]any{"type": "git", "git_connection_id": g.conn.ID, "git_repo_id": 55})
	if r.status != 201 {
		t.Fatalf("service: %d %s", r.status, r.body)
	}
	eventually(t, "the webhook", func() bool {
		_, err := h.s.d.Store.Org(w.orgA).GitRepoHook(context.Background(), g.conn.ID, 55)
		return len(p.gl.Hooks()) == 1 && err == nil
	})
	g.secret = p.gl.Hooks()[0].Token
	return g
}

func (g *gitWorld) deployments(t *testing.T, envID string) []core.Deployment {
	t.Helper()
	ds, err := g.h.db.Org(g.orgA).Deployments(context.Background(), g.svc.ID, envID, 50)
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

func (g *gitWorld) preview(t *testing.T, number int) *core.Environment {
	t.Helper()
	envs, err := g.h.db.Org(g.orgA).Environments(context.Background(), g.project)
	if err != nil {
		t.Fatal(err)
	}
	for i := range envs {
		if envs[i].Kind == core.EnvPreview && envs[i].PRNumber == number && envs[i].PRConnectionID != "" {
			return &envs[i]
		}
	}
	return nil
}

func TestGitPushWebhookDeploys(t *testing.T) {
	g := newGitWorld(t)
	post := func(delivery string, body any) int {
		t.Helper()
		code := g.p.hook(t, g.h, g.conn.ID, glHeaders("Push Hook", g.secret, delivery), body)
		g.p.wh.Wait()
		return code
	}

	// Wrong secret, unknown connection.
	if code := g.p.hook(t, g.h, g.conn.ID, glHeaders("Push Hook", "wrong", "d0"), gitPush("trunk", gitSHA1, 55)); code != 401 {
		t.Fatalf("bad secret: %d", code)
	}
	if code := g.p.hook(t, g.h, "gcn_aaaaaaaaaaaaaaaaaaaa", glHeaders("Push Hook", g.secret, "d0"), gitPush("trunk", gitSHA1, 55)); code != 404 {
		t.Fatalf("unknown connection: %d", code)
	}
	if ds := g.deployments(t, g.prod); len(ds) != 0 {
		t.Fatalf("deployments before any push: %+v", ds)
	}

	// A push to another branch, and to another repository, does nothing.
	if code := post("d1", gitPush("main", gitSHA1, 55)); code != 202 {
		t.Fatalf("other branch: %d", code)
	}
	if code := post("d2", gitPush("trunk", gitSHA1, 56)); code != 202 {
		t.Fatalf("other repository: %d", code)
	}
	if ds := g.deployments(t, g.prod); len(ds) != 0 {
		t.Fatalf("deployments after unrelated pushes: %+v", ds)
	}

	// The default branch (the service's branch) deploys to production, when the pushed commit
	// is still the branch head on the instance.
	g.p.gl.SetBranch(55, "trunk", gitSHA2)
	if code := post("d3", gitPush("trunk", gitSHA2, 55)); code != 202 {
		t.Fatalf("push: %d", code)
	}
	ds := g.deployments(t, g.prod)
	if len(ds) != 1 || ds[0].Trigger != "push" || ds[0].CreatedBy != "git" || ds[0].CommitSHA != gitSHA2 || ds[0].CommitMessage != "Ship it" ||
		ds[0].Status != core.DeployQueued || ds[0].EnvironmentID != g.prod {
		t.Fatalf("deployments %+v", ds)
	}
	// A redelivery (the same id, or the same body under another id: GitLab's token does not
	// bind the body) and the same commit in another body queue nothing more.
	if code := post("d3", gitPush("trunk", gitSHA2, 55)); code != 200 {
		t.Fatalf("duplicate delivery: %d", code)
	}
	if code := post("d4", gitPush("trunk", gitSHA2, 55)); code != 200 {
		t.Fatalf("same body, new delivery id: %d", code)
	}
	again := gitPush("trunk", gitSHA2, 55)
	again["commits"] = []map[string]any{{"id": gitSHA2, "message": "Ship it again"}}
	if code := post("d4b", again); code != 202 {
		t.Fatalf("same commit, new delivery: %d", code)
	}
	if n := len(g.deployments(t, g.prod)); n != 1 {
		t.Fatalf("%d deployments for one commit", n)
	}
	// Tag pushes and other events are acknowledged and ignored.
	if code := post("d5", gitPush("v1", gitSHA3, 55)); code != 202 {
		t.Fatalf("branch named v1: %d", code)
	}
	tag := gitPush("trunk", gitSHA3, 55)
	tag["ref"] = "refs/tags/v2"
	if code := post("d6", tag); code != 200 {
		t.Fatalf("tag push: %d", code)
	}
	if n := len(g.deployments(t, g.prod)); n != 1 {
		t.Fatalf("%d deployments after ignored events", n)
	}
	// A new commit deploys again.
	g.p.gl.SetBranch(55, "trunk", gitSHA3)
	if code := post("d7", gitPush("trunk", gitSHA3, 55)); code != 202 {
		t.Fatalf("second commit: %d", code)
	}
	if n := len(g.deployments(t, g.prod)); n != 2 {
		t.Fatalf("%d deployments after the second commit", n)
	}
	// A late redelivery of the older push (no longer the branch head) does not roll back.
	late := gitPush("trunk", gitSHA2, 55)
	late["commits"] = []map[string]any{{"id": gitSHA2, "message": "retried later"}}
	if code := post("d8", late); code != 202 {
		t.Fatalf("late push: %d", code)
	}
	if ds := g.deployments(t, g.prod); len(ds) != 2 || ds[0].CommitSHA != gitSHA3 {
		t.Fatalf("an old push deployed again: %+v", ds)
	}
}

func TestGitMergeRequestPreviews(t *testing.T) {
	g := newGitWorld(t)
	mr := func(delivery string, body any) int {
		t.Helper()
		code := g.p.hook(t, g.h, g.conn.ID, glHeaders("Merge Request Hook", g.secret, delivery), body)
		g.p.wh.Wait()
		return code
	}

	// The instance is the authority on a merge request's head and source project; the payloads
	// below agree with it.
	setMR := func(iid int, sha string, source int64, state string) {
		g.p.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: iid, SHA: sha, SourceBranch: "feature", SourceProject: source, State: state})
	}

	// Same project: a preview environment is created and deploys.
	setMR(3, gitSHA1, 55, "")
	if code := mr("m1", gitMR("open", 3, 55, 55, gitSHA1)); code != 202 {
		t.Fatalf("open: %d", code)
	}
	env := g.preview(t, 3)
	if env == nil {
		t.Fatal("no preview environment for the merge request")
	}
	if env.PRConnectionID != g.conn.ID || env.PRRepoID != 55 || env.FromFork || env.Branch != "feature" || env.HeadSHA != gitSHA1 || env.Status != core.EnvActive {
		t.Fatalf("preview %+v", env)
	}
	ds := g.deployments(t, env.ID)
	if len(ds) != 1 || ds[0].CreatedBy != "git" || ds[0].CommitSHA != gitSHA1 {
		t.Fatalf("preview deployments %+v", ds)
	}
	// The environment is visible through the API with the connection set.
	var envs list[envView]
	g.owner.must(200, "GET", "/orgs/"+g.orgA+"/projects/"+g.project+"/environments", nil, &envs)
	found := false
	for _, e := range envs.Items {
		if e.ID == env.ID {
			found = e.PRConnectionID == g.conn.ID
		}
	}
	if !found {
		t.Fatalf("environments %+v", envs.Items)
	}

	// New commits of the merge request: oldrev marks them (title edits do not).
	setMR(3, gitSHA2, 55, "")
	upd := gitMR("update", 3, 55, 55, gitSHA2)
	upd["object_attributes"].(map[string]any)["oldrev"] = gitSHA1
	if code := mr("m2", upd); code != 202 {
		t.Fatalf("update: %d", code)
	}
	if env = g.preview(t, 3); env.HeadSHA != gitSHA2 || len(g.deployments(t, env.ID)) != 2 {
		t.Fatalf("after an update: %+v %d", env, len(g.deployments(t, env.ID)))
	}
	if code := mr("m3", gitMR("update", 3, 55, 55, gitSHA2)); code != 200 {
		t.Fatalf("title edit (no oldrev) should be ignored: %d", code)
	}

	// From a fork: pending approval and nothing deployed (AGENTS.md rule 7).
	setMR(4, gitSHA3, 99, "")
	if code := mr("f1", gitMR("open", 4, 99, 55, gitSHA3)); code != 202 {
		t.Fatalf("fork open: %d", code)
	}
	fork := g.preview(t, 4)
	if fork == nil {
		t.Fatal("no environment for the fork merge request")
	}
	if fork.Status != core.EnvPending || !fork.FromFork || fork.PRConnectionID != g.conn.ID || fork.PRRepoID != 55 {
		t.Fatalf("fork preview %+v", fork)
	}
	if ds := g.deployments(t, fork.ID); len(ds) != 0 {
		t.Fatalf("a fork merge request queued deployments: %+v", ds)
	}
	// A new commit of the fork changes nothing either.
	setMR(4, gitSHA1, 99, "")
	upd = gitMR("update", 4, 99, 55, gitSHA1)
	upd["object_attributes"].(map[string]any)["oldrev"] = gitSHA3
	if code := mr("f2", upd); code != 202 {
		t.Fatalf("fork update: %d", code)
	}
	if fork = g.preview(t, 4); fork.Status != core.EnvPending || len(g.deployments(t, fork.ID)) != 0 {
		t.Fatalf("fork after a new commit: %+v", fork)
	}
	// A fork merge request from a deleted source project (source id 0) is a fork too.
	setMR(5, gitSHA3, 0, "")
	if code := mr("f3", gitMR("open", 5, 0, 55, gitSHA3)); code != 202 {
		t.Fatalf("deleted-source open: %d", code)
	}
	if e := g.preview(t, 5); e == nil || e.Status != core.EnvPending || len(g.deployments(t, e.ID)) != 0 {
		t.Fatalf("deleted-source preview %+v", e)
	}

	// Closing and merging tear the previews down.
	setMR(4, gitSHA1, 99, "closed")
	if code := mr("c1", gitMR("close", 4, 99, 55, gitSHA1)); code != 202 {
		t.Fatalf("close: %d", code)
	}
	setMR(3, gitSHA2, 55, "merged")
	if code := mr("c2", gitMR("merge", 3, 55, 55, gitSHA2)); code != 202 {
		t.Fatalf("merge: %d", code)
	}
	for _, n := range []int{3, 4} {
		if e := g.preview(t, n); e == nil || e.Status == core.EnvActive || e.Status == core.EnvPending {
			t.Errorf("preview %d after close: %+v", n, e)
		}
	}
	// A merge request of a repository no service uses creates nothing.
	g.p.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 56, IID: 8, SHA: gitSHA1, SourceBranch: "feature", SourceProject: 56})
	if code := mr("o1", gitMR("open", 8, 56, 56, gitSHA1)); code != 202 {
		t.Fatalf("other repository: %d", code)
	}
	if e := g.preview(t, 8); e != nil {
		t.Fatalf("preview for an unconnected repository: %+v", e)
	}
}

// Previews do not run for a project that has them off, even through a connection.
func TestGitMergeRequestPreviewsOff(t *testing.T) {
	g := newGitWorld(t)
	g.owner.must(200, "PATCH", "/orgs/"+g.orgA+"/projects/"+g.project, map[string]any{"previews_enabled": false}, nil)
	g.p.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 3, SHA: gitSHA1, SourceBranch: "feature", SourceProject: 55})
	if code := g.p.hook(t, g.h, g.conn.ID, glHeaders("Merge Request Hook", g.secret, "off1"), gitMR("open", 3, 55, 55, gitSHA1)); code != 202 {
		t.Fatalf("open: %d", code)
	}
	g.p.wh.Wait()
	if e := g.preview(t, 3); e != nil {
		t.Fatalf("preview with previews off: %+v", e)
	}
}

// The hook secret is shared by every repository of the connection, so a signed payload that
// says "same project" for a fork's merge request must not get the fork's code deployed (rule 7):
// the instance's answer decides, and events it contradicts are dropped.
func TestGitForgedMergeRequestEvents(t *testing.T) {
	g := newGitWorld(t)
	mr := func(delivery string, body any) int {
		t.Helper()
		code := g.p.hook(t, g.h, g.conn.ID, glHeaders("Merge Request Hook", g.secret, delivery), body)
		g.p.wh.Wait()
		return code
	}

	// The merge request is from a fork (project 99) at gitSHA3; the payload claims a same-project one at gitSHA1.
	g.p.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 6, SHA: gitSHA3, SourceBranch: "feature", SourceProject: 99})
	if code := mr("forge1", gitMR("open", 6, 55, 55, gitSHA1)); code != 202 {
		t.Fatalf("forged open: %d", code)
	}
	env := g.preview(t, 6)
	if env == nil {
		t.Fatal("no environment for the merge request")
	}
	if env.Status != core.EnvPending || !env.FromFork || env.HeadSHA != gitSHA3 {
		t.Fatalf("forged same-project event for a fork: %+v", env)
	}
	if ds := g.deployments(t, env.ID); len(ds) != 0 {
		t.Fatalf("a forged event queued deployments for a fork: %+v", ds)
	}

	// A forged "update" with new commits does not deploy either.
	upd := gitMR("update", 6, 55, 55, gitSHA1)
	upd["object_attributes"].(map[string]any)["oldrev"] = gitSHA2
	mr("forge2", upd)
	if env = g.preview(t, 6); env.Status != core.EnvPending || len(g.deployments(t, env.ID)) != 0 {
		t.Fatalf("forged update: %+v", env)
	}

	// A "close" of a merge request the instance still reports open changes nothing.
	g.p.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 7, SHA: gitSHA1, SourceBranch: "feature", SourceProject: 55})
	if code := mr("forge3", gitMR("open", 7, 55, 55, gitSHA1)); code != 202 {
		t.Fatalf("open: %d", code)
	}
	if code := mr("forge4", gitMR("close", 7, 55, 55, gitSHA1)); code != 202 {
		t.Fatalf("forged close: %d", code)
	}
	if e := g.preview(t, 7); e == nil || e.Status != core.EnvActive {
		t.Fatalf("a forged close tore the preview down: %+v", e)
	}
	// An "open" of a merge request the instance does not know creates nothing.
	if code := mr("forge5", gitMR("open", 123, 55, 55, gitSHA1)); code != 202 {
		t.Fatalf("unknown open: %d", code)
	}
	if e := g.preview(t, 123); e != nil {
		t.Fatalf("preview for an unknown merge request: %+v", e)
	}
}

func TestGitDisconnectKeepsServices(t *testing.T) {
	g := newGitWorld(t)
	base := "/orgs/" + g.orgA + "/git/connections/" + g.conn.ID
	g.owner.must(204, "DELETE", base, nil, nil)

	var svc core.Service
	g.owner.must(200, "GET", "/orgs/"+g.orgA+"/services/"+g.svc.ID, nil, &svc)
	if svc.Source.GitConnectionID != "" || svc.Source.RepoURL != "https://gitlab.example/acme/web.git" || svc.Source.Branch != "trunk" {
		t.Fatalf("service after disconnect: %+v", svc.Source)
	}
	if hooks := g.p.gl.Hooks(); len(hooks) != 0 {
		t.Fatalf("the instance kept Berth's webhook: %+v", hooks)
	}
	// The webhook route no longer knows the connection; the old secret is useless.
	if code := g.p.hook(t, g.h, g.conn.ID, glHeaders("Push Hook", g.secret, "x1"), gitPush("trunk", gitSHA1, 55)); code != 404 {
		t.Fatalf("webhook of a deleted connection: %d", code)
	}
	if ds := g.deployments(t, g.prod); len(ds) != 0 {
		t.Fatalf("a deleted connection deployed: %+v", ds)
	}
	var listed struct {
		Connections []gitConnView `json:"connections"`
	}
	g.owner.must(200, "GET", "/orgs/"+g.orgA+"/git/connections", nil, &listed)
	if len(listed.Connections) != 0 {
		t.Fatalf("connections %+v", listed)
	}
	// Deploying by hand still works: the service is an ordinary git service now.
	g.owner.must(201, "POST", "/orgs/"+g.orgA+"/services/"+g.svc.ID+"/deployments", map[string]string{"environment_id": g.prod}, nil)
}

func TestGitTrustedHostsAdmin(t *testing.T) {
	p := newGitParts(t)
	h := newHarness(t, withGitConn(p))
	w := setupWorld(t, h)
	admin := w.owner // the first user is the platform admin
	member := h.login("member@example.com", "member password")
	var got struct {
		Hosts []string `json:"hosts"`
	}
	admin.must(200, "GET", "/platform/git-trusted-hosts", nil, &got)
	if got.Hosts == nil || len(got.Hosts) != 0 {
		t.Fatalf("initial %#v", got)
	}
	admin.must(200, "PUT", "/platform/git-trusted-hosts", map[string]any{"hosts": []string{"Git.Example.com", "git.example.com:443", "10.0.0.5:8443"}}, &got)
	if strings.Join(got.Hosts, ",") != "git.example.com:443,10.0.0.5:8443" {
		t.Fatalf("put %v", got.Hosts)
	}
	got.Hosts = nil
	admin.must(200, "GET", "/platform/git-trusted-hosts", nil, &got)
	if strings.Join(got.Hosts, ",") != "git.example.com:443,10.0.0.5:8443" {
		t.Fatalf("get %v", got.Hosts)
	}
	if r := admin.do("PUT", "/platform/git-trusted-hosts", map[string]any{"hosts": []string{"http://bad/host"}}); r.status != 422 || !strings.Contains(string(r.body), `"field":"hosts"`) {
		t.Fatalf("junk: %d %s", r.status, r.body)
	}
	admin.must(200, "GET", "/platform/git-trusted-hosts", nil, &got)
	if len(got.Hosts) != 2 {
		t.Fatalf("a refused update changed the list: %v", got.Hosts)
	}
	// Members, and org owners who are not platform admins, are refused.
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, nil)
	for name, c := range map[string]*client{"member": member, "other org owner": b} {
		if r := c.do("GET", "/platform/git-trusted-hosts", nil); r.status != 403 {
			t.Errorf("%s GET: %d %s", name, r.status, r.body)
		}
		if r := c.do("PUT", "/platform/git-trusted-hosts", map[string]any{"hosts": []string{"evil.example.com"}}); r.status != 403 {
			t.Errorf("%s PUT: %d %s", name, r.status, r.body)
		}
	}
	if r := h.client().do("GET", "/platform/git-trusted-hosts", nil); r.status != 401 {
		t.Errorf("anonymous GET: %d", r.status)
	}
	admin.must(200, "GET", "/platform/git-trusted-hosts", nil, &got)
	if len(got.Hosts) != 2 {
		t.Fatalf("a refused PUT changed the list: %v", got.Hosts)
	}
}

// A service detached from its connection by PATCH (a plain repo_url, no connection) gives up
// Berth's webhook on the repository, like a deleted service does.
func TestGitDetachReleasesHook(t *testing.T) {
	g := newGitWorld(t)
	g.owner.must(200, "PATCH", "/orgs/"+g.orgA+"/services/"+g.svc.ID, map[string]any{"source": map[string]any{
		"type": "git", "repo_url": "https://example.com/other.git", "git_connection_id": "", "git_repo_id": 0}}, nil)
	var svc core.Service
	g.owner.must(200, "GET", "/orgs/"+g.orgA+"/services/"+g.svc.ID, nil, &svc)
	if svc.Source.GitConnectionID != "" || svc.Source.RepoURL != "https://example.com/other.git" {
		t.Fatalf("service after detach: %+v", svc.Source)
	}
	eventually(t, "the webhook removed", func() bool { return len(g.p.gl.Hooks()) == 0 })
}

// failingClose is the preview manager with a teardown that cannot finish (a node offline).
type failingClose struct{ Previews }

func (failingClose) CloseConnection(context.Context, string, string) (int, error) {
	return 0, errors.New("node offline")
}

// Disconnecting removes the connection at once, and its open previews are torn down afterwards
// (no close event can reach them any more). A teardown that fails never blocks the disconnect.
func TestGitDisconnectClosesPreviews(t *testing.T) {
	g := newGitWorld(t)
	g.p.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 3, SHA: gitSHA1, SourceBranch: "feature", SourceProject: 55})
	if code := g.p.hook(t, g.h, g.conn.ID, glHeaders("Merge Request Hook", g.secret, "c1"), gitMR("open", 3, 55, 55, gitSHA1)); code != 202 {
		t.Fatalf("open: %d", code)
	}
	g.p.wh.Wait()
	if env := g.preview(t, 3); env == nil || env.Status == core.EnvDeleted {
		t.Fatalf("preview %+v", env)
	}
	g.owner.must(204, "DELETE", "/orgs/"+g.orgA+"/git/connections/"+g.conn.ID, nil, nil)
	eventually(t, "the connection's preview torn down", func() bool {
		env := g.preview(t, 3)
		return env != nil && env.Status == core.EnvDeleted
	})

	// A second connection whose previews cannot be torn down still disconnects.
	conn := g.p.connectGL(t, g.owner, g.orgA)
	g.h.s.d.Previews = failingClose{g.h.s.d.Previews}
	g.owner.must(204, "DELETE", "/orgs/"+g.orgA+"/git/connections/"+conn.ID, nil, nil)
	if _, err := g.h.db.Org(g.orgA).GitConnection(context.Background(), conn.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("connection after disconnect: %v", err)
	}
}
