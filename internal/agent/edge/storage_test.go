package edge

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// storageApp is the storage service: it answers like an S3 endpoint with the headers set by
// hdr, honours If-None-Match and can be told what status to answer.
type storageApp struct {
	hdr    http.Header
	body   string
	status int
	count  atomic.Int64
}

func newStorageApp(hdr ...string) *storageApp {
	a := &storageApp{hdr: http.Header{"Etag": {`"v1"`}, "Content-Type": {"image/png"}}, body: "object"}
	for i := 0; i+1 < len(hdr); i += 2 {
		a.hdr.Set(hdr[i], hdr[i+1])
	}
	return a
}

func (a *storageApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.count.Add(1)
	w.Header()["Date"] = nil
	for k, v := range a.hdr {
		w.Header()[k] = v
	}
	w.Header().Set("Set-Cookie", "tracking=1") // the edge drops it, or nothing would be cacheable
	if a.status != 0 && a.status != http.StatusOK {
		w.WriteHeader(a.status)
		return
	}
	if r.Header.Get("If-None-Match") == a.hdr.Get("Etag") {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = io.WriteString(w, a.body)
}

func storageFixture(t *testing.T, app http.Handler, st *agentpb.EdgeStorage) *fixture {
	t.Helper()
	if st == nil {
		st = &agentpb.EdgeStorage{Bucket: "media"}
	}
	return cacheFixture(t, app, func(h *agentpb.EdgeHost) {
		h.Storage = st
		h.HealthPath = ""
	})
}

func TestStorageRequestAllowed(t *testing.T) {
	tests := []struct {
		name, method, target string
		hdr                  map[string]string
		ok                   bool
	}{
		{"GET", "GET", "/a/b.png", nil, true},
		{"HEAD", "HEAD", "/a", nil, true},
		{"preflight GET", "OPTIONS", "/a", map[string]string{"Access-Control-Request-Method": "GET"}, true},
		{"preflight without method", "OPTIONS", "/a", nil, true},
		{"preflight PUT", "OPTIONS", "/a", map[string]string{"Access-Control-Request-Method": "PUT"}, false},
		{"POST", "POST", "/a", nil, false},
		{"PUT", "PUT", "/a", nil, false},
		{"DELETE", "DELETE", "/a", nil, false},
		{"PATCH", "PATCH", "/a", nil, false},
		{"bucket root", "GET", "/", nil, false},
		{"slashes only", "GET", "//", nil, false},
		{"dot segment", "GET", "/a/./b", nil, false},
		{"parent segment", "GET", "/a/../b", nil, false},
		{"encoded parent", "GET", "/a/%2e%2e/b", nil, false},
		{"encoded dot", "GET", "/a/%2E/b", nil, false},
		{"backslash", "GET", "/a%5Cb", nil, false},
		{"nul", "GET", "/a%00b", nil, false},
		{"encoded slash is one key", "GET", "/a%2Fb", nil, true},
		{"space", "GET", "/a%20b", nil, true},
		{"response override", "GET", "/a?response-content-type=text/plain", nil, true},
		{"presigned v4", "GET", "/a?X-Amz-Signature=abc&X-Amz-Credential=k", nil, false},
		{"presigned v2", "GET", "/a?Signature=abc&AWSAccessKeyId=k&Expires=1", nil, false},
		{"list objects", "GET", "/a?list-type=2", nil, false},
		{"acl", "GET", "/a?acl", nil, false},
		{"versionId", "GET", "/a?versionId=1", nil, false},
		{"override plus other", "GET", "/a?response-content-type=x&uploads", nil, false},
		{"bad query escape", "GET", "/a?x=%zz", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "http://cdn.example.com"+tt.target, nil)
			for k, v := range tt.hdr {
				r.Header.Set(k, v)
			}
			if got := storageRequestAllowed(r); got != tt.ok {
				t.Fatalf("allowed=%v want %v", got, tt.ok)
			}
		})
	}
}

