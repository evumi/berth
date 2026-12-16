package edge

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/edgelog"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gatetoken"
)

const host = "web-pr-1.acme.preview.example.com"

type fixture struct {
	t       *testing.T
	edge    *Server
	url     string // http://127.0.0.1:port of the edge
	priv    ed25519.PrivateKey
	nowMu   sync.Mutex
	now     time.Time
	mu      sync.Mutex
	seen    []*http.Request // requests the app received
	app     http.Handler
	backend *httptest.Server
	// hostCfg is the host as last applied (cache tests re-apply it with changes).
	hostCfg *agentpb.EdgeHost
}

func newFixture(t *testing.T, app http.Handler, mod func(*agentpb.EdgeHost)) *fixture {
	t.Helper()
	return newFixtureCfg(t, app, mod, nil)
}

// newFixtureCfg is newFixture with a hook on the edge's Config (cache tests set a disk dir).
func newFixtureCfg(t *testing.T, app http.Handler, mod func(*agentpb.EdgeHost), cfgMod func(*Config)) *fixture {
	t.Helper()
	f := &fixture{t: t, now: time.Unix(1_800_000_000, 0), app: app}
	f.backend = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r.Clone(context.Background()))
		f.mu.Unlock()
		f.app.ServeHTTP(w, r)
	}))
	t.Cleanup(f.backend.Close)
	_, f.priv, _ = ed25519.GenerateKey(rand.Reader)
	cfg := Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: f.clock}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	f.edge = New(cfg)
	h := &agentpb.EdgeHost{Host: host, OrgId: "org_a", EnvId: "env_1", ServiceId: "svc_web", Protected: true, Toolbar: true,
		Backends:   []*agentpb.EdgeBackend{{Url: f.backend.URL}},
		Deployment: &agentpb.EdgeDeployment{EnvName: "pr-1", EnvKind: "preview", Branch: "feat", CommitSha: "abc1234", Status: "live", OpenUrl: "https://panel.example.com/o/org_a/services/svc_web?env=env_1", PrUrl: "javascript:alert(1)"}}
	if mod != nil {
		mod(h)
	}
	f.hostCfg = h
	f.apply(&agentpb.ApplyEdge{Version: "0000000000000001-a", Hosts: []*agentpb.EdgeHost{h}, GatePublicKeys: [][]byte{f.priv.Public().(ed25519.PublicKey)},
		PanelUrl: "https://panel.example.com"})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { defer close(served); _ = f.edge.Serve(ctx, ln) }()
	// Wait for the edge to stop: it saves its cache on the way out, into a directory the
	// test removes afterwards.
	t.Cleanup(func() { cancel(); <-served })
	f.url = "http://" + ln.Addr().String()
	return f
}

func (f *fixture) clock() time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	return f.now
}

func (f *fixture) advance(d time.Duration) {
	f.nowMu.Lock()
	f.now = f.now.Add(d)
	f.nowMu.Unlock()
}

func (f *fixture) apply(ae *agentpb.ApplyEdge) {
	f.t.Helper()
	if err := f.edge.Apply(ae); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) token(c gatetoken.Claims) string {
	f.t.Helper()
	if c.Org == "" {
		c.Org = "org_a"
	}
	if c.Env == "" {
		c.Env = "env_1"
	}
	if c.JTI == "" {
		c.JTI = "j1"
	}
	if c.IAT == 0 {
		c.IAT = f.clock().Unix()
	}
	if c.Exp == 0 {
		c.Exp = f.clock().Add(time.Hour).Unix()
	}
	tok, err := gatetoken.Sign(f.priv, c)
	if err != nil {
		f.t.Fatal(err)
	}
	return tok
}

// testBind is the browser's bind cookie in tests; testNonce is a login flow of that browser.
const (
	testBind    = "bindbindbindbindbindbindbindbindbindbind123"
	testFlowID  = "6b49d200abcd"
	testFlowSec = "statestatestate1"
)

var testNonce = testFlowID + testFlowSec + bindHash(testBind)

func (f *fixture) gateToken() string {
	return f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: host, Sub: "usr_1", Email: "dev@example.com", Nonce: testNonce})
}

// member is the Cookie header of a signed-in browser (gate cookie plus its bind cookie).
func member(tok string) string {
	return CookiePlain + "=" + tok + "; " + bindBase + "=" + testBind
}

