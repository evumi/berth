package edge

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/gatetoken"
)

// Cookies. Over https every Berth cookie has the __Host- prefix (Secure, Path=/, no Domain), so
// no other hostname can set or overwrite it, and only the prefixed names are read: a plain-named
// cookie a sibling hostname set with Domain=<parent> is ignored. Plain http (local development
// without Traefik's TLS) cannot use the prefix and reads the plain names.
//
//   - gate:   a member's gate token (TypeGate), bound to the bind cookie.
//   - share:  a share token (TypeShare) the edge took from a share link.
//   - bind:   a random browser secret. A gate token carries its hash (in the nonce) and is only
//     accepted together with it, so a token that leaks (the callback URL, a log) is useless alone.
//   - gate_state_<id>: one per login flow, so concurrent logins do not clobber each other.
//   - gate_retry: a failed callback restarts the login once; a second failure shows a page.
const (
	CookieSecure = "__Host-berth_gate"
	CookiePlain  = "berth_gate"

	gateBase    = "berth_gate"
	shareBase   = "berth_share"
	sandboxBase = "berth_sandbox"
	bindBase    = "berth_bind"
	stateBase   = "berth_gate_state_"
	retryBase   = "berth_gate_retry"
	hostPrefix  = "__Host-"

	// ShareParam carries a share token in a URL.
	ShareParam = "_berth_share"
	// SandboxTokenParam carries a sandbox preview access token in a URL (stripped via cookie redirect for browsers).
	SandboxTokenParam = "_berth_sandbox_token"
	// SandboxTokenHeader carries a sandbox preview access token for programmatic callers.
	SandboxTokenHeader = "X-Berth-Sandbox-Token"
	// UserHeader names the gated visitor (email) for projects that opt in.
	UserHeader = "X-Berth-User"
	// RequestIDHeader carries the edge's request id to the app; the app echoes nothing back.
	RequestIDHeader     = "X-Berth-Request-Id"
	ClientIPHeader      = "X-Berth-Client-IP"
	ClientCountryHeader = "X-Berth-Client-Country"
	// City-level location, set only while the platform's city setting is on (clientlocation.go).
	ClientCityHeader      = "X-Berth-Client-City"
	ClientRegionHeader    = "X-Berth-Client-Region"
	ClientLatitudeHeader  = "X-Berth-Client-Latitude"
	ClientLongitudeHeader = "X-Berth-Client-Longitude"
	prefixPath            = "/_berth/"
	stateTTL              = 10 * time.Minute
	bindTTL               = 30 * 24 * time.Hour
	retryTTL              = 2 * time.Minute
	// maxStates bounds the per-flow state cookies of one browser; the oldest go first.
	maxStates = 4
)

// The gate token nonce (the state the panel echoes) is fixed-width base64url, inside the
// panel's ^[A-Za-z0-9_-]{16,64}$: flow id (8 hex of the unix time + 4 random), the flow's state
// secret, and the hash of the bind cookie.
const (
	flowIDLen   = 12
	stateSecLen = 16
	bindHashLen = 22
	nonceLen    = flowIDLen + stateSecLen + bindHashLen
	bindLen     = 43 // 32 random bytes
)

type visitor struct {
	claims    *gatetoken.Claims
	stripAuth bool // true when Authorization: Bearer carried the sandbox preview token
}

func cookieName(base string, secure bool) string {
	if secure {
		return hostPrefix + base
	}
	return base
}

// cookie returns the value of the scheme's cookie (see the comment on the names).
func cookie(r *http.Request, base string, secure bool) string {
	c, err := r.Cookie(cookieName(base, secure))
	if err != nil {
		return ""
	}
	return c.Value
}

