package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type harness struct {
	t     *testing.T
	svc   *Service
	srv   *httptest.Server
	clk   *clock
	user  *core.User
	orgID string
	db    *sqlite.DB
	// panel overrides the panel URL (the panel moved to another domain).
	panel atomic.Value
}

func (h *harness) panelURL() string {
	if p, _ := h.panel.Load().(string); p != "" {
		return p
	}
	return h.srv.URL
}

func newHarness(t *testing.T, opts ...func(*Config)) *harness {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(testDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sys := db.System()
	u := &core.User{Email: "{{EMAIL_q62c6kif}}", Name: "Ada"}
	if err := sys.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	o := &core.Org{Slug: "o", Name: "o"}
	if err := sys.CreateOrg(ctx, o, u.ID, &core.OrgKey{WrappedDEK: []byte("k")}); err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, clk: &clock{t: time.Now()}, user: u, orgID: o.ID, db: db}
	mux := http.NewServeMux()
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	cfg := Config{Store: sys, MasterKey: []byte("master-key-for-tests-0123456789ab"), PanelURL: h.panelURL, Now: h.clk.now}
	for _, o := range opts {
		o(&cfg)
	}
	h.svc, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle(Path+"/", h.svc.Handler())
	return h
}

// noRedirect keeps 302s visible to the test.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (h *harness) post(path string, form url.Values) (int, map[string]any) {
	h.t.Helper()
	res, err := http.PostForm(h.srv.URL+path, form)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	var body map[string]any
	json.NewDecoder(res.Body).Decode(&body)
	return res.StatusCode, body
}

func (h *harness) approve(id string, scopes ...string) *Approved {
	h.t.Helper()
	a, err := h.svc.Approve(context.Background(), id, Approval{UserID: h.user.ID, OrgIDs: []string{h.orgID}, Scopes: scopes, HighRiskTTL: time.Hour})
	if err != nil {
		h.t.Fatal(err)
	}
	return a
}

func (h *harness) deviceStart() (deviceCode string, p *Pending) {
	h.t.Helper()
	code, body := h.post(Path+"/device_authorization", url.Values{"client_id": {ClientID},
		"scope": {"openid offline_access projects:read secrets:reveal"}, "device_name": {"ada-laptop\x07"}})
	if code != http.StatusOK {
		h.t.Fatalf("device_authorization: %d %v", code, body)
	}
	if v, _ := body["verification_uri"].(string); v != h.srv.URL+ConsentPath {
		h.t.Fatalf("verification_uri %q", v)
	}
	p, err := h.svc.PendingByUserCode(strings.ToLower(strings.ReplaceAll(body["user_code"].(string), "-", "")))
	if err != nil {
		h.t.Fatal(err)
	}
	return body["device_code"].(string), p
}