func TestStorageRefusedRequestsNeverReachTheService(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60")
	f := storageFixture(t, app, nil)
	for _, tt := range []struct{ method, path string }{
		{"POST", "/a"}, {"PUT", "/a"}, {"DELETE", "/a"}, {"GET", "/"}, {"GET", "/a/../b"}, {"GET", "/a?X-Amz-Signature=x"},
		{"GET", "/a?uploads"}, {"GET", "/a%5Cb"},
	} {
		resp := f.do(tt.method, tt.path, nil, nil)
		if resp.StatusCode != 404 {
			t.Errorf("%s %s: %d", tt.method, tt.path, resp.StatusCode)
		}
	}
	if app.count.Load() != 0 {
		t.Fatalf("the service saw %d refused requests", app.count.Load())
	}
}

func TestStorageRewriteAndRequestHeaders(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60")
	f := storageFixture(t, app, &agentpb.EdgeStorage{Bucket: "media", Prefix: "site files/v1/"})
	resp := f.do("GET", "/img/a%20b.png", map[string]string{
		"Authorization": "AWS4-HMAC-SHA256 Credential=k", "Cookie": "sid=1; berth_gate=x", "X-Amz-Security-Token": "t",
		"X-Amz-Content-Sha256": "e3b0", "X-Berth-Id": "spoof", "X-Forwarded-For": "1.2.3.4", "Origin": "https://app.example.com",
		"Accept": "image/png", "User-Agent": "ua", "Range": "bytes=0-1", "If-None-Match": `"zz"`, "Accept-Encoding": "identity",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	got := f.last()
	if got.URL.Path != "/media/site files/v1/img/a b.png" || got.URL.EscapedPath() != "/media/site%20files/v1/img/a%20b.png" {
		t.Fatalf("rewritten path %q (%q)", got.URL.Path, got.URL.EscapedPath())
	}
	if got.Host != strings.TrimPrefix(f.backend.URL, "http://") {
		t.Fatalf("Host %q: the storage service gets its own address, not the visitor's host", got.Host)
	}
	for _, name := range []string{"Authorization", "Cookie", "X-Amz-Security-Token", "X-Amz-Content-Sha256", "X-Berth-Id", "X-Berth-Request-Id", "X-Forwarded-For", "X-Forwarded-Host"} {
		if v := got.Header.Get(name); v != "" {
			t.Errorf("%s reached the service: %q", name, v)
		}
	}
	for name, want := range map[string]string{"Origin": "https://app.example.com", "Accept": "image/png", "User-Agent": "ua", "Range": "bytes=0-1", "If-None-Match": `"zz"`} {
		if got.Header.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, got.Header.Get(name), want)
		}
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Fatal("Set-Cookie reached the visitor")
	}
}

func TestStorageRewriteWithoutPrefixKeepsEscapes(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60")
	f := storageFixture(t, app, nil)
	f.get("/a%2Fb/%C3%A9.txt", nil)
	if p := f.last().URL.EscapedPath(); p != "/media/a%2Fb/%C3%A9.txt" {
		t.Fatalf("escaped path %q", p)
	}
}

