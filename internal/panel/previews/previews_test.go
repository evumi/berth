package previews_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

const (
	secret     = "whsec-test"
	prodSecret = "prod-only-secret-value-aaaa"
	sharedVal  = "shared-value-for-previews-1234"
	sha1       = "1111111111111111111111111111111111111111"
	sha2       = "2222222222222222222222222222222222222222"
	sha3       = "3333333333333333333333333333333333333333"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeOrch struct {
	mu      sync.Mutex
	kicks   int
	stopped []string
	torn    []string
	routes  int
}

func (f *fakeOrch) Kick() { f.mu.Lock(); f.kicks++; f.mu.Unlock() }
func (f *fakeOrch) StopEnvironment(_ context.Context, orgID, envID string) error {
	f.mu.Lock()
	f.stopped = append(f.stopped, orgID+"/"+envID)
	f.mu.Unlock()
	return nil
}

// TeardownEnvironment (close) sets the status through the callback, then stops like
// StopEnvironment; torn records which environments also had their data removed.
func (f *fakeOrch) TeardownEnvironment(ctx context.Context, orgID, envID string, setDeleted func(context.Context) error) error {
	if setDeleted != nil {
		if err := setDeleted(ctx); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.torn = append(f.torn, orgID+"/"+envID)
	f.mu.Unlock()
	return f.StopEnvironment(ctx, orgID, envID)
}
func (f *fakeOrch) teardowns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.torn...)
}
func (f *fakeOrch) RefreshRoutes(context.Context) error {
	f.mu.Lock()
	f.routes++
	f.mu.Unlock()
	return nil
}
func (f *fakeOrch) DomainsChanged() {}
func (f *fakeOrch) stops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stopped...)
}

type fakeHB struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (f *fakeHB) ConnectedNodes() []string { return []string{"nod_ingress"} }
func (f *fakeHB) LastHeartbeat(string) (*agentpb.Heartbeat, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := map[string]int64{}
	for k, v := range f.counts {
		m[k] = v
	}
	return &agentpb.Heartbeat{RouterRequests: m}, true
}
func (f *fakeHB) set(router string, n int64) {
	f.mu.Lock()
	f.counts[router] = n
	f.mu.Unlock()
}

type orgFix struct {
	org      *core.Org
	project  *core.Project
	prod     *core.Environment
	web      *core.Service
	cache    *core.Service
	inst     int64
	repo     int64
	repoName string
}

