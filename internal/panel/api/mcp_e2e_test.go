package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/mcp"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

type mcpEnv struct {
	h         *harness
	w         *world
	srv       *httptest.Server
	op        *httptest.Server
	userID    string
	sawCookie atomic.Bool
}

func newMCPEnv(t *testing.T, settings mcp.Settings) *mcpEnv {
	t.Helper()
	h, op := oauthHarness(t)
	e := &mcpEnv{h: h, w: setupWorld(t, h), op: op}
	var me meWithGrant
	e.w.owner.must(200, "GET", "/me", nil, &me)
	e.userID = me.User.ID
	routes := h.s.routes()
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			e.sawCookie.Store(true)
		}
		routes.ServeHTTP(w, r)
	})
	settings.Enabled = true
	m := mcp.New(mcp.Config{API: api, Bearer: h.s.d.OAuth, PanelURL: func() string { return op.URL }, Version: "test", Settings: settings})
	mux := http.NewServeMux()
	mux.Handle(mcp.Path, m)
	mux.Handle(mcp.MetadataPath+mcp.Path, m.MetadataHandler())
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	return e
}

type headerRT struct {
	h    http.Header
	next http.RoundTripper
}

func (rt headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	maps.Copy(r.Header, rt.h)
	return rt.next.RoundTrip(r)
}

func (e *mcpEnv) connect(t *testing.T, token, query string) *sdk.ClientSession {
	t.Helper()
	hdr := http.Header{"Authorization": {"Bearer " + token}}
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: e.srv.URL + mcp.Path + query,
		HTTPClient: &http.Client{Transport: headerRT{hdr, http.DefaultTransport}}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func callTool(t *testing.T, s *sdk.ClientSession, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	res, err := s.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*sdk.TextContent); ok {
			text = tc.Text
		}
	}
	var out map[string]any
	if res.StructuredContent != nil {
		b, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(b, &out)
	}
	return out, text, res.IsError
}

