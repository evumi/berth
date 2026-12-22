package edge

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// cacheApp answers with the headers set by hdr and body; count is how often it was asked.
type cacheApp struct {
	mu    sync.Mutex
	hdr   http.Header
	body  string
	st    int
	count atomic.Int64
	// hook, when set, replaces the default answer.
	hook func(w http.ResponseWriter, r *http.Request)
}

func (a *cacheApp) set(k, v string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hdr.Set(k, v)
}

func (a *cacheApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.count.Add(1)
	a.mu.Lock()
	hook, hdr, body, st := a.hook, a.hdr.Clone(), a.body, a.st
	a.mu.Unlock()
	// The fixture's clock is not the wall clock: a real Date would make every entry look
	// months old. Tests that care set one on the fixture's clock.
	w.Header()["Date"] = nil
	if hook != nil {
		hook(w, r)
		return
	}
	maps.Copy(w.Header(), hdr)
	if st == 0 {
		st = 200
	}
	w.WriteHeader(st)
	_, _ = io.WriteString(w, body)
}

func publicApp(cc string) *cacheApp {
	return &cacheApp{hdr: http.Header{"Cache-Control": {cc}, "Content-Type": {"text/plain"}, "Etag": {`"v1"`}}, body: "hello"}
}

// cacheFixture is an unprotected, toolbar-less host (the common case: an ordinary application
// domain) with a disk tier in a temp dir.
func cacheFixture(t *testing.T, app http.Handler, mod func(*agentpb.EdgeHost)) *fixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "edge-cache")
	return newFixtureCfg(t, app, func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar = false, false
		h.Deployment.DeploymentId = "dep_1"
		if mod != nil {
			mod(h)
		}
	}, func(c *Config) { c.CacheDir = dir })
}

func (f *fixture) get(path string, hdr map[string]string) (*http.Response, string) {
	f.t.Helper()
	resp := f.do("GET", path, hdr, nil)
	body := readAll(f.t, resp.Body)
	f.settle()
	return resp, body
}

// settle waits until no origin fetch is in flight: the client can finish reading a body a
// moment before the handler stores it (or a background revalidation ends).
func (f *fixture) settle() {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.edge.cache.fmu.Lock()
		n := len(f.edge.cache.flights)
		f.edge.cache.fmu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	f.t.Fatal("origin fetches still in flight")
}

func (f *fixture) reapply(mod func(*agentpb.EdgeHost), ae func(*agentpb.ApplyEdge)) {
	f.t.Helper()
	h := f.hostCfg
	if mod != nil {
		mod(h)
	}
	msg := &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{h}, GatePublicKeys: [][]byte{f.priv.Public().(ed25519.PublicKey)}, PanelUrl: "https://panel.example.com"}
	if ae != nil {
		ae(msg)
	}
	f.apply(msg)
}

func TestCachePolicyMatrix(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := func(kv ...string) http.Header {
		out := http.Header{"Cache-Control": {"public, max-age=60"}}
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] == "" {
				out.Del(kv[i])
			} else {
				out.Set(kv[i], kv[i+1])
			}
		}
		return out
	}
	tests := []struct {
		name   string
		status int
		hdr    http.Header
		ok     bool
		ttl    time.Duration
	}{
		{"public max-age", 200, h(), true, time.Minute},
		{"203", 203, h(), true, time.Minute},
		{"204", 204, h(), true, time.Minute},
		{"301", 301, h(), true, time.Minute},
		{"308", 308, h(), true, time.Minute},
		{"404", 404, h(), true, time.Minute},
		{"410", 410, h(), true, time.Minute},
		{"302 not cacheable", 302, h(), false, 0},
		{"500 not cacheable", 500, h(), false, 0},
		{"206 not cacheable", 206, h("Content-Range", "bytes 0-1/2"), false, 0},
		{"s-maxage wins", 200, h("Cache-Control", "max-age=10, s-maxage=100"), true, 100 * time.Second},
		{"max-age alone", 200, h("Cache-Control", "max-age=30"), true, 30 * time.Second},
		{"s-maxage alone", 200, h("Cache-Control", "s-maxage=5"), true, 5 * time.Second},
		{"private", 200, h("Cache-Control", "private, max-age=60"), false, 0},
		{"no-store", 200, h("Cache-Control", "public, no-store"), false, 0},
		{"no-cache", 200, h("Cache-Control", "public, no-cache, max-age=60"), false, 0},
		{"no directive", 200, h("Cache-Control", ""), false, 0},
		{"max-age=0 without validator", 200, h("Cache-Control", "public, max-age=0"), false, 0},
		{"max-age=0 with etag", 200, h("Cache-Control", "public, max-age=0", "Etag", `"x"`), true, 0},
		{"public with Expires", 200, h("Cache-Control", "public", "Date", now.UTC().Format(http.TimeFormat), "Expires", now.Add(90*time.Second).UTC().Format(http.TimeFormat)), true, 90 * time.Second},
		{"set-cookie", 200, h("Set-Cookie", "a=b"), false, 0},
		{"content-range", 200, h("Content-Range", "bytes 0-1/2"), false, 0},
		{"vary star", 200, h("Vary", "*"), false, 0},
		{"vary accept-encoding only", 200, h("Vary", "Accept-Encoding"), true, time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, ok := responsePolicy(tt.status, tt.hdr, now, now)
			if ok != tt.ok {
				t.Fatalf("ok=%v want %v", ok, tt.ok)
			}
			if ok && p.ttl != tt.ttl {
				t.Fatalf("ttl=%s want %s", p.ttl, tt.ttl)
			}
		})
	}
	p, _ := responsePolicy(200, h("Vary", "Accept-Encoding, Accept-Language", "Cache-Control", "public, max-age=1, stale-while-revalidate=5, stale-if-error=7"), now, now)
	if len(p.vary) != 1 || p.vary[0] != "Accept-Language" || p.swr != 5*time.Second || p.sie != 7*time.Second {
		t.Fatalf("params %+v", p)
	}
	if p, _ := responsePolicy(200, h(), now, now); p.sie != -1 {
		t.Fatalf("absent stale-if-error should be -1, got %s", p.sie)
	}
}

func TestCacheRequestRules(t *testing.T) {
	ok := func(method string, kv ...string) bool {
		r := httptest.NewRequest(method, "http://a/", nil)
		for i := 0; i+1 < len(kv); i += 2 {
			r.Header.Set(kv[i], kv[i+1])
		}
		return requestCacheable(r)
	}
	if !ok("GET") || !ok("HEAD") || ok("POST") || ok("GET", "Authorization", "Bearer x") || ok("GET", "Range", "bytes=0-1") || ok("GET", "Cache-Control", "no-store") || ok("GET", "Upgrade", "websocket") {
		t.Fatal("request rules")
	}
	nc := func(kv ...string) bool {
		r := httptest.NewRequest("GET", "http://a/", nil)
		for i := 0; i+1 < len(kv); i += 2 {
			r.Header.Set(kv[i], kv[i+1])
		}
		return requestNoCache(r)
	}
	if nc() || !nc("Cache-Control", "no-cache") || !nc("Cache-Control", "max-age=0") || !nc("Pragma", "no-cache") {
		t.Fatal("no-cache rules")
	}
}