type world struct {
	t     *testing.T
	ctx   context.Context
	db    *sqlite.DB
	box   *secrets.Box
	gh    *githubtest.Server
	app   *github.App
	fb    *github.Feedback
	m     *previews.Manager
	wh    *github.Webhook
	orch  *fakeOrch
	hb    *fakeHB
	clk   *clock
	a, b  orgFix
	seq   int
	srv   *httptest.Server
	whSec string
	quota *fakeQuota
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, ctx: ctx, db: db, box: box, gh: githubtest.New(t), orch: &fakeOrch{}, hb: &fakeHB{counts: map[string]int64{}},
		clk: &clock{t: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)}, whSec: secret, quota: &fakeQuota{}}
	w.app = github.New(github.Config{AppID: w.gh.AppID, Slug: "berth", PrivateKey: w.gh.Key, WebhookSecret: secret,
		StateKey: []byte("0123456789abcdef0123456789abcdef"), APIURL: w.gh.URL, PanelURL: "https://panel.example.com",
		Now: w.clk.Now, Sleep: func(context.Context, time.Duration) error { return nil }})
	w.fb = github.NewFeedback(w.app, db, nil)
	w.m = previews.New(previews.Config{BaseDomain: "example.com", Now: w.clk.Now,
		ProductionHostname: func(s, e, o string) string { return s + "-" + e + "." + o + ".example.com" }},
		previews.Deps{Store: db, Deploys: w.orch, Stopper: w.orch, Routes: w.orch, Certs: w.orch, Secrets: box, Notifier: w.fb, Heartbeats: w.hb, Quota: w.quota,
			Branches: &github.GitTokens{App: w.app, Store: db}})
	w.wh = &github.Webhook{App: w.app, Store: db, Handler: w.m, Now: w.clk.Now}
	w.srv = httptest.NewServer(w.wh)
	t.Cleanup(w.srv.Close)
	w.a = w.mkOrg("alpha", 100, 11, "alpha/web")
	w.b = w.mkOrg("bravo", 200, 22, "bravo/app")
	// Org B also has a service pointing at A's repository id (as if forged into the store):
	// A's webhooks must still never reach it.
	evil := &core.Service{ProjectID: w.b.project.ID, Slug: "evil", Name: "evil",
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/alpha/web.git", Branch: "main", GitHubRepoID: w.a.repo}, Port: 80, Public: true}
	evil.Defaults()
	w.must(db.Org(w.b.org.ID).CreateService(ctx, evil))
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) mkOrg(slug string, inst, repo int64, repoName string) orgFix {
	ctx := w.ctx
	f := orgFix{inst: inst, repo: repo, repoName: repoName}
	u := &core.User{Email: slug + "@example.com", Name: slug, PasswordHash: "x"}
	w.must(w.db.System().CreateUser(ctx, u))
	f.org = &core.Org{ID: "org_" + slug, Slug: slug, Name: slug}
	key, err := w.box.NewOrgKey(f.org.ID)
	w.must(err)
	w.must(w.db.System().CreateOrg(ctx, f.org, u.ID, key))
	os := w.db.Org(f.org.ID)
	w.must(os.AddInstallation(ctx, &core.GitHubInstallation{InstallationID: inst, AccountLogin: slug}))
	w.gh.AddInstallation(inst, slug, w.clk.Now(), githubtest.Repo{ID: repo, FullName: repoName, DefaultBranch: "main"})
	f.project = &core.Project{Slug: "shop", Name: "Shop", PreviewsEnabled: true}
	f.prod, err = os.CreateProject(ctx, f.project)
	w.must(err)
	f.web = &core.Service{ProjectID: f.project.ID, Slug: "web", Name: "web", Port: 3000, Public: true,
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/" + repoName + ".git", GitHubRepoID: repo}}
	f.web.Defaults()
	w.must(os.CreateService(ctx, f.web))
	f.cache = &core.Service{ProjectID: f.project.ID, Slug: "cache", Name: "cache", Source: core.Source{Type: core.SourceImage, Image: "redis:7"}}
	f.cache.Defaults()
	w.must(os.CreateService(ctx, f.cache))
	w.setVar(os.OrgID(), f.prod, "", "SECRET_A", prodSecret)
	w.setVar(os.OrgID(), f.prod, f.web.ID, "SHARED_KEY", sharedVal)
	w.must(os.SetPreviewCopyKeys(ctx, f.project.ID, []string{"SHARED_KEY"}))
	return f
}

func (w *world) setVar(orgID string, env *core.Environment, svcID, key, val string) {
	v := &core.Variable{OrgID: orgID, ProjectID: env.ProjectID, EnvironmentID: env.ID, ServiceID: svcID, Key: key, UpdatedAt: w.clk.Now()}
	w.must(w.box.EncryptVariable(w.ctx, v, []byte(val)))
	w.must(w.db.Org(orgID).SetVariable(w.ctx, v))
}

// send delivers a signed webhook and waits until it and the feedback it caused are processed.
func (w *world) send(event string, payload any) int {
	w.t.Helper()
	w.seq++
	return w.sendAs(event, fmt.Sprintf("delivery-%d", w.seq), payload, w.whSec)
}

func (w *world) sendAs(event, delivery string, payload any, key string) int {
	w.t.Helper()
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, w.srv.URL, bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	m := hmac.New(sha256.New, []byte(key))
	m.Write(body)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(m.Sum(nil)))
	res, err := http.DefaultClient.Do(req)
	w.must(err)
	res.Body.Close()
	w.wh.Wait()
	w.fb.Wait()
	return res.StatusCode
}

