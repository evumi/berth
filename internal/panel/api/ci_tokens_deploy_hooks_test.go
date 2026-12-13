package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/mcp"
	"github.com/evumi/berth/internal/panel/oauth"
)

func loginClient(t *testing.T, h *harness, email, pass string) *client {
	t.Helper()
	c := h.client()
	c.must(200, "POST", "/auth/login", map[string]string{"email": email, "password": pass}, nil)
	return c
}

func TestMachineTokensCRUDAuthScopeCIDRProjectAndMCPRejection(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	h := newHarness(t, func(d *Deps) { d.Clock = clock })
	w := setupWorld(t, h)
	ctx := context.Background()

	// Create member, viewer, and a second org.
	h.createUser("mem@example.com", "member password 123")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "mem@example.com", "role": "member"}, nil)
	memberC := loginClient(t, h, "mem@example.com", "member password 123")

	h.createUser("view@example.com", "viewer password 123")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "view@example.com", "role": "viewer"}, nil)
	viewerC := loginClient(t, h, "view@example.com", "viewer password 123")

	var orgB core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other Org"}, &orgB)

	// Create two projects in orgA so we can verify project scoping.
	var p1, p2 struct {
		Project     core.Project     `json:"project"`
		Environment core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]any{"name": "Alpha"}, &p1)
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]any{"name": "Beta"}, &p2)

	var svc1, svc2 core.Service
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+p1.Project.ID+"/services", map[string]any{
		"name": "web1", "source": map[string]any{"type": "image", "image": "nginx:1.25"}, "port": 80,
	}, &svc1)
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+p2.Project.ID+"/services", map[string]any{
		"name": "web2", "source": map[string]any{"type": "image", "image": "nginx:1.25"}, "port": 80,
	}, &svc2)

	base := "/orgs/" + w.orgA + "/machine-tokens"

	// Member and viewer cannot list or create machine tokens.
	memberC.must(403, "GET", base, nil, nil)
	memberC.must(403, "POST", base, map[string]any{"name": "x", "role": "member", "scopes": []string{"deploy"}, "expires_in_days": 30}, nil)
	viewerC.must(403, "GET", base, nil, nil)

	// Reject owner role.
	w.owner.must(422, "POST", base, map[string]any{"name": "bad-role", "role": "owner", "scopes": []string{"deploy"}, "expires_in_days": 30}, nil)

	// Reject missing / invalid expiry (0 or >365).
	w.owner.must(422, "POST", base, map[string]any{"name": "no-exp", "role": "member", "scopes": []string{"deploy"}}, nil)
	w.owner.must(422, "POST", base, map[string]any{"name": "long-exp", "role": "member", "scopes": []string{"deploy"}, "expires_in_days": 366}, nil)

	// Explicitly refuse all disallowed scopes.
	for _, bad := range []string{
		oauth.ScopePlatformAdmin, oauth.ScopeOrgAdmin, oauth.ScopeProjectsDelete,
		oauth.ScopeTerminal, oauth.ScopeSecretsReveal, oauth.ScopeDatabasesRead,
		oauth.ScopeDatabasesQuery, oauth.ScopeDeployApprove, oauth.ScopeAPITokensWrite,
		oauth.ScopeAccountRead,
	} {
		w.owner.must(422, "POST", base, map[string]any{
			"name": "bad-" + bad, "role": "member", "scopes": []string{bad}, "expires_in_days": 30,
		}, nil)
	}

	// Create a project-scoped member token with CIDR restriction.
	var created struct {
		Token  machineTokenView `json:"token"`
		Secret string           `json:"secret"`
	}
	res := w.owner.must(201, "POST", base, map[string]any{
		"name":            "github-ci",
		"project_id":      p1.Project.ID,
		"role":            "member",
		"scopes":          []string{"projects:read", "projects:write", "services:read", "services:write", "deploy"},
		"allow_cidrs":     []string{"203.0.113.0/24"},
		"expires_in_days": 30,
	}, &created)
	if res.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing no-store header: %q", res.header.Get("Cache-Control"))
	}
	if !strings.HasPrefix(created.Secret, "bmt_") || len(created.Secret) != 47 {
		t.Fatalf("unexpected token format: %q", created.Secret)
	}
	if strings.Contains(string(h.rawDB()), created.Secret) {
		t.Fatal("machine token secret leaked in DB")
	}

	// List never returns secret; only metadata and last4.
	lr := w.owner.must(200, "GET", base, nil, nil)
	if strings.Contains(string(lr.body), created.Secret) || !strings.Contains(string(lr.body), created.Token.TokenLast4) {
		t.Fatalf("list response unsafe or missing last4: %s", lr.body)
	}

	// Helper to send a request authenticated with the machine token from a given client IP.
	callAsToken := func(method, path string, body any, ip string) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, apiPrefix+path, rdr)
		req.RemoteAddr = "127.0.0.1:43210"
		req.Header.Set("X-Forwarded-For", ip)
		req.Header.Set("Authorization", "Bearer "+created.Secret)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.s.mux.ServeHTTP(rec, req)
		return rec
	}

	// Disallowed CIDR -> 403.
	if rec := callAsToken("GET", "/orgs/"+w.orgA+"/projects/"+p1.Project.ID, nil, "198.51.100.5"); rec.Code != 403 {
		t.Fatalf("disallowed CIDR: got %d want 403 (%s)", rec.Code, rec.Body.String())
	}

	// Allowed CIDR -> can read own project & service.
	if rec := callAsToken("GET", "/orgs/"+w.orgA+"/projects/"+p1.Project.ID, nil, "203.0.113.42"); rec.Code != 200 {
		t.Fatalf("allowed CIDR own project: got %d want 200 (%s)", rec.Code, rec.Body.String())
	}
	if rec := callAsToken("GET", "/orgs/"+w.orgA+"/services/"+svc1.ID, nil, "203.0.113.42"); rec.Code != 200 {
		t.Fatalf("own service: got %d want 200 (%s)", rec.Code, rec.Body.String())
	}

	// Project list returns ONLY p1.
	plRec := callAsToken("GET", "/orgs/"+w.orgA+"/projects", nil, "203.0.113.42")
	if plRec.Code != 200 || !strings.Contains(plRec.Body.String(), p1.Project.ID) || strings.Contains(plRec.Body.String(), p2.Project.ID) {
		t.Fatalf("project-scoped list leaked other project: %d %s", plRec.Code, plRec.Body.String())
	}

	// Accessing other project / service / env returns 404.
	if rec := callAsToken("GET", "/orgs/"+w.orgA+"/projects/"+p2.Project.ID, nil, "203.0.113.42"); rec.Code != 404 {
		t.Fatalf("other project: got %d want 404", rec.Code)
	}
	if rec := callAsToken("GET", "/orgs/"+w.orgA+"/services/"+svc2.ID, nil, "203.0.113.42"); rec.Code != 404 {
		t.Fatalf("other project service: got %d want 404", rec.Code)
	}
	if rec := callAsToken("POST", "/orgs/"+w.orgA+"/environments/"+p2.Environment.ID+"/wake", map[string]any{}, "203.0.113.42"); rec.Code != 404 {
		t.Fatalf("other project env: got %d want 404", rec.Code)
	}

	// Project-scoped token cannot create a new org-wide project.
	if rec := callAsToken("POST", "/orgs/"+w.orgA+"/projects", map[string]any{"name": "Sneaky"}, "203.0.113.42"); rec.Code != 403 {
		t.Fatalf("project-scoped token creating project: got %d want 403", rec.Code)
	}

	// Other org -> 404.
	if rec := callAsToken("GET", "/orgs/"+orgB.ID+"/projects", nil, "203.0.113.42"); rec.Code != 404 {
		t.Fatalf("other org: got %d want 404", rec.Code)
	}

	// Rejected on /account/* and /oauth/*.
	if rec := callAsToken("GET", "/account/security", nil, "203.0.113.42"); rec.Code != 403 {
		t.Fatalf("/account/security: got %d want 403", rec.Code)
	}
	if rec := callAsToken("GET", "/oauth/grants", nil, "203.0.113.42"); rec.Code != 403 {
		t.Fatalf("/oauth/grants: got %d want 403", rec.Code)
	}

	// Rejected on /mcp (wrong audience).
	mcpHandler := mcp.New(mcp.Config{
		API:      h.s.mux,
		Bearer:   h.s.mw.Bearer,
		PanelURL: func() string { return "https://panel.example.com" },
		Settings: mcp.Settings{Enabled: true},
	})
	mcpReq := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{}`))
	mcpReq.Header.Set("Authorization", "Bearer "+created.Secret)
	mcpRec := httptest.NewRecorder()
	mcpHandler.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != 401 {
		t.Fatalf("machine token on /mcp: got %d want 401 (%s)", mcpRec.Code, mcpRec.Body.String())
	}

	// Queueing a deploy attributes actor cleanly in audit & deployment.CreatedBy.
	depRec := callAsToken("POST", "/orgs/"+w.orgA+"/services/"+svc1.ID+"/deployments", map[string]any{
		"environment_id": p1.Environment.ID,
	}, "203.0.113.42")
	if depRec.Code != 201 {
		t.Fatalf("deploy via machine token: got %d want 201 (%s)", depRec.Code, depRec.Body.String())
	}
	var dep core.Deployment
	_ = json.Unmarshal(depRec.Body.Bytes(), &dep)
	if dep.CreatedBy != "token:"+created.Token.ID {
		t.Fatalf("deployment CreatedBy = %q, want token:%s", dep.CreatedBy, created.Token.ID)
	}

	// Throttled last_used_at: first use wrote t=now; 30s later should NOT overwrite; 61s later SHOULD advance.
	mtRow, err := h.db.Org(w.orgA).MachineToken(ctx, created.Token.ID)
	must(t, err)
	firstUsed := mtRow.LastUsedAt
	if !firstUsed.Equal(now) {
		t.Fatalf("first last_used_at = %v, want %v", firstUsed, now)
	}
	now = now.Add(30 * time.Second)
	if rec := callAsToken("GET", "/orgs/"+w.orgA+"/services/"+svc1.ID, nil, "203.0.113.42"); rec.Code != 200 {
		t.Fatalf("second call: %d", rec.Code)
	}
	mtRow, _ = h.db.Org(w.orgA).MachineToken(ctx, created.Token.ID)
	if !mtRow.LastUsedAt.Equal(firstUsed) {
		t.Fatalf("last_used_at should be throttled within 60s: got %v, want %v", mtRow.LastUsedAt, firstUsed)
	}
	now = now.Add(31 * time.Second)
	if rec := callAsToken("GET", "/orgs/"+w.orgA+"/services/"+svc1.ID, nil, "203.0.113.42"); rec.Code != 200 {
		t.Fatalf("third call: %d", rec.Code)
	}
	mtRow, _ = h.db.Org(w.orgA).MachineToken(ctx, created.Token.ID)
	if !mtRow.LastUsedAt.Equal(now) {
		t.Fatalf("last_used_at did not advance after 60s: got %v, want %v", mtRow.LastUsedAt, now)
	}

	// Viewer machine token cannot write even if granted services:write scope.
	var viewerTok struct {
		Token  machineTokenView `json:"token"`
		Secret string           `json:"secret"`
	}
	w.owner.must(201, "POST", base, map[string]any{
		"name": "readonly-ci", "role": "viewer", "scopes": []string{"services:read", "services:write", "deploy"}, "expires_in_days": 7,
	}, &viewerTok)
	vReq := httptest.NewRequest("POST", apiPrefix+"/orgs/"+w.orgA+"/services/"+svc1.ID+"/deployments", strings.NewReader(`{"environment_id":"`+p1.Environment.ID+`"}`))
	vReq.Header.Set("Authorization", "Bearer "+viewerTok.Secret)
	vReq.Header.Set("Content-Type", "application/json")
	vRec := httptest.NewRecorder()
	h.s.mux.ServeHTTP(vRec, vReq)
	if vRec.Code != 403 {
		t.Fatalf("viewer machine token write: got %d want 403", vRec.Code)
	}

	// Revoking token immediately causes 401 and emits machine_token.revoke audit.
	w.owner.must(204, "DELETE", base+"/"+created.Token.ID, nil, nil)
	if rec := callAsToken("GET", "/orgs/"+w.orgA+"/services/"+svc1.ID, nil, "203.0.113.42"); rec.Code != 401 {
		t.Fatalf("revoked token: got %d want 401", rec.Code)
	}

	// Expiry causes 401.
	now = now.Add(10 * 24 * time.Hour)
	expReq := httptest.NewRequest("GET", apiPrefix+"/orgs/"+w.orgA+"/services/"+svc1.ID, nil)
	expReq.Header.Set("Authorization", "Bearer "+viewerTok.Secret)
	expRec := httptest.NewRecorder()
	h.s.mux.ServeHTTP(expRec, expReq)
	if expRec.Code != 401 {
		t.Fatalf("expired token: got %d want 401", expRec.Code)
	}

	// Verify audit entries exist for create, revoke, and machine-attributed deploy.
	var audits struct {
		Items []core.AuditEntry `json:"items"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audits)
	seen := map[string]bool{}
	for _, e := range audits.Items {
		seen[e.Action] = true
		if e.Action == "deployment.create" && e.Target == "deployment:"+dep.ID && e.ActorID != "token:"+created.Token.ID {
			t.Errorf("deployment audit actor = %q, want token:%s", e.ActorID, created.Token.ID)
		}
	}
	for _, want := range []string{"machine_token.create", "machine_token.revoke", "deployment.create"} {
		if !seen[want] {
			t.Errorf("missing audit action %q", want)
		}
	}
}

