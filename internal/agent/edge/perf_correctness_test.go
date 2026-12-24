package edge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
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
	// RFC 9110 §12.5.3: when identity is omitted and an acceptable compressed encoding is
	// explicitly listed, implicit identity ranks below the explicitly acceptable encoding.
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"deflate, gzip;q=0.5"}}); got == nil || got.encoding != "gzip" {
		t.Fatalf("explicit gzip over implicit identity got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"br;q=0.9, gzip;q=0.8"}}); got == nil || got.encoding != "br" {
		t.Fatalf("br;q=0.9, gzip;q=0.8 lookup got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"br;q=0.5, identity;q=0.8"}}); got == nil || got.encoding != "" {
		t.Fatalf("explicit identity;q=0.8 over br;q=0.5 got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"identity;q=0"}}); got != nil {
		t.Fatalf("identity;q=0 should reject identity, got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"*;q=0"}}); got != nil {
		t.Fatalf("*;q=0 should reject all encodings including identity, got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"*;q=0, identity;q=0.5"}}); got == nil || got.encoding != "" {
		t.Fatalf("*;q=0, identity;q=0.5 should accept explicit identity, got %+v", got)
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"identity;q=0, *"}}); got == nil || got.encoding == "" {
		t.Fatalf("identity;q=0, * should reject identity and pick compressed, got %+v", got)
	}
	for _, bad := range []string{"gzip;q=NaN", "gzip;q=Inf", "gzip;q=-Inf", "gzip;q=-0.5", "gzip;q=1.5"} {
		r := httptest.NewRequest(http.MethodGet, "http://a/", nil)
		r.Header.Set("Accept-Encoding", bad)
		if acceptsEncoding(r, "gzip") {
			t.Fatalf("Accept-Encoding %q must reject invalid qvalue for gzip", bad)
		}
		if got := st.lookup("host|dep|GET|/app.js|", r.Header); got == nil || got.encoding != "" {
			t.Fatalf("Accept-Encoding %q should fall back to identity, got %+v", bad, got)
		}
	}
	if got := st.lookup("host|dep|GET|/app.js|", http.Header{}); got == nil || got.encoding != "" {
		t.Fatalf("plain lookup got %+v", got)
	}

	// Single identity-only variant still honors identity;q=0, *;q=0, and implicit identity.
	stOnlyPlain := newCacheStore(t.TempDir(), quietLog())
	if !stOnlyPlain.put(mk("", "plain-only")) {
		t.Fatal("failed to store identity-only entry")
	}
	if got := stOnlyPlain.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"br;q=0.9, gzip;q=0.8"}}); got == nil || got.encoding != "" {
		t.Fatalf("implicit identity fallback got %+v", got)
	}
	if got := stOnlyPlain.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"br;q=0.9, identity;q=0"}}); got != nil {
		t.Fatalf("identity;q=0 with identity-only entry got %+v, want nil", got)
	}
	if got := stOnlyPlain.lookup("host|dep|GET|/app.js|", http.Header{"Accept-Encoding": {"br;q=0.9, *;q=0"}}); got != nil {
		t.Fatalf("*;q=0 with identity-only entry got %+v, want nil", got)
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

func TestTrafficSaltCacheInvalidationRace(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	day := now.UTC().Format("2006-01-02")
	c := newEdgeTrafficCollector(func() time.Time { return now })

	// Prime a local salt first.
	_ = c.salt(now)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = c.salt(now)
				}
			}
		}()
	}
	for i := range 50 {
		s := bytes.Repeat([]byte{byte(i + 1)}, 32)
		c.setVisitorSalts(day, s, "", nil)
	}
	finalSalt := bytes.Repeat([]byte{0xAB}, 32)
	c.setVisitorSalts(day, finalSalt, "", nil)
	close(stop)
	wg.Wait()

	if got := c.salt(now); !bytes.Equal(got, finalSalt) {
		t.Fatalf("stale salt persisted in cache after setVisitorSalts: got %x, want %x", got, finalSalt)
	}
}

func TestCacheWriterPreallocCapped(t *testing.T) {
	rec := httptest.NewRecorder()
	cw := newCacheWriter(rec, 8<<20, nil, func(int, http.Header) cacheAction { return actTee })
	cw.Header().Set("Content-Length", "8388608")
	_, _ = cw.Write([]byte("x"))
	if cap(cw.buf) != 64<<10 {
		t.Fatalf("preallocated cap(cw.buf) = %d, want %d", cap(cw.buf), 64<<10)
	}

	recSmall := httptest.NewRecorder()
	cwSmall := newCacheWriter(recSmall, 8<<20, nil, func(int, http.Header) cacheAction { return actTee })
	cwSmall.Header().Set("Content-Length", "1024")
	_, _ = cwSmall.Write([]byte("x"))
	if cap(cwSmall.buf) != 1024 {
		t.Fatalf("small preallocated cap(cw.buf) = %d, want 1024", cap(cwSmall.buf))
	}
	cw.close(true)
	cwSmall.close(true)
}