func push(f orgFix, branch, sha string) map[string]any {
	return map[string]any{"ref": "refs/heads/" + branch, "after": sha,
		"installation": map[string]any{"id": f.inst},
		"repository":   map[string]any{"id": f.repo, "full_name": f.repoName, "default_branch": "main"},
		"head_commit":  map[string]any{"id": sha, "message": "Fix the checkout\n\nlong body"}}
}

func pr(f orgFix, action string, n int, sha string, headRepo int64) map[string]any {
	return map[string]any{"action": action, "number": n, "installation": map[string]any{"id": f.inst},
		"repository": map[string]any{"id": f.repo, "full_name": f.repoName},
		"pull_request": map[string]any{"title": "Feature", "head": map[string]any{"sha": sha, "ref": "feature", "repo": map[string]any{"id": headRepo}},
			"base": map[string]any{"repo": map[string]any{"id": f.repo, "full_name": f.repoName}}}}
}

func (w *world) deployments(f orgFix, svc *core.Service, envID string) []core.Deployment {
	w.t.Helper()
	ds, err := w.db.Org(f.org.ID).Deployments(w.ctx, svc.ID, envID, 100)
	w.must(err)
	return ds
}

func (w *world) previewEnv(f orgFix, n int) *core.Environment {
	w.t.Helper()
	e, err := w.db.Org(f.org.ID).EnvironmentForPR(w.ctx, f.project.ID, f.repo, n)
	w.must(err)
	return e
}

func (w *world) vars(f orgFix, envID string) map[string]string {
	w.t.Helper()
	vs, err := w.db.Org(f.org.ID).Variables(w.ctx, envID)
	w.must(err)
	out := map[string]string{}
	for i := range vs {
		pt, err := w.box.DecryptVariable(w.ctx, &vs[i])
		w.must(err)
		out[vs[i].Key] = string(pt)
	}
	return out
}

func (w *world) assertBUntouched() {
	w.t.Helper()
	os := w.db.Org(w.b.org.ID)
	envs, err := os.Environments(w.ctx, w.b.project.ID)
	w.must(err)
	if len(envs) != 1 {
		w.t.Fatalf("org B got environments: %+v", envs)
	}
	svcs, _ := os.Services(w.ctx, w.b.project.ID)
	for _, s := range svcs {
		if ds, _ := os.Deployments(w.ctx, s.ID, "", 10); len(ds) > 0 {
			w.t.Fatalf("org B service %s was deployed: %+v", s.Slug, ds)
		}
	}
}

func TestWebhookHTTP(t *testing.T) {
	w := newWorld(t)
	if st := w.sendAs("push", "d-1", push(w.a, "main", sha1), "wrong-secret"); st != http.StatusUnauthorized {
		t.Fatalf("bad signature: %d", st)
	}
	if st := w.sendAs("push", "d-1", push(w.a, "main", sha1), secret); st != http.StatusAccepted {
		t.Fatalf("valid: %d", st)
	}
	// Replay of the same delivery id is ignored.
	if st := w.sendAs("push", "d-1", push(w.a, "main", sha1), secret); st != http.StatusOK {
		t.Fatalf("replay: %d", st)
	}
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 1 {
		t.Fatalf("deployments after replay = %d, want 1", n)
	}
	// A panel without a webhook secret rejects everything, even "validly" signed bodies.
	noSecret := &github.Webhook{App: github.New(github.Config{}), Store: w.db, Handler: w.m}
	rec := httptest.NewRecorder()
	body := []byte(`{}`)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	m := hmac.New(sha256.New, nil)
	m.Write(body)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(m.Sum(nil)))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "d-2")
	noSecret.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("empty secret: %d", rec.Code)
	}
}