func setCookie(w http.ResponseWriter, base, value string, maxAge int, secure bool) {
	http.SetCookie(w, &http.Cookie{Name: cookieName(base, secure), Value: value, Path: "/", MaxAge: maxAge, Secure: secure,
		HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func clearCookie(w http.ResponseWriter, base string, secure bool) {
	setCookie(w, base, "", -1, secure)
}

type reqStateKey struct{}

// reqState consolidates per-request edge state into a single pooled struct attached once
// to the request context, avoiding per-request ReverseProxy, poolTransport, closure, and
// multiple context.WithValue allocations on the hot proxy path.
type reqState struct {
	ipCache    reqClientIPCache
	timing     upstreamTiming
	latencyReq latencyRequest
	wafResp    wafResponseState
	hasWAFResp bool
	idRW       identityResponseWriter
	det        detRequest
	// gatewayResult is 1 + the gateway* result of a signed request, 0 without a signature.
	gatewayResult uint8
	gatewayUnsure bool // the signature holds, and may have been used before

	e         *hostEntry
	v         *visitor
	rid       string
	inReq     *http.Request
	pool      *pool
	geo       *geoChoice
	broken    *atomic.Bool
	inject    bool
	protected bool
}

var reqStatePool = sync.Pool{
	New: func() any { return new(reqState) },
}

func acquireReqState() *reqState {
	return reqStatePool.Get().(*reqState)
}

func releaseReqState(st *reqState) {
	if st == nil {
		return
	}
	*st = reqState{}
	reqStatePool.Put(st)
}

func reqStateOf(r *http.Request) *reqState {
	if r == nil {
		return nil
	}
	st, _ := r.Context().Value(reqStateKey{}).(*reqState)
	return st
}

// ridRandPool pools ChaCha8 PRNGs seeded from crypto/rand for high-throughput non-secret
// correlation IDs (X-Berth-Request-Id). Security tokens (bind, state, CSRF, PoW, CSP nonces,
// WAF transactions) ALWAYS stay on crypto/rand directly.
var ridRandPool = sync.Pool{
	New: func() any {
		var seed [32]byte
		if _, err := rand.Read(seed[:]); err != nil {
			panic(err)
		}
		return randv2.NewChaCha8(seed)
	},
}

func fastRequestID() string {
	rng := ridRandPool.Get().(*randv2.ChaCha8)
	v := rng.Uint64()
	ridRandPool.Put(rng)
	var raw [8]byte
	binary.LittleEndian.PutUint64(raw[:], v)
	var enc [11]byte // base64.RawURLEncoding.EncodedLen(8) == 11
	base64.RawURLEncoding.Encode(enc[:], raw[:])
	return string(enc[:])
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t := s.tab.Load()
	host := hostOnly(r.Host)
	e := t.hosts[host]
	rid := fastRequestID()
	// Set once here: the proxied response copies the app's headers on top of these.
	h := w.Header()
	h.Set("Server", errorpage.ServerName)
	berthID := errorpage.ID(s.tag, deploymentOf(e), rid)
	h.Set("X-Berth-Id", berthID)
	h.Set("Server-Timing", s.ingressTiming)
	if e == nil {
		// The cache's Prometheus text, for a scraper on this node: the listener is loopback
		// only and Traefik routes by tenant hostname, so a loopback Host never comes from a
		// client (docs/EDGE-CACHE.md "Observability").
		if r.URL.Path == "/_berth/metrics" && s.cache != nil && isLoopbackHost(host) {
			s.cache.writeMetrics(w)
			s.writeMetrics(w)
			return
		}
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.NotFound, RequestID: rid})
		return
	}
	// Only attach pooled reqState when a downstream stage uses it (proxy, WAF, gate,
	// attack mode, latency tracking, or artifact proxy). Pure static/redirect hits skip the
	// r.WithContext + context.WithValue allocations entirely.
	var st *reqState
	if e.storage != nil || e.static == nil || e.waf != nil ||
		e.cfg.GetProtected() || e.attackMode != nil || e.detect != nil || e.gateway != nil || s.detect.bans.blocks.n.Load() > 0 ||
		(e.cfg.GetServiceId() != "" && e.cfg.GetEnvId() != "") ||
		(e.static != nil && len(e.static.proxies) > 0) {
		st = acquireReqState()
		defer releaseReqState(st)
		r = r.WithContext(context.WithValue(r.Context(), reqStateKey{}, st))
	}

	s.admitGateway(r, e, st)
	if !s.admitAddress(w, r, e, rid) {
		return
	}
	if e.storage != nil {
		// Before /_berth/: a bucket may hold a key under that prefix, and a storage host
		// serves none of the edge's own endpoints.
		s.serveStorage(w, r, t, e, rid)
		return
	}
	secure := isHTTPS(r)
	// Unlike the gate callback or toolbar, artifact state always passes
	// through the site's normal gate, traffic accounting and WAF.
	state := e.static != nil && !e.static.waiting && e.cfg.GetStatic().GetStateEnabled() && strings.HasPrefix(r.URL.Path, statePath)
	if !state && strings.HasPrefix(r.URL.Path, prefixPath) {
		s.serveBerth(w, r, t, e, host, secure, rid)
		return
	}
	var v *visitor
	if e.cfg.GetProtected() {
		var ok bool
		if v, ok = s.gate(w, r, t, e, host, secure, rid); !ok {
			return
		}
	}
	// Before everything that costs something: a banned client does not solve challenges, use the
	// WAF or wake a sleeping service, and a flood of refusals is not one traffic event each (the
	// detection counts them).
	if e.detect != nil && !s.detectAdmit(w, r, e, &st.det, rid) {
		return
	}
	w, finishTraffic := s.startEdgeTraffic(w, r, t, e, host, rid)
	defer finishTraffic()
	tw, _ := w.(*trafficResponseWriter)
	w, finishTrace := s.startEdgeTrace(w, r, e, host, rid, berthID)
	defer finishTrace()
	if e.detect != nil && tw != nil {
		judged := r
		defer func() { s.detectFinish(judged, e, &st.det, tw.status) }()
	}
	if !s.checkAttackMode(w, r, t, e, host, secure, rid) {
		return
	}
	var releaseWAF func()
	r, releaseWAF = s.prepareWAFResponse(r, e)
	defer releaseWAF()
	if !s.inspectWAF(w, r, e, rid) {
		return
	}
	if st != nil {
		st.det.reached = true
	}
	if state {
		s.serveArtifactState(w, r, e, v, rid)
		return
	}
	if !s.scriptRequest(w, r, e) {
		return
	}
	if s.serveRedirect(w, r, e) {
		return
	}
	if e.cfg.GetServiceId() != "" && e.cfg.GetEnvId() != "" {
		lr := s.latency.trackInto(&st.latencyReq, e.cfg.GetServiceId(), e.cfg.GetEnvId())
		defer lr.finish()
		st.ipCache.latency = lr
	}
	if e.static != nil {
		if s.proxyArtifact(w, r, t, e, v, rid) {
			return
		}
		s.serveStatic(w, r, t, e, v, rid)
		return
	}
	s.proxy(w, r, t, e, v, rid)
}

// serveStorage answers a public bucket's domain: the request allow-list, then the cache and
// the storage service (storage.go).
func (s *Server) serveStorage(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, rid string) {
	if !storageRequestAllowed(r) {
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.NotFound, RequestID: rid})
		return
	}
	if storageOverride(r) {
		http.Error(w, "response-* query parameters are not supported on a public bucket domain", http.StatusBadRequest)
		return
	}
	s.proxy(w, r, t, e, nil, rid)
}

func deploymentOf(e *hostEntry) string {
	if e == nil {
		return ""
	}
	return e.cfg.GetDeployment().GetDeploymentId()
}

