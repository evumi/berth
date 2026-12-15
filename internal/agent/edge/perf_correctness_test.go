package edge

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestTrafficUADFAEquivalence(t *testing.T) {
	naiveFlags := func(ua string) uint8 {
		lower := strings.ToLower(ua)
		var f uint8
		for _, sub := range monitorUASubstrings {
			if strings.Contains(lower, sub) {
				f |= uaFlagMonitor
				break
			}
		}
		for _, sub := range botUASubstrings {
			if strings.Contains(lower, sub) {
				f |= uaFlagBot
				break
			}
		}
		for _, sub := range inAppOrWebViewUASubstrings {
			if strings.Contains(lower, sub) {
				f |= uaFlagInApp
				break
			}
		}
		return f
	}
	naiveInApp := func(ua string) bool {
		lower := strings.ToLower(ua)
		for _, sub := range inAppOrWebViewUASubstrings {
			if strings.Contains(lower, sub) {
				return true
			}
		}
		return false
	}

	samples := []string{
		"",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.6 Mobile/15E148 Safari/604.1",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:132.0) Gecko/20100101 Firefox/132.0",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0",
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		"UptimeRobot/2.0",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) Mobile/15E148 MicroMessenger/8.0.40",
		"CURL/8.7.1",
	}
	for _, list := range [][]string{monitorUASubstrings, botUASubstrings, inAppOrWebViewUASubstrings} {
		for _, sub := range list {
			samples = append(samples,
				sub,
				strings.ToUpper(sub),
				"Mozilla/5.0 Prefix "+sub+" Suffix/1.0",
				"Mozilla/5.0 Prefix "+strings.ToUpper(sub)+" Suffix/1.0",
			)
		}
	}

	const classFlagsMask = uaFlagMonitor | uaFlagBot | uaFlagInApp
	for _, ua := range samples {
		got := uaClassDFA.matchMask(ua) & classFlagsMask
		want := naiveFlags(ua)
		if got != want {
			t.Fatalf("uaClassDFA.matchMask(%q) = %03b, want %03b", ua, got, want)
		}
		gotInApp := (inAppDFA.matchMask(ua) & uaFlagInApp) != 0
		wantInApp := naiveInApp(ua)
		if gotInApp != wantInApp {
			t.Fatalf("inAppDFA(%q) = %v, want %v", ua, gotInApp, wantInApp)
		}
	}
}

func TestTrafficDailySaltAndIPHashEquivalence(t *testing.T) {
	salt := []byte("0123456789abcdef0123456789abcdef")
	const ua = "Mozilla/5.0 Chrome/131.0"
	ips := []string{
		"198.51.100.42",
		"127.0.0.1",
		"::ffff:203.0.113.7",
		"2001:db8:abcd:1234:5678:9abc:def0:1111",
		"2001:db8:abcd:1234::1",
		"::1",
	}
	for _, s := range ips {
		addr := netip.MustParseAddr(s)
		want := hashVisitor(salt, s, ua)
		got := hashVisitorAddr(salt, addr, "", ua)
		if got != want {
			t.Fatalf("hashVisitorAddr(%s) = %d, want %d", s, got, want)
		}
	}
	if got, want := hashVisitorAddr(salt, netip.Addr{}, "", ua), hashVisitor(salt, "", ua); got != want {
		t.Fatalf("empty addr with ua hash = %d, want %d", got, want)
	}
	if got, want := hashVisitorAddr(salt, netip.Addr{}, "", ""), hashVisitor(salt, "", ""); got != want {
		t.Fatalf("empty addr and ua hash = %d, want %d", got, want)
	}
	if got, want := hashVisitorAddr(nil, netip.Addr{}, "", ""), hashVisitor(nil, "", ""); got != want {
		t.Fatalf("empty salt hash = %d, want %d", got, want)
	}
}