// The bucket's default fills in what the object leaves unsaid and never overrides it.
func TestStorageDefaultCacheControlPrecedence(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC().Format(http.TimeFormat)
	soon := time.Unix(1_800_000_000+90, 0).UTC().Format(http.TimeFormat)
	tests := []struct {
		name  string
		cache *agentpb.EdgeStorageCache
		hdr   []string
		// cc is the Cache-Control the visitor sees; ttl how long the second request is a HIT
		// (0: it never is).
		cc      string
		fresh   time.Duration
		bypass  bool
		noCache bool // the cache is off: no X-Berth-Cache at all
	}{
		{"default 60 + 300", nil, nil, "public, max-age=60, stale-while-revalidate=300", time.Minute, false, false},
		{"bucket ttl", &agentpb.EdgeStorageCache{Mode: "ttl", TtlSeconds: 120, SwrSeconds: 0}, nil, "public, max-age=120", 2 * time.Minute, false, false},
		{"bucket ttl and swr", &agentpb.EdgeStorageCache{Mode: "ttl", TtlSeconds: 10, SwrSeconds: 20}, nil, "public, max-age=10, stale-while-revalidate=20", 10 * time.Second, false, false},
		{"empty mode is ttl", &agentpb.EdgeStorageCache{TtlSeconds: 30}, nil, "public, max-age=30", 30 * time.Second, false, false},
		{"revalidate mode", &agentpb.EdgeStorageCache{Mode: "revalidate"}, nil, "public, max-age=0", 0, false, false},
		{"object max-age wins", nil, []string{"Cache-Control", "max-age=10"}, "max-age=10", 10 * time.Second, false, false},
		{"object public s-maxage wins", &agentpb.EdgeStorageCache{Mode: "ttl", TtlSeconds: 500}, []string{"Cache-Control", "public, s-maxage=20, max-age=5"}, "public, s-maxage=20, max-age=5", 20 * time.Second, false, false},
		{"object immutable year", nil, []string{"Cache-Control", "public, max-age=31536000, immutable"}, "public, max-age=31536000, immutable", 365 * 24 * time.Hour, false, false},
		{"object private is not stored", nil, []string{"Cache-Control", "private, max-age=60"}, "private, max-age=60", 0, true, false},
		{"object no-store is not stored", nil, []string{"Cache-Control", "no-store"}, "no-store", 0, true, false},
		{"object no-cache is not stored", nil, []string{"Cache-Control", "no-cache"}, "no-cache", 0, true, false},
		{"object Expires is its freshness", nil, []string{"Expires", soon, "Date", now}, "public", 90 * time.Second, false, false},
		{"only must-revalidate gets the default", nil, []string{"Cache-Control", "must-revalidate"}, "must-revalidate, public, max-age=60, stale-while-revalidate=300", 60 * time.Second, false, false},
		{"mode off proxies without a cache", &agentpb.EdgeStorageCache{Mode: "off"}, nil, "", 0, false, true},
		{"unknown mode caches nothing", &agentpb.EdgeStorageCache{Mode: "forever"}, nil, "", 0, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newStorageApp(tt.hdr...)
			f := storageFixture(t, app, &agentpb.EdgeStorage{Bucket: "media", Cache: tt.cache})
			r1, body := f.get("/o.png", nil)
			if body != "object" || r1.StatusCode != 200 {
				t.Fatalf("status %d body %q", r1.StatusCode, body)
			}
			if got := r1.Header.Get("Cache-Control"); got != tt.cc {
				t.Fatalf("Cache-Control %q, want %q", got, tt.cc)
			}
			if tt.noCache && r1.Header.Get(CacheHeader) != "" {
				t.Fatalf("cache header %q with the cache off", r1.Header.Get(CacheHeader))
			}
			if tt.bypass && r1.Header.Get(CacheHeader) != cacheBypass {
				t.Fatalf("cache header %q, want BYPASS", r1.Header.Get(CacheHeader))
			}
			if tt.fresh == 0 {
				r2, _ := f.get("/o.png", nil)
				if r2.Header.Get(CacheHeader) == cacheHit {
					t.Fatalf("second request was a hit")
				}
				return
			}
			f.now = f.now.Add(tt.fresh - time.Second)
			if r, _ := f.get("/o.png", nil); r.Header.Get(CacheHeader) != cacheHit || app.count.Load() != 1 {
				t.Fatalf("just inside the lifetime: %q origin=%d", r.Header.Get(CacheHeader), app.count.Load())
			}
			f.now = f.now.Add(2 * time.Second)
			if r, _ := f.get("/o.png", nil); r.Header.Get(CacheHeader) == cacheHit {
				t.Fatalf("past the lifetime still a hit")
			}
		})
	}
}

func TestStorageRevalidateModeUsesTheObjectsETag(t *testing.T) {
	app := newStorageApp()
	f := storageFixture(t, app, &agentpb.EdgeStorage{Bucket: "media", Cache: &agentpb.EdgeStorageCache{Mode: "revalidate"}})
	f.get("/o", nil)
	r, body := f.get("/o", nil)
	if r.Header.Get(CacheHeader) != cacheRevalidated || body != "object" || app.count.Load() != 2 {
		t.Fatalf("%s %q origin=%d: every request asks the service with the stored ETag", r.Header.Get(CacheHeader), body, app.count.Load())
	}
}