func TestCacheKeyCanonical(t *testing.T) {
	a := cacheKey("h", "d", "GET", "/p", "b=2&a=1")
	if a != cacheKey("h", "d", "GET", "/p", "a=1&b=2") {
		t.Fatal("query order split the key")
	}
	if a == cacheKey("h", "d2", "GET", "/p", "a=1&b=2") || a == cacheKey("h2", "d", "GET", "/p", "a=1&b=2") || a == cacheKey("h", "d", "GET", "/p", "") {
		t.Fatal("deployment, host or query missing from the key")
	}
}

// Behind Cloudflare every request carries CF-* headers that differ per PoP and request; they
// are not part of the key, so the edge is one shared origin shield for all of them.
func TestCacheIgnoresCloudflareHeaders(t *testing.T) {
	app := publicApp("public, max-age=60")
	f := cacheFixture(t, app, nil)
	f.get("/cf", nil)
	r, _ := f.get("/cf", map[string]string{"CF-Connecting-IP": "203.0.113.9", "CF-Ray": "8a1b2c3d4e5f-SIN", "CF-IPCountry": "SG", "X-Forwarded-For": "203.0.113.9"})
	if r.Header.Get(CacheHeader) != cacheHit || app.count.Load() != 1 {
		t.Fatalf("CF headers split the key: %s origin=%d", r.Header.Get(CacheHeader), app.count.Load())
	}
	r, _ = f.get("/cf", map[string]string{"CF-Connecting-IP": "198.51.100.7", "CF-Ray": "9f9f9f9f9f9f-LAX", "CF-IPCountry": "US"})
	if r.Header.Get(CacheHeader) != cacheHit {
		t.Fatal("another PoP, same entry")
	}
}

func TestCacheAgeArithmetic(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := http.Header{"Cache-Control": {"public, max-age=60"}, "Date": {now.Add(-10 * time.Second).UTC().Format(http.TimeFormat)}, "Age": {"3"}}
	p, _ := responsePolicy(200, h, now.Add(-time.Second), now)
	if p.initAge != 10*time.Second {
		t.Fatalf("apparent age should win: %s", p.initAge)
	}
	h.Set("Age", "20")
	p, _ = responsePolicy(200, h, now.Add(-2*time.Second), now)
	if p.initAge != 22*time.Second {
		t.Fatalf("corrected age (20 + 2 s delay) should win: %s", p.initAge)
	}
	e := &cacheEntry{storedAt: now, initAge: 22 * time.Second}
	if e.age(now.Add(5*time.Second)) != 27*time.Second {
		t.Fatal(e.age(now.Add(5 * time.Second)))
	}
}

func TestCacheHitMissAndRequestIds(t *testing.T) {
	app := publicApp("public, max-age=60")
	app.set("Date", time.Unix(1_800_000_000, 0).UTC().Format(http.TimeFormat))
	f := cacheFixture(t, app, nil)
	r1, b1 := f.get("/a?x=1&y=2", nil)
	r2, b2 := f.get("/a?y=2&x=1", nil)
	if b1 != "hello" || b2 != "hello" || r1.Header.Get(CacheHeader) != cacheMiss || r2.Header.Get(CacheHeader) != cacheHit || app.count.Load() != 1 {
		t.Fatalf("miss/hit: %s %s origin=%d", r1.Header.Get(CacheHeader), r2.Header.Get(CacheHeader), app.count.Load())
	}
	f.advance(5 * time.Second)
	r3, _ := f.get("/a?x=1&y=2", nil)
	if r2.Header.Get("Age") != "0" || r3.Header.Get("Age") != "5" {
		t.Fatalf("age %q then %q", r2.Header.Get("Age"), r3.Header.Get("Age"))
	}
	if r3.Header.Get("Date") != app.hdr.Get("Date") {
		t.Fatal("the stored Date must be kept")
	}
	ids := [3]string{r1.Header.Get("X-Berth-Id"), r2.Header.Get("X-Berth-Id"), r3.Header.Get("X-Berth-Id")}
	for _, id := range ids {
		parts := strings.Split(id, "::")
		if len(parts) != 3 || parts[1] != "dep_1" {
			t.Fatalf("X-Berth-Id %q", id)
		}
	}
	if ids[1] == ids[2] || ids[0] == ids[1] {
		t.Fatal("served hits must carry their own request id")
	}
	if r2.Header.Get("Server") == "" {
		t.Fatal("Server header missing on a hit")
	}
	// The stored entry has no X-Berth-* header at all.
	st := f.edge.cache.st
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.entries) != 1 {
		t.Fatalf("%d entries", len(st.entries))
	}
	for _, e := range st.entries {
		for k := range e.header {
			if strings.HasPrefix(strings.ToLower(k), "x-berth-") || k == "Age" || k == "Server" {
				t.Fatalf("stored header %s", k)
			}
		}
		if e.header.Get("Date") == "" || e.header.Get("Etag") == "" {
			t.Fatalf("stored headers %v", e.header)
		}
	}
}

func TestCacheHeadAndBypass(t *testing.T) {
	app := publicApp("public, max-age=60")
	f := cacheFixture(t, app, nil)
	// A HEAD's flight can outlive its response. Settle after each one, or the GET below may
	// join it as a follower and store without a flight of its own, which settle cannot see,
	// so the next HEAD would race the store (seen as a MISS under CI load).
	h := f.do("HEAD", "/h", nil, nil)
	f.settle()
	if h.Header.Get(CacheHeader) != cacheMiss || app.count.Load() != 1 {
		t.Fatal("HEAD miss goes to the origin")
	}
	h = f.do("HEAD", "/h", nil, nil)
	f.settle()
	if h.Header.Get(CacheHeader) != cacheMiss || app.count.Load() != 2 {
		t.Fatal("a HEAD response is never stored")
	}
	f.get("/h", nil)
	h = f.do("HEAD", "/h", nil, nil)
	if body := readAll(t, h.Body); h.Header.Get(CacheHeader) != cacheHit || body != "" || app.count.Load() != 3 {
		t.Fatalf("HEAD from the GET entry: %s %q", h.Header.Get(CacheHeader), body)
	}
	for _, hdr := range []map[string]string{{"Authorization": "Bearer x"}, {"Range": "bytes=0-1"}, {"Cache-Control": "no-store"}} {
		r, _ := f.get("/h", hdr)
		if r.Header.Get(CacheHeader) != cacheBypass {
			t.Fatalf("%v: %s", hdr, r.Header.Get(CacheHeader))
		}
	}
	p := f.do("POST", "/h", nil, strings.NewReader("x"))
	if p.Header.Get(CacheHeader) != cacheBypass {
		t.Fatal("POST bypasses")
	}
	// A no-cache request goes to the origin (conditionally; this origin never answers 304).
	r, _ := f.get("/h", map[string]string{"Cache-Control": "no-cache"})
	if r.Header.Get(CacheHeader) != cacheMiss || app.count.Load() != 8 || f.last().Header.Get("If-None-Match") != `"v1"` {
		t.Fatalf("no-cache request revalidates: %s origin=%d", r.Header.Get(CacheHeader), app.count.Load())
	}
}