func TestTrafficCfVisitorFastPathEquivalence(t *testing.T) {
	cases := []struct {
		cfv  string
		want bool
	}{
		{`{"scheme":"https"}`, true},
		{`{"scheme":"http"}`, false},
		{`{"scheme": "https"}`, true},
		{`{"scheme": "HTTPS"}`, true},
		{`{"scheme": "http"}`, false},
		{`not-json`, false},
		{``, false},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
		if tc.cfv != "" {
			r.Header.Set("Cf-Visitor", tc.cfv)
		}
		if got := trafficClientHTTPS(r, true); got != tc.want {
			t.Fatalf("trafficClientHTTPS(%q) = %v, want %v", tc.cfv, got, tc.want)
		}
	}
}

func TestEdgeCacheAcceptEncodingCoexistence(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	st := newCacheStore(t.TempDir(), quietLog())
	mk := func(enc, body string) *cacheEntry {
		h := http.Header{"Content-Type": {"text/plain"}}
		if enc != "" {
			h.Set("Content-Encoding", enc)
		}
		return &cacheEntry{
			primary:  "host|dep|GET|/app.js|",
			host:     "host",
			deploy:   "dep",
			path:     "/app.js",
			status:   http.StatusOK,
			header:   h,
			encoding: enc,
			body:     []byte(body),
			storedAt: now,
			ttl:      time.Hour,
			sie:      -1,
		}
	}
	if !st.put(mk("br", "brotli-bytes")) || !st.put(mk("gzip", "gzip-bytes")) || !st.put(mk("", "plain-bytes")) {
		t.Fatal("failed to store encoding variants")
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"gzip, deflate, br"}}); got == nil || got.encoding != "br" {
		t.Fatalf("br lookup got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"gzip"}}); got == nil || got.encoding != "gzip" {
		t.Fatalf("gzip lookup got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"deflate, gzip;q=0.5"}}); got == nil || got.encoding != "" {
		t.Fatalf("identity-over-low-q lookup got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{}); got == nil || got.encoding != "" {
		t.Fatalf("plain lookup got %+v", got)
	}
}

func TestEdgeCacheHitForPassBypassAndClear(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var cacheable atomic.Bool
	var inFlight, maxInFlight atomic.Int32
	gate := make(chan struct{})

	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		if !cacheable.Load() {
			// Hold briefly when two concurrent dynamic requests run so we prove they overlap.
			select {
			case <-gate:
			case <-time.After(25 * time.Millisecond):
			}
			return &http.Response{
				Request:    r,
				StatusCode: http.StatusOK,
				Proto:      "HTTP/1.1",
				Header: http.Header{
					"Content-Type":  {"application/json"},
					"Cache-Control": {"private, no-store"},
					"Set-Cookie":    {"sid=1"},
				},
				Body: http.NoBody,
			}, nil
		}
		return &http.Response{
			Request:    r,
			StatusCode: http.StatusOK,
			Proto:      "HTTP/1.1",
			Header: http.Header{
				"Content-Type":  {"application/json"},
				"Cache-Control": {"public, max-age=60"},
			},
			Body: http.NoBody,
		}, nil
	})

	s := New(Config{Log: quietLog(), Now: func() time.Time { return now }, Transport: tr})
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:       "dyn.example.com",
			Deployment: &agentpb.EdgeDeployment{DeploymentId: "dep_1"},
			Backends:   []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	e := s.tab.Load().hosts["dyn.example.com"]

	// 1. First uncacheable GET records Hit-for-Pass.
	close(gate)
	rec0 := httptest.NewRecorder()
	req0 := httptest.NewRequest(http.MethodGet, "https://dyn.example.com/api/me", nil)
	req0.Host = "dyn.example.com"
	s.serveCached(rec0, req0, e, nil, "r0")
	if rec0.Header().Get(CacheHeader) != cacheBypass {
		t.Fatalf("first dynamic GET cache=%q, want BYPASS", rec0.Header().Get(CacheHeader))
	}

	// 2. Concurrent GETs bypass singleflight and overlap in flight.
	gate = make(chan struct{})
	maxInFlight.Store(0)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "https://dyn.example.com/api/me", nil)
			req.Host = "dyn.example.com"
			s.serveCached(rec, req, e, nil, "r1")
		}()
	}
	wg.Wait()
	if maxInFlight.Load() < 2 {
		t.Fatalf("Hit-for-Pass failed to allow concurrent dynamic GETs: maxInFlight=%d", maxInFlight.Load())
	}

	// 3. Once the route returns a cacheable response, Hit-for-Pass is cleared and hits are served.
	cacheable.Store(true)
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "https://dyn.example.com/api/me", nil)
	req2.Host = "dyn.example.com"
	s.serveCached(rec2, req2, e, nil, "r2")
	if rec2.Header().Get(CacheHeader) != cacheMiss {
		t.Fatalf("cacheable transition cache=%q, want MISS", rec2.Header().Get(CacheHeader))
	}
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "https://dyn.example.com/api/me", nil)
	req3.Host = "dyn.example.com"
	s.serveCached(rec3, req3, e, nil, "r3")
	if rec3.Header().Get(CacheHeader) != cacheHit {
		t.Fatalf("subsequent cached GET cache=%q, want HIT", rec3.Header().Get(CacheHeader))
	}
}

