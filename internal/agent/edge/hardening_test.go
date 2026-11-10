package edge

// Security review findings on preview protection (see ARCHITECTURE "Preview protection and
// toolbar"), each pinned by a test.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/gatetoken"
)

// Over https only the __Host- cookies count: a plain berth_gate tossed by a sibling hostname
// with Domain=<parent> is no identity.
func TestPlainCookieIgnoredOverHTTPS(t *testing.T) {
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) { h.ForwardUser = true })
	attacker := f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: host, Sub: "usr_attacker", Email: "attacker@example.com", Nonce: testNonce})
	for _, c := range []string{
		CookiePlain + "=" + attacker + "; " + bindBase + "=" + testBind,
		CookiePlain + "=" + attacker + "; __Host-" + bindBase + "=" + testBind,
		shareBase + "=" + f.token(gatetoken.Claims{Type: gatetoken.TypeShare}),
	} {
		resp := f.do("GET", "/", map[string]string{"Accept": "text/html", "X-Forwarded-Proto": "https", "Cookie": c}, nil)
		if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "/gate/authorize") {
			t.Fatalf("%s: status %d", c, resp.StatusCode)
		}
	}
	if f.count() != 0 {
		t.Fatal("a plain cookie over https reached the app")
	}
	// The __Host- pair works.
	resp := f.do("GET", "/", map[string]string{"Accept": "text/html", "X-Forwarded-Proto": "https",
		"Cookie": CookieSecure + "=" + attacker + "; __Host-" + bindBase + "=" + testBind}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("__Host- cookies: %d", resp.StatusCode)
	}
}

// Header names CGI/WSGI/Rack map to HTTP_X_BERTH_* never reach the app from the client.
func TestUnderscoreBerthHeadersStripped(t *testing.T) {
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) { h.ForwardUser = true })
	share := f.token(gatetoken.Claims{Type: gatetoken.TypeShare})
	resp := f.do("GET", "/?"+ShareParam+"="+url.QueryEscape(share), map[string]string{
		"Accept":       "application/json",
		"X_Berth_User": "owner@example.com",
		"x_berth-org":  "org_b",
		"X_Other":      "kept",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	for k, v := range f.last().Header {
		if k == RequestIDHeader {
			continue // the edge's own request id, never the client's
		}
		if strings.HasPrefix(strings.ReplaceAll(strings.ToLower(k), "_", "-"), "x-berth-") {
			t.Fatalf("app saw %s: %v", k, v)
		}
	}
	if f.last().Header.Get("X_other") != "kept" {
		t.Fatalf("other underscore header dropped: %v", f.last().Header)
	}
}

// jar is a tiny cookie jar for one host (the edge sets host-only cookies).
type jar map[string]string

func (j jar) take(resp *http.Response) {
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			delete(j, c.Name)
		} else {
			j[c.Name] = c.Value
		}
	}
}