func TestDeployHooksCRUDTriggerRefPolicyAndRateLimit(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	h := newHarness(t, func(d *Deps) {
		d.Clock = clock
		d.PanelOrigin = "https://panel.example.com"
	})
	w := setupWorld(t, h)
	ctx := context.Background()

	h.createUser("mem@example.com", "member password 123")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "mem@example.com", "role": "member"}, nil)
	memberC := loginClient(t, h, "mem@example.com", "member password 123")

	h.createUser("view@example.com", "viewer password 123")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "view@example.com", "role": "viewer"}, nil)
	viewerC := loginClient(t, h, "view@example.com", "viewer password 123")

	var p struct {
		Project     core.Project     `json:"project"`
		Environment core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]any{"name": "Storefront"}, &p)

	// Create a preview environment to verify Hard Rule 7 rejection.
	preview := &core.Environment{ProjectID: p.Project.ID, Kind: core.EnvPreview, Name: "pr-42", PRNumber: 42, Status: core.EnvActive}
	must(t, h.db.Org(w.orgA).CreateEnvironment(ctx, preview))

	// Create a Git service and an Image service.
	var gitSvc, imgSvc core.Service
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+p.Project.ID+"/services", map[string]any{
		"name": "api", "source": map[string]any{"type": "git", "repo_url": "https://github.com/org/api", "branch": "main"}, "port": 8080,
	}, &gitSvc)
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+p.Project.ID+"/services", map[string]any{
		"name": "worker", "source": map[string]any{"type": "image", "image": "ghcr.io/org/worker:latest"}, "port": 8080,
	}, &imgSvc)

	hookPath := "/orgs/" + w.orgA + "/services/" + gitSvc.ID + "/deploy-hooks"

	// Viewer can list deploy hooks (read-only metadata, no secrets), but cannot create or delete (P1-10).
	viewerC.must(200, "GET", hookPath, nil, nil)
	viewerC.must(403, "POST", hookPath, map[string]any{"name": "nope"}, nil)

	// Preview environment strictly refused (Hard Rule 7).
	memberC.must(422, "POST", hookPath, map[string]any{
		"name": "bad-preview", "environment_id": preview.ID,
	}, nil)

	// Create Git rebuild hook with allow_ref_override=true.
	var created struct {
		Hook  deployHookView `json:"hook"`
		Token string         `json:"token"`
		URL   string         `json:"url"`
	}
	res := memberC.must(201, "POST", hookPath, map[string]any{
		"name": "ci-prod", "mode": "rebuild", "allow_ref_override": true,
	}, &created)
	if res.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing no-store on hook create")
	}
	if !strings.HasPrefix(created.Token, "bdh_") || len(created.Token) != 47 {
		t.Fatalf("unexpected hook token: %q", created.Token)
	}
	if created.URL != "https://panel.example.com/api/v1/deploy-hooks/"+created.Token {
		t.Fatalf("unexpected hook URL: %q", created.URL)
	}
	if strings.Contains(string(h.rawDB()), created.Token) {
		t.Fatal("deploy hook token leaked in DB")
	}

	// Trigger via path token with empty body (no cookie/CSRF).
	postHook := func(path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", apiPrefix+path, strings.NewReader(body))
		req.RemoteAddr = "198.51.100.10:12345"
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.s.mux.ServeHTTP(rec, req)
		return rec
	}

	r1 := postHook("/deploy-hooks/"+created.Token, "", "")
	if r1.Code != 202 || r1.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("path trigger: status=%d cc=%q body=%s", r1.Code, r1.Header().Get("Cache-Control"), r1.Body.String())
	}
	var trigResp struct {
		DeploymentID string `json:"deployment_id"`
		Status       string `json:"status"`
	}
	_ = json.Unmarshal(r1.Body.Bytes(), &trigResp)
	dep1, err := h.db.Org(w.orgA).Deployment(ctx, trigResp.DeploymentID)
	must(t, err)
	if dep1.Trigger != "deploy_hook" || dep1.CreatedBy != "hook:"+created.Hook.ID {
		t.Fatalf("unexpected deployment metadata: trigger=%q created_by=%q", dep1.Trigger, dep1.CreatedBy)
	}

	// Trigger via Authorization: Bearer bdh_... with valid commit SHA ref override.
	sha := "abcdef0123456789abcdef0123456789abcdef01"
	r2 := postHook("/deploy-hooks", created.Token, `{"ref":"`+sha+`"}`)
	if r2.Code != 202 {
		t.Fatalf("bearer trigger with ref: got %d (%s)", r2.Code, r2.Body.String())
	}
	_ = json.Unmarshal(r2.Body.Bytes(), &trigResp)
	dep2, err := h.db.Org(w.orgA).Deployment(ctx, trigResp.DeploymentID)
	must(t, err)
	if dep2.CommitSHA != sha {
		t.Fatalf("ref override not applied: got %q want %q", dep2.CommitSHA, sha)
	}

	// Reject unknown override fields (repo/image/environment_id) and bad ref SHAs.
	if rec := postHook("/deploy-hooks", created.Token, `{"image":"evil:latest"}`); rec.Code != 422 {
		t.Fatalf("unknown field image: got %d want 422", rec.Code)
	}
	if rec := postHook("/deploy-hooks", created.Token, `{"ref":"not-a-sha!"}`); rec.Code != 422 {
		t.Fatalf("bad ref sha: got %d want 422", rec.Code)
	}

	// Release policy freeze window blocks deploy hook trigger with 409 release_frozen!
	w.owner.must(200, "PUT", "/orgs/"+w.orgA+"/projects/"+p.Project.ID+"/release-policy", map[string]any{
		"freezes": []map[string]any{{
			"name": "Black Friday", "kind": "once",
			"start": now.Add(-time.Hour).Format(time.RFC3339),
			"end":   now.Add(time.Hour).Format(time.RFC3339),
		}},
	}, nil)
	if rec := postHook("/deploy-hooks/"+created.Token, "", ""); rec.Code != 409 || !strings.Contains(rec.Body.String(), "release_frozen") {
		t.Fatalf("freeze window should block hook: got %d (%s)", rec.Code, rec.Body.String())
	}
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/projects/"+p.Project.ID+"/release-policy", nil, nil)

	// Per-hook rate limit: 10/min (already consumed 5 requests on this hook -> 5 more pass, 11th -> 429).
	for i := 0; i < 5; i++ {
		if rec := postHook("/deploy-hooks/"+created.Token, "", ""); rec.Code != 202 {
			t.Fatalf("call %d within rate limit: got %d (%s)", i, rec.Code, rec.Body.String())
		}
	}
	if rec := postHook("/deploy-hooks/"+created.Token, "", ""); rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("11th call within 1 min should be 429 with Retry-After, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Image service pull_image hook works and refuses allow_ref_override.
	imgHookPath := "/orgs/" + w.orgA + "/services/" + imgSvc.ID + "/deploy-hooks"
	memberC.must(422, "POST", imgHookPath, map[string]any{"name": "bad", "mode": "pull_image", "allow_ref_override": true}, nil)
	var imgHook struct {
		Hook  deployHookView `json:"hook"`
		Token string         `json:"token"`
	}
	memberC.must(201, "POST", imgHookPath, map[string]any{"name": "pull-prod", "mode": "pull_image"}, &imgHook)
	if rec := postHook("/deploy-hooks/"+imgHook.Token, "", ""); rec.Code != 202 {
		t.Fatalf("pull_image hook: got %d (%s)", rec.Code, rec.Body.String())
	}

	// Max 10 hooks per service enforced.
	for i := 0; i < 9; i++ {
		memberC.must(201, "POST", hookPath, map[string]any{"name": "extra"}, nil)
	}
	memberC.must(429, "POST", hookPath, map[string]any{"name": "eleventh"}, nil)

	// Delete hook invalidates token immediately.
	memberC.must(204, "DELETE", hookPath+"/"+created.Hook.ID, nil, nil)
	if rec := postHook("/deploy-hooks/"+created.Token, "", ""); rec.Code != 404 {
		t.Fatalf("deleted hook: got %d want 404", rec.Code)
	}
}