func TestStorageStaleWhileRevalidateDefault(t *testing.T) {
	app := newStorageApp()
	f := storageFixture(t, app, nil)
	f.get("/o", nil)
	f.now = f.now.Add(61 * time.Second)
	app.body = "newer"
	app.hdr.Set("Etag", `"v2"`)
	r, body := f.get("/o", nil)
	if r.Header.Get(CacheHeader) != cacheStale || body != "object" {
		t.Fatalf("inside the 300 s window: %s %q", r.Header.Get(CacheHeader), body)
	}
	if r, body = f.get("/o", nil); r.Header.Get(CacheHeader) != cacheHit || body != "newer" {
		t.Fatalf("after the background revalidation: %s %q", r.Header.Get(CacheHeader), body)
	}
	f.now = f.now.Add(400 * time.Second)
	if r, _ = f.get("/o", nil); r.Header.Get(CacheHeader) != cacheRevalidated && r.Header.Get(CacheHeader) != cacheMiss {
		t.Fatalf("past the window the service is asked first: %s", r.Header.Get(CacheHeader))
	}
}

func TestStorageNeverStoresErrors(t *testing.T) {
	for _, status := range []int{404, 403, 410} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			// Even an origin that says "cache me" (an object-less key with a stored Cache-Control).
			app := newStorageApp("Cache-Control", "public, max-age=3600")
			app.status = status
			f := storageFixture(t, app, nil)
			f.get("/missing", nil)
			r, _ := f.get("/missing", nil)
			if r.StatusCode != status || r.Header.Get(CacheHeader) == cacheHit || app.count.Load() != 2 {
				t.Fatalf("%d: cache %q origin=%d", r.StatusCode, r.Header.Get(CacheHeader), app.count.Load())
			}
			if n := f.edge.cache.st.stats().memEntries; n != 0 {
				t.Fatalf("%d entries stored", n)
			}
		})
	}
}

func TestStorageReadAfterTheKeyIsWritten(t *testing.T) {
	app := newStorageApp()
	app.status = 404
	f := storageFixture(t, app, nil)
	f.get("/later", nil)
	app.status = 200
	r, body := f.get("/later", nil)
	if r.StatusCode != 200 || body != "object" {
		t.Fatalf("a miss was pinned: %d %q", r.StatusCode, body)
	}
}

func TestStorageDeletedObjectDropsTheEntry(t *testing.T) {
	app := newStorageApp()
	f := storageFixture(t, app, &agentpb.EdgeStorage{Bucket: "media", Cache: &agentpb.EdgeStorageCache{Mode: "ttl", TtlSeconds: 1}})
	f.get("/o", nil)
	f.now = f.now.Add(10 * time.Second)
	app.status = 404
	if r, _ := f.get("/o", nil); r.StatusCode != 404 {
		t.Fatalf("status %d", r.StatusCode)
	}
	if n := f.edge.cache.st.stats().memEntries; n != 0 {
		t.Fatalf("the deleted object's entry stayed: %d", n)
	}
}