// gate admits a visitor with a valid (bound) gate cookie, a share token or a share cookie;
// otherwise it answers (a redirect to the panel login for browsers, 401 for everything else)
// and returns false. A member's gate cookie wins over a share link opened in the same browser.
func (s *Server) gate(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string, secure bool, rid string) (*visitor, bool) {
	now := s.cfg.Now()
	rest, shareTok, hasShare := cutParam(r.URL.RawQuery, ShareParam)
	rest, sbxTok, hasSbxParam := cutParam(rest, SandboxTokenParam)
	stripTokenParams := func() {
		// Keep tokens out of the address bar, history, caches and Referer from here on.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		u := *r.URL
		u.RawQuery = rest
		http.Redirect(w, r, relative(&u), http.StatusFound)
	}
	if c := s.member(r, t, e, host, secure, now); c != nil {
		if (hasShare || hasSbxParam) && wantsHTML(r) {
			stripTokenParams()
			return nil, false
		}
		return &visitor{claims: c}, true
	}
	if e.cfg.GetSandboxTokenHash() != "" {
		if tok := strings.TrimSpace(r.Header.Get(SandboxTokenHeader)); matchSandboxToken(e, tok) {
			return &visitor{}, true
		}
		if tok := bearerToken(r.Header.Get("Authorization")); matchSandboxToken(e, tok) {
			return &visitor{stripAuth: true}, true
		}
		if matchSandboxToken(e, sbxTok) {
			if wantsHTML(r) {
				setCookie(w, sandboxBase, sbxTok, int((24 * time.Hour).Seconds()), secure)
				stripTokenParams()
				return nil, false
			}
			return &visitor{}, true
		}
		if tok := cookie(r, sandboxBase, secure); matchSandboxToken(e, tok) {
			return &visitor{}, true
		}
	}
	if shareTok != "" {
		if c, err := s.verify(t, e, host, shareTok, now); err == nil && c.Type == gatetoken.TypeShare {
			if wantsHTML(r) {
				setCookie(w, shareBase, shareTok, cookieTTL(c, now), secure)
				stripTokenParams()
				return nil, false
			}
			return &visitor{claims: c}, true
		}
	}
	if tok := cookie(r, shareBase, secure); tok != "" {
		if c, err := s.verify(t, e, host, tok, now); err == nil && c.Type == gatetoken.TypeShare {
			return &visitor{claims: c}, true
		}
	}
	if wantsHTML(r) && t.panelURL != "" {
		u := *r.URL
		u.RawQuery = rest // an invalid or revoked share/sandbox token never travels on to the panel
		s.startLogin(w, r, t, host, relative(&u), secure, now)
		return nil, false
	}
	w.Header().Set("WWW-Authenticate", `Berth realm="preview"`)
	errorpage.Write(w, r, errorpage.Page{Kind: errorpage.PreviewProtected, RequestID: rid})
	return nil, false
}