func (h *harness) poll(deviceCode string) (int, map[string]any) {
	h.clk.add(PollInterval)
	return h.post(Path+"/token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {deviceCode}, "client_id": {ClientID}})
}

func TestDiscovery(t *testing.T) {
	h := newHarness(t)
	res, err := http.Get(h.srv.URL + Path + "/.well-known/openid-configuration")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var d map[string]any
	json.NewDecoder(res.Body).Decode(&d)
	if d["issuer"] != h.srv.URL+Path || d["token_endpoint"] != h.srv.URL+Path+"/token" ||
		d["device_authorization_endpoint"] != h.srv.URL+Path+"/device_authorization" {
		t.Fatalf("discovery %v", d)
	}
}

func TestDeviceFlow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	dc, p := h.deviceStart()
	if p.Kind != KindDevice || p.Origin.DeviceName != "ada-laptop" || !slices.Equal(p.Scopes, []string{"projects:read", "secrets:reveal"}) {
		t.Fatalf("pending %+v", p)
	}
	if code, body := h.poll(dc); code != http.StatusBadRequest || body["error"] != "authorization_pending" {
		t.Fatalf("before approval: %d %v", code, body)
	}
	// Polling faster than the interval is told to slow down.
	if code, body := h.post(Path+"/token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {dc}, "client_id": {ClientID}}); code != http.StatusBadRequest || body["error"] != "slow_down" {
		t.Fatalf("fast poll: %d %v", code, body)
	}

	a := h.approve(p.ID, "projects:read", "secrets:reveal", "account:read")
	if a.Redirect != "" || a.Grant.DeviceName != "ada-laptop" {
		t.Fatalf("approved %+v", a)
	}
	if _, err := h.svc.Approve(ctx, p.ID, Approval{UserID: h.user.ID, OrgIDs: []string{h.orgID}, Scopes: []string{"projects:read"}}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second approval: %v", err)
	}
	code, tok := h.poll(dc)
	if code != http.StatusOK {
		t.Fatalf("token: %d %v", code, tok)
	}
	access, _ := tok["access_token"].(string)
	refresh, _ := tok["refresh_token"].(string)
	if !strings.HasPrefix(access, AccessPrefix) || !strings.HasPrefix(refresh, RefreshPrefix) || tok["id_token"] == nil {
		t.Fatalf("tokens %v", tok)
	}
	// The device code is single-use.
	if code, body := h.poll(dc); code != http.StatusBadRequest || body["error"] != "access_denied" {
		t.Fatalf("reused device code: %d %v", code, body)
	}

	b, err := h.svc.AuthenticateBearer(ctx, access)
	if err != nil {
		t.Fatal(err)
	}
	if b.User.ID != h.user.ID || !b.HasOrg(h.orgID) || !b.HasScope("secrets:reveal") || !b.HasScope("projects:read") {
		t.Fatalf("bearer %+v", b)
	}

	// /userinfo answers from the token alone.
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+Path+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var info map[string]any
	json.NewDecoder(res.Body).Decode(&info)
	res.Body.Close()
	if info["sub"] != h.user.ID || info["email"] != h.user.Email {
		t.Fatalf("userinfo %v", info)
	}

	// After the high-risk TTL the refreshed grant keeps everything else.
	h.clk.add(time.Hour)
	code, tok2 := h.post(Path+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {ClientID}})
	if code != http.StatusOK {
		t.Fatalf("refresh: %d %v", code, tok2)
	}
	if strings.Contains(tok2["scope"].(string), "secrets:reveal") {
		t.Fatalf("refreshed scope still high-risk: %v", tok2["scope"])
	}
	b, err = h.svc.AuthenticateBearer(ctx, tok2["access_token"].(string))
	if err != nil || b.HasScope("secrets:reveal") || !b.HasScope("projects:read") {
		t.Fatalf("bearer after high-risk expiry %+v %v", b, err)
	}

	// Replaying the spent refresh token revokes the grant.
	if code, body := h.post(Path+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {ClientID}}); code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("replay: %d %v", code, body)
	}
	if _, err := h.svc.AuthenticateBearer(ctx, tok2["access_token"].(string)); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("access token after replay: %v", err)
	}
}

func TestDeviceDeny(t *testing.T) {
	h := newHarness(t)
	dc, p := h.deviceStart()
	if r, err := h.svc.Deny(context.Background(), p.ID); err != nil || r != "" {
		t.Fatalf("deny: %q %v", r, err)
	}
	if code, body := h.poll(dc); code != http.StatusBadRequest || body["error"] != "access_denied" {
		t.Fatalf("after deny: %d %v", code, body)
	}
	if _, err := h.svc.Pending(p.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("pending after deny: %v", err)
	}
}