func (j jar) header() string {
	var parts []string
	for k, v := range j {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

// Two navigations that both need a login (two tabs) each get their own flow; both callbacks
// succeed. A callback that does fail never renders a page (its URL holds the token), and the
// token alone is useless.
func TestConcurrentLogins(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	b := jar{}
	nonce := func(r *http.Response) string {
		u, _ := url.Parse(r.Header.Get("Location"))
		return u.Query().Get("state")
	}
	r1 := f.do("GET", "/a", browser, nil)
	b.take(r1)
	r2 := f.do("GET", "/b", map[string]string{"Accept": "text/html", "Cookie": b.header()}, nil)
	b.take(r2)
	n1, n2 := nonce(r1), nonce(r2)
	if n1 == n2 || n1[flowIDLen+stateSecLen:] != n2[flowIDLen+stateSecLen:] {
		t.Fatalf("flows %q %q: the second should keep the browser's bind cookie", n1, n2)
	}
	tok1 := f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: host, Sub: "usr_1", Nonce: n1, JTI: "j1"})
	tok2 := f.token(gatetoken.Claims{Type: gatetoken.TypeGate, Host: host, Sub: "usr_1", Nonce: n2, JTI: "j2"})
	for _, c := range []struct{ tok, rd string }{{tok2, "/b"}, {tok1, "/a"}} {
		resp := f.do("GET", "/_berth/callback?t="+url.QueryEscape(c.tok)+"&rd="+c.rd, map[string]string{"Cookie": b.header()}, nil)
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != c.rd {
			t.Fatalf("callback %s: %d %q", c.rd, resp.StatusCode, resp.Header.Get("Location"))
		}
		b.take(resp)
	}
	if resp := f.do("GET", "/a", map[string]string{"Accept": "text/html", "Cookie": b.header()}, nil); resp.StatusCode != 200 {
		t.Fatalf("signed in: %d", resp.StatusCode)
	}
	// Another browser replaying tok1 (leaked from the URL) gets nothing: no page, no access.
	other := jar{}
	resp := f.do("GET", "/_berth/callback?t="+url.QueryEscape(tok1)+"&rd=/a", nil, nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/a" {
		t.Fatalf("replayed callback: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	other.take(resp)
	if _, ok := other[CookiePlain]; ok {
		t.Fatal("a replayed callback set the gate cookie")
	}
	if resp := f.do("GET", "/a", map[string]string{"Accept": "text/html", "Cookie": CookiePlain + "=" + tok1}, nil); resp.StatusCode != http.StatusFound {
		t.Fatalf("leaked token alone: %d", resp.StatusCode)
	}
	// State cookies are bounded per browser.
	many := jar{}
	for i := 0; i < 10; i++ {
		many.take(f.do("GET", "/x", map[string]string{"Accept": "text/html", "Cookie": many.header()}, nil))
		f.now = f.now.Add(time.Second)
	}
	n := 0
	for k := range many {
		if strings.HasPrefix(k, stateBase) {
			n++
		}
	}
	if n > maxStates {
		t.Fatalf("%d state cookies", n)
	}
}

// Injection streams: the shell a server-side renderer flushes early reaches the browser at once.
func TestInjectionStreams(t *testing.T) {
	release := make(chan struct{})
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<!doctype html><html><head></head><body><p>shell</p>")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "<p>late</p></body></html>")
	})
	f := newFixture(t, app, func(h *agentpb.EdgeHost) { h.Protected = false })
	resp := f.do("GET", "/", browser, nil)
	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 64)
		n, _ := resp.Body.Read(buf)
		got <- string(buf[:n])
	}()
	select {
	case s := <-got:
		if !strings.HasPrefix(s, "<!doctype html>") {
			t.Fatalf("first bytes %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the shell was buffered")
	}
	close(release)
	rest := readAll(t, resp.Body)
	if !strings.HasSuffix(rest, "<p>late</p>"+Snippet+"</body></html>") {
		t.Fatalf("rest %q", rest)
	}
	if resp.Header.Get("Vary") != "Accept" {
		t.Fatalf("Vary = %q", resp.Header.Values("Vary"))
	}
}

// Many concurrent large pages hold a bounded amount of memory in the edge.
func TestInjectionMemoryBounded(t *testing.T) {
	page := "<html><body>" + strings.Repeat("a", 4<<20) // shared: the app allocates nothing per request
	release := make(chan struct{})
	releaseAll := sync.OnceFunc(func() { close(release) })
	defer releaseAll()
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, page)
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "</body></html>")
	})
	f := newFixture(t, app, func(h *agentpb.EdgeHost) { h.Protected = false })
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const n = 20
	ready := make(chan struct{}, n)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	want := Snippet + "</body></html>"
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("GET", f.url+"/", nil)
			req.Host = host
			req.Header.Set("Accept", "text/html")
			resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			tw := &tailWriter{ready: ready, readyAt: len(page) - len(closeBody) + 1}
			_, _ = io.Copy(tw, resp.Body)
			if tw.n == len(page)+len(want) && strings.HasSuffix(string(tw.tail), want) {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	// Wait for the prefixes (apart from closing-tag lookbehind) to stream through. A
	// fixed sleep also counted transient application buffers on busy CI runners.
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	for range n {
		select {
		case <-ready:
		case <-deadline.C:
			t.Fatal("page prefixes did not stream before the deadline")
		}
	}
	runtime.GC()
	var during runtime.MemStats
	runtime.ReadMemStats(&during)
	releaseAll()
	wg.Wait()
	grew := int64(during.HeapInuse) - int64(before.HeapInuse)
	t.Logf("heap grew by %d KiB for %d concurrent injected navigations", grew>>10, n)
	if grew > 16<<20 {
		t.Fatalf("heap grew by %d MiB for %d concurrent injected navigations", grew>>20, n)
	}
	if ok != n {
		t.Fatalf("%d of %d pages injected intact", ok, n)
	}
}

// tailWriter counts bytes and keeps the last 256.
type tailWriter struct {
	ready   chan<- struct{}
	readyAt int
	n       int
	tail    []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	if w.ready != nil && w.n >= w.readyAt {
		w.ready <- struct{}{}
		w.ready = nil
	}
	w.tail = append(w.tail, p...)
	if len(w.tail) > 256 {
		w.tail = append([]byte(nil), w.tail[len(w.tail)-256:]...)
	}
	return len(p), nil
}