func TestStorageVariantAndVaryValueCaps(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60", "Vary", "Origin")
	f := storageFixture(t, app, nil)
	variants := func() int {
		st := f.edge.cache.st
		st.mu.Lock()
		defer st.mu.Unlock()
		n := 0
		for _, vs := range st.primary {
			n += len(vs)
		}
		return n
	}
	for i := range storageMaxVariants + 4 {
		f.get("/o", map[string]string{"Origin": fmt.Sprintf("https://site%d.example.com", i)})
	}
	if n := variants(); n != storageMaxVariants {
		t.Fatalf("%d variants of one key, want the cap %d", n, storageMaxVariants)
	}
	if r, _ := f.get("/o", map[string]string{"Origin": "https://site0.example.com"}); r.Header.Get(CacheHeader) != cacheHit {
		t.Fatalf("a stored variant is still served: %s", r.Header.Get(CacheHeader))
	}
	before := app.count.Load()
	for range 2 {
		f.get("/o", map[string]string{"Origin": "https://over.example.com"})
	}
	if app.count.Load() != before+2 {
		t.Fatal("a variant past the cap must go to the service every time")
	}
	f.get("/other", map[string]string{"Origin": "https://" + strings.Repeat("a", storageMaxVaryValue+1) + ".example.com"})
	if r, _ := f.get("/other", map[string]string{"Origin": "https://" + strings.Repeat("a", storageMaxVaryValue+1) + ".example.com"}); r.Header.Get(CacheHeader) == cacheHit {
		t.Fatal("a huge Vary value was stored")
	}
}

// A response without Vary still varies on Origin: the service adds CORS headers per Origin.
func TestStorageVariesOnOriginEvenIfTheServiceDoesNot(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60")
	f := storageFixture(t, app, nil)
	r, _ := f.get("/o", nil)
	if !strings.Contains(r.Header.Get("Vary"), "Origin") {
		t.Fatalf("Vary %q", r.Header.Get("Vary"))
	}
	f.get("/o", map[string]string{"Origin": "https://a.example.com"})
	if app.count.Load() != 2 {
		t.Fatal("a response for no Origin was served to a request that has one")
	}
}

func TestStorageCredentialsNeverTouchTheCache(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60")
	f := storageFixture(t, app, nil)
	f.get("/o", nil) // anonymous: stored
	r, _ := f.get("/o", map[string]string{"Authorization": "AWS4-HMAC-SHA256 Credential=k"})
	if r.Header.Get(CacheHeader) != cacheBypass || app.count.Load() != 2 {
		t.Fatalf("authenticated request: %s origin=%d", r.Header.Get(CacheHeader), app.count.Load())
	}
	if f.last().Header.Get("Authorization") != "" {
		t.Fatal("the credential reached the service")
	}
	// A different object fetched with credentials is not stored for the next anonymous request.
	f.get("/p", map[string]string{"Authorization": "x"})
	f.get("/p", nil)
	if app.count.Load() != 4 {
		t.Fatalf("origin=%d: an authenticated response was stored", app.count.Load())
	}
	// A presigned URL is refused outright, so it can never fetch a private object through here.
	if r := f.do("GET", "/o?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=abc", nil, nil); r.StatusCode != 404 {
		t.Fatalf("presigned: %d", r.StatusCode)
	}
}

func TestStorageRangePassesThroughOverridesRefused(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60")
	f := storageFixture(t, app, nil)
	f.get("/o", nil)
	r, _ := f.get("/o", map[string]string{"Range": "bytes=0-1"})
	if r.Header.Get(CacheHeader) != cacheBypass || f.last().Header.Get("Range") != "bytes=0-1" || app.count.Load() != 2 {
		t.Fatalf("range: %s range=%q origin=%d", r.Header.Get(CacheHeader), f.last().Header.Get("Range"), app.count.Load())
	}
	// The storage service answers response-* overrides 400 on anonymous requests: the edge
	// says so itself and never forwards them (nor serves them from the cache).
	for _, q := range []string{"response-content-disposition=attachment", "response-content-type=text%2Fplain"} {
		r, _ = f.get("/o?"+q, nil)
		if r.StatusCode != http.StatusBadRequest || app.count.Load() != 2 {
			t.Fatalf("override %s: status %d, origin %d", q, r.StatusCode, app.count.Load())
		}
	}
	// A 206 from the service is never stored either.
	rapp := &cacheApp{hdr: http.Header{"Cache-Control": {"public, max-age=60"}, "Content-Range": {"bytes 0-1/6"}, "Etag": {`"r"`}}, body: "ob", st: 206}
	f2 := storageFixture(t, rapp, nil)
	f2.get("/o", map[string]string{"Range": "bytes=0-1"})
	if n := f2.edge.cache.st.stats().memEntries; n != 0 {
		t.Fatalf("a partial response was stored")
	}
}