func TestPushDeploysProduction(t *testing.T) {
	w := newWorld(t)
	tests := []struct {
		name    string
		payload map[string]any
		want    int
	}{
		{"other branch", push(w.a, "dev", sha1), 0},
		{"branch deleted", func() map[string]any { p := push(w.a, "main", sha1); p["deleted"] = true; return p }(), 0},
		{"tag", func() map[string]any { p := push(w.a, "main", sha1); p["ref"] = "refs/tags/v1"; return p }(), 0},
		{"unknown installation", func() map[string]any {
			p := push(w.a, "main", sha1)
			p["installation"] = map[string]any{"id": 777}
			return p
		}(), 0},
		{"default branch", push(w.a, "main", sha2), 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := len(w.deployments(w.a, w.a.web, w.a.prod.ID))
			w.send("push", tc.payload)
			if got := len(w.deployments(w.a, w.a.web, w.a.prod.ID)) - before; got != tc.want {
				t.Fatalf("deployments queued = %d, want %d", got, tc.want)
			}
		})
	}
	d := w.deployments(w.a, w.a.web, w.a.prod.ID)[0]
	if d.Trigger != "push" || d.CommitSHA != sha2 || d.CommitMessage != "Fix the checkout" || d.Status != core.DeployQueued {
		t.Fatalf("deployment %+v", d)
	}
	if len(w.deployments(w.a, w.a.cache, w.a.prod.ID)) != 0 {
		t.Fatal("image service deployed on push")
	}
	st := w.gh.Statuses()
	if len(st) != 1 || st[0].SHA != sha2 || st[0].State != "pending" || st[0].Context != "berth/web/production" || st[0].Repo != "alpha/web" {
		t.Fatalf("commit statuses %+v", st)
	}
	// The production domain was generated with the push.
	ds, _ := w.db.Org(w.a.org.ID).Domains(w.ctx, w.a.web.ID, w.a.prod.ID)
	if len(ds) != 1 || ds[0].Hostname != "web-production.alpha.example.com" {
		t.Fatalf("domains %+v", ds)
	}
	w.assertBUntouched()
}

