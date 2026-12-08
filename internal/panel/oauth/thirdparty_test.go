package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func withDCR(c *Config) { c.DCR = true }

func (h *harness) postJSON(path string, body any) (int, map[string]any, http.Header) {
	h.t.Helper()
	b, _ := json.Marshal(body)
	res, err := http.Post(h.srv.URL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	out := map[string]any{}
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out, res.Header
}

func (h *harness) getJSON(path string) (int, map[string]any, http.Header) {
	h.t.Helper()
	res, err := http.Get(h.srv.URL + path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	out := map[string]any{}
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out, res.Header
}

// startBrowser begins an authorization-code sign-in and returns where op sent the browser.
func (h *harness) startBrowser(clientID, redirect string, extra url.Values) (loc *url.URL, verifier string) {
	h.t.Helper()
	verifier, challenge := pkce()
	q := url.Values{"client_id": {clientID}, "response_type": {"code"}, "redirect_uri": {redirect}, "state": {"st"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	maps.Copy(q, extra)
	res := h.authorize(q)
	loc, _ = url.Parse(res.Header.Get("Location"))
	return loc, verifier
}

// finishBrowser follows an approval back to the client and exchanges the code.
func (h *harness) finishBrowser(a *Approved, clientID, redirect, verifier string, extra url.Values) (int, map[string]any) {
	h.t.Helper()
	res, err := noRedirect.Get(a.Redirect)
	if err != nil {
		h.t.Fatal(err)
	}
	res.Body.Close()
	back, _ := url.Parse(res.Header.Get("Location"))
	if !strings.HasPrefix(back.String(), redirect) || back.Query().Get("code") == "" {
		h.t.Fatalf("callback %v", back)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {redirect},
		"client_id": {clientID}, "code_verifier": {verifier}}
	maps.Copy(form, extra)
	return h.post(Path+"/token", form)
}

func TestAuthorizationServerMetadata(t *testing.T) {
	for _, dcr := range []bool{true, false} {
		h := newHarness(t, func(c *Config) { c.DCR = dcr })
		mux := http.NewServeMux()
		mux.Handle(ASMetadataPath, h.svc.MetadataHandler())
		mux.Handle(Path+"/", h.svc.Handler())
		h.srv.Config.Handler = mux

		for _, path := range []string{ASMetadataPath, Path + "/.well-known/openid-configuration"} {
			code, doc, hdr := h.getJSON(path)
			if code != http.StatusOK || doc["issuer"] != h.srv.URL+Path || doc["client_id_metadata_document_supported"] != true {
				t.Fatalf("%s: %d %v", path, code, doc)
			}
			if m, _ := doc["code_challenge_methods_supported"].([]any); len(m) != 1 || m[0] != "S256" {
				t.Fatalf("%s: pkce methods %v", path, m)
			}
			if _, ok := doc["registration_endpoint"]; ok != dcr || (dcr && doc["registration_endpoint"] != h.srv.URL+Path+RegisterPath) {
				t.Fatalf("%s dcr=%v: registration_endpoint %v", path, dcr, doc["registration_endpoint"])
			}
			if hdr.Get("Access-Control-Allow-Origin") != "*" || hdr.Get("Access-Control-Allow-Credentials") != "" {
				t.Fatalf("%s: CORS %v", path, hdr)
			}
		}
	}

	// The metadata follows the panel to a new domain.
	h := newHarness(t)
	h.srv.Config.Handler = h.svc.MetadataHandler()
	h.panel.Store("https://panel.example")
	if _, doc, _ := h.getJSON(ASMetadataPath); doc["issuer"] != "https://panel.example"+Path ||
		doc["token_endpoint"] != "https://panel.example"+Path+"/token" {
		t.Fatalf("after a move: %v", doc)
	}
}

func TestRegister(t *testing.T) {
	h := newHarness(t, withDCR)
	ok := map[string]any{"client_name": "Claude Code\x07", "redirect_uris": []string{"http://localhost:5555/callback"},
		"grant_types": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_method": "none",
		"client_uri": "javascript:alert(1)"}
	code, out, hdr := h.postJSON(Path+RegisterPath, ok)
	id, _ := out["client_id"].(string)
	if code != http.StatusCreated || !strings.HasPrefix(id, RegisteredPrefix) || out["client_secret"] != nil ||
		out["token_endpoint_auth_method"] != "none" || out["client_name"] != "Claude Code" || out["client_uri"] != nil {
		t.Fatalf("register: %d %v", code, out)
	}
	if hdr.Get("Cache-Control") != "no-store" || hdr.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("register headers %v", hdr)
	}
	info := h.svc.ClientInfo(context.Background(), id)
	if info.Kind != ClientRegistered || info.Verified || info.Name != "Claude Code" {
		t.Fatalf("client info %+v", info)
	}

	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"no redirect", map[string]any{"client_name": "x"}, "invalid_redirect_uri"},
		{"http on a public host", map[string]any{"redirect_uris": []string{"http://evil.example/cb"}}, "invalid_redirect_uri"},
		{"custom scheme", map[string]any{"redirect_uris": []string{"cursor://callback"}}, "invalid_redirect_uri"},
		{"fragment", map[string]any{"redirect_uris": []string{"https://a.example/cb#x"}}, "invalid_redirect_uri"},
		{"credentials", map[string]any{"redirect_uris": []string{"https://u:p@a.example/cb"}}, "invalid_redirect_uri"},
		{"confidential", map[string]any{"redirect_uris": []string{"https://a.example/cb"}, "token_endpoint_auth_method": "client_secret_basic"}, "invalid_client_metadata"},
		{"client credentials", map[string]any{"redirect_uris": []string{"https://a.example/cb"}, "grant_types": []string{"client_credentials"}}, "invalid_client_metadata"},
		{"implicit", map[string]any{"redirect_uris": []string{"https://a.example/cb"}, "response_types": []string{"token"}}, "invalid_client_metadata"},
	} {
		if code, out, _ := h.postJSON(Path+RegisterPath, tc.body); code != http.StatusBadRequest || out["error"] != tc.want {
			t.Fatalf("%s: %d %v", tc.name, code, out)
		}
	}

	// 1 + 8 above; the 10th is the last one this address gets this hour.
	if code, _, _ := h.postJSON(Path+RegisterPath, ok); code != http.StatusCreated {
		t.Fatalf("10th: %d", code)
	}
	if code, _, hdr := h.postJSON(Path+RegisterPath, ok); code != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" {
		t.Fatalf("11th: %d", code)
	}
	h.clk.add(registerWindow)
	if code, _, _ := h.postJSON(Path+RegisterPath, ok); code != http.StatusCreated {
		t.Fatalf("next hour: %d", code)
	}

	off := newHarness(t)
	if code, out, _ := off.postJSON(Path+RegisterPath, ok); code != http.StatusNotFound {
		t.Fatalf("registration off: %d %v", code, out)
	}
}