func TestMCPEndToEnd(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	w := e.w
	scopes := []string{oauth.ScopeAccountRead, oauth.ScopeProjectsRead, oauth.ScopeProjectsWrite, oauth.ScopeServicesRead,
		oauth.ScopeLogsRead, oauth.ScopeDeploy}
	tok, grant := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{w.orgA}, scopes)
	s := e.connect(t, tok, "")

	tools, err := s.ListTools(t.Context(), nil)
	must(t, err)
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "berth_context,berth_deploy,berth_diagnose,berth_logs,berth_overview,berth_publish_static,berth_read,berth_search,berth_write" {
		t.Fatalf("tools %v", names)
	}

	ctxOut, _, isErr := callTool(t, s, "berth_context", nil)
	data, _ := ctxOut["data"].(map[string]any)
	g, _ := data["grant"].(map[string]any)
	if isErr || data["signed_in"] != true || g["id"] != grant || g["resource"] != store.OAuthResourceMCP {
		t.Fatalf("context %v", ctxOut)
	}
	if id, _ := data["id"].(string); !strings.HasPrefix(id, "user:"+e.userID+"@") {
		t.Fatalf("identity %v", data["id"])
	}

	if out, _, isErr := callTool(t, s, "berth_search", map[string]any{"query": "project list"}); isErr || out["data"] == nil {
		t.Fatalf("search %v", out)
	}

	out, text, isErr := callTool(t, s, "berth_read", map[string]any{"command": "project list", "args": map[string]any{"org": w.orgA}})
	if isErr || !strings.Contains(text, w.project) {
		t.Fatalf("project list: %v %s", out, text)
	}
	// A batch: one good call, one in an org the grant does not cover.
	out, text, isErr = callTool(t, s, "berth_read", map[string]any{"calls": []any{
		map[string]any{"command": "project get", "args": map[string]any{"org": w.orgA, "project": w.project}},
		map[string]any{"command": "project list", "args": map[string]any{"org": "org_other"}},
	}})
	if isErr || !strings.Contains(text, w.project) || !strings.Contains(text, `"error"`) {
		t.Fatalf("batch: %s", text)
	}

	// Outside the grant's orgs the answer is what /api/v1 gives the CLI.
	_, text, isErr = callTool(t, s, "berth_read", map[string]any{"command": "project list", "args": map[string]any{"org": "org_other"}})
	cliTok, _ := mintGrantToken(t, e.h, e.userID, "", []string{w.orgA}, scopes)
	c := e.h.client()
	c.bearer, c.noCSRF = cliTok, true
	r := c.do("GET", "/orgs/org_other/projects", nil)
	if !isErr || !strings.Contains(text, "HTTP "+itoa(r.status)) {
		t.Fatalf("other org via MCP %q, via API %d", text, r.status)
	}

	// A change goes through berth_write and is audited without its values.
	_, text, isErr = callTool(t, s, "berth_write", map[string]any{"command": "project create", "args": map[string]any{"org": w.orgA, "name": "Secret Codename"}})
	if isErr {
		t.Fatalf("project create: %s", text)
	}
	if _, text, isErr := callTool(t, s, "berth_read", map[string]any{"command": "project create", "args": map[string]any{"org": w.orgA, "name": "x"}}); !isErr || !strings.Contains(text, "berth_write") {
		t.Fatalf("write through read: %s", text)
	}
	entries, err := e.h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	found := false
	for _, en := range entries {
		if en.Action != "mcp.tool_called" {
			continue
		}
		found = true
		if strings.Contains(en.Meta, "Secret Codename") || !strings.Contains(en.Meta, `"command":"project create"`) ||
			!strings.Contains(en.Meta, grant) || !strings.Contains(en.Meta, `"tool":"berth_write"`) {
			t.Fatalf("audit meta %s", en.Meta)
		}
	}
	if !found {
		t.Fatal("no mcp.tool_called audit")
	}

	// Bounded logs.
	_, text, isErr = callTool(t, s, "berth_logs", map[string]any{"org": w.orgA, "service": w.svc, "env": w.prod, "tail": 10})
	if isErr || !strings.Contains(text, "hello from "+w.svc) {
		t.Fatalf("logs: %s", text)
	}

	// berth_deploy queues a deployment and follows its stream (dispatched as SSE) to the end.
	go func() {
		for range 400 {
			e.h.deploys.mu.Lock()
			var ch chan core.DeployUpdate
			for k, c := range e.h.deploys.subs {
				if strings.HasPrefix(k, w.orgA+"/") {
					ch = c
				}
			}
			e.h.deploys.mu.Unlock()
			if ch != nil {
				ch <- core.DeployUpdate{BuildLog: []byte("step 1/2\nstep 2/2\n")}
				ch <- core.DeployUpdate{Status: core.DeployLive}
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	out, text, isErr = callTool(t, s, "berth_deploy", map[string]any{"org": w.orgA, "service": w.svc, "env": w.prod, "timeout_seconds": 20})
	if d, _ := out["data"].(map[string]any); isErr || d["outcome"] != "live" || !strings.Contains(text, "step 2/2") {
		t.Fatalf("deploy: %s", text)
	}

	// Remote never offers terminals or platform administration, high-risk or not.
	s2 := e.connect(t, tok, "?high_risk=1")
	if _, text, isErr := callTool(t, s2, "berth_read", map[string]any{"command": "node list"}); !isErr || !strings.Contains(text, "not available over remote MCP") {
		t.Fatalf("node list: %s", text)
	}
	if e.sawCookie.Load() {
		t.Fatal("an internal request carried a cookie")
	}

	// A CLI token works on /mcp; a revoked grant stops at once.
	sc := e.connect(t, cliTok, "")
	if _, text, isErr := callTool(t, sc, "berth_read", map[string]any{"command": "project list", "args": map[string]any{"org": w.orgA}}); isErr {
		t.Fatalf("cli token: %s", text)
	}
	must(t, e.h.db.System().RevokeOAuthGrant(t.Context(), e.userID, grant, e.h.s.now()))
	if res := e.post(t, tok, nil, toolsCall("berth_context", nil)); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked grant: %d", res.StatusCode)
	}
}

func toolsCall(name string, args map[string]any) []byte {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	return b
}

func (e *mcpEnv) post(t *testing.T, token string, hdr http.Header, body []byte) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+mcp.Path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	maps.Copy(req.Header, hdr)
	res, err := http.DefaultClient.Do(req)
	must(t, err)
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func TestMCPAuthAndCORS(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{RateLimit: 3})
	tok, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{e.w.orgA}, []string{oauth.ScopeAccountRead})
	cookie := e.w.owner.hc.Jar.Cookies(mustURL(e.h.srv.URL))
	var jar []string
	for _, ck := range cookie {
		jar = append(jar, ck.Name+"="+ck.Value)
	}
	cookieHdr := http.Header{"Cookie": {strings.Join(jar, "; ")}, "Origin": {"https://evil.example"}}

	// No bearer: 401 with where to sign in, whatever cookies come along.
	res := e.post(t, "", cookieHdr, toolsCall("berth_context", nil))
	if res.StatusCode != http.StatusUnauthorized || !strings.Contains(res.Header.Get("WWW-Authenticate"), `resource_metadata="`) {
		t.Fatalf("cookie only: %d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
	if res.Header.Get("Access-Control-Allow-Origin") != "*" || res.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("cors on 401: %v", res.Header)
	}
	if res := e.post(t, "bto_nope", nil, toolsCall("berth_context", nil)); res.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(res.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("bad token: %d", res.StatusCode)
	}

	// Any origin with a bearer works; the cookie is ignored and never forwarded.
	res = e.post(t, tok, cookieHdr, toolsCall("berth_context", nil))
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `\"signed_in\":true`) && !strings.Contains(string(body), `"signed_in":true`) {
		t.Fatalf("evil origin with bearer: %d %s", res.StatusCode, body)
	}
	if res.Header.Get("Access-Control-Allow-Origin") != "*" || res.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("cors: %v", res.Header)
	}
	if e.sawCookie.Load() {
		t.Fatal("cookie forwarded")
	}

	// Preflight.
	req, _ := http.NewRequest(http.MethodOptions, e.srv.URL+mcp.Path, nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization, content-type, mcp-protocol-version")
	pre, err := http.DefaultClient.Do(req)
	must(t, err)
	pre.Body.Close()
	allow := strings.ToLower(pre.Header.Get("Access-Control-Allow-Headers"))
	if pre.StatusCode != http.StatusNoContent || !strings.Contains(allow, "authorization") || !strings.Contains(allow, "mcp-protocol-version") ||
		!strings.Contains(pre.Header.Get("Access-Control-Expose-Headers"), "WWW-Authenticate") {
		t.Fatalf("preflight %d %v", pre.StatusCode, pre.Header)
	}

	// Rate limit: three calls a minute here (one used above).
	e.post(t, tok, nil, toolsCall("berth_context", nil))
	e.post(t, tok, nil, toolsCall("berth_context", nil))
	res = e.post(t, tok, nil, toolsCall("berth_context", nil))
	body, _ = io.ReadAll(res.Body)
	if !strings.Contains(string(body), "too many tool calls") {
		t.Fatalf("rate limit: %s", body)
	}

	// Protected resource metadata follows the panel URL.
	mres, err := http.Get(e.srv.URL + mcp.MetadataPath + mcp.Path)
	must(t, err)
	var meta struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		Scopes               []string `json:"scopes_supported"`
	}
	json.NewDecoder(mres.Body).Decode(&meta)
	mres.Body.Close()
	base := strings.TrimSuffix(e.h.s.d.OAuth.(*oauth.Service).Issuer(), oauth.Path)
	if meta.Resource != base+"/mcp" || len(meta.AuthorizationServers) != 1 || meta.AuthorizationServers[0] != base+oauth.Path ||
		slices.Contains(meta.Scopes, oauth.ScopeTerminal) || slices.Contains(meta.Scopes, oauth.ScopePlatformAdmin) {
		t.Fatalf("metadata %+v", meta)
	}
}