// flowCookies are the cookies of a browser in the middle of the test login flow.
const flowCookies = stateBase + testFlowID + "=" + testFlowSec + "; " + bindBase + "=" + testBind

// do sends a request for host through the edge without following redirects.
func (f *fixture) do(method, path string, hdr map[string]string, body io.Reader) *http.Response {
	f.t.Helper()
	req, err := http.NewRequest(method, f.url+path, body)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableCompression: true}}
	resp, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (f *fixture) last() *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		f.t.Fatal("the app received nothing")
	}
	return f.seen[len(f.seen)-1]
}

func (f *fixture) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.seen)
}

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const pageHTML = "<!doctype html><html><head><title>x</title></head><body><h1>app</h1></body></html>"

func htmlApp() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(pageHTML)))
		_, _ = io.WriteString(w, pageHTML)
	})
}

var browser = map[string]string{"Accept": "text/html,application/xhtml+xml"}

func TestUnauthenticated(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	// A browser navigation goes to the panel, with a state cookie for the callback.
	resp := f.do("GET", "/dash?tab=1", browser, nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	q := loc.Query()
	if loc.Host != "panel.example.com" || loc.Path != "/gate/authorize" || q.Get("host") != host || q.Get("rd") != "/dash?tab=1" || q.Get("state") == "" {
		t.Fatalf("location = %s", loc)
	}
	nonce := q.Get("state")
	if len(nonce) != nonceLen {
		t.Fatalf("state = %q", nonce)
	}
	var state, bind *http.Cookie
	for _, c := range resp.Cookies() {
		switch c.Name {
		case stateBase + nonce[:flowIDLen]:
			state = c
		case bindBase:
			bind = c
		}
	}
	if state == nil || state.Value != nonce[flowIDLen:flowIDLen+stateSecLen] || !state.HttpOnly {
		t.Fatalf("state cookie = %+v", state)
	}
	if bind == nil || !bind.HttpOnly || bindHash(bind.Value) != nonce[flowIDLen+stateSecLen:] || bind.MaxAge < 86400 {
		t.Fatalf("bind cookie = %+v", bind)
	}
	// API clients and non-GET requests get 401, never a redirect.
	for _, tc := range []struct {
		method string
		hdr    map[string]string
	}{
		{"GET", map[string]string{"Accept": "application/json"}},
		{"GET", nil},
		{"POST", browser},
	} {
		resp := f.do(tc.method, "/api", tc.hdr, nil)
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
			t.Fatalf("%s %v: status %d", tc.method, tc.hdr, resp.StatusCode)
		}
	}
	if f.count() != 0 {
		t.Fatal("an unauthenticated request reached the app")
	}
	// Over https (Traefik says so) the cookies get the __Host- prefix and Secure.
	resp = f.do("GET", "/", map[string]string{"Accept": "text/html", "X-Forwarded-Proto": "https"}, nil)
	c := resp.Cookies()
	if len(c) != 2 {
		t.Fatalf("https cookies = %+v", c)
	}
	for _, ck := range c {
		if !strings.HasPrefix(ck.Name, "__Host-berth_") || !ck.Secure || ck.Path != "/" || ck.Domain != "" {
			t.Fatalf("https cookie = %+v", ck)
		}
	}
	// Unknown host.
	req, _ := http.NewRequest("GET", f.url+"/", nil)
	req.Host = "other.example.com"
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown host: %d", r2.StatusCode)
	}
}