func TestDeployHookSecurityRegressions(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	var logBuf bytes.Buffer
	h := newHarness(t, func(d *Deps) {
		d.Clock = clock
		d.Logger = slog.New(slog.NewTextHandler(&logBuf, nil))
	})
	w := setupWorld(t, h)
	ctx := context.Background()

	memU := h.createUser("mem2@example.com", "member password 123")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "mem2@example.com", "role": "member"}, nil)
	memberC := loginClient(t, h, "mem2@example.com", "member password 123")

	owner2U := h.createUser("owner2@example.com", "owner2 password 123")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "owner2@example.com", "role": "owner"}, nil)
	owner2C := loginClient(t, h, "owner2@example.com", "owner2 password 123")

	var p struct {
		Project     core.Project     `json:"project"`
		Environment core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]any{"name": "PolicyProj"}, &p)
	var gitSvc core.Service
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+p.Project.ID+"/services", map[string]any{
		"name": "api", "source": map[string]any{"type": "git", "repo_url": "https://github.com/org/api", "branch": "main"}, "port": 8080,
	}, &gitSvc)

	hookPath := "/orgs/" + w.orgA + "/services/" + gitSvc.ID + "/deploy-hooks"

	// P0-2a: bmt_ token with services:write (without deploy scope) CANNOT create a deploy hook.
	var noDeployTok struct {
		Secret string `json:"secret"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/machine-tokens", map[string]any{
		"name": "write-no-deploy", "role": "member", "scopes": []string{oauth.ScopeServicesWrite, oauth.ScopeServicesRead}, "expires_in_days": 7,
	}, &noDeployTok)
	req := httptest.NewRequest("POST", apiPrefix+hookPath, strings.NewReader(`{"name":"from-ci"}`))
	req.Header.Set("Authorization", "Bearer "+noDeployTok.Secret)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.s.mux.ServeHTTP(rec, req)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), `"required_scope":"deploy"`) {
		t.Fatalf("deploy hook create without deploy scope: got %d (%s)", rec.Code, rec.Body.String())
	}

	// P0-2b: Member creates hook BEFORE policy is tightened, owner2 also creates a hook.
	var memHook, owner2Hook struct {
		Hook  deployHookView `json:"hook"`
		Token string         `json:"token"`
	}
	memberC.must(201, "POST", hookPath, map[string]any{"name": "member-hook", "mode": "rebuild"}, &memHook)
	owner2C.must(201, "POST", hookPath, map[string]any{"name": "owner2-hook", "mode": "rebuild"}, &owner2Hook)

	// Tighten release policy to deployers="owner".
	w.owner.must(200, "PUT", "/orgs/"+w.orgA+"/projects/"+p.Project.ID+"/release-policy", map[string]any{
		"deployers": "owner",
	}, nil)

	// Member can no longer create a deploy hook (403).
	memberC.must(403, "POST", hookPath, map[string]any{"name": "blocked-member"}, nil)

	postHook := func(tok string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", apiPrefix+"/deploy-hooks/"+tok, nil)
		r.RemoteAddr = "198.51.100.20:1234"
		rec := httptest.NewRecorder()
		h.s.mux.ServeHTTP(rec, r)
		return rec
	}
	// Pre-existing member-created hook is refused under Deployers=owner (403).
	if r := postHook(memHook.Token); r.Code != 403 {
		t.Fatalf("member-created hook should be refused when deployers=owner: got %d (%s)", r.Code, r.Body.String())
	}
	// Owner2-created hook succeeds while owner2 is an owner (202).
	if r := postHook(owner2Hook.Token); r.Code != 202 {
		t.Fatalf("owner2-created hook should succeed: got %d (%s)", r.Code, r.Body.String())
	}
	// Demote owner2 to member -> owner2's hook is now refused (403)!
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+owner2U.ID, map[string]string{"role": "member"}, nil)
	if r := postHook(owner2Hook.Token); r.Code != 403 {
		t.Fatalf("demoted owner's hook should be refused when deployers=owner: got %d (%s)", r.Code, r.Body.String())
	}
	_ = memU
	// Clear release policy for subsequent tests.
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/projects/"+p.Project.ID+"/release-policy", nil, nil)

	// P1-12: Switching service source to image refuses existing rebuild hook (409).
	gitSvc.Source = core.Source{Type: core.SourceImage, Image: "nginx:1.27"}
	must(t, h.db.Org(w.orgA).UpdateService(ctx, &gitSvc))
	if r := postHook(memHook.Token); r.Code != 409 {
		t.Fatalf("rebuild hook after source switch to image: got %d want 409 (%s)", r.Code, r.Body.String())
	}
	// Marking service deleting refuses both create and trigger (409).
	must(t, h.db.Org(w.orgA).MarkServiceDeleting(ctx, gitSvc.ID))
	w.owner.must(409, "POST", hookPath, map[string]any{"name": "deleting-svc"}, nil)
	if r := postHook(memHook.Token); r.Code != 409 {
		t.Fatalf("trigger hook on deleting service: got %d want 409 (%s)", r.Code, r.Body.String())
	}

	// P0-3: Plaintext bdh_ deploy hook token is NEVER logged on 5xx errors or panics.
	secretTok := "bdh_SUPERSECRETTOKENVALUE0123456789abcdefghijk"
	rctx := chi.NewRouteContext()
	rctx.RoutePatterns = []string{apiPrefix + "/deploy-hooks/{token}"}
	req500 := httptest.NewRequest("POST", apiPrefix+"/deploy-hooks/"+secretTok, nil).WithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx))
	h.s.writeError(httptest.NewRecorder(), req500, errors.New("boom"))
	// Also test fallback redaction when RoutePattern is empty (e.g. panic before match).
	panicHandler := h.s.recoverer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	}))
	panicHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", apiPrefix+"/deploy-hooks/"+secretTok, nil))
	if strings.Contains(logBuf.String(), secretTok) {
		t.Fatalf("Hard Rule 3 violation: deploy hook token leaked into logs:\n%s", logBuf.String())
	}
}

func TestProjectScopedMachineTokenBlocksCrossProjectLinksAndOrgReads(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	h := newHarness(t, func(d *Deps) { d.Clock = func() time.Time { return now } })
	w := setupWorld(t, h)
	ctx := context.Background()

	// Create two projects: proj1 (with a DB service) and proj2 (with an app service).
	var p1, p2 struct {
		Project     core.Project     `json:"project"`
		Environment core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]any{"name": "ProjAlpha"}, &p1)
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]any{"name": "ProjBeta"}, &p2)

	db1 := &core.Service{
		ProjectID: p1.Project.ID, Slug: "pg1", Name: "pg1",
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"},
	}
	db1.Defaults()
	must(t, h.db.Org(w.orgA).CreateService(ctx, db1))

	var svc2 core.Service
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+p2.Project.ID+"/services", map[string]any{
		"name": "beta-app", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80,
	}, &svc2)

	// Mint a project-scoped machine token for proj1 with broad allowed scopes.
	var tok struct {
		Secret string `json:"secret"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/machine-tokens", map[string]any{
		"name":       "proj1-ci",
		"project_id": p1.Project.ID,
		"role":       "member",
		"scopes": []string{
			oauth.ScopeOrgRead, oauth.ScopeProjectsRead, oauth.ScopeServicesRead,
			oauth.ScopeServicesWrite, oauth.ScopeVariablesRead, oauth.ScopeDeploy,
		},
		"expires_in_days": 7,
	}, &tok)

	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, apiPrefix+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok.Secret)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.s.mux.ServeHTTP(rec, req)
		return rec
	}

	// P0-4: Cross-project DB link/unlink returns 404 (not 503/200), org-share returns 403.
	if r := call("PUT", "/orgs/"+w.orgA+"/services/"+db1.ID+"/org-share", `{"shared":true}`); r.Code != 403 {
		t.Fatalf("project-scoped org-share: got %d want 403 (%s)", r.Code, r.Body.String())
	}
	// Wire a real databases.Manager so addLink/deleteLink reach the os.Service guard (and would
	// otherwise have linked across projects).
	h.s.d.P2.Databases = &databases.Manager{Store: h.db}
	if r := call("POST", "/orgs/"+w.orgA+"/services/"+db1.ID+"/links", `{"service_id":"`+svc2.ID+`"}`); r.Code != 404 {
		t.Fatalf("project-scoped cross-project addLink: got %d want 404 (%s)", r.Code, r.Body.String())
	}
	if r := call("DELETE", "/orgs/"+w.orgA+"/services/"+db1.ID+"/links/"+svc2.ID, ""); r.Code != 404 {
		t.Fatalf("project-scoped cross-project deleteLink: got %d want 404 (%s)", r.Code, r.Body.String())
	}

	// P1-13: Org-wide metadata reads are blocked (403) for project-scoped tokens.
	for _, path := range []string{
		"/orgs/" + w.orgA + "/backup-target",
		"/orgs/" + w.orgA + "/org-variables",
		"/orgs/" + w.orgA + "/shared-databases",
		"/orgs/" + w.orgA + "/uptime/monitors",
		"/orgs/" + w.orgA + "/alerts/incidents",
		"/orgs/" + w.orgA + "/status-pages",
		"/orgs/" + w.orgA + "/members",
		"/orgs/" + w.orgA + "/approvals",
	} {
		if r := call("GET", path, ""); r.Code != 403 {
			t.Fatalf("project-scoped GET %s: got %d want 403 (%s)", path, r.Code, r.Body.String())
		}
	}
	for projectID, want := range map[string]int{p1.Project.ID: 200, p2.Project.ID: 404} {
		if r := call("GET", "/orgs/"+w.orgA+"/projects/"+projectID+"/backup-settings", ""); r.Code != want {
			t.Fatalf("backup settings for project %s: got %d, want %d", projectID, r.Code, want)
		}
	}
	// Still allowed to read its own project list (filtered to p1 only).
	if r := call("GET", "/orgs/"+w.orgA+"/projects", ""); r.Code != 200 || strings.Contains(r.Body.String(), p2.Project.ID) {
		t.Fatalf("project-scoped GET /projects: got %d (%s)", r.Code, r.Body.String())
	}
}