func TestMCPScopeChallenge(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{ScopeChallenge: true})
	tok, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{e.w.orgA}, []string{oauth.ScopeAccountRead})
	res := e.post(t, tok, nil, toolsCall("berth_read", map[string]any{"command": "project list", "args": map[string]any{"org": e.w.orgA}}))
	h := res.Header.Get("WWW-Authenticate")
	if res.StatusCode != http.StatusForbidden || !strings.Contains(h, `error="insufficient_scope"`) || !strings.Contains(h, `scope="account:read projects:read"`) {
		t.Fatalf("challenge: %d %q", res.StatusCode, h)
	}
	// With the scope the same call succeeds.
	ok, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{e.w.orgA}, []string{oauth.ScopeAccountRead, oauth.ScopeProjectsRead})
	if res := e.post(t, ok, nil, toolsCall("berth_read", map[string]any{"command": "project list", "args": map[string]any{"org": e.w.orgA}})); res.StatusCode != http.StatusOK {
		t.Fatalf("with scope: %d", res.StatusCode)
	}
}

func TestMCPHighRiskAudit(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	tok, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{e.w.orgA},
		[]string{oauth.ScopeAccountRead, oauth.ScopeVariablesRead, oauth.ScopeSecretsReveal})
	// A reveal answers with nothing but the secret: MCP refuses it before the API, even with
	// high_risk=1 and the scope (CLAUDE.md hard rule 3), so no use is recorded either.
	for _, q := range []string{"?high_risk=1", ""} {
		s := e.connect(t, tok, q)
		_, text, isErr := callTool(t, s, "berth_write", map[string]any{"command": "variable reveal",
			"args": map[string]any{"org": e.w.orgA, "env": e.w.prod, "variable": e.w.variable}})
		if !isErr || !strings.Contains(text, "secret value") || strings.Contains(text, secretA) {
			t.Fatalf("reveal %q: %s", q, text)
		}
	}
	entries, err := e.h.db.Org(e.w.orgA).AuditLog(t.Context(), 100, store.AuditCursor{})
	must(t, err)
	for _, en := range entries {
		if en.Action == "oauth.scope_used" || en.Action == "variable.revealed" {
			t.Fatalf("a refused reveal reached the API: %s %s", en.Action, en.Meta)
		}
	}
}