func TestCallbackAndCookie(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	tok := f.gateToken()
	stateHdr := map[string]string{"Cookie": flowCookies}
	cases := []struct {
		name   string
		query  string
		hdr    map[string]string
		status int
	}{
		{"no state cookie", "t=" + url.QueryEscape(tok) + "&rd=/x", map[string]string{"Cookie": bindBase + "=" + testBind}, 400},
		{"no bind cookie", "t=" + url.QueryEscape(tok) + "&rd=/x", map[string]string{"Cookie": stateBase + testFlowID + "=" + testFlowSec}, 400},
		{"wrong state", "t=" + url.QueryEscape(tok) + "&rd=/x", map[string]string{"Cookie": stateBase + testFlowID + "=otherstateother1; " + bindBase + "=" + testBind}, 400},
		{"other browser", "t=" + url.QueryEscape(tok) + "&rd=/x", map[string]string{"Cookie": stateBase + testFlowID + "=" + testFlowSec + "; " + bindBase + "=other" + testBind[5:]}, 400},
		{"bad token", "t=v1.abc.def&rd=/x", stateHdr, 400},
		{"share token is not a login", "t=" + url.QueryEscape(f.token(gatetoken.Claims{Type: gatetoken.TypeShare, Nonce: testNonce})), stateHdr, 400},
		{"other host", "t=" + url.QueryEscape(f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: "evil.example.com", Nonce: testNonce})), stateHdr, 400},
		{"other env", "t=" + url.QueryEscape(f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: host, Env: "env_2", Nonce: testNonce})), stateHdr, 400},
		{"other org", "t=" + url.QueryEscape(f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: host, Org: "org_b", Nonce: testNonce})), stateHdr, 400},
		{"expired", "t=" + url.QueryEscape(f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: host, Exp: f.clock().Add(-time.Second).Unix(), IAT: f.clock().Add(-time.Hour).Unix(), Nonce: testNonce})), stateHdr, 400},
		{"ok", "t=" + url.QueryEscape(tok) + "&rd=" + url.QueryEscape("/dash?tab=1"), stateHdr, 302},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := f.do("GET", "/_berth/callback?"+tc.query, tc.hdr, nil)
			if tc.status != 302 {
				// Refused: never a page (its URL holds the token). The login restarts once, then
				// the failure shows on a URL without the token.
				if loc := resp.Header.Get("Location"); resp.StatusCode != 302 || strings.Contains(loc, "t=") || loc != "/x" && loc != "/" {
					t.Fatalf("refused: %d %q", resp.StatusCode, loc)
				}
				for _, c := range resp.Cookies() {
					if c.Name == CookiePlain && c.MaxAge > 0 {
						t.Fatal("a refused callback set the gate cookie")
					}
				}
				hdr := map[string]string{"Cookie": retryBase + "=1"}
				if tc.hdr != nil {
					hdr["Cookie"] += "; " + tc.hdr["Cookie"]
				}
				resp = f.do("GET", "/_berth/callback?"+tc.query, hdr, nil)
				if loc := resp.Header.Get("Location"); resp.StatusCode != 302 || !strings.HasPrefix(loc, "/_berth/signin-failed?rd=") {
					t.Fatalf("second refusal: %d %q", resp.StatusCode, loc)
				}
				return
			}
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			if resp.Header.Get("Location") != "/dash?tab=1" {
				t.Fatalf("location = %q", resp.Header.Get("Location"))
			}
			var gate *http.Cookie
			for _, c := range resp.Cookies() {
				if c.Name == CookiePlain {
					gate = c
				}
			}
			if gate == nil || gate.Value != tok || !gate.HttpOnly || gate.SameSite != http.SameSiteLaxMode || gate.MaxAge != 3600 {
				t.Fatalf("gate cookie = %+v", gate)
			}
		})
	}
	// Open redirects through rd are refused.
	for _, rd := range []string{"https://evil.example.com/", "//evil.example.com/", "/\\evil.example.com", "javascript:alert(1)", "/ok\r\nX: y"} {
		resp := f.do("GET", "/_berth/callback?t="+url.QueryEscape(tok)+"&rd="+url.QueryEscape(rd), stateHdr, nil)
		if loc := resp.Header.Get("Location"); loc != "/" {
			t.Fatalf("rd %q → %q", rd, loc)
		}
	}
	// With the cookie the app is reached; the cookie itself is not forwarded.
	resp := f.do("GET", "/page", map[string]string{"Cookie": member(tok) + "; app_session=s1; " + stateBase + "abc=x; " + shareBase + "=y; __Host-berth_gate=z"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	got := f.last()
	if c := got.Header.Get("Cookie"); c != "app_session=s1" {
		t.Fatalf("app saw cookies %q", c)
	}
	// A cookie for another host (copied over) does not work.
	other := f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: "web-pr-2.acme.preview.example.com"})
	if resp := f.do("GET", "/page", map[string]string{"Cookie": member(other)}, nil); resp.StatusCode != 401 {
		t.Fatalf("other host's cookie: %d", resp.StatusCode)
	}
	// The token alone (leaked from a callback URL) is useless without the browser's bind cookie.
	if resp := f.do("GET", "/page", map[string]string{"Cookie": CookiePlain + "=" + tok}, nil); resp.StatusCode != 401 {
		t.Fatalf("unbound token: %d", resp.StatusCode)
	}
	// Logout: GET only asks; a POST from another origin (or without any origin) is refused.
	resp = f.do("GET", "/_berth/logout", map[string]string{"Cookie": member(tok)}, nil)
	if resp.StatusCode != 200 || len(resp.Cookies()) != 0 || !strings.Contains(readAll(t, resp.Body), `method="post"`) {
		t.Fatalf("logout GET: %d %+v", resp.StatusCode, resp.Cookies())
	}
	for _, hdr := range []map[string]string{
		{"Cookie": member(tok)},
		{"Cookie": member(tok), "Origin": "https://evil.example.com"},
		{"Cookie": member(tok), "Sec-Fetch-Site": "cross-site", "Origin": "http://" + host},
	} {
		if resp := f.do("POST", "/_berth/logout", hdr, nil); resp.StatusCode != 403 || len(resp.Cookies()) != 0 {
			t.Fatalf("logout POST %v: %d", hdr, resp.StatusCode)
		}
	}
	for _, hdr := range []map[string]string{
		{"Cookie": member(tok), "Origin": "http://" + host},
		{"Cookie": member(tok), "Sec-Fetch-Site": "same-origin"},
	} {
		resp = f.do("POST", "/_berth/logout", hdr, nil)
		cleared := map[string]bool{}
		for _, c := range resp.Cookies() {
			if c.MaxAge < 0 {
				cleared[c.Name] = true
			}
		}
		if resp.StatusCode != 303 || resp.Header.Get("Location") != "/_berth/logout?done=1" || !cleared[CookiePlain] || !cleared[bindBase] {
			t.Fatalf("logout POST %v: %d %+v", hdr, resp.StatusCode, resp.Cookies())
		}
	}
}