func TestEdgeCacheHitForPassSkipsCookieAndHTMLInjection(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)

	t.Run("cookie bypass does not disable singleflight for anonymous requests", func(t *testing.T) {
		var anonCalls atomic.Int32
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Cookie") != "" {
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusOK,
					Proto:      "HTTP/1.1",
					Header: http.Header{
						"Content-Type":  {"application/json"},
						"Cache-Control": {"private, no-store"},
					},
					Body: io.NopCloser(strings.NewReader(`{"user":"alice"}`)),
				}, nil
			}
			anonCalls.Add(1)
			started <- struct{}{}
			<-release
			return &http.Response{
				Request:    r,
				StatusCode: http.StatusOK,
				Proto:      "HTTP/1.1",
				Header: http.Header{
					"Content-Type":  {"application/json"},
					"Cache-Control": {"public, max-age=60"},
				},
				Body: io.NopCloser(strings.NewReader(`{"user":"anon"}`)),
			}, nil
		})
		s := New(Config{Log: quietLog(), Now: func() time.Time { return now }, Transport: tr})
		if err := s.Apply(&agentpb.ApplyEdge{
			Version: "1",
			Hosts: []*agentpb.EdgeHost{{
				Host:       "app.example.com",
				Deployment: &agentpb.EdgeDeployment{DeploymentId: "dep_1"},
				Backends:   []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		e := s.tab.Load().hosts["app.example.com"]
		key := cacheKey("app.example.com", "dep_1", http.MethodGet, "/feed", "")

		// Personalized Cookie request bypasses cache but must NOT mark Hit-for-Pass.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "https://app.example.com/feed", nil)
		req.Host = "app.example.com"
		req.Header.Set("Cookie", "sid=secret")
		s.serveCached(rec, req, e, nil, "r0")
		if rec.Header().Get(CacheHeader) != cacheBypass {
			t.Fatalf("cookie request cache=%q, want BYPASS", rec.Header().Get(CacheHeader))
		}
		if s.cache.isHitForPass(key, now) {
			t.Fatal("cookie bypass poisoned Hit-for-Pass for shared key")
		}

		// Concurrent anonymous requests must still coalesce via singleflight.
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rr := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, "https://app.example.com/feed", nil)
				r.Host = "app.example.com"
				s.serveCached(rr, r, e, nil, "r1")
			}()
		}
		<-started
		time.Sleep(20 * time.Millisecond)
		close(release)
		wg.Wait()
		if got := anonCalls.Load(); got != 1 {
			t.Fatalf("anonymous origin calls = %d, want 1 (singleflight preserved)", got)
		}
	})

	t.Run("HTML injection bypass does not disable singleflight for JSON requests", func(t *testing.T) {
		var jsonCalls atomic.Int32
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.Header.Get("Accept"), "text/html") {
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusOK,
					Proto:      "HTTP/1.1",
					Header: http.Header{
						"Content-Type":  {"text/html; charset=utf-8"},
						"Cache-Control": {"public, max-age=60"},
						"Vary":          {"Accept"},
					},
					Body: io.NopCloser(strings.NewReader("<html><body>hi</body></html>")),
				}, nil
			}
			jsonCalls.Add(1)
			started <- struct{}{}
			<-release
			return &http.Response{
				Request:    r,
				StatusCode: http.StatusOK,
				Proto:      "HTTP/1.1",
				Header: http.Header{
					"Content-Type":  {"application/json"},
					"Cache-Control": {"public, max-age=60"},
					"Vary":          {"Accept"},
				},
				Body: io.NopCloser(strings.NewReader(`{"ok":true}`)),
			}, nil
		})
		s := New(Config{Log: quietLog(), Now: func() time.Time { return now }, Transport: tr})
		if err := s.Apply(&agentpb.ApplyEdge{
			Version: "1",
			Hosts: []*agentpb.EdgeHost{{
				Host:       "app.example.com",
				Toolbar:    true,
				Deployment: &agentpb.EdgeDeployment{DeploymentId: "dep_1"},
				Backends:   []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		e := s.tab.Load().hosts["app.example.com"]
		key := cacheKey("app.example.com", "dep_1", http.MethodGet, "/item", "")

		// Browser HTML request is bypassed due to toolbar injection; must NOT mark Hit-for-Pass.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "https://app.example.com/item", nil)
		req.Host = "app.example.com"
		req.Header.Set("Accept", "text/html")
		s.serveCached(rec, req, e, nil, "r0")
		if rec.Header().Get(CacheHeader) != cacheBypass {
			t.Fatalf("html request cache=%q, want BYPASS", rec.Header().Get(CacheHeader))
		}
		if s.cache.isHitForPass(key, now) {
			t.Fatal("HTML injection bypass poisoned Hit-for-Pass for shared key")
		}

		// Concurrent JSON requests to the same URL must coalesce via singleflight.
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rr := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, "https://app.example.com/item", nil)
				r.Host = "app.example.com"
				r.Header.Set("Accept", "application/json")
				s.serveCached(rr, r, e, nil, "r1")
			}()
		}
		<-started
		time.Sleep(20 * time.Millisecond)
		close(release)
		wg.Wait()
		if got := jsonCalls.Load(); got != 1 {
			t.Fatalf("JSON origin calls = %d, want 1 (singleflight preserved)", got)
		}
	})
}