func TestThirdPartyClientFlow(t *testing.T) {
	h := newHarness(t, withDCR)
	ctx := context.Background()
	redirect := "http://localhost:5555/callback"
	_, reg, _ := h.postJSON(Path+RegisterPath, map[string]any{"client_name": "Agent", "redirect_uris": []string{redirect}})
	id := reg["client_id"].(string)
	resource := url.Values{"resource": {h.srv.URL + "/mcp"}}

	// Without resource=<panel>/mcp the client is sent back with invalid_target.
	loc, _ := h.startBrowser(id, redirect, nil)
	if !strings.HasPrefix(loc.String(), redirect) || loc.Query().Get("error") != "invalid_target" {
		t.Fatalf("no resource: %v", loc)
	}
	loc, _ = h.startBrowser(id, redirect, url.Values{"resource": {h.srv.URL + "/api/v1"}})
	if loc.Query().Get("error") != "invalid_target" {
		t.Fatalf("other resource: %v", loc)
	}
	// A redirect URI that was not registered is never followed.
	if loc, _ := h.startBrowser(id, "https://evil.example/cb", resource); loc != nil && strings.HasPrefix(loc.String(), "https://evil.example") {
		t.Fatal("redirected to an unregistered URI")
	}
	// Only the CLI uses the device flow.
	if code, body := h.post(Path+"/device_authorization", url.Values{"client_id": {id}, "scope": {"openid projects:read"}}); code == http.StatusOK {
		t.Fatalf("device flow for a third party: %v", body)
	}

	// No scope at all: the MCP defaults are asked for, with a refresh token.
	loc, verifier := h.startBrowser(id, redirect, resource)
	if loc.Path != ConsentPath {
		t.Fatalf("login redirect %v", loc)
	}
	reqID := loc.Query().Get("request")
	p, err := h.svc.Pending(reqID)
	if err != nil || p.Resource != store.OAuthResourceMCP || p.RedirectURI != redirect || !slices.Equal(p.Scopes, MCPDefaultScopes()) {
		t.Fatalf("pending %+v %v", p, err)
	}

	approve := func(scopes []string, ttl time.Duration) (*Approved, error) {
		return h.svc.Approve(ctx, reqID, Approval{UserID: h.user.ID, OrgIDs: []string{h.orgID}, Scopes: scopes, HighRiskTTL: ttl})
	}
	var in *InputError
	for _, bad := range [][]string{{"terminal"}, {"platform:admin"}, {"projects:read", "terminal"}} {
		if _, err := approve(bad, 0); !errors.As(err, &in) || in.Field != "scopes" {
			t.Fatalf("%v granted to a third party: %v", bad, err)
		}
	}
	if _, err := approve([]string{"secrets:reveal"}, 7*24*time.Hour); !errors.As(err, &in) || in.Field != "high_risk_ttl" {
		t.Fatalf("a week of secrets:reveal: %v", err)
	}
	a, err := approve([]string{"projects:read", "secrets:reveal"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	g := a.Grant
	if g.ClientID != id || g.Resource != store.OAuthResourceMCP || g.DeviceName != "Agent" || !g.HighRiskExpiresAt.Equal(h.clk.now().Add(24*time.Hour)) {
		t.Fatalf("grant %+v", g)
	}

	code, tok := h.finishBrowser(a, id, redirect, verifier, resource)
	if code != http.StatusOK || tok["refresh_token"] == nil {
		t.Fatalf("exchange: %d %v", code, tok)
	}
	b, err := h.svc.AuthenticateBearer(ctx, tok["access_token"].(string))
	if err != nil || b.ClientID != id || b.Resource != store.OAuthResourceMCP {
		t.Fatalf("bearer %+v %v", b, err)
	}

	refresh := func(token string, extra url.Values) (int, map[string]any) {
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "client_id": {id}}
		maps.Copy(form, extra)
		return h.post(Path+"/token", form)
	}
	// Refresh cannot move the grant to another resource...
	if code, body := refresh(tok["refresh_token"].(string), url.Values{"resource": {h.srv.URL}}); code == http.StatusOK || body["error"] != "invalid_target" {
		t.Fatalf("refresh to another resource: %d %v", code, body)
	}
	// ...and keeps it on /mcp with or without the parameter. (The failed attempt did not
	// spend the refresh token: the resource is checked before rotation.)
	code, tok = refresh(tok["refresh_token"].(string), resource)
	if code != http.StatusOK {
		t.Fatalf("refresh: %d %v", code, tok)
	}
	code, tok = refresh(tok["refresh_token"].(string), nil)
	if code != http.StatusOK {
		t.Fatalf("refresh without resource: %d %v", code, tok)
	}
	if b, err := h.svc.AuthenticateBearer(ctx, tok["access_token"].(string)); err != nil || b.Resource != store.OAuthResourceMCP || b.GrantID != g.ID {
		t.Fatalf("bearer after refresh %+v %v", b, err)
	}
	// The high-risk scope ends after a day; the rest keeps working.
	h.clk.add(24 * time.Hour)
	code, tok = refresh(tok["refresh_token"].(string), nil)
	if b, err := h.svc.AuthenticateBearer(ctx, tok["access_token"].(string)); code != http.StatusOK || err != nil || !slices.Equal(b.Scopes, []string{"projects:read"}) {
		t.Fatalf("after a day: %d %+v %v", code, b, err)
	}
	// Registered clients are kept while used.
	c, err := h.db.System().OAuthClient(ctx, id)
	if err != nil || c.LastUsedAt.IsZero() {
		t.Fatalf("client after use %+v %v", c, err)
	}
}

func TestCLIResource(t *testing.T) {
	h := newHarness(t)
	redirect := "http://127.0.0.1:53682/callback"
	scope := url.Values{"scope": {"openid offline_access deploy"}}
	// The CLI may still ask for a general grant, or bind one to /mcp; nothing else.
	loc, _ := h.startBrowser(ClientID, redirect, scope)
	if p, err := h.svc.Pending(loc.Query().Get("request")); err != nil || p.Resource != "" {
		t.Fatalf("general: %+v %v", p, err)
	}
	scope.Set("resource", h.srv.URL+"/mcp/")
	loc, _ = h.startBrowser(ClientID, redirect, scope)
	if p, err := h.svc.Pending(loc.Query().Get("request")); err != nil || p.Resource != store.OAuthResourceMCP {
		t.Fatalf("mcp: %+v %v", p, err)
	}
	scope.Set("resource", "https://other.example/mcp")
	if loc, _ := h.startBrowser(ClientID, redirect, scope); loc.Query().Get("error") != "invalid_target" {
		t.Fatalf("foreign resource: %v", loc)
	}
	scope["resource"] = []string{h.srv.URL + "/mcp", h.srv.URL + "/mcp"}
	if loc, _ := h.startBrowser(ClientID, redirect, scope); loc.Query().Get("error") != "invalid_target" {
		t.Fatalf("two resources: %v", loc)
	}
}

// metadataServer serves a client metadata document over TLS on loopback.
type metadataServer struct {
	srv     *httptest.Server
	fetches atomic.Int32
	doc     atomic.Value // func(id string) (body []byte, cacheControl string, status int)
}

func newMetadataServer(t *testing.T) *metadataServer {
	m := &metadataServer{}
	m.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.fetches.Add(1)
		body, cc, status := m.doc.Load().(func(string) ([]byte, string, int))(m.srv.URL + r.URL.Path)
		if cc != "" {
			w.Header().Set("Cache-Control", cc)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
	}))
	t.Cleanup(m.srv.Close)
	m.serve(func(id string) map[string]any {
		return map[string]any{"client_id": id, "client_name": "Doc Agent", "redirect_uris": []string{"https://agent.example/cb", "http://127.0.0.1/cb"},
			"grant_types": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_method": "none"}
	}, "max-age=600", http.StatusOK)
	return m
}