func matchSandboxToken(e *hostEntry, presented string) bool {
	want := strings.ToLower(strings.TrimSpace(e.cfg.GetSandboxTokenHash()))
	if want == "" || presented == "" {
		return false
	}
	sum := sha256.Sum256([]byte(presented))
	got := hex.EncodeToString(sum[:])
	return len(got) == len(want) && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func bearerToken(authz string) string {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(authz), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(rest)
}

// member verifies the gate cookie: a gate token for this host bound to this browser. (A share
// token in the gate cookie, as edges before per-type cookies stored it, is still accepted.)
func (s *Server) member(r *http.Request, t *table, e *hostEntry, host string, secure bool, now time.Time) *gatetoken.Claims {
	tok := cookie(r, gateBase, secure)
	if tok == "" {
		return nil
	}
	c, err := s.verify(t, e, host, tok, now)
	if err != nil {
		return nil
	}
	if c.Type == gatetoken.TypeShare {
		return c
	}
	if !boundTo(c.Nonce, cookie(r, bindBase, secure)) {
		return nil
	}
	return c
}

// hasValidGateOrShareCookie reports whether r carries a valid (bound) gate cookie or valid
// share cookie for this host without redirecting or mutating response cookies.
func (s *Server) hasValidGateOrShareCookie(r *http.Request, t *table, e *hostEntry, host string, secure bool, now time.Time) bool {
	if s.member(r, t, e, host, secure, now) != nil {
		return true
	}
	if tok := cookie(r, shareBase, secure); tok != "" {
		if c, err := s.verify(t, e, host, tok, now); err == nil && c.Type == gatetoken.TypeShare {
			return true
		}
	}
	if tok := cookie(r, sandboxBase, secure); matchSandboxToken(e, tok) {
		return true
	}
	return false
}

// boundTo reports whether a gate token nonce carries the hash of this bind cookie value.
func boundTo(nonce, bind string) bool {
	if len(nonce) != nonceLen || len(bind) != bindLen {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(nonce[flowIDLen+stateSecLen:]), []byte(bindHash(bind))) == 1
}

func bindHash(bind string) string {
	h := sha256.Sum256([]byte("berth-bind\x00" + bind))
	return base64.RawURLEncoding.EncodeToString(h[:16])
}

// startLogin sends a browser to the panel: a state cookie for this flow, the bind cookie (kept
// when the browser has one), and the nonce the panel puts into the gate token.
func (s *Server) startLogin(w http.ResponseWriter, r *http.Request, t *table, host, rd string, secure bool, now time.Time) {
	bind := cookie(r, bindBase, secure)
	if len(bind) != bindLen || !isB64(bind) {
		bind = randomB64(32)
	}
	setCookie(w, bindBase, bind, int(bindTTL.Seconds()), secure)
	// Bound the flows: the oldest states go when a browser keeps starting logins it never ends.
	states := stateIDs(r, secure)
	for i := 0; i+maxStates-1 < len(states); i++ {
		clearCookie(w, stateBase+states[i], secure)
	}
	id := fmt.Sprintf("%08x", uint32(now.Unix())) + randomB64(3)
	sec := randomB64(12)
	setCookie(w, stateBase+id, sec, int(stateTTL.Seconds()), secure)
	nonce := id + sec + bindHash(bind)
	w.Header().Set("Cache-Control", "no-store")
	q := url.Values{"host": {host}, "rd": {rd}, "state": {nonce}}
	http.Redirect(w, r, t.panelURL+"/gate/authorize?"+q.Encode(), http.StatusFound)
}

// stateIDs lists the flow ids of the request's state cookies, oldest first (ids start with
// the hex time).
func stateIDs(r *http.Request, secure bool) []string {
	prefix := cookieName(stateBase, secure)
	var ids []string
	for _, c := range r.Cookies() {
		if id, ok := strings.CutPrefix(c.Name, prefix); ok && len(id) == flowIDLen {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// verify checks a token for this host: signature, expiry, the host's org and environment, the
// hostname for gate tokens, and the revocation list for share tokens.
func (s *Server) verify(t *table, e *hostEntry, host, tok string, now time.Time) (*gatetoken.Claims, error) {
	c, err := gatetoken.Verify(tok, t.keys, now)
	if err != nil {
		return nil, err
	}
	if c.Org != e.cfg.GetOrgId() || c.Env != e.cfg.GetEnvId() {
		return nil, errWrongScope
	}
	switch c.Type {
	case gatetoken.TypeGate:
		if !strings.EqualFold(c.Host, host) {
			return nil, errWrongScope
		}
	case gatetoken.TypeShare:
		if t.revoked[c.JTI] {
			return nil, errRevoked
		}
	}
	return c, nil
}

var (
	errWrongScope = errors.New("token is for another host")
	errRevoked    = errors.New("share link revoked")
)

func cookieTTL(c *gatetoken.Claims, now time.Time) int {
	ttl := max(c.Exp-now.Unix(), 1)
	return int(ttl)
}

func randomB64(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func isB64(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// serveBerth answers /_berth/*: the login callback, logout, toolbar assets and metadata.
func (s *Server) serveBerth(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string, secure bool, rid string) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch r.URL.Path {
	case "/_berth/static-ready":
		if e.static == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]bool{"ready": !e.static.waiting})
		}
	case "/_berth/callback":
		s.callback(w, r, t, e, host, secure)
	case "/_berth/signin-failed":
		page(w, http.StatusBadRequest, "Sign-in failed", "登录失败",
			"This sign-in link is invalid or expired, or cookies are blocked for this site. Try again.",
			"登录链接无效或已过期，或此网站的 Cookie 被阻止，请重试。", gatetoken.SafeRedirect(r.URL.Query().Get("rd")))
	case "/_berth/logout":
		s.logout(w, r, secure)
	case analyticsScriptPath, analyticsEventPath, artifactAnalyticsScriptPath, artifactAnalyticsEventPath:
		s.serveAnalytics(w, r, e)
	case otelRUMTracesPath:
		s.serveOTelRUM(w, r, t, e, host, secure, rid)
	case powWasmPath:
		s.servePoWWasm(w, r)
	case powVerifyPath:
		s.servePoWVerify(w, r, t, e, host, secure)
	case core.WAFEventsPath:
		s.serveSecurityEvents(w, r, e)
	case flagsPath:
		s.serveFlags(w, r, t, e, host, secure, rid)
	case "/_berth/toolbar.js", "/_berth/toolbar.css":
		s.asset(w, r, strings.TrimPrefix(r.URL.Path, "/_berth/"))
	case "/_berth/toolbar.json":
		if e.toolbar == nil {
			http.NotFound(w, r)
			return
		}
		body := e.toolbarPublic
		if e.cfg.GetProtected() {
			if _, ok := s.gate(w, r, t, e, host, secure, rid); !ok {
				return
			}
			body = e.toolbar
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	default:
		http.NotFound(w, r)
	}
}

// logout: GET shows a confirmation (a link or image elsewhere must not sign anyone out), POST
// from this origin clears the cookies and lands on GET ?done=1.
func (s *Server) logout(w http.ResponseWriter, r *http.Request, secure bool) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if r.URL.Query().Get("done") != "" {
			page(w, http.StatusOK, "Signed out", "已退出预览登录",
				"You signed out of this preview. Your Berth login is unchanged.", "已退出此预览的登录，Berth 账号的登录不受影响。", "/")
			return
		}
		logoutConfirm(w)
	case http.MethodPost:
		if !sameOrigin(r, secure) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "cross-origin sign-out refused", http.StatusForbidden)
			return
		}
		scopes := []bool{false}
		if secure {
			scopes = []bool{true, false} // plain leftovers from http go too
		}
		for _, sec := range scopes {
			for _, b := range []string{gateBase, shareBase, sandboxBase, bindBase} {
				if _, err := r.Cookie(cookieName(b, sec)); err == nil {
					clearCookie(w, b, sec)
				}
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, "/_berth/logout?done=1", http.StatusSeeOther)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// sameOrigin: the browser says the request comes from this origin (Sec-Fetch-Site), or its
// Origin header is this host. Requests with neither are refused.
func sameOrigin(r *http.Request, secure bool) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" {
		return sfs == "same-origin"
	}
	o := r.Header.Get("Origin")
	if o == "" || o == "null" {
		return false
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	scheme := "http"
	if secure {
		scheme = "https"
	}
	return u.Scheme == scheme && strings.EqualFold(u.Host, r.Host)
}

// callback is where /gate/authorize sends the browser with a fresh gate token. The token's
// nonce must name a login flow this browser started (its state cookie) and this browser's bind
// cookie, so a token minted for someone else cannot be planted here (login CSRF). A refused
// callback never renders a page: its URL holds the token. It restarts the login once (another
// tab's flow, an expired state), then shows the failure on a URL without the token.
func (s *Server) callback(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string, secure bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	q := r.URL.Query()
	rd := gatetoken.SafeRedirect(q.Get("rd"))
	now := s.cfg.Now()
	tok := q.Get("t")
	c, err := s.verify(t, e, host, tok, now)
	if err == nil && c.Type != gatetoken.TypeGate {
		err = errWrongScope
	}
	var id string
	if err == nil {
		if len(c.Nonce) != nonceLen {
			err = errors.New("state mismatch")
		} else {
			id = c.Nonce[:flowIDLen]
			st := cookie(r, stateBase+id, secure)
			if subtle.ConstantTimeCompare([]byte(st), []byte(c.Nonce[flowIDLen:flowIDLen+stateSecLen])) != 1 ||
				!boundTo(c.Nonce, cookie(r, bindBase, secure)) {
				err = errors.New("state mismatch")
			}
		}
	}
	if err != nil {
		s.log.Info("edge: gate callback refused", "host", host, "err", err)
		if id != "" && cookie(r, stateBase+id, secure) != "" {
			clearCookie(w, stateBase+id, secure)
		}
		if cookie(r, retryBase, secure) == "" {
			setCookie(w, retryBase, "1", int(retryTTL.Seconds()), secure)
			http.Redirect(w, r, rd, http.StatusFound)
			return
		}
		clearCookie(w, retryBase, secure)
		http.Redirect(w, r, "/_berth/signin-failed?"+url.Values{"rd": {rd}}.Encode(), http.StatusFound)
		return
	}
	clearCookie(w, stateBase+id, secure)
	if cookie(r, retryBase, secure) != "" {
		clearCookie(w, retryBase, secure)
	}
	setCookie(w, gateBase, tok, cookieTTL(c, now), secure)
	http.Redirect(w, r, rd, http.StatusFound)
}

func relative(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return gatetoken.SafeRedirect(p)
}

// cutParam removes every name=value pair from a raw query by string surgery, keeping the other
// pairs byte for byte and in order ('&' and ';' both separate pairs). It returns the first
// value (unescaped).
func cutParam(raw, name string) (rest, value string, found bool) {
	if !strings.Contains(raw, name) && !strings.Contains(raw, "%") {
		return raw, "", false
	}
	var b strings.Builder
	first := true
	for i := 0; ; {
		j := strings.IndexAny(raw[i:], "&;")
		end := len(raw)
		if j >= 0 {
			end = i + j
		}
		seg := raw[i:end]
		k, v, _ := strings.Cut(seg, "=")
		if ku, err := url.QueryUnescape(k); err == nil && ku == name {
			if !found {
				value, _ = url.QueryUnescape(v)
				found = true
			}
		} else {
			if !first {
				b.WriteByte(raw[i-1]) // the separator before this pair
			}
			b.WriteString(seg)
			first = false
		}
		if j < 0 {
			break
		}
		i = end + 1
	}
	if !found {
		return raw, "", false
	}
	return b.String(), value, true
}

// proxy forwards to the host's backends, through the response cache where the host allows it
// (docs/EDGE-CACHE.md "Pipeline").
func (s *Server) proxy(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, v *visitor, rid string) {
	if st := reqStateOf(r); st != nil {
		st.idRW.ResponseWriter = w
		w = &st.idRW
	} else {
		w = &identityResponseWriter{ResponseWriter: w}
	}
	defer stripClientHeaders(w.Header())
	if len(e.pool.backends) == 0 {
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.DeploymentNotReady, RequestID: rid})
		return
	}
	if s.cacheApplies(e) {
		s.serveCached(w, r, e, v, rid)
		return
	}
	s.serveProxy(w, r, e, v, rid, nil)
}