func TestCacheVary(t *testing.T) {
	app := &cacheApp{hook: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Vary", "Accept-Language, Accept-Encoding")
		_, _ = io.WriteString(w, "lang="+r.Header.Get("Accept-Language"))
	}}
	f := cacheFixture(t, app, nil)
	_, en := f.get("/v", map[string]string{"Accept-Language": "en"})
	_, de := f.get("/v", map[string]string{"Accept-Language": "de"})
	r, en2 := f.get("/v", map[string]string{"Accept-Language": "en", "Accept-Encoding": "br"})
	if en != "lang=en" || de != "lang=de" || en2 != "lang=en" || r.Header.Get(CacheHeader) != cacheHit || app.count.Load() != 2 {
		t.Fatalf("variants: %q %q %q origin=%d", en, de, en2, app.count.Load())
	}
	r, _ = f.get("/v", map[string]string{"Accept-Language": "fr"})
	if r.Header.Get(CacheHeader) != cacheMiss || app.count.Load() != 3 {
		t.Fatal("a new variant is a miss")
	}
}

func TestCacheVaryChangesOn304(t *testing.T) {
	for _, tc := range []struct {
		name, policy string
		wantCalls    int64
	}{
		{"synchronous", "public, max-age=1", 3}, // original, 304, refetch
		{"background", "public, max-age=1, stale-while-revalidate=30", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := publicApp(tc.policy)
			app.body = "en"
			f := cacheFixture(t, app, nil)
			get := func(lang string) (*http.Response, string) {
				return f.get("/vary", map[string]string{"Accept-Language": lang})
			}
			get("en")
			app.mu.Lock()
			app.hook = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "public, max-age=60")
				w.Header().Set("Vary", "Accept-Encoding, Accept-Language")
				if r.Header.Get("If-None-Match") == `"v1"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				_, _ = io.WriteString(w, r.Header.Get("Accept-Language"))
			}
			app.mu.Unlock()
			f.advance(2 * time.Second)
			if r, body := get("en"); r.StatusCode != http.StatusOK || body != "en" || app.count.Load() != tc.wantCalls {
				t.Errorf("revalidation: %d %q, origin calls=%d", r.StatusCode, body, app.count.Load())
			}
			if r, body := get("de"); body != "de" || r.Header.Get(CacheHeader) != cacheMiss {
				t.Fatalf("new language got %q (%s)", body, r.Header.Get(CacheHeader))
			}
			if _, body := get("en"); body != "en" {
				t.Fatalf("English got %q", body)
			}
		})
	}
}

func TestCacheEncodedBody(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("hello"))
	_ = zw.Close()
	app := publicApp("public, max-age=60")
	app.set("Content-Encoding", "gzip")
	app.body = gz.String()
	f := cacheFixture(t, app, nil)
	f.get("/g", map[string]string{"Accept-Encoding": "gzip"})
	r, _ := f.get("/g", nil)
	if r.Header.Get(CacheHeader) != cacheMiss || app.count.Load() != 2 {
		t.Fatal("a gzip entry must not be served to a client without gzip")
	}
	// Both encodings now coexist in the cache: a client that does not accept gzip hits the
	// stored identity variant, while a client accepting gzip (even at q=0.5) hits the gzip variant.
	if r, body := f.get("/g", map[string]string{"Accept-Encoding": "deflate"}); r.Header.Get(CacheHeader) != cacheHit || r.Header.Get("Content-Encoding") != "" || body != "hello" {
		t.Fatalf("identity hit after the identity fetch: %s enc=%q %q", r.Header.Get(CacheHeader), r.Header.Get("Content-Encoding"), body)
	}
	if r, body := f.get("/g", map[string]string{"Accept-Encoding": "deflate, gzip;q=0.5"}); r.Header.Get(CacheHeader) != cacheHit || r.Header.Get("Content-Encoding") != "gzip" || body != gz.String() {
		t.Fatalf("gzip hit with coexisting variants: %s enc=%q %q", r.Header.Get(CacheHeader), r.Header.Get("Content-Encoding"), body)
	}
	// Stored as gzip again, a gzip client gets it as gzip.
	f.reapply(nil, func(ae *agentpb.ApplyEdge) { ae.Purge = []*agentpb.EdgePurge{{Id: "g", Host: host}} })
	f.get("/g", map[string]string{"Accept-Encoding": "gzip"})
	if r, body := f.get("/g", map[string]string{"Accept-Encoding": "gzip"}); r.Header.Get(CacheHeader) != cacheHit || r.Header.Get("Content-Encoding") != "gzip" || body != gz.String() {
		t.Fatal("a gzip client gets the gzip entry")
	}
}

func TestCacheStaleWhileRevalidate(t *testing.T) {
	app := publicApp("public, max-age=1, stale-while-revalidate=60")
	f := cacheFixture(t, app, nil)
	f.get("/s", nil)
	f.advance(2 * time.Second)
	app.mu.Lock()
	app.body = "fresh"
	app.mu.Unlock()
	r, body := f.get("/s", nil)
	if r.Header.Get(CacheHeader) != cacheStale || body != "hello" || r.Header.Get("Age") != "2" {
		t.Fatalf("stale: %s %q age=%s", r.Header.Get(CacheHeader), body, r.Header.Get("Age"))
	}
	r, body = f.get("/s", nil)
	if r.Header.Get(CacheHeader) != cacheHit || body != "fresh" || app.count.Load() != 2 {
		t.Fatalf("after revalidation: %s %q origin=%d", r.Header.Get(CacheHeader), body, app.count.Load())
	}
}

func TestCacheStaleIfError(t *testing.T) {
	app := publicApp("public, max-age=1")
	f := cacheFixture(t, app, nil)
	f.get("/e", nil)
	app.mu.Lock()
	app.st = 500
	app.mu.Unlock()
	f.advance(2 * time.Second)
	r, body := f.get("/e", nil)
	if r.StatusCode != 200 || body != "hello" || r.Header.Get(CacheHeader) != cacheStale || app.count.Load() != 2 {
		t.Fatalf("origin 500 inside the default stale-if-error: %d %s", r.StatusCode, r.Header.Get(CacheHeader))
	}
	f.backend.Close() // connect failure
	r, body = f.get("/e", nil)
	if r.StatusCode != 200 || body != "hello" || r.Header.Get(CacheHeader) != cacheStale {
		t.Fatalf("connect failure inside stale-if-error: %d %s", r.StatusCode, r.Header.Get(CacheHeader))
	}
	f.advance(90 * time.Second)
	r, _ = f.get("/e", nil)
	if r.StatusCode == 200 || r.Header.Get(CacheHeader) == cacheStale {
		t.Fatalf("beyond stale-if-error the failure shows: %d %s", r.StatusCode, r.Header.Get(CacheHeader))
	}
}

func TestCacheStaleIfErrorHeaderWindow(t *testing.T) {
	app := publicApp("public, max-age=1, stale-if-error=5")
	f := cacheFixture(t, app, nil)
	f.get("/e", nil)
	app.mu.Lock()
	app.st = 503
	app.mu.Unlock()
	f.advance(3 * time.Second)
	if r, _ := f.get("/e", nil); r.Header.Get(CacheHeader) != cacheStale {
		t.Fatal("inside the response's own window")
	}
	f.advance(10 * time.Second)
	if r, _ := f.get("/e", nil); r.StatusCode != 503 {
		t.Fatalf("outside it: %d", r.StatusCode)
	}
}

func TestCacheSingleflight(t *testing.T) {
	release := make(chan struct{})
	app := &cacheApp{hook: func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Header().Set("Cache-Control", "public, max-age=60")
		_, _ = io.WriteString(w, "one")
	}}
	f := cacheFixture(t, app, nil)
	const n = 8
	results := make(chan string, n)
	for range n {
		go func() {
			r, body := f.get("/sf", nil)
			results <- r.Header.Get(CacheHeader) + ":" + body
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.edge.cache.fmu.Lock()
		waiting := len(f.edge.cache.flights)
		f.edge.cache.fmu.Unlock()
		if waiting == 1 && app.count.Load() == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	miss, hit := 0, 0
	for range n {
		switch <-results {
		case "MISS:one":
			miss++
		case "HIT:one":
			hit++
		default:
			t.Fatal("unexpected result")
		}
	}
	if miss != 1 || hit != n-1 || app.count.Load() != 1 {
		t.Fatalf("miss=%d hit=%d origin=%d", miss, hit, app.count.Load())
	}
}

func TestCacheSingleflightReleasesOnUncacheable(t *testing.T) {
	release := make(chan struct{})
	app := &cacheApp{hook: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-release
	}}
	f := cacheFixture(t, app, nil)
	const n = 4
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			resp := f.do("GET", "/stream", nil, nil)
			_, _ = io.Copy(io.Discard, resp.Body)
		})
	}
	deadline := time.Now().Add(5 * time.Second)
	for app.count.Load() < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if app.count.Load() != n {
		t.Fatalf("followers of an uncacheable stream must fetch on their own: origin=%d", app.count.Load())
	}
	close(release)
	wg.Wait()
}

// A leader whose client disconnects mid-body makes the reverse proxy panic with
// http.ErrAbortHandler (the server swallows it). The flight must still be released, else every
// later request for the key waits on it for as long as its own client does.
func TestCacheSingleflightReleasesWhenTheLeaderAborts(t *testing.T) {
	release := make(chan struct{})
	app := &cacheApp{hook: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		<-release
		chunk := strings.Repeat("x", 16<<10)
		for range 64 { // enough writes for the closed client connection to fail the copy
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
	}}
	f := cacheFixture(t, app, nil)
	conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "GET /abort HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "first" {
		t.Fatalf("first chunk: %q %v", buf, err)
	}
	conn.Close()
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.edge.cache.fmu.Lock()
		n := len(f.edge.cache.flights)
		f.edge.cache.fmu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	req, _ := http.NewRequest("GET", f.url+"/abort", nil)
	req.Host = host
	r, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("the next request for the key must not wait on the aborted flight: %v", err)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 || len(readAll(t, r.Body)) < 5 {
		t.Fatalf("after the abort: %d", r.StatusCode)
	}
	f.settle()
}

func TestCacheConditionalFromClient(t *testing.T) {
	app := publicApp("public, max-age=60")
	app.set("Last-Modified", "Tue, 01 Jan 2030 00:00:00 GMT")
	f := cacheFixture(t, app, nil)
	f.get("/c", nil)
	r := f.do("GET", "/c", map[string]string{"If-None-Match": `W/"v1"`}, nil)
	if r.StatusCode != 304 || readAll(t, r.Body) != "" || app.count.Load() != 1 || r.Header.Get("Etag") != `"v1"` || r.Header.Get("Age") == "" || r.Header.Get(CacheHeader) != cacheHit {
		t.Fatalf("304 from the edge: %d %v", r.StatusCode, r.Header)
	}
	if id := r.Header.Get("X-Berth-Id"); !strings.Contains(id, "::dep_1::") {
		t.Fatalf("304 without X-Berth-Id: %q", id)
	}
	r = f.do("GET", "/c", map[string]string{"If-Modified-Since": "Wed, 02 Jan 2030 00:00:00 GMT"}, nil)
	if r.StatusCode != 304 {
		t.Fatal("If-Modified-Since")
	}
	r = f.do("GET", "/c", map[string]string{"If-None-Match": `"other"`}, nil)
	if r.StatusCode != 200 || app.count.Load() != 1 {
		t.Fatal("a mismatching condition gets the entry")
	}
}

func TestCacheRevalidationToOrigin(t *testing.T) {
	var sawINM atomic.Value
	app := &cacheApp{hook: func(w http.ResponseWriter, r *http.Request) {
		sawINM.Store(r.Header.Get("If-None-Match"))
		w.Header().Set("Cache-Control", "public, max-age=1")
		w.Header().Set("ETag", `"v1"`)
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.Header().Set("X-Refreshed", "yes")
			w.WriteHeader(304)
			return
		}
		_, _ = io.WriteString(w, "body-v1")
	}}
	f := cacheFixture(t, app, nil)
	f.get("/r", nil)
	f.advance(2 * time.Second)
	r, body := f.get("/r", nil)
	if r.StatusCode != 200 || body != "body-v1" || r.Header.Get(CacheHeader) != cacheRevalidated || app.count.Load() != 2 || sawINM.Load() != `"v1"` || r.Header.Get("X-Refreshed") != "yes" {
		t.Fatalf("304 refresh: %d %q %s origin=%d inm=%v", r.StatusCode, body, r.Header.Get(CacheHeader), app.count.Load(), sawINM.Load())
	}
	if r, _ := f.get("/r", nil); r.Header.Get(CacheHeader) != cacheHit || r.Header.Get("Age") != "0" {
		t.Fatalf("refreshed entry is fresh again: %s age=%s", r.Header.Get(CacheHeader), r.Header.Get("Age"))
	}
	// A changed resource comes back in full and replaces the entry.
	app.mu.Lock()
	app.hook = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("ETag", `"v2"`)
		_, _ = io.WriteString(w, "body-v2")
	}
	app.mu.Unlock()
	f.advance(2 * time.Second)
	r, body = f.get("/r", nil)
	if r.Header.Get(CacheHeader) != cacheMiss || body != "body-v2" {
		t.Fatalf("replaced: %s %q", r.Header.Get(CacheHeader), body)
	}
	if r, body := f.get("/r", nil); r.Header.Get(CacheHeader) != cacheHit || body != "body-v2" {
		t.Fatal("new entry")
	}
}

func TestCacheStoreTiersAndRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "edge-cache")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := newCacheStore(dir, log)
	now := time.Unix(1_800_000_000, 0)
	mk := func(key string, size int) *cacheEntry {
		return &cacheEntry{primary: key, host: "h", deploy: "d", path: "/" + key, status: 200, header: http.Header{"Content-Type": {"text/plain"}}, body: []byte(strings.Repeat("x", size)), storedAt: now, ttl: time.Minute}
	}
	probe := mk("a", 40)
	probe.key, probe.size = "a", 40
	mem := 2*probe.cost() + 20 // the memory tier holds two 40-byte entries, not three
	st.configure(mem, 1<<20, 1<<20)
	st.threshold = 50
	for _, k := range []string{"a", "b", "c"} {
		if !st.put(mk(k, 40)) {
			t.Fatal(k)
		}
	}
	// a, b, c in a memory tier with room for two: a was evicted.
	if st.lookup("a", nil) != nil || st.lookup("b", nil) == nil || st.lookup("c", nil) == nil || st.evictions.Load() != 1 {
		t.Fatalf("LRU eviction: stats=%+v", st.stats())
	}
	st.lookup("b", nil) // b is now the most recently used
	st.put(mk("d", 40))
	if st.lookup("c", nil) != nil || st.lookup("b", nil) == nil {
		t.Fatal("least recently used must go first")
	}
	big := mk("big", 500)
	if !st.put(big) || !big.disk || big.body != nil {
		t.Fatal("large bodies go to disk")
	}
	if s := st.stats(); s.diskBytes != 500 || s.diskEntries != 1 || s.memEntries != 2 {
		t.Fatalf("%+v", s)
	}
	rc, err := st.open(big)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); len(b) != 500 {
		t.Fatal(len(b))
	}
	rc.Close()
	if !st.put(mk("big2", 600)) {
		t.Fatal("second disk entry")
	}
	if st.put(mk("huge", 2<<20)) {
		t.Fatal("over max object")
	}
	// Disk limit of 1 KiB: a third 500-byte entry evicts the least recently used disk entry.
	st.configure(mem, 1000, 1<<20)
	if st.lookup("big", nil) != nil || st.lookup("big2", nil) == nil {
		t.Fatal("disk LRU")
	}
	// Files are private.
	for _, n := range []string{"big2"} {
		e := st.lookup(n, nil)
		if fi, err := os.Stat(e.file); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("body mode %v %v", fi, err)
		}
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v %v", fi, err)
	}
	// Restart: the disk tier is rebuilt, memory is gone; a corrupt meta, a truncated body and
	// a stray body are removed.
	st.put(mk("big3", 300))
	corrupt := filepath.Join(dir, "deadbeefdeadbeefdeadbeefdeadbeef.meta")
	_ = os.WriteFile(corrupt, []byte("{not json"), 0o600)
	_ = os.WriteFile(strings.TrimSuffix(corrupt, ".meta")+".body", []byte("zzz"), 0o600)
	stray := filepath.Join(dir, "cafecafecafecafecafecafecafecafe.body")
	_ = os.WriteFile(stray, []byte("zzz"), 0o600)
	trunc := st.lookup("big3", nil)
	_ = os.WriteFile(trunc.file, []byte("short"), 0o600)
	st2 := newCacheStore(dir, log)
	st2.load()
	if st2.lookup("big2", nil) == nil || st2.lookup("big3", nil) != nil || st2.lookup("b", nil) != nil {
		t.Fatalf("recovery: %+v", st2.stats())
	}
	e := st2.lookup("big2", nil)
	if e.ttl != time.Minute || e.header.Get("Content-Type") != "text/plain" || !e.storedAt.Equal(now) || e.path != "/big2" {
		t.Fatalf("recovered entry %+v", e)
	}
	for _, p := range []string{corrupt, strings.TrimSuffix(corrupt, ".meta") + ".body", stray, trunc.file} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s should be gone", p)
		}
	}
	// Purges.
	st2.put(mk("x", 10))
	st2.put(mk("xy", 10))
	if n := st2.purgePrefix("h", "/x"); n != 2 || st2.lookup("big2", nil) == nil {
		t.Fatal("prefix purge")
	}
	if n := st2.purgeHost("h"); n != 1 || st2.stats().diskEntries != 0 {
		t.Fatal("host purge")
	}
	if names, _ := os.ReadDir(dir); len(names) != 0 {
		t.Fatalf("files left: %v", names)
	}
}

func TestCacheLargeObjectsThroughTheEdge(t *testing.T) {
	big := strings.Repeat("y", cacheMemoryThreshold+1)
	app := publicApp("public, max-age=60")
	app.body = big
	f := cacheFixture(t, app, nil)
	f.reapply(nil, func(ae *agentpb.ApplyEdge) { ae.Cache = &agentpb.EdgeCacheConfig{Enabled: true, MaxObjectMb: 1} })
	f.get("/big", nil)
	r, body := f.get("/big", nil)
	if r.Header.Get(CacheHeader) != cacheHit || body != big || f.edge.cache.st.stats().diskEntries != 1 {
		t.Fatalf("disk-tier hit: %s len=%d stats=%+v", r.Header.Get(CacheHeader), len(body), f.edge.cache.st.stats())
	}
	app.mu.Lock()
	app.body = strings.Repeat("z", 1<<20+1)
	app.mu.Unlock()
	f.get("/huge", nil)
	r, body = f.get("/huge", nil)
	if r.Header.Get(CacheHeader) != cacheMiss || len(body) != 1<<20+1 || app.count.Load() != 3 {
		t.Fatal("over max_object_mb is never stored and still streams")
	}
}

func TestCachePurgePaths(t *testing.T) {
	app := publicApp("public, max-age=60")
	f := cacheFixture(t, app, nil)
	fill := func() {
		for _, p := range []string{"/a/1", "/a/2", "/b"} {
			f.get(p, nil)
		}
	}
	hit := func(p string) bool { r, _ := f.get(p, nil); return r.Header.Get(CacheHeader) == cacheHit }
	entries := func() int { return f.edge.cache.st.stats().memEntries }
	fill()
	if entries() != 3 {
		t.Fatal(entries())
	}
	// Manual purge with a prefix, executed once per id.
	purge := func(ae *agentpb.ApplyEdge) { ae.Purge = []*agentpb.EdgePurge{{Id: "p1", Host: host, Prefix: "/a/"}} }
	f.reapply(nil, purge)
	if entries() != 1 || !hit("/b") || hit("/a/1") {
		t.Fatalf("prefix purge: %d", entries())
	}
	fill()
	f.reapply(nil, purge) // the same id again: nothing happens
	if entries() != 3 {
		t.Fatalf("repeated purge id ran again: %d", entries())
	}
	f.reapply(nil, func(ae *agentpb.ApplyEdge) {
		ae.Purge = []*agentpb.EdgePurge{{Id: "p1", Host: host, Prefix: "/a/"}, {Id: "p2", Host: host}}
	})
	if entries() != 0 {
		t.Fatal("whole-host purge")
	}
	// A new deployment id: the old entries are unreachable and dropped.
	fill()
	f.reapply(func(h *agentpb.EdgeHost) { h.Deployment.DeploymentId = "dep_2" }, nil)
	if entries() != 0 || hit("/b") {
		t.Fatal("deployment change")
	}
	// The environment sleeps: its entries go, nothing is stored meanwhile.
	fill()
	f.reapply(func(h *agentpb.EdgeHost) { h.Wake = true }, nil)
	if entries() != 0 {
		t.Fatal("wake")
	}
	f.reapply(func(h *agentpb.EdgeHost) { h.Wake = false }, nil)
	fill()
	// cache_off: entries go, requests bypass.
	f.reapply(func(h *agentpb.EdgeHost) { h.CacheOff = true }, nil)
	if r, _ := f.get("/b", nil); entries() != 0 || r.Header.Get(CacheHeader) != "" {
		t.Fatalf("cache_off: %d %q", entries(), r.Header.Get(CacheHeader))
	}
	f.reapply(func(h *agentpb.EdgeHost) { h.CacheOff = false }, nil)
	fill()
	// The host leaves the table.
	f.apply(&agentpb.ApplyEdge{Hosts: nil})
	if entries() != 0 {
		t.Fatal("host removed")
	}
	// Disabling the cache drops everything and stops serving from it.
	f.reapply(nil, nil)
	fill()
	f.reapply(nil, func(ae *agentpb.ApplyEdge) { ae.Cache = &agentpb.EdgeCacheConfig{Enabled: false} })
	if r, _ := f.get("/b", nil); entries() != 0 || r.Header.Get(CacheHeader) != "" || f.edge.CacheStatus().Enabled {
		t.Fatal("disabled")
	}
}

func TestCacheNeverStoresProtectedOrInjected(t *testing.T) {
	app := &cacheApp{hdr: http.Header{"Cache-Control": {"public, max-age=60"}, "Content-Type": {"text/html"}}, body: pageHTML}
	f := newFixtureCfg(t, app, nil, nil) // protected + toolbar
	r := f.do("GET", "/", map[string]string{"Cookie": member(f.gateToken()), "Accept": "text/html"}, nil)
	if r.StatusCode != 200 || r.Header.Get(CacheHeader) != "" || f.edge.cache.st.stats().memEntries != 0 {
		t.Fatalf("protected host: %d %q", r.StatusCode, r.Header.Get(CacheHeader))
	}
	f.reapply(func(h *agentpb.EdgeHost) { h.Protected = false }, nil)
	r = f.do("GET", "/", map[string]string{"Accept": "text/html"}, nil)
	body := readAll(t, r.Body)
	if !strings.Contains(body, Snippet) || r.Header.Get(CacheHeader) != cacheBypass || f.edge.cache.st.stats().memEntries != 0 {
		t.Fatalf("injected page: %s stored=%d", r.Header.Get(CacheHeader), f.edge.cache.st.stats().memEntries)
	}
	r = f.do("GET", "/", map[string]string{"Accept": "application/json"}, nil)
	if readAll(t, r.Body) != pageHTML || r.Header.Get(CacheHeader) != cacheBypass {
		t.Fatal("HTML on a toolbar host is never stored, injected or not")
	}
	app.set("Content-Type", "application/json")
	f.get("/api", nil)
	if r, _ := f.get("/api", nil); r.Header.Get(CacheHeader) != cacheHit {
		t.Fatal("non-HTML on a toolbar host caches")
	}
}

func TestCacheWAFRunsOnHits(t *testing.T) {
	waf := &fakeWAF{action: "allow"}
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled, s.Production.Mode = true, "block"
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	b, _ := json.Marshal(profile)
	app := publicApp("public, max-age=60")
	f := cacheFixture(t, app, func(h *agentpb.EdgeHost) { h.WafProfileJson = b })
	f.edge.cfg.WAF = waf
	f.get("/w", nil)
	waf.action = "block"
	r, _ := f.get("/w", nil)
	if r.StatusCode != 403 || !waf.called || app.count.Load() != 1 {
		t.Fatalf("WAF before the cache: %d", r.StatusCode)
	}
	waf.action = "allow"
	if r, _ := f.get("/w", nil); r.Header.Get(CacheHeader) != cacheHit {
		t.Fatal("hit after the WAF allows")
	}
}

// An answer the cache may not store is a bypass, not a miss: only storable answers can ever
// become hits, so they alone make up the hit rate.
func TestCacheUnstorableCountsAsBypass(t *testing.T) {
	for _, tc := range []struct {
		name string
		hdr  http.Header
		want string
	}{
		{"no cache-control", http.Header{}, cacheBypass},
		{"private", http.Header{"Cache-Control": {"private, max-age=60"}}, cacheBypass},
		{"no-store", http.Header{"Cache-Control": {"no-store"}}, cacheBypass},
		{"set-cookie", http.Header{"Cache-Control": {"public, max-age=60"}, "Set-Cookie": {"a=b"}}, cacheBypass},
		{"cacheable", http.Header{"Cache-Control": {"public, max-age=60"}}, cacheMiss},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &cacheApp{hdr: tc.hdr, body: "hello"}
			f := cacheFixture(t, app, nil)
			r, _ := f.get("/u", nil)
			st := f.edge.CacheStatus()
			misses, bypass := int64(0), int64(1)
			if tc.want == cacheMiss {
				misses, bypass = 1, 0
			}
			if r.Header.Get(CacheHeader) != tc.want || st.Misses != misses || st.Bypass != bypass {
				t.Fatalf("%s: header %s misses %d bypass %d", tc.name, r.Header.Get(CacheHeader), st.Misses, st.Bypass)
			}
		})
	}
	// A 304 answering the client's own validators: the edge had no entry, so it is a miss.
	app := publicApp("public, max-age=60")
	app.hook = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotModified) }
	f := cacheFixture(t, app, nil)
	r, _ := f.get("/c", map[string]string{"If-None-Match": `"v1"`})
	if st := f.edge.CacheStatus(); r.StatusCode != http.StatusNotModified || r.Header.Get(CacheHeader) != cacheMiss || st.Misses != 1 || st.Bypass != 0 {
		t.Fatalf("client 304: %d %s %+v", r.StatusCode, r.Header.Get(CacheHeader), st)
	}
}

func TestCacheMetricsAndStatus(t *testing.T) {
	app := publicApp("public, max-age=60")
	f := cacheFixture(t, app, nil)
	f.get("/m", nil)
	f.get("/m", nil)
	f.get("/m", map[string]string{"Authorization": "x"})
	st := f.edge.CacheStatus()
	if !st.Enabled || st.Hits != 1 || st.Misses != 1 || st.Bypass != 1 || st.Entries != 1 || st.MemoryBytes != 5 || len(st.Hosts) != 1 || st.Hosts[0].Host != host || st.Hosts[0].Hits != 1 || st.Hosts[0].Misses != 1 {
		t.Fatalf("status %+v", st)
	}
	req, _ := http.NewRequest("GET", f.url+"/_berth/metrics", nil)
	req.Host = "127.0.0.1:8090"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	text := readAll(t, resp.Body)
	for _, want := range []string{`edge_cache_requests_total{result="hit"} 1`, `edge_cache_requests_total{result="miss"} 1`, `edge_cache_requests_total{result="bypass"} 1`, `edge_cache_bytes{tier="memory"} 5`, `edge_cache_entries{tier="memory"} 1`, "edge_cache_evictions_total 0"} {
		if !strings.Contains(text, want) {
			t.Fatalf("metrics missing %q:\n%s", want, text)
		}
	}
	// The same path on a tenant host is just an unknown /_berth/ path.
	if r := f.do("GET", "/_berth/metrics", nil, nil); r.StatusCode != 404 {
		t.Fatalf("metrics exposed on a tenant host: %d", r.StatusCode)
	}
	// Host counters follow the table.
	f.apply(&agentpb.ApplyEdge{})
	if st := f.edge.CacheStatus(); len(st.Hosts) != 0 {
		t.Fatal("host counters outlive the host")
	}
}

func TestCacheConfigPropagation(t *testing.T) {
	app := publicApp("public, max-age=60")
	f := cacheFixture(t, app, nil)
	// An older panel sends no cache message: defaults.
	if m, d, o := f.edge.cache.st.limits(); m != cacheMemoryDefault || d != cacheDiskDefault || o != cacheMaxObjectDefault {
		t.Fatalf("defaults %d %d %d", m, d, o)
	}
	f.reapply(nil, func(ae *agentpb.ApplyEdge) {
		ae.Cache = &agentpb.EdgeCacheConfig{Enabled: true, MemoryMb: 64, DiskMb: -1, MaxObjectMb: 2}
	})
	if m, d, o := f.edge.cache.st.limits(); m != 64<<20 || d != 0 || o != 2<<20 {
		t.Fatalf("configured %d %d %d", m, d, o)
	}
	// Values past the platform maxima are held to them: the panel validates, the agent does
	// not rely on it.
	f.reapply(nil, func(ae *agentpb.ApplyEdge) {
		ae.Cache = &agentpb.EdgeCacheConfig{Enabled: true, MemoryMb: 1 << 30, DiskMb: 1 << 30, MaxObjectMb: 1 << 30}
	})
	if m, d, o := f.edge.cache.st.limits(); m != cacheMemoryMax || d != cacheDiskMax || o != cacheMaxObjectMax {
		t.Fatalf("clamped %d %d %d", m, d, o)
	}
	f.reapply(nil, func(ae *agentpb.ApplyEdge) {
		ae.Cache = &agentpb.EdgeCacheConfig{Enabled: true, MemoryMb: 64, DiskMb: -1, MaxObjectMb: 2}
	})
	app.mu.Lock()
	app.body = strings.Repeat("q", cacheMemoryThreshold+1)
	app.mu.Unlock()
	f.get("/nodisk", nil)
	if r, _ := f.get("/nodisk", nil); r.Header.Get(CacheHeader) != cacheMiss {
		t.Fatal("without a disk tier large objects are not stored")
	}
	// Memory limit enforced through the edge.
	f.reapply(nil, func(ae *agentpb.ApplyEdge) { ae.Cache = &agentpb.EdgeCacheConfig{Enabled: true, MemoryMb: 1} })
	app.mu.Lock()
	app.body = strings.Repeat("q", 400<<10)
	app.mu.Unlock()
	for _, p := range []string{"/1", "/2", "/3"} {
		f.get(p, nil)
	}
	st := f.edge.CacheStatus()
	if st.MemoryBytes > 1<<20 || st.Evictions == 0 || st.Entries != 2 {
		t.Fatalf("memory limit: %+v", st)
	}
	// The table survives a restart with the purge ids it carried, so they do not run again.
	f.reapply(nil, func(ae *agentpb.ApplyEdge) { ae.Purge = []*agentpb.EdgePurge{{Id: "once", Host: host}} })
	if !f.edge.tab.Load().purged["once"] {
		t.Fatal("purge ids kept with the table")
	}
}

func TestCacheWithoutBackendsOrDir(t *testing.T) {
	// No disk dir: memory only, nothing breaks.
	app := publicApp("public, max-age=60")
	f := newFixtureCfg(t, app, func(h *agentpb.EdgeHost) { h.Protected, h.Toolbar = false, false }, nil)
	f.get("/x", nil)
	if r, _ := f.get("/x", nil); r.Header.Get(CacheHeader) != cacheHit {
		t.Fatal("memory-only cache")
	}
}

// Storing a variant again (a revalidation that brought a new body) writes the new body to the
// same hashed path the old one had; the replaced entry's files must not take it with them.
func TestCacheStoreReplacesDiskEntryInPlace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "edge-cache")
	st := newCacheStore(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	st.threshold = 50
	now := time.Unix(1_800_000_000, 0)
	mk := func(body string) *cacheEntry {
		return &cacheEntry{primary: "k", host: "h", deploy: "d", path: "/k", status: 200, header: http.Header{}, body: []byte(body), storedAt: now, ttl: time.Minute}
	}
	if !st.put(mk(strings.Repeat("a", 100))) || !st.put(mk(strings.Repeat("b", 120))) {
		t.Fatal("put")
	}
	e := st.lookup("k", nil)
	rc, err := st.open(e)
	if err != nil {
		t.Fatalf("the replacing entry's body is gone: %v", err)
	}
	defer rc.Close()
	if b, _ := io.ReadAll(rc); len(b) != 120 || b[0] != 'b' {
		t.Fatalf("body %d", len(b))
	}
	if s := st.stats(); s.diskEntries != 1 || s.diskBytes != 120 {
		t.Fatalf("%+v", s)
	}
	names, _ := os.ReadDir(dir)
	if len(names) != 2 {
		t.Fatalf("files: %v", names)
	}
}

// A 304 refresh must not write the entry other requests are serving: the store swaps in a
// copy and the old one stays as it was (run with -race).
func TestCacheStoreRefreshIsCopyOnWrite(t *testing.T) {
	st := newCacheStore("", slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Unix(1_800_000_000, 0)
	e := &cacheEntry{primary: "k", host: "h", deploy: "d", path: "/k", status: 200, header: http.Header{"X-V": {"1"}}, body: []byte("body"), storedAt: now, ttl: time.Second}
	if !st.put(e) {
		t.Fatal("put")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				cur := st.lookup("k", nil)
				_ = cur.header.Get("X-V")
				_ = cur.age(now)
				_ = cur.etag
			}
		})
	}
	for i := range 50 {
		h := http.Header{"X-V": {strconv.Itoa(i + 2)}}
		cur := st.lookup("k", nil)
		st.refresh(cur, h, now.Add(time.Duration(i)*time.Second), cacheParams{ttl: time.Minute, etag: `"e"`})
	}
	wg.Wait()
	if e.header.Get("X-V") != "1" || e.ttl != time.Second {
		t.Fatal("the original entry was written")
	}
	cur := st.lookup("k", nil)
	if cur.header.Get("X-V") != "51" || cur.ttl != time.Minute || string(cur.body) != "body" || st.stats().memEntries != 1 {
		t.Fatalf("refreshed copy %+v", cur)
	}
	// A refresh of an entry that left the store meanwhile is returned but not stored.
	st.purgeAll()
	ne := st.refresh(cur, http.Header{}, now, cacheParams{ttl: time.Hour})
	if ne.ttl != time.Hour || st.lookup("k", nil) != nil || st.stats().memEntries != 0 {
		t.Fatal("refresh of a gone entry must not resurrect it")
	}
}

// An entry without validators is revalidated with a plain request. When the client sent its
// own If-None-Match the origin's 304 answers that, not the entry: it passes through and the
// entry is neither refreshed nor served.
func TestCacheClientConditionalIsNotARevalidation(t *testing.T) {
	app := &cacheApp{hook: func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(304)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=1")
		_, _ = io.WriteString(w, "hello")
	}}
	f := cacheFixture(t, app, nil)
	f.get("/n", nil)
	f.advance(2 * time.Second)
	r, body := f.get("/n", map[string]string{"If-None-Match": `"theirs"`})
	if r.StatusCode != 304 || body != "" || app.count.Load() != 2 {
		t.Fatalf("the client's 304 passes through: %d %q origin=%d", r.StatusCode, body, app.count.Load())
	}
	r, body = f.get("/n", nil)
	if r.StatusCode != 200 || body != "hello" || app.count.Load() != 3 || r.Header.Get(CacheHeader) != cacheMiss {
		t.Fatalf("the stale entry was not refreshed by it: %d %q origin=%d %s", r.StatusCode, body, app.count.Load(), r.Header.Get(CacheHeader))
	}
}

// Once the origin answers a revalidation with something that must not be stored, the entry
// is gone: a 304 that now says private, or a full response without caching headers while
// the entry was still inside stale-while-revalidate.
func TestCacheOriginSupersedesEntry(t *testing.T) {
	var private atomic.Bool
	app := &cacheApp{hook: func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` && private.Load() {
			w.Header().Set("Cache-Control", "private")
			w.WriteHeader(304)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=1")
		w.Header().Set("ETag", `"v1"`)
		_, _ = io.WriteString(w, "hello")
	}}
	f := cacheFixture(t, app, nil)
	f.get("/p", nil)
	private.Store(true)
	f.advance(2 * time.Second)
	r, body := f.get("/p", nil)
	if r.StatusCode != 200 || body != "hello" || app.count.Load() != 3 {
		t.Fatalf("after a private 304 the client gets the origin's answer: %d %q origin=%d", r.StatusCode, body, app.count.Load())
	}
	private.Store(false)
	if r, _ := f.get("/p", nil); r.Header.Get(CacheHeader) != cacheMiss || app.count.Load() != 4 {
		t.Fatalf("the entry is gone: %s origin=%d", r.Header.Get(CacheHeader), app.count.Load())
	}

	app2 := publicApp("public, max-age=1, stale-while-revalidate=30")
	f2 := cacheFixture(t, app2, nil)
	f2.get("/s", nil)
	app2.mu.Lock()
	app2.hdr = http.Header{"Cache-Control": {"no-store"}}
	app2.body = "v2"
	app2.mu.Unlock()
	f2.advance(2 * time.Second)
	if r, body := f2.get("/s", nil); r.Header.Get(CacheHeader) != cacheStale || body != "hello" {
		t.Fatalf("stale served while revalidating: %s %q", r.Header.Get(CacheHeader), body)
	}
	r, body = f2.get("/s", nil)
	if body != "v2" || r.Header.Get(CacheHeader) != cacheBypass {
		t.Fatalf("a no-store answer superseded the entry: %s %q", r.Header.Get(CacheHeader), body)
	}
}