func TestStoragePreflightAndHead(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60")
	f := storageFixture(t, app, nil)
	resp := f.do("OPTIONS", "/o", map[string]string{"Origin": "https://a.example.com", "Access-Control-Request-Method": "GET"}, nil)
	if resp.StatusCode == 404 || f.last().Method != "OPTIONS" || f.last().Header.Get("Access-Control-Request-Method") != "GET" {
		t.Fatalf("preflight: %d %s", resp.StatusCode, f.last().Method)
	}
	if n := f.edge.cache.st.stats().memEntries; n != 0 {
		t.Fatal("a preflight was stored")
	}
	f.get("/o", nil)
	hr := f.do("HEAD", "/o", nil, nil)
	if hr.Header.Get(CacheHeader) != cacheHit {
		t.Fatalf("HEAD from the GET entry: %s", hr.Header.Get(CacheHeader))
	}
}

// Whatever the entry says, a storage host is anonymous: nothing on it can turn on a gate,
// a toolbar or a WAF, and /_berth/ is just a key prefix.
func TestStorageHostIgnoresHostControls(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=60", "Content-Type", "text/html")
	app.body = "<html><body>x</body></html>"
	f := storageFixture(t, app, nil)
	f.reapply(func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar, h.ForwardUser, h.CacheOff = true, true, true, true
		h.WafProfileJson = []byte(`{"id":"w","block":true,"fail_closed":true}`)
		h.ScriptProfileJson = []byte(`{"id":"s"}`)
		h.Analytics = &agentpb.EdgeAnalytics{ScriptUrl: "https://a.example.com/js.js", DataApi: "https://a.example.com/api", DataDomain: "d"}
	}, nil)
	r, body := f.get("/index.html", map[string]string{"Accept": "text/html"})
	if r.StatusCode != 200 || body != app.body {
		t.Fatalf("%d %q: a storage host is neither gated nor injected", r.StatusCode, body)
	}
	if r2, _ := f.get("/index.html", map[string]string{"Accept": "text/html"}); r2.Header.Get(CacheHeader) != cacheHit {
		t.Fatalf("the cache applies to a storage host whatever cache_off says: %s", r2.Header.Get(CacheHeader))
	}
	f.get("/_berth/toolbar.json", nil)
	if f.last().URL.Path != "/media/_berth/toolbar.json" {
		t.Fatalf("/_berth/ is a key prefix on a storage host: %q", f.last().URL.Path)
	}
}

func TestStorageInvalidHostIsNotServed(t *testing.T) {
	for name, st := range map[string]*agentpb.EdgeStorage{
		"empty bucket":      {},
		"upper case bucket": {Bucket: "Media"},
		"slash in bucket":   {Bucket: "me/dia"},
		"short bucket":      {Bucket: "ab"},
		"prefix traversal":  {Bucket: "media", Prefix: "../x/"},
		"prefix absolute":   {Bucket: "media", Prefix: "/x/"},
		"prefix no slash":   {Bucket: "media", Prefix: "x"},
		"prefix escapes":    {Bucket: "media", Prefix: "a%2e%2e/"},
		"prefix empty part": {Bucket: "media", Prefix: "a//b/"},
	} {
		t.Run(name, func(t *testing.T) {
			app := newStorageApp()
			f := storageFixture(t, app, st)
			if r := f.do("GET", "/o", nil, nil); r.StatusCode != 404 || app.count.Load() != 0 {
				t.Fatalf("status %d origin=%d", r.StatusCode, app.count.Load())
			}
		})
	}
}

