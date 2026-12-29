package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ghoidc"
	"github.com/evumi/berth/internal/panel/oauth"
)

// fakeOIDC accepts any token made by its token method, for the audience it was made for.
type fakeOIDC struct {
	tokens map[string]ghoidc.Claims
	aud    map[string]string
}

func (f *fakeOIDC) Verify(_ context.Context, raw, aud string) (*ghoidc.Claims, error) {
	c, ok := f.tokens[raw]
	if !ok || f.aud[raw] != aud {
		return nil, errors.New("invalid")
	}
	return &c, nil
}

func (f *fakeOIDC) token(now time.Time, aud string, change func(*ghoidc.Claims)) string {
	id := strconv.Itoa(len(f.tokens) + 1)
	c := ghoidc.Claims{Claims: jwt.Claims{ID: "jti-" + id, Expiry: jwt.NewNumericDate(now.Add(5 * time.Minute))},
		Repository: "acme/web", RepositoryID: "42", RepositoryOwnerID: "7", EventName: "push", Ref: "refs/heads/main", SHA: strings.Repeat("a", 40), RunID: "99", Actor: "octocat"}
	if change != nil {
		change(&c)
	}
	raw := "github-token-" + id
	f.tokens[raw], f.aud[raw] = c, aud
	return raw
}

const testGrantAud = "berth-deploy:panel.example.com"

type trustWorld struct {
	*world
	h     *harness
	oidc  *fakeOIDC
	now   *time.Time
	web   core.Service // the trusted service
	other core.Service // another service of the same project
}

func newTrustWorld(t *testing.T) *trustWorld {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	tw := &trustWorld{now: &now, oidc: &fakeOIDC{tokens: map[string]ghoidc.Claims{}, aud: map[string]string{}}}
	tw.h = newHarness(t, func(d *Deps) {
		d.Clock = func() time.Time { return *tw.now }
		d.PanelOrigin = "https://panel.example.com"
		d.GitHubOIDC = tw.oidc
	})
	tw.world = setupWorld(t, tw.h)
	for name, svc := range map[string]*core.Service{"site": &tw.web, "other": &tw.other} {
		tw.owner.must(201, "POST", "/orgs/"+tw.orgA+"/projects/"+tw.project+"/services", map[string]any{
			"name": name, "source": map[string]any{"type": "image", "image": "ghcr.io/acme/" + name + ":latest"}, "port": 80}, svc)
	}
	return tw
}

func (tw *trustWorld) trusts() string {
	return "/orgs/" + tw.orgA + "/services/" + tw.web.ID + "/deploy-trusts"
}

// call sends a request without a session, from its own address so the IP limit stays out of the way.
func (tw *trustWorld) call(method, path, bearer string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "https://panel.example.com"+apiPrefix+path, strings.NewReader(string(b)))
	req.RemoteAddr = "198.51.100.7:1234"
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	tw.h.s.mux.ServeHTTP(rec, req)
	return rec
}

func (tw *trustWorld) target() map[string]any {
	return map[string]any{"org_id": tw.orgA, "service_id": tw.web.ID, "environment_id": tw.prod}
}

func (tw *trustWorld) grant(t *testing.T) string {
	t.Helper()
	rec := tw.call("POST", "/deploy-grants/github", tw.oidc.token(*tw.now, testGrantAud, nil), tw.target())
	var out struct {
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 201 || !strings.HasPrefix(out.Token, "bdg_") || out.ExpiresIn != 900 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("grant: %d %s", rec.Code, rec.Body)
	}
	return out.Token
}