func pkce() (verifier, challenge string) {
	verifier = randomID(32)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (h *harness) authorize(q url.Values) *http.Response {
	h.t.Helper()
	res, err := noRedirect.Get(h.srv.URL + Path + "/authorize?" + q.Encode())
	if err != nil {
		h.t.Fatal(err)
	}
	res.Body.Close()
	return res
}

func TestAuthorizationCodeFlow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	verifier, challenge := pkce()
	redirect := "http://127.0.0.1:53682/callback"
	q := url.Values{"client_id": {ClientID}, "response_type": {"code"}, "redirect_uri": {redirect},
		"scope": {"openid offline_access deploy"}, "state": {"st"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}

	// Without PKCE the CLI is sent back with an error.
	noPKCE := url.Values{}
	for k, v := range q {
		if !strings.HasPrefix(k, "code_challenge") {
			noPKCE[k] = v
		}
	}
	if loc := h.authorize(noPKCE).Header.Get("Location"); !strings.Contains(loc, "error=invalid_request") {
		t.Fatalf("no PKCE: %q", loc)
	}
	// Only loopback redirects are accepted.
	bad := url.Values{}
	maps.Copy(bad, q)
	bad.Set("redirect_uri", "https://evil.example/callback")
	if res := h.authorize(bad); res.StatusCode == http.StatusFound && strings.HasPrefix(res.Header.Get("Location"), "https://evil.example") {
		t.Fatal("redirected to a foreign host")
	}

	loc, _ := url.Parse(h.authorize(q).Header.Get("Location"))
	if loc.Path != ConsentPath {
		t.Fatalf("login redirect %v", loc)
	}
	id := loc.Query().Get("request")
	p, err := h.svc.Pending(id)
	if err != nil || p.Kind != KindBrowser || !slices.Equal(p.Scopes, []string{"deploy"}) {
		t.Fatalf("pending %+v %v", p, err)
	}

	a := h.approve(id, "deploy", "logs:read")
	res, err := noRedirect.Get(a.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	back, _ := url.Parse(res.Header.Get("Location"))
	if !strings.HasPrefix(back.String(), redirect) || back.Query().Get("state") != "st" || back.Query().Get("code") == "" {
		t.Fatalf("callback redirect %v", back)
	}
	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {redirect},
		"client_id": {ClientID}, "code_verifier": {verifier}}
	wrong := url.Values{}
	maps.Copy(wrong, exchange)
	wrong.Set("code_verifier", "x"+verifier)
	if code, _ := h.post(Path+"/token", wrong); code == http.StatusOK {
		t.Fatal("exchange with the wrong verifier succeeded")
	}
	// The failed attempt consumed the code.
	if code, _ := h.post(Path+"/token", exchange); code == http.StatusOK {
		t.Fatal("code survived a failed exchange")
	}

	// A clean run: approve, exchange once, a second exchange fails.
	loc, _ = url.Parse(h.authorize(q).Header.Get("Location"))
	a = h.approve(loc.Query().Get("request"), "deploy")
	res, _ = noRedirect.Get(a.Redirect)
	res.Body.Close()
	back, _ = url.Parse(res.Header.Get("Location"))
	exchange.Set("code", back.Query().Get("code"))
	code, tok := h.post(Path+"/token", exchange)
	if code != http.StatusOK || !strings.HasPrefix(tok["access_token"].(string), AccessPrefix) {
		t.Fatalf("exchange: %d %v", code, tok)
	}
	if code, _ := h.post(Path+"/token", exchange); code == http.StatusOK {
		t.Fatal("code exchanged twice")
	}
	b, err := h.svc.AuthenticateBearer(ctx, tok["access_token"].(string))
	if err != nil || !slices.Equal(b.Scopes, []string{"deploy"}) {
		t.Fatalf("bearer %+v %v", b, err)
	}

	// Signing out revokes the grant.
	if code, body := h.post(Path+"/revoke", url.Values{"token": {tok["refresh_token"].(string)}, "client_id": {ClientID}}); code != http.StatusOK {
		t.Fatalf("revoke: %d %v", code, body)
	}
	if _, err := h.svc.AuthenticateBearer(ctx, tok["access_token"].(string)); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("access token after sign-out: %v", err)
	}
}