// serveProxy populates the request's pooled reqState and dispatches through the Server's
// singleton httputil.ReverseProxy.
func (s *Server) serveProxy(w http.ResponseWriter, r *http.Request, e *hostEntry, v *visitor, rid string, broken *atomic.Bool) {
	st := reqStateOf(r)
	if st == nil {
		st = acquireReqState()
		defer releaseReqState(st)
		r = r.WithContext(context.WithValue(r.Context(), reqStateKey{}, st))
	}
	st.e = e
	st.v = v
	st.rid = rid
	st.inReq = r
	st.pool = e.pool
	st.geo = nil
	if e.geo != nil && !e.cfg.GetWake() {
		st.geo = s.geoChoice(r, e.geo)
	}
	st.broken = broken
	st.inject = (e.toolbar != nil || e.analytics != nil) && wantsHTML(r) && (r.Method == http.MethodGet)
	st.protected = e.cfg.GetProtected()
	st.timing.reset()
	s.rp.ServeHTTP(w, r)
}

// newReverseProxy constructs the Server's singleton ReverseProxy once in New. Per-request
// metadata rides on the pooled reqState attached to the request context.
func (s *Server) newReverseProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:  s.poolTr,
		BufferPool: s.proxyPool,
		Rewrite: func(pr *httputil.ProxyRequest) {
			st := reqStateOf(pr.In)
			e, v, rid, inject := st.e, st.v, st.rid, st.inject
			out := pr.Out
			if e.storage != nil {
				rewriteStorage(pr, e.storage)
				return
			}
			out.URL.Scheme, out.URL.Host = "http", "backend"
			out.Host = pr.In.Host
			stripBerthHeaders(out.Header)
			s.setClientHeaders(pr.In, out.Header, e)
			out.Header.Set(RequestIDHeader, rid)
			forwarded(pr.In, out)
			stripGateCookies(out)
			// From the inbound query: ReverseProxy drops pairs with ';' from the outbound one,
			// and the app gets its query unchanged except for Berth's gate and sandbox tokens.
			out.URL.RawQuery = cutTokenParams(pr.In.URL.RawQuery)
			if v != nil && v.stripAuth {
				out.Header.Del("Authorization")
			}
			stripSandboxAuthHeader(out.Header, e)
			if v != nil && v.claims != nil && v.claims.Type == gatetoken.TypeGate && e.cfg.GetForwardUser() && v.claims.Email != "" {
				out.Header.Set(UserHeader, v.claims.Email)
			}
			if inject {
				// Compressed HTML would have to be decoded to inject; ask for identity instead
				// (gzip is still decoded when a backend ignores this).
				out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp == nil || resp.Request == nil {
				return nil
			}
			st := reqStateOf(resp.Request)
			if st == nil || st.e == nil {
				return nil
			}
			r, e, rid, inject, protected := st.inReq, st.e, st.rid, st.inject, st.protected
			if r == nil {
				r = resp.Request
			}
			if err := s.inspectWAFResponse(r, resp, e, rid); err != nil {
				return err
			}
			if isStream(resp) && st.ipCache.latency != nil {
				st.ipCache.latency.responded()
			}
			optedOut := analyticsOptedOut(resp.Header)
			if variesClientIdentity(resp.Header) {
				privatize(resp.Header)
			}
			stripClientHeaders(resp.Trailer)
			if resp.StatusCode != http.StatusSwitchingProtocols && (st.broken != nil || len(resp.Trailer) > 0 || resp.ContentLength < 0 || resp.ProtoMajor >= 2) {
				resp.Body = &identityTrailerBody{ReadCloser: resp.Body, trailer: resp.Trailer, broken: st.broken}
			}
			// The wake page is the panel's own and keeps its X-Berth-Error.
			if !e.cfg.GetWake() {
				stripBerthHeaders(resp.Header)
			} else {
				stripClientHeaders(resp.Header)
			}
			resp.Header.Del("Server")
			if e.storage != nil {
				e.storage.shapeResponse(resp)
			}
			stripBerthTiming(resp.Header)
			if v := st.timing.entry(); v != "" {
				resp.Header.Add("Server-Timing", v)
			}
			if protected {
				privatize(resp.Header)
			}
			if (e.toolbar != nil || e.analytics != nil) && r.Method == http.MethodGet && isHTML(resp.Header) {
				addVary(resp.Header, "Accept") // injected or not depends on Accept
			}
			if inject {
				s.injectPage(resp, pageInfo{optedOut: optedOut, analytics: e.analytics, noToolbar: e.toolbar == nil})
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			st := reqStateOf(r)
			var e *hostEntry
			var rid string
			if st != nil {
				e, rid = st.e, st.rid
			}
			if st != nil {
				st.det.reached = false // the edge answers, not the application
			}
			if errors.Is(err, errWAFBlocked) {
				errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFBlocked, RequestID: rid})
				return
			}
			if errors.Is(err, errWAFUnavailable) {
				errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFUnavailable, RequestID: rid})
				return
			}
			if errors.Is(err, context.Canceled) {
				return
			}
			s.logBackendError(r.Host, err)
			k := errorpage.UpstreamError
			if errors.Is(err, errNoBackend) {
				k = errorpage.DeploymentNotReady
				if e != nil && e.pool != nil {
					e.pool.out.Load().down(e.pool, s.cfg.Now(), true)
				}
			}
			if isTimeoutError(err) {
				k = errorpage.UpstreamTimeout
			}
			errorpage.Write(w, r, errorpage.Page{Kind: k, RequestID: rid})
		},
	}
}