func TestDeployTrustCRUD(t *testing.T) {
	tw := newTrustWorld(t)
	for email, role := range map[string]string{"eng@example.com": "eng", "view@example.com": "viewer"} {
		tw.h.createUser(email, "a long password 1")
		tw.owner.must(201, "POST", "/orgs/"+tw.orgA+"/members", map[string]string{"email": email, "role": role}, nil)
	}
	eng, viewer := loginClient(t, tw.h, "eng@example.com", "a long password 1"), loginClient(t, tw.h, "view@example.com", "a long password 1")
	good := func(change map[string]any) map[string]any {
		m := map[string]any{"environment_id": tw.prod, "repository_id": "42", "repository": "acme/web", "ref": "refs/heads/main"}
		for k, v := range change {
			m[k] = v
		}
		return m
	}
	viewer.must(403, "POST", tw.trusts(), good(nil), nil)
	for name, change := range map[string]map[string]any{
		"any branch":    {"ref": ""},
		"short ref":     {"ref": "main"},
		"wildcard":      {"ref": "refs/heads/*"},
		"pull request":  {"ref": "refs/pull/1/merge"},
		"repo by name":  {"repository_id": "acme/web"},
		"no repository": {"repository_id": ""},
		"preview":       {"environment_id": tw.preview},
	} {
		if r := tw.owner.do("POST", tw.trusts(), good(change)); r.status != 422 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// A token that cannot deploy cannot hand out the right to.
	var ci struct {
		Secret string `json:"secret"`
	}
	tw.owner.must(201, "POST", "/orgs/"+tw.orgA+"/machine-tokens", map[string]any{"name": "no-deploy", "role": "eng",
		"scopes": []string{oauth.ScopeServicesWrite, oauth.ScopeServicesRead}, "expires_in_days": 7}, &ci)
	if rec := tw.call("POST", tw.trusts(), ci.Secret, good(nil)); rec.Code != 403 || !strings.Contains(rec.Body.String(), `"required_scope":"deploy"`) {
		t.Errorf("token without the deploy scope: %d %s", rec.Code, rec.Body)
	}
	var made deployTrustView
	eng.must(201, "POST", tw.trusts(), good(nil), &made)
	eng.must(409, "POST", tw.trusts(), good(nil), nil)
	viewer.must(200, "GET", tw.trusts(), nil, nil)
	viewer.must(403, "DELETE", tw.trusts()+"/"+made.ID, nil, nil)
	// A trust is only found under its own service.
	tw.owner.must(404, "DELETE", "/orgs/"+tw.orgA+"/services/"+tw.other.ID+"/deploy-trusts/"+made.ID, nil, nil)
	eng.must(204, "DELETE", tw.trusts()+"/"+made.ID, nil, nil)

	// Nobody can hand a workflow a right the release policy denies them.
	tw.owner.must(200, "PUT", "/orgs/"+tw.orgA+"/projects/"+tw.project+"/release-policy", map[string]any{"deployers": "owner"}, nil)
	eng.must(403, "POST", tw.trusts(), good(nil), nil)
}

func TestDeployGrantExchange(t *testing.T) {
	tw := newTrustWorld(t)
	tw.owner.must(201, "POST", tw.trusts(), map[string]any{"environment_id": tw.prod, "repository_id": "42", "repository_owner_id": "7",
		"ref": "refs/heads/main", "github_environment": "production"}, nil)
	prod := func(c *ghoidc.Claims) { c.Environment = "production" }

	cases := []struct {
		name   string
		aud    string
		claims func(*ghoidc.Claims)
		body   map[string]any
		status int
	}{
		{"match", testGrantAud, prod, nil, 201},
		{"another repository", testGrantAud, func(c *ghoidc.Claims) { prod(c); c.RepositoryID = "43" }, nil, 403},
		{"transferred repository", testGrantAud, func(c *ghoidc.Claims) { prod(c); c.RepositoryOwnerID = "8" }, nil, 403},
		{"another branch", testGrantAud, func(c *ghoidc.Claims) { prod(c); c.Ref = "refs/heads/dev" }, nil, 403},
		{"tag named like the branch", testGrantAud, func(c *ghoidc.Claims) { prod(c); c.Ref = "refs/tags/main" }, nil, 403},
		{"no environment", testGrantAud, nil, nil, 403},
		{"pull request", testGrantAud, func(c *ghoidc.Claims) { prod(c); c.EventName = "pull_request" }, nil, 403},
		{"pull_request_target", testGrantAud, func(c *ghoidc.Claims) { prod(c); c.EventName = "pull_request_target" }, nil, 403},
		{"workflow_run", testGrantAud, func(c *ghoidc.Claims) { prod(c); c.EventName = "workflow_run" }, nil, 403},
		{"build callback audience", "berth:panel.example.com", prod, nil, 401},
		{"another service", testGrantAud, prod, map[string]any{"service_id": tw.other.ID}, 403},
		{"unknown service", testGrantAud, prod, map[string]any{"service_id": "svc_missing"}, 403},
		{"another environment", testGrantAud, prod, map[string]any{"environment_id": tw.preview}, 403},
		{"another org", testGrantAud, prod, map[string]any{"org_id": "org_other"}, 403},
		{"no org", testGrantAud, prod, map[string]any{"org_id": ""}, 403},
	}
	denied := ""
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tw.target()
			for k, v := range tc.body {
				body[k] = v
			}
			rec := tw.call("POST", "/deploy-grants/github", tw.oidc.token(*tw.now, tc.aud, tc.claims), body)
			if rec.Code != tc.status {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			// A stranger learns nothing about which service exists or which claim is wrong.
			if tc.status == 403 && !strings.Contains(rec.Body.String(), "event") {
				if denied == "" {
					denied = rec.Body.String()
				}
				if rec.Body.String() != denied {
					t.Fatalf("answers differ: %s / %s", denied, rec.Body)
				}
			}
		})
	}

	// One token, one grant; and a refused request does not spend the token.
	tok := tw.oidc.token(*tw.now, testGrantAud, prod)
	wrong := tw.target()
	wrong["service_id"] = tw.other.ID
	for i, want := range []struct {
		body   any
		status int
	}{{wrong, 403}, {tw.target(), 201}, {tw.target(), 401}} {
		if rec := tw.call("POST", "/deploy-grants/github", tok, want.body); rec.Code != want.status {
			t.Fatalf("use %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if db := string(tw.h.rawDB()); strings.Contains(db, tok) {
		t.Fatal("GitHub token stored")
	}
}

func TestDeployGrantRateLimitAndHTTPS(t *testing.T) {
	tw := newTrustWorld(t)
	last := 0
	for range deployGrantIPLimit + 1 {
		last = tw.call("POST", "/deploy-grants/github", "junk", tw.target()).Code
	}
	if last != 429 {
		t.Fatalf("got %d after the limit", last)
	}
	h := newHarness(t, func(d *Deps) { d.PanelOrigin = "http://panel.example.com"; d.GitHubOIDC = tw.oidc })
	plain := &trustWorld{h: h, world: &world{}}
	if rec := plain.call("POST", "/deploy-grants/github", "junk", tw.target()); rec.Code != 503 {
		t.Fatalf("panel without https: %d %s", rec.Code, rec.Body)
	}
}

func TestDeployGrantReach(t *testing.T) {
	tw := newTrustWorld(t)
	var trust deployTrustView
	tw.owner.must(201, "POST", tw.trusts(), map[string]any{"environment_id": tw.prod, "repository_id": "42", "repository": "acme/web", "ref": "refs/heads/main"}, &trust)
	org := "/orgs/" + tw.orgA
	svc, other := org+"/services/"+tw.web.ID, org+"/services/"+tw.other.ID
	var foreign, previewDep core.Deployment
	tw.owner.must(201, "POST", other+"/deployments", map[string]any{"environment_id": tw.prod}, &foreign)
	previewDep = core.Deployment{ServiceID: tw.web.ID, EnvironmentID: tw.preview, Status: core.DeployLive, Trigger: "pr", Image: "x@sha256:" + strings.Repeat("a", 64)}
	must(t, tw.h.db.Org(tw.orgA).CreateDeployment(context.Background(), &previewDep))

	tok := tw.grant(t)
	digest := "ghcr.io/acme/site@sha256:" + strings.Repeat("b", 64)
	rec := tw.call("POST", svc+"/deployments", tok, map[string]any{"environment_id": tw.prod, "mode": "image", "image": digest})
	var dep core.Deployment
	_ = json.Unmarshal(rec.Body.Bytes(), &dep)
	if rec.Code != 201 || dep.Image != digest || dep.CreatedBy != "trust:"+trust.ID {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
	}

	for _, tc := range []struct {
		method, path string
		body         any
		status       int
	}{
		{"GET", svc, nil, 200},
		{"GET", svc + "/domains", nil, 200},
		{"GET", svc + "/deployments", nil, 200},
		{"GET", org + "/deployments/" + dep.ID, nil, 200},
		{"GET", org + "/deployments/" + dep.ID + "/build-log", nil, 200},
		// Other objects of the same project and org are not found.
		{"GET", other, nil, 404},
		{"POST", other + "/deployments", map[string]any{"environment_id": tw.prod}, 404},
		{"POST", svc + "/deployments", map[string]any{"environment_id": tw.preview}, 404},
		{"GET", svc + "/deployments?environment=" + tw.preview, nil, 404},
		{"GET", org + "/deployments/" + foreign.ID, nil, 404},
		{"GET", org + "/deployments/" + foreign.ID + "/build-log", nil, 404},
		{"POST", org + "/deployments/" + foreign.ID + "/cancel", nil, 404},
		{"GET", org + "/deployments/" + previewDep.ID, nil, 404},
		{"POST", org + "/deployments/" + previewDep.ID + "/rollback", nil, 404},
		// Everything else is refused, whatever its scope.
		{"PATCH", svc, map[string]any{"name": "x"}, 403},
		{"GET", org + "/projects", nil, 403},
		{"GET", svc + "/deploy-trusts", nil, 403},
		{"GET", svc + "/deploy-hooks", nil, 403},
		{"POST", org + "/deployments/" + dep.ID + "/approve", nil, 403},
		{"GET", "/me", nil, 403},
		// Releasing past the policy takes an owner.
		{"POST", svc + "/deployments", map[string]any{"environment_id": tw.prod, "override_reason": "now"}, 201},
		{"POST", org + "/deployments/" + dep.ID + "/cancel", nil, 409}, // superseded by the line above
	} {
		if rec := tw.call(tc.method, tc.path, tok, tc.body); rec.Code != tc.status {
			t.Errorf("%s %s: %d, want %d: %s", tc.method, tc.path, rec.Code, tc.status, rec.Body)
		}
	}
	if rec := tw.call("GET", svc+"/deployments", tok, nil); strings.Contains(rec.Body.String(), previewDep.ID) {
		t.Fatal("the list shows a preview deployment")
	}

	// The release policy applies to grants as to any engineer.
	tw.owner.must(200, "PUT", org+"/projects/"+tw.project+"/release-policy", map[string]any{"deployers": "owner"}, nil)
	if rec := tw.call("POST", svc+"/deployments", tok, map[string]any{"environment_id": tw.prod}); rec.Code != 403 {
		t.Fatalf("owner-only policy: %d %s", rec.Code, rec.Body)
	}

	*tw.now = tw.now.Add(deployGrantTTL)
	if rec := tw.call("GET", svc, tok, nil); rec.Code != 401 {
		t.Fatalf("expired grant: %d", rec.Code)
	}
	fresh := tw.grant(t)
	tw.owner.must(204, "DELETE", tw.trusts()+"/"+trust.ID, nil, nil)
	if rec := tw.call("GET", svc, fresh, nil); rec.Code != 401 {
		t.Fatalf("grant of a deleted trust: %d", rec.Code)
	}
}