func TestBrowserDeny(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	q := url.Values{"client_id": {ClientID}, "response_type": {"code"}, "redirect_uri": {"http://127.0.0.1:4000/callback"},
		"scope": {"openid"}, "state": {"s1"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	loc, _ := url.Parse(h.authorize(q).Header.Get("Location"))
	r, err := h.svc.Deny(context.Background(), loc.Query().Get("request"))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(r)
	if u.Host != "127.0.0.1:4000" || u.Query().Get("error") != "access_denied" || u.Query().Get("state") != "s1" {
		t.Fatalf("deny redirect %q", r)
	}
}

func TestApprovalValidation(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name  string
		a     Approval
		field string
	}{
		{"unknown scope", Approval{OrgIDs: []string{"o"}, Scopes: []string{"root"}}, "scopes"},
		{"no scopes", Approval{OrgIDs: []string{"o"}}, "scopes"},
		{"no orgs", Approval{Scopes: []string{"deploy"}}, "orgs"},
		{"odd ttl", Approval{OrgIDs: []string{"o"}, Scopes: []string{"terminal"}, HighRiskTTL: 3 * time.Hour}, "high_risk_ttl"},
	} {
		_, _, _, err := NormalizeApproval(tc.a, now)
		var ie *InputError
		if !errors.As(err, &ie) || ie.Field != tc.field {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	scopes, orgs, exp, err := NormalizeApproval(Approval{OrgIDs: []string{"o", "o"}, Scopes: []string{"deploy", "deploy"}}, now)
	if err != nil || len(scopes) != 1 || len(orgs) != 1 || !exp.IsZero() {
		t.Fatalf("plain approval: %v %v %v %v", scopes, orgs, exp, err)
	}
	_, _, exp, _ = NormalizeApproval(Approval{OrgIDs: []string{"o"}, Scopes: []string{"secrets:reveal"}}, now)
	if !exp.Equal(now.Add(DefaultHighRiskTTL)) {
		t.Fatalf("default high-risk expiry %v", exp)
	}
}

func TestCryptoKeepsCodesOpaque(t *testing.T) {
	c := newTokenCrypto([]byte("k"))
	tok, _ := c.Encrypt("abc:usr_1")
	if tok != AccessPrefix+"abc" {
		t.Fatalf("access token %q", tok)
	}
	if s, err := c.Decrypt(tok); err != nil || s != "abc:" {
		t.Fatalf("decrypt %q %v", s, err)
	}
	code, _ := c.Encrypt("request-id")
	if strings.Contains(code, "request-id") || strings.HasPrefix(code, AccessPrefix) {
		t.Fatalf("code %q", code)
	}
	if s, err := c.Decrypt(code); err != nil || s != "request-id" {
		t.Fatalf("decrypt code %q %v", s, err)
	}
}

func TestPendingCapPerIP(t *testing.T) {
	p := newPendingStore(time.Now)
	expires := time.Now().Add(time.Minute)
	add := func(i int, ip string) error {
		ctx := withOrigin(context.Background(), Origin{IP: ip})
		return p.addDevice(ctx, ClientID, randomID(18), fmt.Sprintf("C%04d", i), expires, []string{"projects:read"})
	}
	for i := range maxPendingPerIP {
		if err := add(i, "203.0.113.7"); err != nil {
			t.Fatalf("pending %d from one IP: %v", i, err)
		}
	}
	if err := add(maxPendingPerIP, "203.0.113.7"); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("pending over the per-IP cap: %v", err)
	}
	if err := add(maxPendingPerIP+1, "198.51.100.9"); err != nil {
		t.Fatalf("another IP after the cap: %v", err)
	}
	st := &storage{s: &Service{pending: p}}
	ctx := withOrigin(context.Background(), Origin{IP: "203.0.113.7"})
	var oe *oidc.Error
	if err := st.StoreDeviceAuthorization(ctx, ClientID, randomID(18), "C9999", expires, nil); !errors.As(err, &oe) || oe.ErrorType != oidc.SlowDown {
		t.Fatalf("device path over the per-IP cap: %v", err)
	}
}

// The pending request's audience becomes the grant's and the bearer's, and refresh keeps it.
func TestGrantResource(t *testing.T) {
	for _, resource := range []string{"", store.OAuthResourceMCP} {
		t.Run("resource="+resource, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			dc, p := h.deviceStart()
			h.svc.pending.mu.Lock()
			h.svc.pending.byID[p.ID].Resource = resource
			h.svc.pending.mu.Unlock()
			a := h.approve(p.ID, "projects:read")
			if a.Grant.Resource != resource || a.Grant.ClientID != ClientID {
				t.Fatalf("grant %+v", a.Grant)
			}
			code, tok := h.poll(dc)
			if code != http.StatusOK {
				t.Fatalf("token: %d %v", code, tok)
			}
			b, err := h.svc.AuthenticateBearer(ctx, tok["access_token"].(string))
			if err != nil || b.ClientID != ClientID || b.Resource != resource {
				t.Fatalf("bearer %+v %v", b, err)
			}
			code, tok = h.post(Path+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {ClientID}})
			if code != http.StatusOK {
				t.Fatalf("refresh: %d %v", code, tok)
			}
			b, err = h.svc.AuthenticateBearer(ctx, tok["access_token"].(string))
			if err != nil || b.Resource != resource || b.GrantID != a.Grant.ID {
				t.Fatalf("bearer after refresh %+v %v", b, err)
			}
		})
	}
}