// stale-if-error bounds staleness from the end of the freshness lifetime (RFC 5861 §4);
// stale-while-revalidate does not extend it.
func TestCacheStaleIfErrorDoesNotAddStaleWhileRevalidate(t *testing.T) {
	app := publicApp("public, max-age=1, stale-while-revalidate=10, stale-if-error=2")
	f := cacheFixture(t, app, nil)
	f.get("/e", nil)
	app.mu.Lock()
	app.st = 503
	app.mu.Unlock()
	f.advance(12 * time.Second)
	if r, _ := f.get("/e", nil); r.StatusCode != 503 {
		t.Fatalf("12 s old, stale for 11 s, stale-if-error=2: the error shows, got %d %s", r.StatusCode, r.Header.Get(CacheHeader))
	}
}

// must-revalidate (and proxy-revalidate) forbid serving the entry stale: no
// stale-while-revalidate, and no stale-if-error, not even the platform default.
func TestCacheMustRevalidate(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, cc := range []string{"public, max-age=1, must-revalidate, stale-while-revalidate=60, stale-if-error=60", "public, max-age=1, proxy-revalidate"} {
		p, ok := responsePolicy(200, http.Header{"Cache-Control": {cc}}, now, now)
		if !ok || p.swr != 0 || p.sie != 0 {
			t.Fatalf("%s: ok=%v swr=%s sie=%s", cc, ok, p.swr, p.sie)
		}
	}
	app := publicApp("public, max-age=1, must-revalidate, stale-while-revalidate=60")
	f := cacheFixture(t, app, nil)
	f.get("/m", nil)
	app.mu.Lock()
	app.body = "fresh"
	app.mu.Unlock()
	f.advance(2 * time.Second)
	if r, body := f.get("/m", nil); r.Header.Get(CacheHeader) != cacheMiss || body != "fresh" {
		t.Fatalf("stale-while-revalidate is ignored: %s %q", r.Header.Get(CacheHeader), body)
	}
	app.mu.Lock()
	app.st = 500
	app.mu.Unlock()
	f.advance(2 * time.Second)
	if r, _ := f.get("/m", nil); r.StatusCode != 500 {
		t.Fatalf("an origin error is not masked: %d %s", r.StatusCode, r.Header.Get(CacheHeader))
	}
}