func TestPullRequestLifecycle(t *testing.T) {
	w := newWorld(t)

	// opened, same repository: preview + deploy + comment.
	w.send("pull_request", pr(w.a, "opened", 7, sha1, w.a.repo))
	env := w.previewEnv(w.a, 7)
	if env.Status != core.EnvActive || env.Name != "pr-7" || env.HeadSHA != sha1 || env.FromFork || env.Branch != "feature" {
		t.Fatalf("env %+v", env)
	}
	web := w.deployments(w.a, w.a.web, env.ID)
	if len(web) != 1 || web[0].CommitSHA != sha1 || web[0].Trigger != "pr" {
		t.Fatalf("web deployments %+v", web)
	}
	if c := w.deployments(w.a, w.a.cache, env.ID); len(c) != 1 || c[0].CommitSHA != "" {
		t.Fatalf("cache deployments %+v", c)
	}
	ds, _ := w.db.Org(w.a.org.ID).Domains(w.ctx, w.a.web.ID, env.ID)
	if len(ds) != 1 || ds[0].Hostname != "web-pr-7.alpha.preview.example.com" || !ds[0].Generated {
		t.Fatalf("preview domain %+v", ds)
	}
	// Rule 7: only the listed key came over, with its value; production-only values did not.
	if v := w.vars(w.a, env.ID); len(v) != 1 || v["SHARED_KEY"] != sharedVal {
		t.Fatalf("preview variables %v", keys(v))
	}
	cs := w.gh.Comments()
	if len(cs) != 1 || cs[0].Number != 7 || !strings.Contains(cs[0].Body, "https://web-pr-7.alpha.preview.example.com") {
		t.Fatalf("comments %+v", cs)
	}
	for _, c := range cs {
		if strings.Contains(c.Body, sharedVal) || strings.Contains(c.Body, prodSecret) {
			t.Fatal("comment contains a variable value")
		}
	}

	// synchronize: redeploy the new head, cancel the queued old one, edit the same comment.
	w.send("pull_request", pr(w.a, "synchronize", 7, sha2, w.a.repo))
	web = w.deployments(w.a, w.a.web, env.ID)
	if len(web) != 2 || web[0].CommitSHA != sha2 || web[1].Status != core.DeployCancelled {
		t.Fatalf("after synchronize %+v", web)
	}
	if c := w.deployments(w.a, w.a.cache, env.ID); len(c) != 1 {
		t.Fatal("cache redeployed on synchronize while its first deployment is pending")
	}
	cs = w.gh.Comments()
	if len(cs) != 1 || cs[0].Edits == 0 || !strings.Contains(cs[0].Body, "`2222222`") {
		t.Fatalf("comment not updated in place: %+v", cs)
	}
	// A redelivered synchronize of the same commit does nothing.
	w.send("pull_request", pr(w.a, "synchronize", 7, sha2, w.a.repo))
	if n := len(w.deployments(w.a, w.a.web, env.ID)); n != 2 {
		t.Fatalf("duplicate synchronize deployed again: %d", n)
	}

	// A deleted comment is recreated.
	w.gh.DeleteComment(cs[0].ID)
	w.send("pull_request", pr(w.a, "synchronize", 7, sha3, w.a.repo))
	old := cs[0].ID
	cs = w.gh.Comments()
	if len(cs) != 1 || cs[0].ID == old {
		t.Fatalf("comment not recreated: %+v", cs)
	}

	// closed: teardown.
	w.send("pull_request", pr(w.a, "closed", 7, sha3, w.a.repo))
	env = w.previewEnv(w.a, 7)
	if env.Status != core.EnvDeleted {
		t.Fatalf("env after close %+v", env)
	}
	if st := w.orch.stops(); len(st) != 1 || st[0] != w.a.org.ID+"/"+env.ID {
		t.Fatalf("StopEnvironment calls %v", st)
	}
	if ds, _ := w.db.Org(w.a.org.ID).Domains(w.ctx, w.a.web.ID, env.ID); len(ds) != 0 {
		t.Fatalf("domains left after close: %+v", ds)
	}
	cs = w.gh.Comments()
	if len(cs) != 1 || !strings.Contains(cs[0].Body, "removed") {
		t.Fatalf("comment after close %+v", cs)
	}

	// reopened: the same environment comes back and deploys again.
	w.send("pull_request", pr(w.a, "reopened", 7, sha3, w.a.repo))
	if e := w.previewEnv(w.a, 7); e.ID != env.ID || e.Status != core.EnvActive {
		t.Fatalf("reopened env %+v", e)
	}
	w.assertBUntouched()
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestForkPullRequestNeedsApproval(t *testing.T) {
	w := newWorld(t)
	const forkRepo = 999
	w.send("pull_request", pr(w.a, "opened", 9, sha1, forkRepo))
	env := w.previewEnv(w.a, 9)
	if env.Status != core.EnvPending || !env.FromFork {
		t.Fatalf("fork env %+v", env)
	}
	assertNoDeploys := func(when string) {
		t.Helper()
		for _, s := range []*core.Service{w.a.web, w.a.cache} {
			if ds := w.deployments(w.a, s, env.ID); len(ds) != 0 {
				t.Fatalf("%s: fork deployed %s: %+v", when, s.Slug, ds)
			}
		}
	}
	assertNoDeploys("opened")
	if v := w.vars(w.a, env.ID); len(v) != 0 {
		t.Fatalf("fork preview received variables before approval: %v", keys(v))
	}
	cs := w.gh.Comments()
	if len(cs) != 1 || !strings.Contains(cs[0].Body, "waiting for approval") || strings.Contains(cs[0].Body, sharedVal) || strings.Contains(cs[0].Body, prodSecret) {
		t.Fatalf("fork comment %+v", cs)
	}
	if len(w.gh.Statuses()) != 0 {
		t.Fatal("commit status posted for an unapproved fork")
	}

	// A new commit on the fork keeps waiting.
	w.send("pull_request", pr(w.a, "synchronize", 9, sha2, forkRepo))
	assertNoDeploys("synchronize")

	// Approving an older commit than the head is refused.
	if _, err := w.m.Approve(w.ctx, w.a.org.ID, env.ID, "usr_x", sha1); !errors.Is(err, previews.ErrState) {
		t.Fatalf("stale approval: %v", err)
	}
	// Another org cannot approve it.
	if _, err := w.m.Approve(w.ctx, w.b.org.ID, env.ID, "usr_x", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org approve: %v", err)
	}
	got, err := w.m.Approve(w.ctx, w.a.org.ID, env.ID, "usr_x", sha2)
	w.must(err)
	w.fb.Wait()
	if got.Status != core.EnvActive {
		t.Fatalf("approved env %+v", got)
	}
	web := w.deployments(w.a, w.a.web, env.ID)
	if len(web) != 1 || web[0].CommitSHA != sha2 || web[0].CreatedBy != "usr_x" {
		t.Fatalf("approved deployments %+v", web)
	}
	if v := w.vars(w.a, env.ID); len(v) != 1 || v["SHARED_KEY"] != sharedVal {
		t.Fatalf("variables after approval %v", keys(v))
	}
	// The next fork commit needs approval again.
	w.send("pull_request", pr(w.a, "synchronize", 9, sha3, forkRepo))
	if e := w.previewEnv(w.a, 9); e.Status != core.EnvPending {
		t.Fatalf("fork commit after approval: %+v", e)
	}
	if n := len(w.deployments(w.a, w.a.web, env.ID)); n != 1 {
		t.Fatalf("fork commit after approval deployed: %d", n)
	}
}

func TestPreviewsDisabledOrUnconnected(t *testing.T) {
	w := newWorld(t)
	p := *w.a.project
	p.PreviewsEnabled = false
	w.must(w.db.Org(w.a.org.ID).UpdateProject(w.ctx, &p))
	w.send("pull_request", pr(w.a, "opened", 3, sha1, w.a.repo))
	if _, err := w.db.Org(w.a.org.ID).EnvironmentForPR(w.ctx, w.a.project.ID, w.a.repo, 3); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("preview created with previews disabled: %v", err)
	}
	w.assertBUntouched()
}