func TestCacheStoreRefreshRemoveRace(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	st := newCacheStore(t.TempDir(), quietLog())

	for _, size := range []int{64, cacheMemoryThreshold + 128} {
		for i := range 30 {
			primary := fmt.Sprintf("host|dep|GET|/r/%d/%d|", size, i)
			e := &cacheEntry{
				primary:  primary,
				host:     "host",
				deploy:   "dep",
				path:     fmt.Sprintf("/r/%d/%d", size, i),
				status:   http.StatusOK,
				header:   http.Header{"Content-Type": {"text/plain"}},
				body:     bytes.Repeat([]byte("a"), size),
				storedAt: now,
				ttl:      time.Minute,
				sie:      -1,
			}
			if !st.put(e) {
				t.Fatalf("put failed for size=%d i=%d", size, i)
			}
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				_ = st.refresh(e, http.Header{"Content-Type": {"text/plain"}}, now.Add(time.Second), cacheParams{ttl: time.Hour, sie: -1})
			}()
			go func() {
				defer wg.Done()
				st.removeKey(e.key)
			}()
			go func() {
				defer wg.Done()
				_ = st.lookup(primary, http.Header{})
			}()
			wg.Wait()
		}
	}
}

func TestEdgeStaticHotCachePipeFilenameNoCollision(t *testing.T) {
	dir := t.TempDir()
	const rawPipeBody = "RAW-PIPE-FILE-CONTENT"
	res := buildTestBundle(t, dir, "pipe_bundle", map[string]string{
		"index.html":       "<!doctype html><html><body><h1>Home</h1></body></html>",
		"inj|index.html|1": rawPipeBody,
	})
	s := New(Config{SitesDir: dir, Log: quietLog(), Now: func() time.Time { return time.Unix(1_800_000_000, 0) }})
	defer s.staticPool.close()
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:    "pipe.example.com",
			Toolbar: true,
			Static:  &agentpb.EdgeStatic{BundleId: "pipe_bundle", Sha256: res.SHA256, CleanUrls: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Populate injected hot cache entry for index.html first.
	reqHTML := httptest.NewRequest(http.MethodGet, "https://pipe.example.com/", nil)
	reqHTML.Host = "pipe.example.com"
	reqHTML.Header.Set("Accept", "text/html")
	recHTML := httptest.NewRecorder()
	s.ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK || !strings.Contains(recHTML.Body.String(), Snippet) {
		t.Fatalf("index.html response = %d %q", recHTML.Code, recHTML.Body.String())
	}

	// Request raw file whose path contains '|' that previously collided with the inj cache key.
	reqPipe := httptest.NewRequest(http.MethodGet, "https://pipe.example.com/inj%7Cindex.html%7C1", nil)
	reqPipe.Host = "pipe.example.com"
	recPipe := httptest.NewRecorder()
	s.ServeHTTP(recPipe, reqPipe)
	if recPipe.Code != http.StatusOK || recPipe.Body.String() != rawPipeBody {
		t.Fatalf("pipe file collided in hot cache: code=%d body=%q, want %q", recPipe.Code, recPipe.Body.String(), rawPipeBody)
	}

	// Repeat both to ensure hot hits remain isolated.
	recPipe2 := httptest.NewRecorder()
	s.ServeHTTP(recPipe2, reqPipe)
	if recPipe2.Body.String() != rawPipeBody {
		t.Fatalf("second pipe file hit body=%q, want %q", recPipe2.Body.String(), rawPipeBody)
	}

	s.EvictStaticBundle("pipe_bundle")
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

func TestClientIPCacheNilPolicyAndWAFInvalidation(t *testing.T) {
	// 1. p == nil must not falsely match an unpopulated reqClientIPCache.
	rNil := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	rNil.RemoteAddr = "203.0.113.5:4321"
	rNil = withClientIPCache(rNil)
	if got, cf := resolveClientIP(rNil, nil); got != "203.0.113.5" || cf {
		t.Fatalf("resolveClientIP(r, nil) = (%q, %v), want (203.0.113.5, false)", got, cf)
	}

	// 2. When WAF strips an untrusted CF-Connecting-IP header, reqClientIPCache must be
	// invalidated so subsequent s.clientIP and resolveClientIP calls do not return the stale IP.
	wafEng := &fakeWAF{action: "allow"}
	plat := core.DefaultWAFPlatform()
	plat.Enabled = true
	plat.ClientIP = core.WAFClientIP{
		Mode:         "cloudflare",
		TrustedCIDRs: []string{"173.245.48.0/20"}, // deliberately excludes 104.16.0.1
	}
	settings := core.DefaultWAFSettings()
	settings.Production.Enabled = true
	prof := core.EffectiveWAF(plat, settings, core.EnvProduction, nil)
	profJSON, err := json.Marshal(prof)
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Config{Log: quietLog(), WAF: wafEng})
	if err := srv.ApplyWithClientIP(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:           "waf.example.com",
			WafProfileJson: profJSON,
		}},
	}, &core.WAFClientIP{Mode: "direct"}); err != nil {
		t.Fatal(err)
	}
	e := srv.tab.Load().hosts["waf.example.com"]

	req := httptest.NewRequest(http.MethodGet, "https://waf.example.com/", nil)
	req.Host = "waf.example.com"
	req.RemoteAddr = "127.0.0.1:12345"
	// 104.16.0.1 is in built-in cloudflarePolicy, so pre-WAF s.clientIP trusts CF-Connecting-IP.
	req.Header.Set("X-Forwarded-For", "104.16.0.1")
	req.Header.Set("CF-Connecting-IP", "198.51.100.77")
	req = withClientIPCache(req)

	preAddr, preCF, preOK := srv.clientIP(req, e)
	if !preOK || preAddr != netip.MustParseAddr("198.51.100.77") || !preCF {
		t.Fatalf("pre-WAF clientIP = (%v, %v, %v), want (198.51.100.77, true, true)", preAddr, preCF, preOK)
	}
	if got, cf := resolveClientIP(req, &cloudflarePolicy); got != "198.51.100.77" || !cf {
		t.Fatalf("pre-WAF resolveClientIP = (%q, %v), want (198.51.100.77, true)", got, cf)
	}

	// inspectWAF sees peer 104.16.0.1 is not trusted by e.wafIP, deletes CF-Connecting-IP,
	// and must invalidate reqClientIPCache.
	if ok := srv.inspectWAF(httptest.NewRecorder(), req, e, "rid1"); !ok {
		t.Fatal("inspectWAF unexpectedly blocked")
	}
	if req.Header.Get("CF-Connecting-IP") != "" {
		t.Fatal("expected inspectWAF to delete untrusted CF-Connecting-IP")
	}

	postAddr, postCF, postOK := srv.clientIP(req, e)
	if !postOK || postAddr != netip.MustParseAddr("104.16.0.1") || postCF {
		t.Fatalf("post-WAF clientIP = (%v, %v, %v), want (104.16.0.1, false, true)", postAddr, postCF, postOK)
	}
	if got, cf := resolveClientIP(req, &cloudflarePolicy); got != "104.16.0.1" || cf {
		t.Fatalf("post-WAF resolveClientIP = (%q, %v), want (104.16.0.1, false)", got, cf)
	}
}

func TestInjectHTMLBytesRespectsSmallHold(t *testing.T) {
	// Body under 32 KiB with tail after </body> exceeding custom hold (32 bytes): must NOT inject.
	raw := []byte("<html><body>hi</body>" + strings.Repeat(" ", 64) + "</html>")
	got, outcome := injectHTMLBytes(raw, 32, true, "<script>a</script>")
	if !bytes.Equal(got, raw) || outcome != "" {
		t.Fatalf("expected no injection when tail > small hold: outcome=%q body=%q", outcome, got)
	}
	// When tail fits within hold, injection succeeds.
	gotOK, outcomeOK := injectHTMLBytes(raw, 128, true, "<script>a</script>")
	if outcomeOK != OutcomeInjected || !strings.Contains(string(gotOK), Snippet) || !strings.Contains(string(gotOK), "<script>a</script>") {
		t.Fatalf("expected injection when tail <= hold: outcome=%q body=%q", outcomeOK, gotOK)
	}
}