func (m *metadataServer) serve(doc func(id string) map[string]any, cc string, status int) {
	m.doc.Store(func(id string) ([]byte, string, int) {
		b, _ := json.Marshal(doc(id))
		return b, cc, status
	})
}

func TestMetadataDocumentClient(t *testing.T) {
	m := newMetadataServer(t)
	h := newHarness(t, func(c *Config) { c.MetadataClient = m.srv.Client() })
	ctx := context.Background()
	id := m.srv.URL + "/client.json"
	resource := url.Values{"resource": {h.srv.URL + "/mcp"}}

	loc, verifier := h.startBrowser(id, "https://agent.example/cb", resource)
	if loc.Path != ConsentPath {
		t.Fatalf("login redirect %v", loc)
	}
	info := h.svc.ClientInfo(ctx, id)
	if info.Kind != ClientMetadata || !info.Verified || info.Name != "Doc Agent" || info.Host != strings.TrimPrefix(m.srv.URL, "https://") {
		t.Fatalf("client info %+v", info)
	}
	// A loopback redirect may use any port (RFC 8252); anything else must match exactly.
	if loc, _ := h.startBrowser(id, "http://127.0.0.1:4242/cb", resource); loc.Path != ConsentPath {
		t.Fatalf("loopback port: %v", loc)
	}
	for _, bad := range []string{"https://agent.example/cb2", "https://agent.example/cb?x=1", "https://evil.example/cb"} {
		if loc, _ := h.startBrowser(id, bad, resource); loc != nil && (loc.Path == ConsentPath || strings.HasPrefix(loc.String(), bad)) {
			t.Fatalf("redirect %s accepted: %v", bad, loc)
		}
	}
	if n := m.fetches.Load(); n != 1 {
		t.Fatalf("fetched %d times; the document is cached", n)
	}

	// The whole sign-in works and the grant is bound to /mcp.
	a := h.approve(loc.Query().Get("request"), "projects:read")
	code, tok := h.finishBrowser(a, id, "https://agent.example/cb", verifier, nil)
	if code != http.StatusOK {
		t.Fatalf("exchange: %d %v", code, tok)
	}
	if b, err := h.svc.AuthenticateBearer(ctx, tok["access_token"].(string)); err != nil || b.ClientID != id || b.Resource != store.OAuthResourceMCP {
		t.Fatalf("bearer %+v %v", b, err)
	}

	// While the document's host is down, the cached client still refreshes.
	m.serve(func(string) map[string]any { return nil }, "", http.StatusBadGateway)
	h.clk.add(time.Hour)
	if code, body := h.post(Path+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {id}}); code != http.StatusOK {
		t.Fatalf("refresh during an outage: %d %v", code, body)
	}
}