// isStream: the response lasts as long as the connection does.
func isStream(resp *http.Response) bool {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return true
	}
	mt, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mt), "text/event-stream")
}

func isTimeoutError(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// isServerClosedIdleError matches Go's unexported http.errServerClosedIdle, which
// http.Transport returns when a reused keep-alive connection was closed by the upstream
// before a non-replayable request could complete.
func isServerClosedIdleError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "server closed idle connection")
}

// logBackendError logs occasional upstream failures at WARN (visible in journald and
// WARN-filtered node Edge Logs) while throttling bursts to Debug so a broken backend
// cannot amplify logs on the public hot path.
func (s *Server) logBackendError(host string, err error) {
	msg := backendErrorLogMessage(err)
	now := s.cfg.Now().UnixNano()
	if last := s.backendErrWarned.Load(); (last == 0 || now < last || now-last >= int64(backendErrWarnInterval)) && s.backendErrWarned.CompareAndSwap(last, now) {
		s.log.Warn(msg, "host", host, "err", err)
		return
	}
	s.log.Debug(msg, "host", host, "err", err)
}

// backendErrorLogMessage maps a proxy error to one of core.ValidEdgeLogMessage's fixed
// diagnostic strings so node edge logs distinguish keep-alive closes, resets, refused dials
// and timeouts without leaking raw error text or tenant hostnames across the node boundary.
func backendErrorLogMessage(err error) string {
	switch {
	case errors.Is(err, errNoBackend):
		return "edge: backend error (no healthy backend)"
	case isTimeoutError(err):
		return "edge: backend error (timeout)"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), isServerClosedIdleError(err):
		return "edge: backend error (upstream closed connection)"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "edge: backend error (connection reset)"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "edge: backend error (connection refused)"
	case isDialError(err):
		return "edge: backend error (dial failed)"
	default:
		return "edge: backend error"
	}
}

// isLoopbackHost: the Host is a loopback IP literal (what a local scraper sends).
func isLoopbackHost(host string) bool {
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && ip.IsLoopback()
}

// setClientHeaders prefers a verified Cloudflare peer, then the platform policy. Unlike
// WAF and scripts, a custom policy does not override Cloudflare here. A loopback peer
// must supply Traefik's valid forwarded chain; a direct network peer is its own IP.
func (s *Server) setClientHeaders(r *http.Request, h http.Header, e *hostEntry) {
	client, cloudflare, ok := s.clientIP(r, e)
	if !ok {
		return
	}
	country := ""
	// "Cf-Ipcountry" is CF-IPCountry in canonical form: read the map without re-canonicalising.
	if v := r.Header["Cf-Ipcountry"]; cloudflare && len(v) == 1 {
		country = v[0]
	}
	if !validCountry(country) && s.cfg.Geo != nil {
		country = s.cfg.Geo.Country(client)
	}
	if !validCountry(country) {
		country = ""
	}
	writeClientHeaders(h, client, country, s.clientLocation(r, client, cloudflare))
}