func TestHeaders(t *testing.T) {
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) { h.ForwardUser = true })
	tok := f.gateToken()
	resp := f.do("GET", "/x?a=1&_berth_share=zzz", map[string]string{
		"Cookie":            CookieSecure + "=" + tok + "; __Host-" + bindBase + "=" + testBind,
		"X-Berth-User":      "admin@evil.example.com",
		"X-Berth-Anything":  "1",
		"X-Forwarded-For":   "203.0.113.9",
		"X-Forwarded-Proto": "https",
		"Accept":            "application/json",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	got := f.last()
	if got.Header.Get("X-Berth-User") != "dev@example.com" || got.Header.Get("X-Berth-Anything") != "" {
		t.Fatalf("berth headers: %v", got.Header)
	}
	if got.Host != host || got.Header.Get("X-Forwarded-For") != "203.0.113.9" || got.Header.Get("X-Forwarded-Proto") != "https" || got.Header.Get("X-Forwarded-Host") != host {
		t.Fatalf("forwarding: host %q %v", got.Host, got.Header)
	}
	if got.URL.RawQuery != "a=1" {
		t.Fatalf("query = %q", got.URL.RawQuery)
	}
	// Without the opt-in no identity header at all, even a spoofed one.
	f2 := newFixture(t, htmlApp(), nil)
	f2.do("GET", "/", map[string]string{"Cookie": member(f2.gateToken()), "X-Berth-User": "spoof@example.com"}, nil)
	if v := f2.last().Header.Get("X-Berth-User"); v != "" {
		t.Fatalf("X-Berth-User = %q", v)
	}
}

func TestShareLinks(t *testing.T) {
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) { h.ForwardUser = true })
	share := f.token(gatetoken.Claims{Type: gatetoken.TypeShare, JTI: "shr_1"})
	// Browser: cookie set, token removed from the URL.
	resp := f.do("GET", "/p?x=1&_berth_share="+url.QueryEscape(share), browser, nil)
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/p?x=1" {
		t.Fatalf("share redirect: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	var ck *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == shareBase {
			ck = c
		}
	}
	if ck == nil || ck.Value != share || len(resp.Cookies()) != 1 {
		t.Fatalf("cookies = %+v", resp.Cookies())
	}
	resp = f.do("GET", "/p?x=1", map[string]string{"Cookie": shareBase + "=" + share}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("with share cookie: %d", resp.StatusCode)
	}
	if f.last().Header.Get("X-Berth-User") != "" {
		t.Fatal("share visitors have no identity to forward")
	}
	// API client with the token in the query: let through once, token stripped.
	resp = f.do("GET", "/api?_berth_share="+url.QueryEscape(share), nil, nil)
	if resp.StatusCode != 200 || f.last().URL.RawQuery != "" {
		t.Fatalf("api share: %d %q", resp.StatusCode, f.last().URL.RawQuery)
	}
	// A share link of another environment does not open this one.
	other := f.token(gatetoken.Claims{Type: gatetoken.TypeShare, Env: "env_2", JTI: "shr_2"})
	if resp := f.do("GET", "/?_berth_share="+url.QueryEscape(other), browser, nil); resp.StatusCode != 302 || !strings.Contains(resp.Header.Get("Location"), "/gate/authorize") {
		t.Fatalf("other env share: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	// Revoked: the cookie stops working with the next table.
	f.apply(&agentpb.ApplyEdge{Version: "0000000000000002-b", Hosts: []*agentpb.EdgeHost{{Host: host, OrgId: "org_a", EnvId: "env_1", Protected: true,
		Backends: []*agentpb.EdgeBackend{{Url: f.backend.URL}}}}, GatePublicKeys: [][]byte{f.priv.Public().(ed25519.PublicKey)},
		RevokedShareIds: []string{"shr_1"}, PanelUrl: "https://panel.example.com"})
	for _, c := range []string{shareBase + "=" + share, CookiePlain + "=" + share} { // the second: as older edges stored it
		if resp := f.do("GET", "/p", map[string]string{"Cookie": c}, nil); resp.StatusCode != 401 {
			t.Fatalf("revoked share %s: %d", c, resp.StatusCode)
		}
	}
	// Expired share token.
	f.advance(2 * time.Hour)
	if resp := f.do("GET", "/p", map[string]string{"Cookie": member(f.gateToken())}, nil); resp.StatusCode != 200 {
		t.Fatalf("fresh gate token after clock move: %d", resp.StatusCode)
	}
	if resp := f.do("GET", "/p?_berth_share="+url.QueryEscape(share), nil, nil); resp.StatusCode != 401 {
		t.Fatalf("expired share: %d", resp.StatusCode)
	}
}

func TestKeyRotation(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	old := f.gateToken()
	_, next, _ := ed25519.GenerateKey(rand.Reader)
	ae := &agentpb.ApplyEdge{Version: "0000000000000002-b", Hosts: []*agentpb.EdgeHost{{Host: host, OrgId: "org_a", EnvId: "env_1", Protected: true,
		Backends: []*agentpb.EdgeBackend{{Url: f.backend.URL}}}}, PanelUrl: "https://panel.example.com",
		GatePublicKeys: [][]byte{next.Public().(ed25519.PublicKey), f.priv.Public().(ed25519.PublicKey)}}
	f.apply(ae)
	if resp := f.do("GET", "/", map[string]string{"Cookie": member(old)}, nil); resp.StatusCode != 200 {
		t.Fatalf("previous key: %d", resp.StatusCode)
	}
	ae.Version, ae.GatePublicKeys = "0000000000000003-c", [][]byte{next.Public().(ed25519.PublicKey)}
	f.apply(ae)
	if resp := f.do("GET", "/", map[string]string{"Cookie": member(old)}, nil); resp.StatusCode != 401 {
		t.Fatalf("dropped key: %d", resp.StatusCode)
	}
	// An older table is ignored.
	if err := f.edge.Apply(&agentpb.ApplyEdge{Version: "0000000000000001-z"}); err == nil {
		t.Fatal("stale table applied")
	}
	if f.edge.Version() != "0000000000000003-c" {
		t.Fatalf("version = %s", f.edge.Version())
	}
}

func TestInjection(t *testing.T) {
	big := strings.Repeat("a", 6<<20)
	gz := func(s string) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = io.WriteString(zw, s)
		_ = zw.Close()
		return b.Bytes()
	}
	var mu sync.Mutex
	var acceptEnc string
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		acceptEnc = r.Header.Get("Accept-Encoding")
		mu.Unlock()
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(pageHTML)))
			_, _ = io.WriteString(w, pageHTML)
		case "/upper":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<HTML><BODY>x</BODY></HTML>")
		case "/gzip":
			// A backend that ignores Accept-Encoding: identity.
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gz(pageHTML))
		case "/br":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, "not really brotli </body>")
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"html":"</body>"}`)
		case "/download":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Disposition", `attachment; filename="page.html"`)
			_, _ = io.WriteString(w, pageHTML)
		case "/big":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, big+"</body>")
		case "/nobody":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<p>fragment</p>")
		case "/404":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(404)
			_, _ = io.WriteString(w, pageHTML)
		}
	})
	f := newFixture(t, app, func(h *agentpb.EdgeHost) { h.Protected = false })
	injected := strings.Replace(pageHTML, "</body>", Snippet+"</body>", 1)
	cases := []struct {
		path, accept, want, wantEnc string
	}{
		{"/html", "text/html", injected, ""},
		{"/upper", "text/html", "<HTML><BODY>x" + Snippet + "</BODY></HTML>", ""},
		{"/gzip", "text/html", injected, ""},
		{"/br", "text/html", "not really brotli </body>", "br"},
		{"/json", "text/html", `{"html":"</body>"}`, ""},
		{"/download", "text/html", pageHTML, ""},
		{"/nobody", "text/html", "<p>fragment</p>", ""},
		{"/404", "text/html", pageHTML, ""},
		{"/html", "application/json", pageHTML, ""}, // fetch/XHR: no injection
	}
	for _, tc := range cases {
		t.Run(tc.path+" "+tc.accept, func(t *testing.T) {
			resp := f.do("GET", tc.path, map[string]string{"Accept": tc.accept, "Accept-Encoding": "gzip, br"}, nil)
			body := readAll(t, resp.Body)
			if body != tc.want {
				t.Fatalf("body = %.200q", body)
			}
			if got := resp.Header.Get("Content-Encoding"); got != tc.wantEnc {
				t.Fatalf("Content-Encoding = %q", got)
			}
			if cl := resp.Header.Get("Content-Length"); cl != "" && cl != strconv.Itoa(len(body)) {
				t.Fatalf("Content-Length %s for %d bytes", cl, len(body))
			}
		})
	}
	resp := f.do("GET", "/html", map[string]string{"Accept": "text/html", "Accept-Encoding": "gzip"}, nil)
	if resp.Header.Get("ETag") != `W/"v1"` || resp.ContentLength != -1 || resp.Header.Get("Content-Length") != "" {
		t.Fatalf("etag %q length %d", resp.Header.Get("ETag"), resp.ContentLength)
	}
	mu.Lock()
	if acceptEnc != "identity" {
		t.Fatalf("navigation asked upstream for %q", acceptEnc)
	}
	mu.Unlock()
	// Large pages are injected too (streamed, nothing is buffered beyond the tail).
	resp = f.do("GET", "/big", map[string]string{"Accept": "text/html"}, nil)
	if b := readAll(t, resp.Body); b != big+Snippet+"</body>" {
		t.Fatalf("large page: %d bytes", len(b))
	}
	// Toolbar off: never injected.
	f.apply(&agentpb.ApplyEdge{Version: "0000000000000002-b", Hosts: []*agentpb.EdgeHost{{Host: host, OrgId: "org_a", EnvId: "env_1",
		Backends: []*agentpb.EdgeBackend{{Url: f.backend.URL}}}}})
	if b := readAll(t, f.do("GET", "/html", browser, nil).Body); b != pageHTML {
		t.Fatalf("toolbar off: %q", b)
	}
	if resp := f.do("GET", "/_berth/toolbar.json", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("toolbar.json without toolbar: %d", resp.StatusCode)
	}
}

func TestToolbarEndpoints(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	// Assets are public; metadata needs the gate on protected hosts.
	for _, p := range []string{"/_berth/toolbar.js", "/_berth/toolbar.css"} {
		resp := f.do("GET", p, nil, nil)
		if resp.StatusCode != 200 || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}
	if resp := f.do("GET", "/_berth/toolbar.json", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("toolbar.json unauthenticated: %d", resp.StatusCode)
	}
	resp := f.do("GET", "/_berth/toolbar.json", map[string]string{"Cookie": member(f.gateToken())}, nil)
	body := readAll(t, resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(body, `"name":"pr-1"`) || strings.Contains(body, "javascript:") || !strings.Contains(body, `"open":"https://panel.example.com/`) {
		t.Fatalf("toolbar.json: %d %s", resp.StatusCode, body)
	}
	if resp := f.do("GET", "/_berth/nope", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("unknown berth path: %d", resp.StatusCode)
	}
	if f.count() != 0 {
		t.Fatal("/_berth/ reached the app")
	}
}