func TestMetadataDocumentRejected(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		doc  func(id string) map[string]any
		path string
	}{
		{"client_id mismatch", func(id string) map[string]any {
			return map[string]any{"client_id": id + "x", "redirect_uris": []string{"https://a.example/cb"}}
		}, "/c.json"},
		{"no redirect", func(id string) map[string]any { return map[string]any{"client_id": id} }, "/c.json"},
		{"http redirect", func(id string) map[string]any {
			return map[string]any{"client_id": id, "redirect_uris": []string{"http://a.example/cb"}}
		}, "/c.json"},
		{"confidential", func(id string) map[string]any {
			return map[string]any{"client_id": id, "redirect_uris": []string{"https://a.example/cb"}, "token_endpoint_auth_method": "private_key_jwt"}
		}, "/c.json"},
		{"too large", func(id string) map[string]any {
			return map[string]any{"client_id": id, "redirect_uris": []string{"https://a.example/cb"}, "pad": strings.Repeat("x", maxMetadataBytes)}
		}, "/c.json"},
		{"dot segment", func(id string) map[string]any {
			return map[string]any{"client_id": id, "redirect_uris": []string{"https://a.example/cb"}}
		}, "/a/../c.json"},
		{"no path", func(id string) map[string]any {
			return map[string]any{"client_id": id, "redirect_uris": []string{"https://a.example/cb"}}
		}, "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMetadataServer(t)
			m.serve(tc.doc, "", http.StatusOK)
			h := newHarness(t, func(c *Config) { c.MetadataClient = m.srv.Client() })
			if _, _, err := h.svc.clients.client(ctx, m.srv.URL+tc.path); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}

	// The real fetcher never reaches a private address, here the loopback test server.
	m := newMetadataServer(t)
	h := newHarness(t)
	if _, _, err := h.svc.clients.client(ctx, m.srv.URL+"/client.json"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("loopback document: %v", err)
	}
	if n := m.fetches.Load(); n != 0 {
		t.Fatalf("the private address was reached %d times", n)
	}
	// Plain http client ids and unknown ids are not clients.
	for _, id := range []string{"http://agent.example/client.json", "someone", RegisteredPrefix + "missing"} {
		if _, _, err := h.svc.clients.client(ctx, id); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

func TestCacheTTL(t *testing.T) {
	for cc, want := range map[string]time.Duration{
		"":                       defaultMetadataTTL,
		"max-age=60":             minMetadataTTL,
		"public, max-age=3600":   time.Hour,
		"max-age=999999":         maxMetadataTTL,
		"no-store":               minMetadataTTL,
		"Max-Age=7200, no-cache": 2 * time.Hour,
	} {
		if got := cacheTTL(cc); got != want {
			t.Errorf("%q: %v, want %v", cc, got, want)
		}
	}
}

func TestCatalogFor(t *testing.T) {
	if got := CatalogFor(ClientID); len(got) != len(Catalog) {
		t.Fatalf("CLI catalog %d", len(got))
	}
	third := CatalogFor(RegisteredPrefix + "x")
	for _, s := range third {
		if s.Name == ScopeTerminal || s.Name == ScopePlatformAdmin {
			t.Fatalf("%s offered to a third party", s.Name)
		}
		if s.HighRisk && !s.StepUp {
			t.Fatalf("%s without step-up", s.Name)
		}
		if s.Default != slices.Contains(MCPDefaultScopes(), s.Name) {
			t.Fatalf("%s default %v", s.Name, s.Default)
		}
	}
	if got := HighRiskTTLsFor(RegisteredPrefix + "x"); !slices.Equal(got, []time.Duration{time.Hour, 24 * time.Hour}) {
		t.Fatalf("third-party TTLs %v", got)
	}
}

func TestSandboxScopesThirdPartyPolicy(t *testing.T) {
	thirdParty := RegisteredPrefix + "mcp-agent"

	readSc, ok := LookupScope(ScopeSandboxesRead)
	if !ok || !readSc.ReadOnly || readSc.Default || readSc.HighRisk || readSc.StepUp {
		t.Fatalf("ScopeSandboxesRead metadata = %+v (ok=%v)", readSc, ok)
	}
	writeSc, ok := LookupScope(ScopeSandboxesWrite)
	if !ok || writeSc.ReadOnly || writeSc.Default || !writeSc.HighRisk || !writeSc.StepUp {
		t.Fatalf("ScopeSandboxesWrite metadata = %+v (ok=%v)", writeSc, ok)
	}

	// Both sandbox scopes are grantable to third-party MCP clients and the CLI;
	// terminal and platform:admin stay strictly forbidden for third-party clients.
	for _, sc := range []string{ScopeSandboxesRead, ScopeSandboxesWrite} {
		if !GrantableTo(thirdParty, sc) || !GrantableTo(ClientID, sc) {
			t.Fatalf("%s must be grantable to both CLI and third-party MCP clients", sc)
		}
	}
	if GrantableTo(thirdParty, ScopeTerminal) || GrantableTo(thirdParty, ScopePlatformAdmin) {
		t.Fatal("terminal and platform:admin must stay forbidden for third-party clients")
	}

	// Neither sandbox scope is pre-selected by default.
	defaults := MCPDefaultScopes()
	if slices.Contains(defaults, ScopeSandboxesRead) || slices.Contains(defaults, ScopeSandboxesWrite) {
		t.Fatalf("sandbox scopes must not be in MCPDefaultScopes: %v", defaults)
	}

	// sandboxes:write requires step-up for both CLI and third-party clients; sandboxes:read does not.
	if !NeedsStepUp(thirdParty, ScopeSandboxesWrite) || !NeedsStepUp(ClientID, ScopeSandboxesWrite) {
		t.Fatal("sandboxes:write must require step-up")
	}
	if NeedsStepUp(thirdParty, ScopeSandboxesRead) || NeedsStepUp(ClientID, ScopeSandboxesRead) {
		t.Fatal("sandboxes:read must not require step-up")
	}

	// End-to-end third-party approval: 7d high-risk TTL is rejected, default TTL caps at 24h,
	// and sandboxes:write expires after 24h while sandboxes:read remains effective.
	h := newHarness(t, withDCR)
	ctx := context.Background()
	redirect := "http://localhost:5556/callback"
	_, reg, _ := h.postJSON(Path+RegisterPath, map[string]any{"client_name": "Sandbox Agent", "redirect_uris": []string{redirect}})
	id := reg["client_id"].(string)
	resource := url.Values{"resource": {h.srv.URL + "/mcp"}}

	loc, verifier := h.startBrowser(id, redirect, url.Values{
		"resource": {h.srv.URL + "/mcp"},
		"scope":    {"sandboxes:read sandboxes:write"},
	})
	if loc.Path != ConsentPath {
		t.Fatalf("consent redirect = %v", loc)
	}
	reqID := loc.Query().Get("request")

	var in *InputError
	if _, err := h.svc.Approve(ctx, reqID, Approval{
		UserID: h.user.ID, OrgIDs: []string{h.orgID},
		Scopes: []string{ScopeSandboxesWrite, ScopeTerminal}, HighRiskTTL: time.Hour,
	}); !errors.As(err, &in) || in.Field != "scopes" {
		t.Fatalf("terminal granted alongside sandboxes:write: %v", err)
	}
	if _, err := h.svc.Approve(ctx, reqID, Approval{
		UserID: h.user.ID, OrgIDs: []string{h.orgID},
		Scopes: []string{ScopeSandboxesRead, ScopeSandboxesWrite}, HighRiskTTL: 7 * 24 * time.Hour,
	}); !errors.As(err, &in) || in.Field != "high_risk_ttl" {
		t.Fatalf("7d TTL allowed for third-party sandboxes:write: %v", err)
	}

	a, err := h.svc.Approve(ctx, reqID, Approval{
		UserID: h.user.ID, OrgIDs: []string{h.orgID},
		Scopes: []string{ScopeSandboxesRead, ScopeSandboxesWrite},
	})
	if err != nil {
		t.Fatalf("approve sandbox scopes: %v", err)
	}
	if want := h.clk.now().Add(MaxThirdPartyHighRiskTTL); !a.Grant.HighRiskExpiresAt.Equal(want) {
		t.Fatalf("HighRiskExpiresAt = %v, want %v (24h cap)", a.Grant.HighRiskExpiresAt, want)
	}

	code, tok := h.finishBrowser(a, id, redirect, verifier, resource)
	if code != http.StatusOK {
		t.Fatalf("token exchange: %d %v", code, tok)
	}
	b, err := h.svc.AuthenticateBearer(ctx, tok["access_token"].(string))
	if err != nil || !slices.Equal(b.Scopes, []string{ScopeSandboxesRead, ScopeSandboxesWrite}) {
		t.Fatalf("bearer scopes = %+v, %v", b, err)
	}

	// After 24h, high-risk sandboxes:write drops out while sandboxes:read stays active.
	h.clk.add(MaxThirdPartyHighRiskTTL)
	code, tok = h.post(Path+"/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {id},
	})
	if code != http.StatusOK {
		t.Fatalf("refresh after 24h: %d %v", code, tok)
	}
	b, err = h.svc.AuthenticateBearer(ctx, tok["access_token"].(string))
	if err != nil || !slices.Equal(b.Scopes, []string{ScopeSandboxesRead}) {
		t.Fatalf("bearer scopes after 24h = %+v, %v", b, err)
	}
}

func TestWindowLimiterMaxKeysCap(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := newWindowLimiter(2, time.Hour, func() time.Time { return now })
	l.maxKeys = 3
	for _, k := range []string{"ip1", "ip2", "ip3"} {
		if ok, _ := l.allow(k); !ok {
			t.Fatalf("%s unexpectedly rejected", k)
		}
	}
	if ok, _ := l.allow("ip4"); ok {
		t.Fatal("overflow key should be rejected at maxKeys")
	}
	if len(l.keys) != 3 {
		t.Fatalf("keys grew past maxKeys: len=%d", len(l.keys))
	}
	if ok, _ := l.allow("ip1"); !ok {
		t.Fatal("existing key should still use remaining quota")
	}
	now = now.Add(time.Hour + time.Second)
	if ok, _ := l.allow("ip4"); !ok {
		t.Fatal("fresh key should succeed after window expires")
	}
}