// clientIP resolves the visitor's address (see setClientHeaders); cloudflare reports that it
// came from a verified Cloudflare peer. ok is false when there is none to report.
func (s *Server) clientIP(r *http.Request, e *hostEntry) (client netip.Addr, cloudflare, ok bool) {
	policy := e.clientPolicy()
	cache := clientIPCacheOf(r)
	if cache != nil && cache.gateway.IsValid() {
		return cache.gateway, false, true
	}
	if cache != nil && cache.edgeDone && cache.edgePolicy == policy {
		return cache.edgeAddr, cache.edgeCF, cache.edgeOK
	}
	addr, peer, chain, final, parsed := cachedVantage(r, cache)
	if !parsed || (addr.IsLoopback() && chain == "") {
		if cache != nil {
			cache.edgeDone, cache.edgePolicy, cache.edgeAddr, cache.edgeCF, cache.edgeOK = true, policy, netip.Addr{}, false, false
		}
		return netip.Addr{}, false, false
	}
	// The panel ships Cloudflare's refreshed ranges; the built-in list is for old panels.
	ranges := &cloudflarePolicy
	if policy.mode == "cloudflare" && policy.cidrs > 0 {
		ranges = policy
	}
	// Both lookups start from the same peer and chain hop: work that out once.
	if final {
		client = peer
	} else if client, cloudflare = pick(r, peer, chain, ranges); !cloudflare {
		eff := policy
		if eff.mode == "cloudflare" {
			eff = &directPolicy
		}
		client, _ = pick(r, peer, chain, eff)
	}
	if addr.IsLoopback() && client.IsLoopback() {
		if cache != nil {
			cache.edgeDone, cache.edgePolicy, cache.edgeAddr, cache.edgeCF, cache.edgeOK = true, policy, netip.Addr{}, false, false
		}
		return netip.Addr{}, false, false
	}
	if cache != nil {
		cache.edgeDone, cache.edgePolicy, cache.edgeAddr, cache.edgeCF, cache.edgeOK = true, policy, client, cloudflare, true
	}
	return client, cloudflare, true
}

func validCountry(country string) bool {
	return len(country) == 2 && country != "XX" && country[0] >= 'A' && country[0] <= 'Z' && country[1] >= 'A' && country[1] <= 'Z'
}

func foldDashByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	if b == '_' {
		return '-'
	}
	return b
}

// hasFoldDashPrefix reports whether s starts with prefix (lowercase ASCII with '-'),
// folding ASCII uppercase to lowercase and '_' to '-' with zero allocations.
func hasFoldDashPrefix(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if foldDashByte(s[i]) != prefix[i] {
			return false
		}
	}
	return true
}

func equalFoldDash(s, lowerDash string) bool {
	if len(s) != len(lowerDash) {
		return false
	}
	for i := 0; i < len(lowerDash); i++ {
		if foldDashByte(s[i]) != lowerDash[i] {
			return false
		}
	}
	return true
}

func isClientIdentityHeader(name string) bool {
	const prefix = "x-berth-client-"
	if !hasFoldDashPrefix(name, prefix) {
		return false
	}
	rest := name[len(prefix):]
	switch len(rest) {
	case 2:
		return equalFoldDash(rest, "ip")
	case 4:
		return equalFoldDash(rest, "city")
	case 6:
		return equalFoldDash(rest, "region")
	case 7:
		return equalFoldDash(rest, "country")
	case 8:
		return equalFoldDash(rest, "latitude")
	case 9:
		return equalFoldDash(rest, "longitude")
	}
	return false
}

// clientIdentityHeaders are the headers the edge derives from the visitor: a response that
// varies on one of them bypasses the cache.
// clientIPKey is ClientIPHeader as Header.Set stores it, so the edge can write the map directly.
const clientIPKey = "X-Berth-Client-Ip"

var clientIdentityHeaders = []string{ClientIPHeader, ClientCountryHeader, ClientCityHeader, ClientRegionHeader, ClientLatitudeHeader, ClientLongitudeHeader}

func isBerthClientHeader(name string) bool {
	return hasFoldDashPrefix(strings.TrimPrefix(name, http.TrailerPrefix), "x-berth-client-")
}

func stripClientHeaders(h http.Header) {
	for k := range h {
		if isBerthClientHeader(k) {
			delete(h, k)
		}
	}
}

func variesClientIdentity(h http.Header) bool {
	for _, line := range h.Values("Vary") {
		for field := range strings.SplitSeq(line, ",") {
			if isClientIdentityHeader(strings.TrimSpace(field)) {
				return true
			}
		}
	}
	return false
}

type identityResponseWriter struct{ http.ResponseWriter }

func (w *identityResponseWriter) WriteHeader(code int) {
	stripClientHeaders(w.Header())
	w.ResponseWriter.WriteHeader(code)
}
func (w *identityResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *identityResponseWriter) Flush()                      { _ = http.NewResponseController(w.ResponseWriter).Flush() }
func (w *identityResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

type identityTrailerBody struct {
	io.ReadCloser
	trailer http.Header
	broken  *atomic.Bool // set when the body ends in an error (nil: nobody asks)
}

func (b *identityTrailerBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		stripClientHeaders(b.trailer)
		if err != io.EOF && b.broken != nil {
			b.broken.Store(true)
		}
	}
	return n, err
}
func (b *identityTrailerBody) Close() error {
	err := b.ReadCloser.Close()
	stripClientHeaders(b.trailer)
	return err
}

// cutTokenParams strips both Berth share and sandbox preview query parameters
// without disturbing any other query parameters.
func cutTokenParams(raw string) string {
	q, _, _ := cutParam(raw, ShareParam)
	q, _, _ = cutParam(q, SandboxTokenParam)
	return q
}