// Pause and resume are catalog commands, so both MCP surfaces reach them through berth_write
// with the caller's own scopes; a paused service's refusals come back with their code.
func TestMCPPauseAndResume(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	w := e.w
	p := &fakePauser{st: e.h.db}
	e.h.s.d.Pauser = p
	stored := func() *core.Service {
		t.Helper()
		svc, err := e.h.db.Org(w.orgA).Service(context.Background(), w.svc)
		must(t, err)
		return svc
	}
	args := map[string]any{"org": w.orgA, "service": w.svc}

	// Without the deploy scope nothing is paused.
	ro, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{w.orgA}, []string{oauth.ScopeAccountRead, oauth.ScopeServicesRead})
	if _, text, isErr := callTool(t, e.connect(t, ro, ""), "berth_write", map[string]any{"command": "service pause", "args": args}); !isErr || !strings.Contains(text, oauth.ScopeDeploy) {
		t.Fatalf("pause without the deploy scope: %s", text)
	}
	if len(p.snapshot()) != 0 || stored().Paused {
		t.Fatal("a call without the scope reached the orchestrator")
	}

	tok, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{w.orgA}, []string{oauth.ScopeAccountRead, oauth.ScopeServicesRead, oauth.ScopeDeploy})
	s := e.connect(t, tok, "")
	if _, text, isErr := callTool(t, s, "berth_search", map[string]any{"query": "pause service"}); isErr || !strings.Contains(text, `"service pause"`) {
		t.Fatalf("search: %.400s", text)
	}
	if _, text, isErr := callTool(t, s, "berth_read", map[string]any{"command": "service pause", "args": args}); !isErr || !strings.Contains(text, "berth_write") {
		t.Fatalf("pause through berth_read: %s", text)
	}
	if _, text, isErr := callTool(t, s, "berth_write", map[string]any{"command": "service pause", "args": args}); isErr || !strings.Contains(text, `"paused":true`) {
		t.Fatalf("pause: %s", text)
	}
	if !stored().Paused {
		t.Fatal("not paused in the store")
	}
	if _, text, isErr := callTool(t, s, "berth_read", map[string]any{"command": "service get", "args": args}); isErr || !strings.Contains(text, `"paused":true`) {
		t.Fatalf("service get: %s", text)
	}
	scale := map[string]any{"org": w.orgA, "service": w.svc, "replicas": 2}
	if _, text, isErr := callTool(t, s, "berth_write", map[string]any{"command": "service scale-now", "args": scale}); !isErr || !strings.Contains(text, "service_paused") {
		t.Fatalf("scale while paused: %s", text)
	}
	if _, text, isErr := callTool(t, s, "berth_write", map[string]any{"command": "service resume", "args": args}); isErr || !strings.Contains(text, `"paused":false`) || !strings.Contains(text, `"trigger":"resume"`) {
		t.Fatalf("resume: %s", text)
	}
	if stored().Paused {
		t.Fatal("still paused in the store")
	}
	if _, text, isErr := callTool(t, s, "berth_write", map[string]any{"command": "service resume", "args": args}); !isErr || !strings.Contains(text, "not paused") {
		t.Fatalf("second resume: %s", text)
	}
}
