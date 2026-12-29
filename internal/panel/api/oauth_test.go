package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

// oauthHarness is the API harness with a real provider; the provider's own endpoints are
// served by a second server so the test can start device sign-ins.
func oauthHarness(t *testing.T) (*harness, *httptest.Server) {
	h, op, _ := oauthHarnessClock(t)
	return h, op
}

type testClock struct {
	mu sync.Mutex
	d  time.Duration
}

func (c *testClock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return time.Now().Add(c.d) }
func (c *testClock) add(d time.Duration) { c.mu.Lock(); c.d += d; c.mu.Unlock() }

func oauthHarnessClock(t *testing.T) (*harness, *httptest.Server, *testClock) {
	t.Helper()
	var op *httptest.Server
	var svc *oauth.Service
	clk := &testClock{}
	h := newHarness(t, func(d *Deps) {
		var err error
		svc, err = oauth.New(oauth.Config{Store: d.Store.System(), MasterKey: []byte("oauth-api-test-master-key-0123456"),
			PanelURL: func() string { return op.URL }, Now: clk.now, DCR: true})
		if err != nil {
			t.Fatal(err)
		}
		d.OAuth = svc
	})
	mux := http.NewServeMux()
	mux.Handle(oauth.Path+"/", svc.Handler())
	op = httptest.NewServer(mux)
	t.Cleanup(op.Close)
	return h, op, clk
}