// Past MaxInjecting concurrent injections, pages go out unchanged instead of piling up.
func TestInjectionBudget(t *testing.T) {
	s := New(Config{MaxInjecting: 1})
	mk := func() *http.Response {
		req, _ := http.NewRequest("GET", "http://x/", nil)
		return &http.Response{StatusCode: 200, Request: req, Header: http.Header{"Content-Type": {"text/html"}},
			Body: io.NopCloser(strings.NewReader("<body></body>"))}
	}
	a, b := mk(), mk()
	s.injectPage(a, pageInfo{})
	s.injectPage(b, pageInfo{})
	if _, ok := a.Body.(*injector); !ok {
		t.Fatal("first page not injected")
	}
	if _, ok := b.Body.(*injector); ok {
		t.Fatal("second page injected past the budget")
	}
	_ = a.Body.Close()
	c := mk()
	s.injectPage(c, pageInfo{})
	if body, _ := io.ReadAll(c.Body); string(body) != "<body>"+Snippet+"</body>" {
		t.Fatalf("after release: %q", body)
	}
}

func TestInjectorEdgeCases(t *testing.T) {
	cases := []struct{ in, want string }{
		{"<body>x</body>", "<body>x" + Snippet + "</body>"},
		{"<body>x</BODY>\n</html>\n", "<body>x" + Snippet + "</BODY>\n</html>\n"},
		{`<script>var s="</body>"</script></body></html>`, `<script>var s="</body>"</script>` + Snippet + "</body></html>"},
		{"no closing tag", "no closing tag"},
		{"</bo", "</bo"},
		// A "</body>" followed by more than the hold is not the end of the page.
		{"<p></body>" + strings.Repeat("z", 200), "<p></body>" + strings.Repeat("z", 200)},
	}
	for _, tc := range cases {
		for _, chunk := range []int{1, 3, 7, 1 << 10} {
			in := &injector{body: io.NopCloser(&chunked{s: tc.in, n: chunk}), hold: 100, release: func() {}, snippets: []string{Snippet}}
			got, err := io.ReadAll(in)
			if err != nil || string(got) != tc.want {
				t.Fatalf("%q in chunks of %d: %q %v", tc.in, chunk, got, err)
			}
		}
	}
}

type chunked struct {
	s string
	n int
}

func (c *chunked) Read(p []byte) (int, error) {
	if c.s == "" {
		return 0, io.EOF
	}
	k := min(c.n, len(p), len(c.s))
	copy(p, c.s[:k])
	c.s = c.s[k:]
	return k, nil
}

// toolbar.json on an unprotected host is public, so it says nothing private.
func TestToolbarJSONReducedOnUnprotectedHost(t *testing.T) {
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) {
		h.Protected = false
		h.Deployment.CommitMessage = "fix: rotate leaked STRIPE key for customer acme-bank"
		h.Deployment.PrUrl = "https://github.com/acme/secret-repo/pull/7"
		h.Deployment.PrNumber = 7
	})
	resp := f.do("GET", "/_berth/toolbar.json", map[string]string{"Accept": "application/json"}, nil)
	body := readAll(t, resp.Body)
	if resp.StatusCode != 200 || body != `{"env":{"kind":"preview"},"protected":false,"reduced":true,"status":"live"}` {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
}

// Responses behind the gate never get into a shared cache.
func TestGatedResponseCacheHeaders(t *testing.T) {
	cc := "public, max-age=3600"
	var mu sync.Mutex
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		v := cc
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		if v != "" {
			w.Header().Set("Cache-Control", v)
		}
		w.Header().Set("Vary", "Accept-Encoding")
		_, _ = io.WriteString(w, "<html><body>secret</body></html>")
	})
	f := newFixture(t, app, nil)
	for _, tc := range []struct{ in, want string }{
		{"public, max-age=3600", "private, max-age=3600"},
		{"max-age=60, s-maxage=600", "private, max-age=60"},
		{"", "private"},
		{"no-store", "no-store"},
		{`private="Set-Cookie", max-age=5`, "private, max-age=5"},
		{"private, max-age=5", "private, max-age=5"},
	} {
		mu.Lock()
		cc = tc.in
		mu.Unlock()
		resp := f.do("GET", "/", map[string]string{"Accept": "text/html", "Cookie": member(f.gateToken())}, nil)
		if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != tc.want {
			t.Fatalf("%q → %d %q", tc.in, resp.StatusCode, resp.Header.Get("Cache-Control"))
		}
		vary := strings.Join(resp.Header.Values("Vary"), ", ")
		if vary != "Accept-Encoding, Cookie, Accept" {
			t.Fatalf("Vary = %q", vary)
		}
	}
	// Unprotected hosts keep the app's headers (Vary: Accept for injection only).
	f2 := newFixture(t, app, func(h *agentpb.EdgeHost) { h.Protected = false })
	mu.Lock()
	cc = "public, max-age=3600"
	mu.Unlock()
	resp := f2.do("GET", "/", browser, nil)
	if resp.Header.Get("Cache-Control") != "public, max-age=3600" || strings.Contains(strings.Join(resp.Header.Values("Vary"), ","), "Cookie") {
		t.Fatalf("unprotected: %q %q", resp.Header.Get("Cache-Control"), resp.Header.Values("Vary"))
	}
}