// stripSandboxTokenHeader drops X-Berth-Sandbox-Token (and '_' spellings) from h.
func stripSandboxTokenHeader(h http.Header) {
	for k := range h {
		if equalFoldDash(k, "x-berth-sandbox-token") {
			delete(h, k)
		}
	}
}

// stripSandboxAuthHeader removes Authorization when it carries the host's sandbox
// preview token (or a bsx_-prefixed token on a sandbox-token-gated host), regardless
// of whether another auth mechanism (gate cookie, X-Berth-Sandbox-Token, etc.) was
// evaluated earlier. Non-sandbox app Authorization headers are preserved.
func stripSandboxAuthHeader(h http.Header, e *hostEntry) {
	if e == nil || e.cfg.GetSandboxTokenHash() == "" {
		return
	}
	for k, vals := range h {
		if !strings.EqualFold(k, "Authorization") {
			continue
		}
		for _, val := range vals {
			tok := bearerToken(val)
			if tok != "" && (matchSandboxToken(e, tok) || strings.HasPrefix(tok, "bsx_")) {
				delete(h, k)
				break
			}
		}
	}
}

// stripBerthHeaders drops client-sent headers that name Berth's: X-Berth-* in any case, and
// spellings with '_' for '-' (CGI, WSGI and Rack servers map both to HTTP_X_BERTH_*).
func stripBerthHeaders(h http.Header) {
	for k := range h {
		if hasFoldDashPrefix(k, "x-berth-") {
			delete(h, k) // the map key itself: non-canonical keys (with '_') are not reached by Del
		}
	}
}

// privatize keeps responses behind the gate out of shared caches (a CDN in front of Traefik
// would otherwise serve them to visitors without a cookie): public and s-maxage go, private is
// added unless the response is no-store, and the response varies on Cookie.
func privatize(h http.Header) {
	var out []string
	noStore, private := false, false
	for _, line := range h.Values("Cache-Control") {
		for d := range strings.SplitSeq(line, ",") {
			d = strings.TrimSpace(d)
			if d == "" {
				continue
			}
			name, _, hasVal := strings.Cut(strings.ToLower(d), "=")
			switch strings.TrimSpace(name) {
			case "public", "s-maxage":
				continue
			case "private":
				if hasVal {
					continue // private="field" lets shared caches keep the rest
				}
				private = true
			case "no-store":
				noStore = true
			}
			out = append(out, d)
		}
	}
	if !noStore && !private {
		out = append([]string{"private"}, out...)
	}
	h.Set("Cache-Control", strings.Join(out, ", "))
	addVary(h, "Cookie")
}

func addVary(h http.Header, field string) {
	for _, line := range h["Vary"] {
		if line == field {
			return
		}
		for v := range strings.SplitSeq(line, ",") {
			v = strings.TrimSpace(v)
			if v == "*" || strings.EqualFold(v, field) {
				return
			}
		}
	}
	h["Vary"] = append(h["Vary"], field)
}

// forwarded restores the X-Forwarded-* headers Traefik set (ReverseProxy.Rewrite removes them
// from the outbound request); the edge's peer is always the local Traefik.
func forwarded(in, out *http.Request) {
	peer, _, _ := net.SplitHostPort(in.RemoteAddr)
	if v := in.Header.Values("X-Forwarded-For"); len(v) > 0 {
		out.Header["X-Forwarded-For"] = v
	} else if peer != "" {
		out.Header.Set("X-Forwarded-For", peer)
	}
	if v := in.Header.Get("X-Forwarded-Proto"); v != "" {
		out.Header.Set("X-Forwarded-Proto", v)
	} else {
		out.Header.Set("X-Forwarded-Proto", "http")
	}
	if v := in.Header.Get("X-Forwarded-Host"); v != "" {
		out.Header.Set("X-Forwarded-Host", v)
	} else {
		out.Header.Set("X-Forwarded-Host", in.Host)
	}
}

// isBerthCookie: the gate, share, bind, retry, pow, flags and state cookies, plain or __Host-.
func isBerthCookie(name string) bool {
	n := strings.TrimPrefix(name, hostPrefix)
	switch n {
	case gateBase, shareBase, sandboxBase, bindBase, retryBase, powBase, powProbeBase, flagsCookieBase, "berth_gate_state":
		return true
	}
	return strings.HasPrefix(n, stateBase)
}

// stripGateCookies removes Berth's cookies from the Cookie header: the app never sees the
// visitor's token.
func stripGateCookies(r *http.Request) {
	stripGateCookiesHeader(r.Header)
}

func stripGateCookiesHeader(h http.Header) {
	vals := h.Values("Cookie")
	if len(vals) == 0 {
		return
	}
	var keep []string
	for _, line := range vals {
		for part := range strings.SplitSeq(line, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			name, _, _ := strings.Cut(p, "=")
			if isBerthCookie(strings.TrimSpace(name)) {
				continue
			}
			keep = append(keep, p)
		}
	}
	h.Del("Cookie")
	if len(keep) > 0 {
		h.Set("Cookie", strings.Join(keep, "; "))
	}
}

func hostOnly(h string) string {
	if strings.IndexByte(h, ':') >= 0 {
		if hh, _, err := net.SplitHostPort(h); err == nil {
			h = hh
		}
	}
	h = strings.TrimSuffix(h, ".")
	for i := 0; i < len(h); i++ {
		if h[i] >= 'A' && h[i] <= 'Z' {
			return strings.ToLower(h)
		}
	}
	return h
}

// isHTTPS: Traefik terminates TLS and says so in X-Forwarded-Proto.
func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// wantsHTML: a browser navigation (GET/HEAD accepting text/html), as opposed to fetch/XHR and
// API clients, which get 401 instead of a login redirect.
func wantsHTML(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}