// An encoded entry goes only to a client that can decode it: a listed coding with a weight
// of 0 is a refusal, "*" accepts any coding not refused by name.
func TestCacheAcceptsEncodingWeights(t *testing.T) {
	ok := func(ae string) bool {
		r := httptest.NewRequest("GET", "http://a/", nil)
		if ae != "-" {
			r.Header.Set("Accept-Encoding", ae)
		}
		return acceptsEncoding(r, "gzip")
	}
	for ae, want := range map[string]bool{"gzip": true, "br, gzip;q=0.5": true, "gzip;q=0": false, "gzip; q=0.0, br": false, "*": true, "*;q=0": false, "gzip;q=0, *": false, "br": false, "-": false, "": false} {
		if got := ok(ae); got != want {
			t.Errorf("Accept-Encoding %q: got %v want %v", ae, got, want)
		}
	}
	r := httptest.NewRequest("GET", "http://a/", nil)
	if !acceptsEncoding(r, "") {
		t.Fatal("an identity entry suits every client")
	}
}

// Background revalidations are bounded in all: with every slot taken a stale entry is served
// without one, and nothing waits.
func TestCacheBackgroundRevalidationBound(t *testing.T) {
	var block atomic.Bool
	release := make(chan struct{})
	app := &cacheApp{hook: func(w http.ResponseWriter, r *http.Request) {
		if block.Load() {
			<-release
		}
		w.Header().Set("Cache-Control", "public, max-age=1, stale-while-revalidate=60")
		_, _ = io.WriteString(w, "hello")
	}}
	f := cacheFixture(t, app, nil)
	const keys = cacheRevalidateMax + 8
	for i := range keys {
		f.get("/k"+strconv.Itoa(i), nil)
	}
	block.Store(true)
	f.advance(2 * time.Second)
	for i := range keys {
		r := f.do("GET", "/k"+strconv.Itoa(i), nil, nil)
		if body := readAll(t, r.Body); r.Header.Get(CacheHeader) != cacheStale || body != "hello" {
			t.Fatalf("stale served: %s %q", r.Header.Get(CacheHeader), body)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for app.count.Load() < keys+cacheRevalidateMax && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	f.edge.cache.fmu.Lock()
	flights := len(f.edge.cache.flights)
	f.edge.cache.fmu.Unlock()
	if n := app.count.Load(); n != keys+cacheRevalidateMax || flights != cacheRevalidateMax {
		t.Fatalf("revalidations in flight: origin=%d (want %d) flights=%d", n, keys+cacheRevalidateMax, flights)
	}
	close(release)
	f.settle()
}

// Storage hosts report what they hold in the heartbeat; application hosts only their counters.
func TestCacheStatusReportsStorageHostBytesAndEntries(t *testing.T) {
	c := newEdgeCache("", quietLog(), time.Now)
	c.st.configure(1<<20, 1<<20, 1<<20)
	mk := func(primary, host string, size int, storage bool) *cacheEntry {
		e := entry(primary, host, "dep_1", size)
		e.storage = storage
		return e
	}
	for _, e := range []*cacheEntry{mk("a", "files.example", 100, true), mk("b", "files.example", 250, true), mk("c", "app.example", 40, false), mk("d", "cold.example", 7, true)} {
		if !c.st.put(e) {
			t.Fatal(e.primary)
		}
	}
	c.count("files.example", cacheHit)
	c.count("files.example", cacheMiss)
	c.count("app.example", cacheHit)
	got := map[string]*agentpb.EdgeCacheHost{}
	for _, h := range c.status().Hosts {
		got[h.Host] = h
	}
	if f := got["files.example"]; f == nil || !f.Storage || f.Bytes != 350 || f.Entries != 2 || f.Hits != 1 || f.Misses != 1 {
		t.Fatalf("files: %v", f)
	}
	if a := got["app.example"]; a == nil || a.Storage || a.Bytes != 0 || a.Entries != 0 || a.Hits != 1 {
		t.Fatalf("app: %v", a)
	}
	// Restored from disk before its first request: still reported.
	if d := got["cold.example"]; d == nil || !d.Storage || d.Bytes != 7 || d.Entries != 1 {
		t.Fatalf("cold: %v", d)
	}
}