func startDevice(t *testing.T, op *httptest.Server, scope string) string {
	t.Helper()
	res, err := http.PostForm(op.URL+oauth.Path+"/device_authorization", url.Values{"client_id": {oauth.ClientID}, "scope": {scope}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct {
		UserCode string `json:"user_code"`
	}
	json.NewDecoder(res.Body).Decode(&body)
	if body.UserCode == "" {
		t.Fatalf("device_authorization: %d", res.StatusCode)
	}
	return body.UserCode
}

type oauthView struct {
	Request struct {
		ID     string   `json:"id"`
		Scopes []string `json:"scopes"`
	} `json:"request"`
	PlatformAdmin bool     `json:"platform_admin"`
	HighRiskTTLs  []string `json:"high_risk_ttls"`
	Orgs          []struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"orgs"`
}

func TestOAuthConsent(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	owner := w.owner

	code := startDevice(t, op, "openid projects:read terminal")
	var v oauthView
	owner.must(200, "GET", "/oauth/device?user_code="+strings.ToLower(code), nil, &v)
	if !v.PlatformAdmin || len(v.Orgs) != 1 || v.Orgs[0].ID != w.orgA || v.Orgs[0].Role != "owner" ||
		strings.Join(v.Request.Scopes, " ") != "projects:read terminal" || strings.Join(v.HighRiskTTLs, ",") != "1h,24h,168h" {
		t.Fatalf("view %+v", v)
	}
	owner.must(404, "GET", "/oauth/device?user_code=BCDFGHJK", nil, nil)
	owner.must(200, "GET", "/oauth/requests/"+v.Request.ID, nil, nil)

	approve := "/oauth/requests/" + v.Request.ID + "/approve"
	body := map[string]any{"orgs": []string{w.orgA}, "scopes": []string{"projects:read", "terminal"}, "high_risk_ttl": "1h"}
	owner.noCSRF = true
	owner.must(403, "POST", approve, body, nil)
	owner.noCSRF = false
	var e errorBody
	owner.must(422, "POST", approve, body, &e)
	if e.Error.Field != "password" {
		t.Fatalf("no password: %+v", e)
	}
	body["password"] = "wrong"
	owner.must(422, "POST", approve, body, nil)
	body["high_risk_ttl"] = "3h"
	body["password"] = "correct horse battery"
	owner.must(422, "POST", approve, body, &e)
	if e.Error.Field != "high_risk_ttl" {
		t.Fatalf("odd ttl: %+v", e)
	}
	body["high_risk_ttl"] = "1h"
	var out struct {
		Grant struct {
			ID                string   `json:"id"`
			Scopes            []string `json:"scopes"`
			HighRiskExpiresAt *string  `json:"high_risk_expires_at"`
		} `json:"grant"`
	}
	owner.must(200, "POST", approve, body, &out)
	if out.Grant.ID == "" || out.Grant.HighRiskExpiresAt == nil {
		t.Fatalf("grant %+v", out)
	}
	// An approved request is gone.
	owner.must(404, "POST", approve, body, nil)

	// A member cannot grant an org they are not in, nor platform:admin.
	member := h.login("member@example.com", "member password")
	code = startDevice(t, op, "openid deploy")
	member.must(200, "GET", "/oauth/device?user_code="+code, nil, &v)
	approve = "/oauth/requests/" + v.Request.ID + "/approve"
	member.must(422, "POST", approve, map[string]any{"orgs": []string{"org_other"}, "scopes": []string{"deploy"}}, nil)
	member.must(403, "POST", approve, map[string]any{"orgs": []string{w.orgA}, "scopes": []string{"platform:admin"}}, nil)
	member.must(200, "POST", "/oauth/requests/"+v.Request.ID+"/deny", nil, nil)
	member.must(404, "POST", approve, map[string]any{"orgs": []string{w.orgA}, "scopes": []string{"deploy"}}, nil)

	// Grants: only the owner's own, revocable once, audited without secrets.
	var list struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	owner.must(200, "GET", "/oauth/grants", nil, &list)
	if len(list.Items) != 1 || list.Items[0].ID != out.Grant.ID {
		t.Fatalf("grants %+v", list)
	}
	member.must(200, "GET", "/oauth/grants", nil, &list)
	if len(list.Items) != 0 {
		t.Fatalf("member sees grants %+v", list)
	}
	member.must(404, "DELETE", "/oauth/grants/"+out.Grant.ID, nil, nil)
	owner.must(204, "DELETE", "/oauth/grants/"+out.Grant.ID, nil, nil)
	owner.must(404, "DELETE", "/oauth/grants/"+out.Grant.ID, nil, nil)

	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Action] = true
		if strings.Contains(e.Meta, "correct horse") {
			t.Fatal("audit leaked the password")
		}
	}
	if !seen["oauth.grant_created"] || !seen["oauth.grant_revoked"] {
		t.Fatalf("audit actions %v", seen)
	}
}

func TestOAuthStepUpLimit(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	var v oauthView
	w.owner.must(200, "GET", "/oauth/device?user_code="+startDevice(t, op, "terminal"), nil, &v)
	body := map[string]any{"orgs": []string{w.orgA}, "scopes": []string{"terminal"}, "password": "wrong"}
	for range oauthStepUpLimit {
		w.owner.must(422, "POST", "/oauth/requests/"+v.Request.ID+"/approve", body, nil)
	}
	body["password"] = "correct horse battery"
	if r := w.owner.must(429, "POST", "/oauth/requests/"+v.Request.ID+"/approve", body, nil); r.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
}

func TestOAuthUnavailable(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	w.owner.must(503, "GET", "/oauth/requests/x", nil, nil)
}

// sessionOnly are the routes a bearer token never reaches. Adding a route means adding it
// to bearerScopes or here. Public signed webhooks also belong here: they authenticate
// their payloads rather than accepting OAuth bearer grants.
var sessionOnly = map[string]bool{
	"GET /setup": true, "POST /setup": true,
	"POST /auth/login": true, "POST /auth/demo-login": true, "POST /auth/logout": true, "POST /auth/register": true, "GET /auth/registration": true,
	"POST /auth/invitations/inspect": true, "POST /auth/invitations/accept": true, "POST /auth/reset-password": true,
	"POST /script-webhooks/{org}/{webhook}":                true,
	"POST /notify-interactions/{provider}/{org}/{channel}": true,
	"POST /deploy-hooks":                                   true, "POST /deploy-hooks/{token}": true,
	"POST /deploy-grants/github": true,
	"GET /public/status/{slug}":  true, "GET /public/status/{slug}/feed.atom": true, "GET /public/templates": true,
	"POST /github/webhook": true, "GET /github/setup": true, "GET /github/oauth/callback": true,
	"POST /git/webhook/{connection}": true,
	"GET /github/manifest/form":      true, "GET /github/manifest/callback": true,
	"GET /oauth/device": true, "GET /oauth/requests/{request}": true, "POST /oauth/requests/{request}/approve": true,
	"POST /oauth/requests/{request}/deny": true, "GET /oauth/grants": true, "DELETE /oauth/grants/{grant}": true,
	"POST /orgs": true,
	// Forced promotion of a PostgreSQL/MySQL replica is an emergency decision a person confirms by
	// typing the measured loss; no CLI or MCP token reaches it (database_promote.go).
	"GET /orgs/{org}/services/{service}/database/promotion": true, "POST /orgs/{org}/services/{service}/database/promote": true,
	// An example card document for the settings page's iframe; nothing a CLI needs.
	"GET /orgs/{org}/notifications/telegram-preview": true,
	"GET /analytics/oauth/callback":                  true, "GET /integrations/jwks.json": true, "POST /integrations/evumi/enroll": true,
	"GET /orgs/{org}/analytics/providers": true, "DELETE /orgs/{org}/analytics/providers/{provider}": true,
	"GET /orgs/{org}/analytics/connections": true, "DELETE /orgs/{org}/analytics/connections/{connection}": true,
	"GET /orgs/{org}/services/{service}/analytics/": true, "DELETE /orgs/{org}/services/{service}/analytics/": true,
	"POST /orgs/{org}/services/{service}/analytics/connect": true, "POST /orgs/{org}/services/{service}/analytics/bind": true,
	"POST /orgs/{org}/services/{service}/analytics/collection": true, "POST /orgs/{org}/services/{service}/analytics/reports/*": true, "GET /orgs/{org}/services/{service}/analytics/site": true,
	// Account security: credentials change only from a browser session (security.go).
	"GET /auth/methods": true, "POST /auth/passkey/begin": true, "POST /auth/code/send": true, "POST /auth/code/verify": true, "POST /auth/passkey/finish": true,
	"GET /auth/sso/{provider}/start": true, "GET /auth/sso/{provider}/callback": true,
	"GET /account/security": true, "POST /account/reauth": true, "POST /account/reauth/passkey/begin": true,
	"POST /account/reauth/passkey/finish": true, "PUT /account/email": true, "PATCH /account/profile": true, "POST /account/password": true,
	"POST /account/passkeys/begin": true, "POST /account/passkeys/finish": true, "PATCH /account/passkeys/{passkey}": true,
	"DELETE /account/passkeys/{passkey}": true, "POST /account/sso/{provider}/link": true, "DELETE /account/sso/{provider}": true,
	"GET /account/chat-identities": true, "POST /account/chat-identities/begin": true, "DELETE /account/chat-identities/{identity}": true,
	"GET /platform/sso/": true, "PUT /platform/sso/{provider}": true,
	// Two-factor: sign-in step, account settings and the admin reset are browser-session only (twofactor.go).
	"POST /auth/login/2fa": true, "POST /account/two-factor/totp/start": true, "POST /account/two-factor/totp/enable": true,
	"POST /account/two-factor/disable": true, "POST /account/two-factor/recovery-codes": true,
	"DELETE /platform/accounts/users/{user}/two-factor":     true,
	"GET /orgs/{org}/projects/{project}/analytics/services": true, "POST /orgs/{org}/projects/{project}/analytics/services": true,
	"DELETE /orgs/{org}/projects/{project}/analytics/services/{service}": true, "GET /orgs/{org}/projects/{project}/analytics/candidates": true,
	// Internal VM bootstrap, standalone runner callbacks, and Actions Cache Proxy authenticate via
	// single-use bootstrap tokens, machine runner tokens, or short-lived HMAC cache JWTs (cloud_machines.go).
	"POST /internal/bootstrap/exchange": true,
	"POST /internal/runner/claim":       true,
	"POST /internal/runner/complete":    true,
	"GET /internal/runner/cache/*":      true,
	"POST /internal/runner/cache/*":     true,
	"PATCH /internal/runner/cache/*":    true,
	// Public Sentry SDK-compatible ingestion endpoints authenticate with X-Sentry-Auth / sentry_key + project_num.
	"OPTIONS /sentry/api/{project_num}/envelope":  true,
	"OPTIONS /sentry/api/{project_num}/envelope/": true,
	"POST /sentry/api/{project_num}/envelope":     true,
	"POST /sentry/api/{project_num}/envelope/":    true,
	"OPTIONS /sentry/api/{project_num}/store":     true,
	"OPTIONS /sentry/api/{project_num}/store/":    true,
	"POST /sentry/api/{project_num}/store":        true,
	"POST /sentry/api/{project_num}/store/":       true,
}

func TestBearerScopeTable(t *testing.T) {
	h := newHarness(t)
	mux := h.s.routes().(*chi.Mux)
	seen := map[string]bool{}
	err := chi.Walk(mux, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		key := method + " " + strings.TrimPrefix(route, apiPrefix)
		seen[key] = true
		// requireScope looks routes up with Find; it must give back the pattern Walk sees.
		path := strings.NewReplacer("{", "", "}", "").Replace(route)
		if got := mux.Find(chi.NewRouteContext(), method, path); got != route {
			t.Errorf("%s %s resolves to %q", method, route, got)
		}
		scope, mapped := bearerScopes[key]
		switch {
		case mapped && sessionOnly[key]:
			t.Errorf("%s is both scoped and session-only", key)
		case !mapped && !sessionOnly[key]:
			t.Errorf("%s has no bearer scope decision: add it to bearerScopes or sessionOnly", key)
		case mapped:
			if _, ok := oauth.LookupScope(scope); !ok {
				t.Errorf("%s maps to unknown scope %q", key, scope)
			}
		}
		return nil
	})
	must(t, err)
	for key := range bearerScopes {
		if !seen[key] {
			t.Errorf("bearerScopes has %s, which is not a route", key)
		}
	}
	for key := range sessionOnly {
		if !seen[key] {
			t.Errorf("sessionOnly has %s, which is not a route", key)
		}
	}
	// The table is not allowed to grant the high-risk actions to anything weaker.
	for key, want := range map[string]string{
		"POST /orgs/{org}/environments/{env}/variables/{variable}/reveal": oauth.ScopeSecretsReveal,
		"POST /orgs/{org}/services/{service}/connection/reveal":           oauth.ScopeSecretsReveal,
		"POST /orgs/{org}/services/{service}/query":                       oauth.ScopeDatabasesQuery,
		"GET /orgs/{org}/instances/{instance}/terminal":                   oauth.ScopeTerminal,
		"POST /nodes/join-tokens":                                         oauth.ScopePlatformAdmin,
		"POST /orgs/{org}/sandboxes":                                      oauth.ScopeSandboxesWrite,
		"POST /orgs/{org}/sandboxes/templates":                            oauth.ScopeSandboxesWrite,
		"PATCH /orgs/{org}/sandboxes/templates/{template}":                oauth.ScopeSandboxesWrite,
		"DELETE /orgs/{org}/sandboxes/templates/{template}":               oauth.ScopeSandboxesWrite,
		"POST /orgs/{org}/sandboxes/{sandbox}/exec":                       oauth.ScopeSandboxesWrite,
		"GET /orgs/{org}/sandboxes/{sandbox}/exec/ws":                     oauth.ScopeSandboxesWrite,
		"GET /orgs/{org}/sandboxes/{sandbox}/terminal":                    oauth.ScopeSandboxesWrite,
		"GET /orgs/{org}/sandboxes/{sandbox}/files":                       oauth.ScopeSandboxesWrite,
		"PUT /orgs/{org}/sandboxes/{sandbox}/files":                       oauth.ScopeSandboxesWrite,
		"GET /platform/sandboxes/settings":                                oauth.ScopePlatformAdmin,
		"PUT /platform/sandboxes/settings":                                oauth.ScopePlatformAdmin,
	} {
		if bearerScopes[key] != want {
			t.Errorf("%s needs %s, table says %q", key, want, bearerScopes[key])
		}
	}
}

// cliLogin signs in through the device flow and returns a client holding only the token.
func cliLogin(t *testing.T, h *harness, op *httptest.Server, approver *client, orgs []string, scopes ...string) *client {
	c, _ := cliLoginRefresh(t, h, op, approver, orgs, scopes...)
	return c
}

func cliLoginRefresh(t *testing.T, h *harness, op *httptest.Server, approver *client, orgs []string, scopes ...string) (*client, string) {
	t.Helper()
	return cliLoginWithPassword(t, h, op, approver, "", orgs, scopes...)
}

func cliLoginWithPassword(t *testing.T, h *harness, op *httptest.Server, approver *client, password string, orgs []string, scopes ...string) (*client, string) {
	t.Helper()
	res, err := http.PostForm(op.URL+oauth.Path+"/device_authorization", url.Values{"client_id": {oauth.ClientID}, "scope": {"openid offline_access"}})
	must(t, err)
	var start struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	json.NewDecoder(res.Body).Decode(&start)
	res.Body.Close()
	var v oauthView
	approver.must(200, "GET", "/oauth/device?user_code="+start.UserCode, nil, &v)
	approver.must(200, "POST", "/oauth/requests/"+v.Request.ID+"/approve", map[string]any{"orgs": orgs, "scopes": scopes, "high_risk_ttl": "1h", "password": password}, nil)
	res, err = http.PostForm(op.URL+oauth.Path+"/token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {start.DeviceCode}, "client_id": {oauth.ClientID}})
	must(t, err)
	tok := tokenResponse(t, res)
	c := h.client()
	c.bearer, c.noCSRF = tok.AccessToken, true
	return c, tok.RefreshToken
}

type tokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func tokenResponse(t *testing.T, res *http.Response) tokenResp {
	t.Helper()
	defer res.Body.Close()
	var tok tokenResp
	json.NewDecoder(res.Body).Decode(&tok)
	if tok.AccessToken == "" {
		t.Fatalf("no access token: %d", res.StatusCode)
	}
	return tok
}

func TestBearerAccess(t *testing.T) {
	h, op, clk := oauthHarnessClock(t)
	w := setupWorld(t, h)
	cli, refresh := cliLoginRefresh(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeAccountRead, oauth.ScopeProjectsRead, oauth.ScopeProjectsWrite,
		oauth.ScopeVariablesRead, oauth.ScopeSecretsReveal)

	var me struct {
		User core.User `json:"user"`
	}
	cli.must(200, "GET", "/me", nil, &me)
	if me.User.Email != "owner@example.com" {
		t.Fatalf("me %+v", me)
	}
	cli.must(200, "GET", "/orgs/"+w.orgA+"/projects", nil, nil)
	// No CSRF header: bearer requests do not need one.
	cli.must(200, "PATCH", "/orgs/"+w.orgA+"/projects/"+w.project, map[string]string{"name": "Shop 2"}, nil)

	var e errorBody
	cli.must(403, "GET", "/orgs/"+w.orgA+"/services/"+w.svc, nil, &e)
	if e.Error.RequiredScope != oauth.ScopeServicesRead {
		t.Fatalf("missing scope: %+v", e)
	}
	// Session-only routes and the consent API are closed to tokens.
	cli.must(403, "GET", "/oauth/grants", nil, nil)
	cli.must(403, "POST", "/orgs", map[string]string{"name": "Other"}, nil)
	cli.must(403, "POST", "/auth/logout", nil, nil)

	// An org outside the grant does not exist for the token.
	other := &core.Org{}
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, other)
	cli.must(404, "GET", "/orgs/"+other.ID+"/projects", nil, nil)

	reveal := "/orgs/" + w.orgA + "/environments/" + w.prod + "/variables/" + w.variable + "/reveal"
	var got struct{ Value string }
	r := cli.must(200, "POST", reveal, nil, &got)
	if got.Value != secretA || r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("bearer reveal")
	}
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	used := false
	for _, e := range entries {
		if strings.Contains(e.Meta, secretA) || strings.Contains(e.Meta, cli.bearer) {
			t.Fatal("audit leaked a secret")
		}
		used = used || e.Action == "oauth.scope_used" && strings.Contains(e.Meta, oauth.ScopeSecretsReveal)
	}
	if !used {
		t.Fatal("high-risk use not audited")
	}

	// The high-risk scope lapses on its own, even inside a live access token; the rest keeps
	// working.
	clk.add(50 * time.Minute)
	res, err := http.PostForm(op.URL+oauth.Path+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {oauth.ClientID}})
	must(t, err)
	cli.bearer = tokenResponse(t, res).AccessToken
	cli.must(200, "POST", reveal, nil, nil)
	clk.add(15 * time.Minute)
	cli.must(403, "POST", reveal, nil, &e)
	if e.Error.RequiredScope != oauth.ScopeSecretsReveal {
		t.Fatalf("after expiry: %+v", e)
	}
	cli.must(200, "GET", "/orgs/"+w.orgA+"/projects", nil, nil)

	// Cookie and token together, or a bad token, are refused outright.
	both := w.owner
	both.bearer = cli.bearer
	both.must(400, "GET", "/me", nil, nil)
	both.bearer = ""
	bad := h.client()
	bad.bearer = oauth.AccessPrefix + "nope"
	if r := bad.must(401, "GET", "/me", nil, nil); !strings.Contains(r.header.Get("WWW-Authenticate"), "invalid_token") {
		t.Fatal("no WWW-Authenticate")
	}
	// A removed member's token loses the org even though the grant still names it.
	dev := h.login("member@example.com", "member password")
	devCLI := cliLogin(t, h, op, dev, []string{w.orgA}, oauth.ScopeProjectsRead)
	devCLI.must(200, "GET", "/orgs/"+w.orgA+"/projects", nil, nil)
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/members/"+w.member, nil, nil)
	devCLI.must(404, "GET", "/orgs/"+w.orgA+"/projects", nil, nil)
}