func TestInstallationRemoved(t *testing.T) {
	w := newWorld(t)
	w.send("installation_repositories", map[string]any{"action": "removed", "installation": map[string]any{"id": w.a.inst},
		"repositories_removed": []map[string]any{{"id": w.a.repo}}})
	s, err := w.db.Org(w.a.org.ID).Service(w.ctx, w.a.web.ID)
	w.must(err)
	if s.Source.GitHubRepoID != 0 || s.Source.RepoURL == "" {
		t.Fatalf("service not disconnected: %+v", s.Source)
	}
	// Org B's service with the same repository id is not A's to disconnect.
	bs, _ := w.db.Org(w.b.org.ID).ServicesByRepo(w.ctx, w.a.repo)
	if len(bs) != 1 {
		t.Fatal("org B's service was changed by A's installation event")
	}
	w.send("installation", map[string]any{"action": "deleted", "installation": map[string]any{"id": w.a.inst}})
	if l, _ := w.db.Org(w.a.org.ID).Installations(w.ctx); len(l) != 0 {
		t.Fatalf("installation not removed: %+v", l)
	}
	// Later events of that installation are ignored.
	w.send("push", push(w.a, "main", sha1))
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 0 {
		t.Fatalf("push after removal deployed: %d", n)
	}
	if l, _ := w.db.Org(w.b.org.ID).Installations(w.ctx); len(l) != 1 {
		t.Fatal("org B's installation removed")
	}
}