func TestStorageObjectLimitIsPerBucket(t *testing.T) {
	big := strings.Repeat("y", cacheMemoryThreshold+10)
	app := newStorageApp("Cache-Control", "public, max-age=60")
	app.body = big
	// Larger than the bucket's 1 MiB but within the platform's 8 MiB default.
	f := storageFixture(t, app, &agentpb.EdgeStorage{Bucket: "media", Cache: &agentpb.EdgeStorageCache{Mode: "ttl", TtlSeconds: 60, MaxObjectMb: 1}})
	f.get("/small", nil)
	if r, body := f.get("/small", nil); r.Header.Get(CacheHeader) != cacheHit || body != big || f.edge.cache.st.stats().diskEntries != 1 {
		t.Fatalf("a body under the bucket limit goes to disk: %s", r.Header.Get(CacheHeader))
	}
	app.body = strings.Repeat("z", 1<<20+1)
	f.get("/large", nil)
	if r, body := f.get("/large", nil); r.Header.Get(CacheHeader) == cacheHit || len(body) != 1<<20+1 {
		t.Fatalf("a body over the bucket limit streams and is not stored: %s", r.Header.Get(CacheHeader))
	}
	// A bucket may raise the limit above the platform's 8 MiB default, never past 256 MiB.
	huge, err := newStorageHost(&agentpb.EdgeStorage{Bucket: "media", Cache: &agentpb.EdgeStorageCache{MaxObjectMb: 1000}})
	if err != nil || huge.maxObject != 256<<20 {
		t.Fatalf("limit %d err %v", huge.maxObject, err)
	}
	raised, _ := newStorageHost(&agentpb.EdgeStorage{Bucket: "media", Cache: &agentpb.EdgeStorageCache{MaxObjectMb: 100}})
	if raised.maxObject != 100<<20 {
		t.Fatalf("limit %d", raised.maxObject)
	}
}

func TestStorageDeploymentIdIsTheCacheGeneration(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=3600")
	f := storageFixture(t, app, nil)
	f.get("/a", nil)
	f.get("/b", nil)
	// Same pseudo id (a member upgrade changes nothing here): the entries stay.
	f.reapply(nil, nil)
	if r, _ := f.get("/a", nil); r.Header.Get(CacheHeader) != cacheHit {
		t.Fatalf("re-applying the same table dropped the entries: %s", r.Header.Get(CacheHeader))
	}
	// A new one (visibility, CORS or cache settings changed): everything of the host goes.
	f.reapply(func(h *agentpb.EdgeHost) { h.Deployment.DeploymentId = "stor-2" }, nil)
	if n := f.edge.cache.st.stats().memEntries; n != 0 {
		t.Fatalf("%d entries survived a new generation", n)
	}
	// And so does turning the host's cache off.
	f.get("/a", nil)
	f.reapply(func(h *agentpb.EdgeHost) { h.Storage.Cache = &agentpb.EdgeStorageCache{Mode: "off"} }, nil)
	if n := f.edge.cache.st.stats().memEntries; n != 0 {
		t.Fatalf("%d entries survived turning the cache off", n)
	}
}

func TestStoragePurgeUsesVisitorPaths(t *testing.T) {
	app := newStorageApp("Cache-Control", "public, max-age=3600")
	f := storageFixture(t, app, &agentpb.EdgeStorage{Bucket: "media", Prefix: "site/"})
	for _, p := range []string{"/img/1.png", "/img/2.png", "/doc.pdf"} {
		f.get(p, nil)
	}
	f.reapply(nil, func(ae *agentpb.ApplyEdge) { ae.Purge = []*agentpb.EdgePurge{{Id: "pg1", Host: host, Prefix: "/img/"}} })
	if n := f.edge.cache.st.stats().memEntries; n != 1 {
		t.Fatalf("%d entries after a prefix purge, want 1", n)
	}
	if r, _ := f.get("/doc.pdf", nil); r.Header.Get(CacheHeader) != cacheHit {
		t.Fatal("the purge took more than its prefix")
	}
}