func TestWebSocket(t *testing.T) {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "upgrade required", 426)
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = brw.Flush()
		line, _ := brw.ReadString('\n')
		_, _ = brw.WriteString("echo:" + line)
		_ = brw.Flush()
	})
	f := newFixture(t, app, nil)
	conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nCookie: %s\r\nSec-WebSocket-Key: x\r\nSec-WebSocket-Version: 13\r\n\r\n", host, member(f.gateToken()))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	fmt.Fprint(conn, "hello\n")
	line, err := br.ReadString('\n')
	if err != nil || line != "echo:hello\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}
	// Without the cookie the upgrade is refused before the app.
	n := f.count()
	c2, _ := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	defer c2.Close()
	fmt.Fprintf(c2, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n", host)
	r2, err := http.ReadResponse(bufio.NewReader(c2), nil)
	if err != nil || r2.StatusCode != 401 || f.count() != n {
		t.Fatalf("unauthenticated upgrade: %v %v", r2, err)
	}
}

func TestStreaming(t *testing.T) {
	release := make(chan struct{})
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: two\n\n")
	})
	f := newFixture(t, app, func(h *agentpb.EdgeHost) { h.Protected = false })
	resp := f.do("GET", "/events", map[string]string{"Accept": "text/event-stream"}, nil)
	br := bufio.NewReader(resp.Body)
	done := make(chan string, 1)
	go func() { l, _ := br.ReadString('\n'); done <- l }()
	select {
	case l := <-done:
		if l != "data: one\n" {
			t.Fatalf("first event %q", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the first event was buffered")
	}
	close(release)
}

func TestBalancing(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	mk := func(name string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[name]++
			mu.Unlock()
		}))
		t.Cleanup(s.Close)
		return s
	}
	a, b := mk("a"), mk("b")
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadURL := "http://" + dead.Addr().String()
	dead.Close()
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) {
		h.Protected = false
		h.Backends = []*agentpb.EdgeBackend{{Url: a.URL, Weight: 90}, {Url: b.URL, Weight: 10}, {Url: deadURL, Weight: 50}}
	})
	for i := range 150 {
		if resp := f.do("GET", "/", nil, nil); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d (a dead backend must be skipped)", i, resp.StatusCode)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if hits["a"]+hits["b"] != 150 || hits["a"] < 110 || hits["b"] < 8 {
		t.Fatalf("hits = %v", hits)
	}
}