// Removing the share token leaves the rest of the query byte for byte.
func TestShareRedirectKeepsQuery(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	share := f.token(gatetoken.Claims{Type: gatetoken.TypeShare})
	resp := f.do("GET", "/dl?z=1&a=x%20y&sig=abc;v=2&"+ShareParam+"="+url.QueryEscape(share)+"&b=%2F", browser, nil)
	if loc := resp.Header.Get("Location"); resp.StatusCode != 302 || loc != "/dl?z=1&a=x%20y&sig=abc;v=2&b=%2F" {
		t.Fatalf("share redirect: %d %q", resp.StatusCode, loc)
	}
	// The app gets the same query (API client, token in the URL).
	f.do("GET", "/dl?"+ShareParam+"="+url.QueryEscape(share)+";z=1&a=x+y", nil, nil)
	if q := f.last().URL.RawQuery; q != "z=1&a=x+y" {
		t.Fatalf("app query %q", q)
	}
}

func TestCutParam(t *testing.T) {
	for _, tc := range []struct{ in, rest, val string }{
		{"", "", ""},
		{"a=1", "a=1", ""},
		{"_berth_share=t", "", "t"},
		{"a=1&_berth_share=t", "a=1", "t"},
		{"_berth_share=t&a=1", "a=1", "t"},
		{"a=1;_berth_share=t;b=2", "a=1;b=2", "t"},
		{"%5Fberth%5Fshare=t&a=%20", "a=%20", "t"},
		{"_berth_share=1&_berth_share=2&x", "x", "1"},
		{"a=1&&b=2", "a=1&&b=2", ""},
	} {
		rest, val, _ := cutParam(tc.in, ShareParam)
		if rest != tc.rest || val != tc.val {
			t.Fatalf("%q → %q %q", tc.in, rest, val)
		}
	}
}

// A member who opens a share link keeps their own login (and identity).
func TestShareLinkKeepsMemberCookie(t *testing.T) {
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) { h.ForwardUser = true })
	share := f.token(gatetoken.Claims{Type: gatetoken.TypeShare})
	resp := f.do("GET", "/p?x=1&"+ShareParam+"="+url.QueryEscape(share), map[string]string{"Accept": "text/html", "Cookie": member(f.gateToken())}, nil)
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/p?x=1" || len(resp.Cookies()) != 0 {
		t.Fatalf("member + share: %d %q %+v", resp.StatusCode, resp.Header.Get("Location"), resp.Cookies())
	}
	f.do("GET", "/p?x=1", map[string]string{"Accept": "text/html", "Cookie": member(f.gateToken())}, nil)
	if f.last().Header.Get(UserHeader) != "dev@example.com" {
		t.Fatal("member identity lost")
	}
}

// An invalid or revoked share token is not carried to the panel in rd.
func TestInvalidShareTokenNotForwarded(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	resp := f.do("GET", "/p?x=1&"+ShareParam+"=v1.bogus.token", browser, nil)
	loc := resp.Header.Get("Location")
	u, _ := url.Parse(loc)
	if resp.StatusCode != 302 || u.Path != "/gate/authorize" || u.Query().Get("rd") != "/p?x=1" || strings.Contains(loc, "bogus") {
		t.Fatalf("%d %q", resp.StatusCode, loc)
	}
}

// Active health checks run concurrently: ten backends that time out are all marked within
// about one timeout, not ten.
func TestHealthChecksConcurrent(t *testing.T) {
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			time.Sleep(3 * time.Second)
		}
	})
	var urls []*agentpb.EdgeBackend
	for i := 0; i < 10; i++ {
		srv := httptest.NewServer(slow)
		t.Cleanup(srv.Close)
		urls = append(urls, &agentpb.EdgeBackend{Url: srv.URL})
	}
	e := New(Config{HealthInterval: 100 * time.Millisecond, HealthFailures: 1})
	if err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: []*agentpb.EdgeHost{{Host: host, Backends: urls, HealthPath: "/healthz"}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go e.healthLoop(ctx)
	p := e.tab.Load().hosts[host].pool
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		n := 0
		p.mu.Lock()
		for _, b := range p.backends {
			if b.unhealthy {
				n++
			}
		}
		p.mu.Unlock()
		if n == len(urls) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("health checks are sequential")
}