func TestStorageDiskShare(t *testing.T) {
	const mib = 1 << 20
	newStore := func(t *testing.T) *cacheStore {
		st := newCacheStore(filepath.Join(t.TempDir(), "c"), quietLog())
		st.configure(64*mib, 8*mib, 8*mib) // storage share: 4 MiB
		return st
	}
	entry := func(host, path string, size int, storage bool, hostCap int64) *cacheEntry {
		return &cacheEntry{primary: host + path, host: host, deploy: "d", path: path, status: 200, header: http.Header{"Etag": {`"x"`}},
			body: make([]byte, size), storedAt: time.Unix(1, 0), ttl: time.Hour, sie: -1, storage: storage, hostDiskLimit: hostCap}
	}
	t.Run("node-wide share evicts the oldest storage entry, never an application's", func(t *testing.T) {
		st := newStore(t)
		app := entry("app.example.com", "/big", 3*mib, false, 0)
		if !st.put(app) {
			t.Fatal("app entry")
		}
		for i := range 3 {
			if !st.put(entry("cdn.example.com", fmt.Sprint("/", i), 1500*1024, true, 0)) {
				t.Fatalf("storage entry %d", i)
			}
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.storageDisk > 4*mib {
			t.Fatalf("storage holds %d bytes of disk, share is %d", st.storageDisk, 4*mib)
		}
		if st.entries[app.key] == nil {
			t.Fatal("an application's entry was evicted for a storage host")
		}
		if st.entries[varyKey("cdn.example.com/0", nil, nil)] != nil {
			t.Fatal("the oldest storage entry should have gone first")
		}
	})
	t.Run("a body larger than the share is refused", func(t *testing.T) {
		st := newStore(t)
		if st.put(entry("cdn.example.com", "/huge", 5*mib, true, 0)) {
			t.Fatal("stored past the node-wide share")
		}
		// An ordinary host may use the whole tier.
		if !st.put(entry("app.example.com", "/huge", 5*mib, false, 0)) {
			t.Fatal("an application entry is not held to the storage share")
		}
	})
	t.Run("per-host cap", func(t *testing.T) {
		st := newStore(t)
		if !st.put(entry("other.example.com", "/o", 1500*1024, true, 2*mib)) {
			t.Fatal("other host")
		}
		for i := range 3 {
			if !st.put(entry("cdn.example.com", fmt.Sprint("/", i), 1000*1024, true, 2*mib)) {
				t.Fatalf("entry %d", i)
			}
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		if got := st.hostDisk["cdn.example.com"]; got > 2*mib {
			t.Fatalf("host holds %d, cap %d", got, 2*mib)
		}
		if st.hostDisk["other.example.com"] != 1500*1024 {
			t.Fatal("another host's entry was evicted for this host's cap")
		}
	})
	t.Run("accounting follows removal and restart", func(t *testing.T) {
		st := newStore(t)
		e := entry("cdn.example.com", "/a", 1*mib, true, 0)
		st.put(e)
		if st.purgeHost("cdn.example.com"); st.storageDisk != 0 || len(st.hostDisk) != 0 {
			t.Fatalf("accounting after purge: %d %v", st.storageDisk, st.hostDisk)
		}
		st.put(entry("cdn.example.com", "/b", 1*mib, true, 0))
		st2 := newCacheStore(st.dir, quietLog())
		st2.configure(64*mib, 8*mib, 8*mib)
		st2.load()
		if st2.storageDisk != 1*mib || st2.hostDisk["cdn.example.com"] != 1*mib {
			t.Fatalf("after reload: %d %v", st2.storageDisk, st2.hostDisk)
		}
	})
}

func TestStorageHostFromWireDefaults(t *testing.T) {
	sh, err := newStorageHost(&agentpb.EdgeStorage{Bucket: "media"})
	if err != nil {
		t.Fatal(err)
	}
	if sh.mode != core.StorageCacheTTL || sh.ttl != 60*time.Second || sh.swr != 300*time.Second || sh.maxObject != 8<<20 || sh.diskShare != 0 {
		t.Fatalf("defaults %+v", sh)
	}
	sh, _ = newStorageHost(&agentpb.EdgeStorage{Bucket: "media", DiskShareMb: 64, Prefix: "a b/c/"})
	if sh.diskShare != 64<<20 || sh.prefix != "a b/c/" || sh.escaped != "a%20b/c/" {
		t.Fatalf("%+v", sh)
	}
}