func TestUserinfoScopeAndAudience(t *testing.T) {
	h := newHarness(t)
	// Grant without account:read must not expose email or name at /userinfo.
	dc, p := h.deviceStart()
	h.approve(p.ID, ScopeProjectsRead)
	code, tok := h.poll(dc)
	if code != http.StatusOK {
		t.Fatalf("token: %d %v", code, tok)
	}
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+Path+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+tok["access_token"].(string))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var info map[string]any
	_ = json.NewDecoder(res.Body).Decode(&info)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || info["sub"] != h.user.ID {
		t.Fatalf("userinfo without account:read: %d %v", res.StatusCode, info)
	}
	if info["email"] != nil || info["name"] != nil {
		t.Fatalf("userinfo leaked PII without account:read: %v", info)
	}

	// MCP resource-bound token must be rejected at /userinfo.
	dc2, p2 := h.deviceStart()
	h.svc.pending.mu.Lock()
	h.svc.pending.byID[p2.ID].Resource = store.OAuthResourceMCP
	h.svc.pending.mu.Unlock()
	h.approve(p2.ID, ScopeAccountRead)
	code2, tok2 := h.poll(dc2)
	if code2 != http.StatusOK {
		t.Fatalf("mcp token: %d %v", code2, tok2)
	}
	req2, _ := http.NewRequest(http.MethodGet, h.srv.URL+Path+"/userinfo", nil)
	req2.Header.Set("Authorization", "Bearer "+tok2["access_token"].(string))
	res2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()
	if res2.StatusCode == http.StatusOK {
		t.Fatalf("userinfo accepted MCP-bound token: %d", res2.StatusCode)
	}
}

// One IPv6 subscriber holds a whole /64: moving inside it buys no further pending sign-ins or
// client registrations, as at the login limiter.
func TestCapsAreSharedByAnIPv6Block(t *testing.T) {
	p := newPendingStore(time.Now)
	expires := time.Now().Add(time.Minute)
	var err error
	for i := range maxPendingPerIP + 1 {
		ctx := withOrigin(context.Background(), Origin{IP: fmt.Sprintf("2001:db8:0:1::%x", i+1)})
		err = p.addDevice(ctx, ClientID, randomID(18), fmt.Sprintf("D%04d", i), expires, []string{"projects:read"})
		if err != nil && i < maxPendingPerIP {
			t.Fatalf("pending %d: %v", i, err)
		}
	}
	if !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("pending over the cap of one /64: %v", err)
	}

	l := newWindowLimiter(1, time.Hour, time.Now)
	if ok, _ := l.allow("2001:db8:0:2::1"); !ok {
		t.Fatal("first registration refused")
	}
	if ok, _ := l.allow("2001:db8:0:2::2"); ok {
		t.Fatal("a second address of the same /64 got its own budget")
	}
	if ok, _ := l.allow("2001:db8:0:3::1"); !ok {
		t.Fatal("another /64 refused")
	}
}