func TestEdgeStaticHotInjectedCacheAndAnalytics(t *testing.T) {
	dir := t.TempDir()
	res := buildTestBundle(t, dir, "hot_html", map[string]string{
		"index.html":   "<!doctype html><html><body><h1>Hi</h1></body></html>",
		"tracked.html": `<!doctype html><html><body><script data-domain="hot.example.com" src="/t.js"></script><h1>Tracked</h1></body></html>`,
	})
	s := New(Config{SitesDir: dir, Log: quietLog(), Now: func() time.Time { return time.Unix(1_800_000_000, 0) }})
	defer s.staticPool.close()
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:    "hot.example.com",
			Toolbar: true,
			Static:  &agentpb.EdgeStatic{BundleId: "hot_html", Sha256: res.SHA256, CleanUrls: true},
			Analytics: &agentpb.EdgeAnalytics{
				ScriptUrl:  "https://analytics.example/script.js",
				DataApi:    "https://analytics.example/event",
				DataDomain: "hot.example.com",
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	get := func(p string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://hot.example.com"+p, nil)
		req.Host = "hot.example.com"
		req.Header.Set("Accept", "text/html")
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}

	for range 3 {
		rec := get("/")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), Snippet) || !strings.Contains(rec.Body.String(), "data-berth></script>") {
			t.Fatalf("unexpected injected body: code=%d body=%q", rec.Code, rec.Body.String())
		}
		if !strings.HasPrefix(rec.Header().Get("ETag"), "W/") {
			t.Fatalf("expected weak ETag, got %q", rec.Header().Get("ETag"))
		}
	}
	for range 2 {
		rec := get("/tracked")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), Snippet) || strings.Contains(rec.Body.String(), "data-berth></script>") {
			t.Fatalf("existing tracker should skip analytics but keep toolbar: %q", rec.Body.String())
		}
	}
	counts := s.AnalyticsCounts()["hot.example.com"]
	if counts[OutcomeInjected] != 3 || counts[SkipExistingTracker] != 2 {
		t.Fatalf("analytics counts = %v, want injected=3 existing_tracker=2", counts)
	}
	s.EvictStaticBundle("hot_html")
	for i := range s.staticPool.hotShards {
		sh := &s.staticPool.hotShards[i]
		sh.mu.RLock()
		n := len(sh.items)
		sh.mu.RUnlock()
		if n != 0 {
			t.Fatalf("hot shard %d still has %d items after EvictStaticBundle", i, n)
		}
	}
}
