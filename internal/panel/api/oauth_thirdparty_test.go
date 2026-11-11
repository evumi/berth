package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/mcp"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

// startThirdParty registers a client and starts its sign-in for /mcp; it returns the pending
// request id.
func startThirdParty(t *testing.T, op *httptest.Server, name string) (clientID, requestID string) {
	t.Helper()
	redirect := "http://127.0.0.1:7777/callback"
	b, _ := json.Marshal(map[string]any{"client_name": name, "redirect_uris": []string{redirect}})
	res, err := http.Post(op.URL+oauth.Path+oauth.RegisterPath, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	json.NewDecoder(res.Body).Decode(&reg)
	res.Body.Close()
	if reg.ClientID == "" {
		t.Fatalf("register: %d", res.StatusCode)
	}
	sum := sha256.Sum256([]byte("verifier-verifier-verifier-verifier-verifier"))
	q := url.Values{"client_id": {reg.ClientID}, "response_type": {"code"}, "redirect_uri": {redirect},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"resource": {op.URL + "/mcp"}, "scope": {"projects:read terminal secrets:reveal"}}
	nr := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err = nr.Get(op.URL + oauth.Path + "/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	loc, _ := url.Parse(res.Header.Get("Location"))
	if loc.Path != oauth.ConsentPath {
		t.Fatalf("authorize: %d %v", res.StatusCode, loc)
	}
	return reg.ClientID, loc.Query().Get("request")
}

func TestOAuthThirdPartyConsent(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	owner := w.owner
	clientID, id := startThirdParty(t, op, "Some Agent")

	var v struct {
		Request struct {
			Resource string   `json:"resource"`
			Scopes   []string `json:"scopes"`
		} `json:"request"`
		ClientName   string           `json:"client_name"`
		Client       oauth.ClientInfo `json:"client"`
		RedirectHost string           `json:"redirect_host"`
		Scopes       []oauth.Scope    `json:"scopes"`
		HighRiskTTLs []string         `json:"high_risk_ttls"`
	}
	owner.must(200, "GET", "/oauth/requests/"+id, nil, &v)
	if v.Client.Kind != oauth.ClientRegistered || v.Client.Verified || v.ClientName != "Some Agent" || v.RedirectHost != "127.0.0.1:7777" ||
		v.Request.Resource != "mcp" || strings.Join(v.HighRiskTTLs, ",") != "1h,24h" {
		t.Fatalf("view %+v", v)
	}
	// terminal is filtered out when requested; the catalog never offers it.
	if !slices.Equal(v.Request.Scopes, []string{"projects:read", "secrets:reveal"}) {
		t.Fatalf("requested scopes %v", v.Request.Scopes)
	}
	for _, s := range v.Scopes {
		if s.Name == oauth.ScopeTerminal || s.Name == oauth.ScopePlatformAdmin || (s.HighRisk && !s.StepUp) {
			t.Fatalf("catalog offers %+v", s)
		}
	}

	approve := "/oauth/requests/" + id + "/approve"
	var e errorBody
	owner.must(422, "POST", approve, map[string]any{"orgs": []string{w.orgA}, "scopes": []string{"terminal"}, "password": "correct horse battery"}, &e)
	if e.Error.Field != "scopes" {
		t.Fatalf("terminal: %+v", e)
	}
	// secrets:reveal needs the password for a third party, and at most a day.
	body := map[string]any{"orgs": []string{w.orgA}, "scopes": []string{"projects:read", "secrets:reveal"}, "high_risk_ttl": "24h"}
	owner.must(422, "POST", approve, body, &e)
	if e.Error.Field != "password" {
		t.Fatalf("no password: %+v", e)
	}
	body["password"] = "correct horse battery"
	body["high_risk_ttl"] = "168h"
	owner.must(422, "POST", approve, body, &e)
	if e.Error.Field != "high_risk_ttl" {
		t.Fatalf("a week: %+v", e)
	}
	body["high_risk_ttl"] = "24h"
	var out struct {
		Grant oauthGrant `json:"grant"`
	}
	owner.must(200, "POST", approve, body, &out)
	g := out.Grant
	if g.ClientID != clientID || g.ClientName != "Some Agent" || g.ClientKind != oauth.ClientRegistered || g.ClientVerified || g.Resource != "mcp" {
		t.Fatalf("grant %+v", g)
	}

	var list struct {
		Items []oauthGrant `json:"items"`
	}
	owner.must(200, "GET", "/oauth/grants", nil, &list)
	if len(list.Items) != 1 || list.Items[0].ClientName != "Some Agent" || list.Items[0].Resource != "mcp" {
		t.Fatalf("grants %+v", list.Items)
	}
}

// TestMCPThirdPartyOAuth is the whole MCP client path: register, sign in for /mcp, approve on
// the consent page, exchange the code, call tools. The token never works on /api/v1.
func TestMCPThirdPartyOAuth(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	owner := e.w.owner
	clientID, id := startThirdParty(t, e.op, "Agent")

	var out struct {
		Redirect string `json:"redirect"`
	}
	owner.must(200, "POST", "/oauth/requests/"+id+"/approve", map[string]any{"orgs": []string{e.w.orgA},
		"scopes": []string{oauth.ScopeAccountRead, oauth.ScopeProjectsRead}}, &out)
	nr := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := nr.Get(out.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	back, _ := url.Parse(res.Header.Get("Location"))
	res, err = http.PostForm(e.op.URL+oauth.Path+"/token", url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")},
		"redirect_uri": {"http://127.0.0.1:7777/callback"}, "client_id": {clientID}, "code_verifier": {"verifier-verifier-verifier-verifier-verifier"},
		"resource": {e.op.URL + "/mcp"}})
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	json.NewDecoder(res.Body).Decode(&tok)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || tok.AccessToken == "" || tok.RefreshToken == "" {
		t.Fatalf("token: %d %+v", res.StatusCode, tok)
	}

	s := e.connect(t, tok.AccessToken, "")
	ctxOut, _, isErr := callTool(t, s, "berth_context", nil)
	data, _ := ctxOut["data"].(map[string]any)
	g, _ := data["grant"].(map[string]any)
	if isErr || g["client_id"] != clientID || g["client_name"] != "Agent" || g["resource"] != store.OAuthResourceMCP {
		t.Fatalf("context %v", ctxOut)
	}
	if out, _, isErr := callTool(t, s, "berth_read", map[string]any{"command": "project list", "args": map[string]any{"org": e.w.orgA}}); isErr {
		t.Fatalf("read %v", out)
	}

	c := e.h.client()
	c.bearer, c.noCSRF = tok.AccessToken, true
	c.must(401, "GET", "/me", nil, nil)
}