// liveIn records a live deployment with an image and a healthy instance, as the orchestrator
// would after a successful deploy.
func (w *world) liveIn(f orgFix, svc *core.Service, env *core.Environment) *core.Deployment {
	os := w.db.Org(f.org.ID)
	d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, Status: core.DeployLive, Trigger: "pr", Image: "berth/" + svc.ID + ":x", CommitSHA: env.HeadSHA, CreatedAt: w.clk.Now()}
	w.must(os.CreateDeployment(w.ctx, d))
	return d
}

func TestSleepAndWake(t *testing.T) {
	w := newWorld(t)
	os := w.db.Org(w.a.org.ID)
	w.send("pull_request", pr(w.a, "opened", 5, sha1, w.a.repo))
	env := w.previewEnv(w.a, 5)
	// Finish the queued deployments the way the orchestrator would.
	for _, s := range []*core.Service{w.a.web, w.a.cache} {
		for _, d := range w.deployments(w.a, s, env.ID) {
			w.must(os.UpdateDeploymentStatus(w.ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", w.clk.Now()))
		}
	}
	webLive := w.liveIn(w.a, w.a.web, env)
	cacheLive := w.liveIn(w.a, w.a.cache, env)
	ds, _ := os.Domains(w.ctx, w.a.web.ID, env.ID)
	router := "dom-" + ds[0].ID + "@file"

	w.hb.set(router, 5)
	w.m.Sweep(w.ctx) // baseline only
	w.clk.Add(10 * time.Hour)
	w.hb.set(router, 9)
	w.m.Sweep(w.ctx)
	if e := w.previewEnv(w.a, 5); !e.LastActive.Equal(w.clk.Now()) || e.Status != core.EnvActive {
		t.Fatalf("traffic not recorded: %+v", e)
	}
	w.clk.Add(23 * time.Hour) // 23 h since the last request: still awake
	w.m.Sweep(w.ctx)
	if e := w.previewEnv(w.a, 5); e.Status != core.EnvActive {
		t.Fatalf("slept too early: %+v", e)
	}
	w.clk.Add(2 * time.Hour)
	w.m.Sweep(w.ctx)
	w.fb.Wait()
	if e := w.previewEnv(w.a, 5); e.Status != core.EnvSleeping {
		t.Fatalf("idle preview not asleep: %+v", e)
	}
	if st := w.orch.stops(); len(st) != 1 {
		t.Fatalf("StopEnvironment calls %v", st)
	}
	if d, _ := os.Deployment(w.ctx, webLive.ID); d.Status != core.DeployLive {
		t.Fatal("sleeping changed the deployment rows")
	}
	if cs := w.gh.Comments(); len(cs) != 1 || !strings.Contains(cs[0].Body, "asleep") {
		t.Fatalf("comment while asleep %+v", cs)
	}

	// The wake page answers for the preview host and wakes the environment.
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })
	h := w.m.WakeHandler(next)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = ds[0].Hostname + ":443"
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "正在唤醒预览环境") || !strings.Contains(rec.Body.String(), `http-equiv="refresh"`) {
		t.Fatalf("wake page %d %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for w.previewEnv(w.a, 5).Status != core.EnvActive {
		if time.Now().After(deadline) {
			t.Fatal("not woken")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Each service: the first (cancelled) deployment, the live one, and now the wake.
	waitFor(t, func() bool {
		return len(w.deployments(w.a, w.a.web, env.ID)) == 3 && len(w.deployments(w.a, w.a.cache, env.ID)) == 3
	})
	for svc, live := range map[*core.Service]*core.Deployment{w.a.web: webLive, w.a.cache: cacheLive} {
		d := w.deployments(w.a, svc, env.ID)[0]
		if d.RollbackOf != live.ID || d.Trigger != "wake" || d.Status != core.DeployQueued {
			t.Fatalf("wake deployment of %s: %+v", svc.Slug, d)
		}
	}
	// Other hosts reach the panel.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "panel.example.com"
	h.ServeHTTP(rec, req)
	if rec.Code != 299 {
		t.Fatalf("panel host intercepted: %d", rec.Code)
	}
	// Waking an active preview is a no-op; another org cannot wake it.
	if _, err := w.m.Wake(w.ctx, w.b.org.ID, env.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org wake: %v", err)
	}
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPreviewLimitRefusesNewPreviews: at the org's limit (pending previews count) a new pull
// request gets no preview and one plain comment; nothing else is put to sleep.
func TestPreviewLimitRefusesNewPreviews(t *testing.T) {
	w := newWorld(t)
	o := *w.a.org
	o.MaxPreviews = 2
	w.must(w.db.Org(w.a.org.ID).UpdateQuotas(w.ctx, &o))
	w.send("pull_request", pr(w.a, "opened", 1, sha1, w.a.repo))
	w.send("pull_request", pr(w.a, "opened", 2, sha2, 999)) // fork: pending, but it counts
	w.clk.Add(time.Minute)
	before := len(w.gh.Comments())
	w.send("pull_request", pr(w.a, "opened", 3, sha3, w.a.repo))
	if _, err := w.db.Org(w.a.org.ID).EnvironmentForPR(w.ctx, w.a.project.ID, w.a.repo, 3); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("preview over the limit was created: %v", err)
	}
	if e := w.previewEnv(w.a, 1); e.Status != core.EnvActive {
		t.Fatalf("another preview was put to sleep: %+v", e)
	}
	if e := w.previewEnv(w.a, 2); e.Status != core.EnvPending {
		t.Fatalf("pending preview changed: %+v", e)
	}
	cs := w.gh.Comments()
	if len(cs) != before+1 {
		t.Fatalf("comments %d -> %d", before, len(cs))
	}
	last := cs[len(cs)-1]
	if last.Number != 3 || !strings.Contains(last.Body, "did not create a preview") || strings.Contains(last.Body, prodSecret) {
		t.Fatalf("refusal comment %+v", last)
	}
	// A new commit on that pull request does not comment again.
	w.send("pull_request", pr(w.a, "synchronize", 3, sha1, w.a.repo))
	if n := len(w.gh.Comments()); n != before+1 {
		t.Fatalf("refusal commented again: %d", n)
	}
	// Once a preview is closed there is room again.
	w.send("pull_request", pr(w.a, "closed", 1, sha1, w.a.repo))
	w.send("pull_request", pr(w.a, "synchronize", 3, sha2, w.a.repo))
	if e := w.previewEnv(w.a, 3); e.Status != core.EnvActive {
		t.Fatalf("preview after room was made: %+v", e)
	}
}

// fakeQuota refuses every deployment while deny is set; previews use the real checker.
type fakeQuota struct{ deny bool }

func (q *fakeQuota) CheckPreview(ctx context.Context, os store.OrgStore) error {
	return quota.Checker{}.CheckPreview(ctx, os)
}

func (q *fakeQuota) CheckDeployment(context.Context, store.OrgStore, *core.Service) error {
	if q.deny {
		return fmt.Errorf("over quota: %w", core.ErrQuotaExceeded)
	}
	return nil
}

func TestWebhookDeploymentsRespectQuota(t *testing.T) {
	w := newWorld(t)
	w.quota.deny = true
	w.send("push", push(w.a, "main", sha2))
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 0 {
		t.Fatalf("an org over its quota got %d webhook deployments", n)
	}
	w.quota.deny = false
	w.send("push", push(w.a, "main", sha1))
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 1 {
		t.Fatalf("deployments after the quota allows = %d, want 1", n)
	}
}