func TestApplyValidation(t *testing.T) {
	e := New(Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: []*agentpb.EdgeHost{
		{Host: "Bad Host"},
		{Host: "ok.example.com", Backends: []*agentpb.EdgeBackend{{Url: "https://x:1"}, {Url: "http://u:p@x:1"}, {Url: "http://127.0.0.1:9/path"}, {Url: "http://127.0.0.1:9"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	tab := e.tab.Load()
	if len(tab.hosts) != 1 || len(tab.hosts["ok.example.com"].pool.backends) != 1 {
		t.Fatalf("hosts = %v", tab.hosts)
	}
	for _, a := range []string{"0.0.0.0:18090", "10.0.0.1:18090", "localhost:18090"} {
		if err := New(Config{Addr: a}).ListenAndServe(context.Background()); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("%s: %v", a, err)
		}
	}
}

type testTimeoutErr struct{}

func (testTimeoutErr) Error() string   { return "i/o timeout" }
func (testTimeoutErr) Timeout() bool   { return true }
func (testTimeoutErr) Temporary() bool { return true }

type errRoundTripper struct{ err error }

func (e errRoundTripper) RoundTrip(*http.Request) (*http.Response, error) { return nil, e.err }

func TestBackendErrorClassificationAndEdgeLogs(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantMsg    string
	}{
		{
			name:       "upstream EOF",
			err:        io.EOF,
			wantStatus: http.StatusBadGateway,
			wantMsg:    "edge: backend error (upstream closed connection)",
		},
		{
			name:       "upstream unexpected EOF",
			err:        fmt.Errorf("read: %w", io.ErrUnexpectedEOF),
			wantStatus: http.StatusBadGateway,
			wantMsg:    "edge: backend error (upstream closed connection)",
		},
		{
			name:       "server closed idle connection",
			err:        errors.New("http: server closed idle connection"),
			wantStatus: http.StatusBadGateway,
			wantMsg:    "edge: backend error (upstream closed connection)",
		},
		{
			name:       "connection reset",
			err:        &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
			wantStatus: http.StatusBadGateway,
			wantMsg:    "edge: backend error (connection reset)",
		},
		{
			name:       "broken pipe",
			err:        &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE},
			wantStatus: http.StatusBadGateway,
			wantMsg:    "edge: backend error (connection reset)",
		},
		{
			name:       "connection refused",
			err:        &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			wantStatus: http.StatusBadGateway,
			wantMsg:    "edge: backend error (connection refused)",
		},
		{
			name:       "dial failed",
			err:        &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("no route to host")},
			wantStatus: http.StatusBadGateway,
			wantMsg:    "edge: backend error (dial failed)",
		},
		{
			name:       "context deadline exceeded",
			err:        context.DeadlineExceeded,
			wantStatus: http.StatusGatewayTimeout,
			wantMsg:    "edge: backend error (timeout)",
		},
		{
			name:       "net timeout",
			err:        &net.OpError{Op: "dial", Net: "tcp", Err: testTimeoutErr{}},
			wantStatus: http.StatusGatewayTimeout,
			wantMsg:    "edge: backend error (timeout)",
		},
		{
			name:       "no healthy backend",
			err:        errNoBackend,
			wantStatus: http.StatusServiceUnavailable,
			wantMsg:    "edge: backend error (no healthy backend)",
		},
		{
			name:       "generic error",
			err:        errors.New("secret-backend-detail"),
			wantStatus: http.StatusBadGateway,
			wantMsg:    "edge: backend error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !core.ValidEdgeLogMessage(tc.wantMsg) {
				t.Fatalf("wantMsg %q is not allowlisted in core.ValidEdgeLogMessage", tc.wantMsg)
			}
			buf := edgelog.New()
			srv := New(Config{
				Log:       slog.New(buf.Handler(slog.NewTextHandler(io.Discard, nil))),
				Transport: errRoundTripper{err: tc.err},
			})
			if err := srv.Apply(&agentpb.ApplyEdge{
				Version: "1",
				Hosts: []*agentpb.EdgeHost{{
					Host:     "secret-tenant.example.com",
					Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999"}},
				}},
			}); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodPost, "http://secret-tenant.example.com/api/event", strings.NewReader(`{"ok":true}`))
			req.Host = "secret-tenant.example.com"
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			entries := buf.Snapshot().Entries
			var found *core.EdgeLogEntry
			for i := range entries {
				if entries[i].Message == tc.wantMsg {
					found = &entries[i]
					break
				}
			}
			if found == nil {
				t.Fatalf("edge logs = %+v, want entry with message %q", entries, tc.wantMsg)
			}
			if found.Level != slog.LevelWarn.String() {
				t.Fatalf("level = %q, want %q", found.Level, slog.LevelWarn.String())
			}
			if strings.Contains(found.Message, "secret-tenant") || strings.Contains(found.Message, "secret-backend-detail") {
				t.Fatalf("edge log message leaked sensitive attribute: %q", found.Message)
			}
		})
	}
}

func TestBackendErrorWarnRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	buf := edgelog.New()
	srv := New(Config{
		Log:       slog.New(buf.Handler(slog.NewTextHandler(io.Discard, nil))),
		Now:       func() time.Time { return now },
		Transport: errRoundTripper{err: io.EOF},
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:     "burst.example.com",
			Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	fire := func() {
		req := httptest.NewRequest(http.MethodPost, "http://burst.example.com/api/event", strings.NewReader(`{}`))
		req.Host = "burst.example.com"
		srv.ServeHTTP(httptest.NewRecorder(), req)
	}

	// Burst of 5 errors at the same instant: 1 WARN + 4 DEBUG.
	for range 5 {
		fire()
	}
	// Still within 1 s window: stays DEBUG.
	now = now.Add(500 * time.Millisecond)
	fire()
	// Past 1 s window: emits WARN again.
	now = now.Add(500 * time.Millisecond)
	fire()

	var warns, debugs int
	for _, e := range buf.Snapshot().Entries {
		if e.Message != "edge: backend error (upstream closed connection)" {
			continue
		}
		switch e.Level {
		case slog.LevelWarn.String():
			warns++
		case slog.LevelDebug.String():
			debugs++
		}
	}
	if warns != 2 || debugs != 5 {
		t.Fatalf("warns=%d debugs=%d, want 2 warns and 5 debugs", warns, debugs)
	}
}
