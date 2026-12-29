package edge

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/evumi/berth/internal/agentpb"
)

func brTestServer(t *testing.T, memoryMB int32, app http.HandlerFunc) (*cacheStore, func(path string, hdr map[string]string) *http.Response) {
	t.Helper()
	origin := httptest.NewServer(app)
	t.Cleanup(origin.Close)
	s := New(Config{NodeID: "n", CacheDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := s.Apply(&agentpb.ApplyEdge{Version: "1", Cache: &agentpb.EdgeCacheConfig{Enabled: true, MemoryMb: memoryMB, DiskMb: 64, MaxObjectMb: 8},
		Hosts: []*agentpb.EdgeHost{{Host: "app.example.com", OrgId: "o", EnvId: "e", ServiceId: "s",
			Backends: []*agentpb.EdgeBackend{{Url: origin.URL, Weight: 1}}, Deployment: &agentpb.EdgeDeployment{DeploymentId: "d"}}}}); err != nil {
		t.Fatal(err)
	}
	return s.cache.st, func(path string, hdr map[string]string) *http.Response {
		r := httptest.NewRequest("GET", "http://app.example.com"+path, nil)
		r.RemoteAddr = "127.0.0.1:1"
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		return rec.Result()
	}
}

func bodyBytes(t *testing.T, r io.Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCacheServesBrCopyAfterFirstHit(t *testing.T) {
	const browser = "gzip, deflate, br, zstd"
	js := []byte(strings.Repeat("export function add(a, b) { return a + b }\n", 4000))     // ~170 KiB
	big := bytes.Repeat([]byte("const table = { alpha: 1, beta: 2, gamma: 3 };\n"), 20000) // ~940 KiB: disk tier
	types := map[string]string{"/app.js": "text/javascript; charset=utf-8", "/big.js": "text/javascript", "/photo.png": "image/png",
		"/fixed.js": "text/javascript", "/small.js": "text/javascript"}
	st, get := brTestServer(t, 64, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", types[r.URL.Path])
		w.Header().Set("Cache-Control", "public, max-age=600")
		w.Header().Set("ETag", `"v1"`)
		body := js
		switch r.URL.Path {
		case "/big.js":
			body = big
		case "/small.js":
			body = js[:200]
		case "/fixed.js":
			w.Header().Set("Cache-Control", "public, max-age=600, no-transform")
		}
		_, _ = w.Write(body)
	})
	// warm stores the object, takes the first hit and waits for a br copy (or its absence).
	warm := func(path string) *http.Response {
		get(path, nil)
		var res *http.Response
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if res = get(path, map[string]string{"Accept-Encoding": browser}); res.Header.Get("Content-Encoding") == "br" {
				return res
			}
			if path == "/photo.png" || path == "/fixed.js" || path == "/small.js" {
				time.Sleep(100 * time.Millisecond)
				return get(path, map[string]string{"Accept-Encoding": browser})
			}
		}
		return res
	}
	for path, want := range map[string][]byte{"/app.js": js, "/big.js": big} {
		res := warm(path)
		if res.Header.Get("Content-Encoding") != "br" || res.Header.Get(CacheHeader) != cacheHit {
			t.Fatalf("%s: encoding %q, cache %q", path, res.Header.Get("Content-Encoding"), res.Header.Get(CacheHeader))
		}
		wire := bodyBytes(t, res.Body)
		if got := bodyBytes(t, brotli.NewReader(bytes.NewReader(wire))); !bytes.Equal(got, want) {
			t.Fatalf("%s: br body decodes to %d bytes, want %d", path, len(got), len(want))
		}
		if cl := res.Header.Get("Content-Length"); cl != fmt.Sprint(len(wire)) {
			t.Fatalf("%s: Content-Length %s for %d bytes", path, cl, len(wire))
		}
		if res.Header.Get("ETag") != `W/"v1"` || !strings.Contains(strings.Join(res.Header.Values("Vary"), ","), "Accept-Encoding") {
			t.Fatalf("%s: ETag %q, Vary %q", path, res.Header.Get("ETag"), res.Header.Values("Vary"))
		}
		// Clients that do not take br get the stored bytes and the strong validator.
		for _, ae := range []string{"", "gzip", "br;q=0", "identity;q=1, br;q=0.5"} {
			plain := get(path, map[string]string{"Accept-Encoding": ae})
			if plain.Header.Get("Content-Encoding") != "" || plain.Header.Get("ETag") != `"v1"` || !bytes.Equal(bodyBytes(t, plain.Body), want) {
				t.Fatalf("%s with Accept-Encoding %q: encoding %q, ETag %q", path, ae, plain.Header.Get("Content-Encoding"), plain.Header.Get("ETag"))
			}
		}
		plain := get(path, map[string]string{"Accept-Encoding": browser, "Cache-Control": "no-transform"})
		if plain.Header.Get("Content-Encoding") != "" || !bytes.Equal(bodyBytes(t, plain.Body), want) {
			t.Errorf("%s: a no-transform request received a transformed response", path)
		}
		for ae, etag := range map[string]string{browser: `W/"v1"`, "identity": `"v1"`} {
			nm := get(path, map[string]string{"Accept-Encoding": ae, "If-None-Match": `W/"v1"`})
			if nm.StatusCode != http.StatusNotModified || nm.Header.Get("ETag") != etag || !strings.Contains(strings.Join(nm.Header.Values("Vary"), ","), "Accept-Encoding") {
				t.Errorf("%s: conditional request (%s): %d, ETag %q, Vary %q", path, ae, nm.StatusCode, nm.Header.Get("ETag"), nm.Header.Values("Vary"))
			}
		}
	}
	for _, path := range []string{"/photo.png", "/fixed.js", "/small.js"} {
		if res := warm(path); res.Header.Get("Content-Encoding") != "" {
			t.Fatalf("%s must be served as stored, got %q", path, res.Header.Get("Content-Encoding"))
		}
	}
	// Accounting returns to zero when everything goes.
	snap := st.stats()
	if snap.memCost <= 0 || snap.diskBrBytes <= 0 {
		t.Fatalf("memCost %d, diskBrCost %d", snap.memCost, snap.diskBrBytes)
	}
	st.purgeAll()
	snap = st.stats()
	if snap.memCost != 0 || snap.memBytes != 0 || snap.diskBrBytes != 0 || snap.diskBytes != 0 {
		t.Fatalf("after purge: memCost %d, memBytes %d, diskBrCost %d, diskBytes %d", snap.memCost, snap.memBytes, snap.diskBrBytes, snap.diskBytes)
	}
}

func TestCacheRefreshBrEligibility(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"memory", cacheBrMin},
		{"disk", cacheMemoryThreshold + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newCacheStore(t.TempDir(), quietLog())
			e := entry("a", "h", "d", tc.size)
			if !st.put(e) || e.br == nil {
				t.Fatal("expected compressible entry")
			}
			st.attachBr(e, []byte("br"))
			refresh := func(h http.Header) *cacheEntry {
				return st.refresh(e, refreshedHeader(e.header, h), time.Now(), cacheParams{ttl: time.Minute})
			}
			e = refresh(http.Header{"Cache-Control": {"public, max-age=60"}})
			if e.brBytes() == 0 {
				t.Fatal("a normal refresh lost the compressed copy")
			}
			e = refresh(http.Header{"Cache-Control": {"public, max-age=60, no-transform"}})
			var wantCost int64
			if !e.disk {
				wantCost = e.cost()
			}
			if e.br != nil || st.diskBrCost.Load() != 0 || st.memCost.Load() != wantCost {
				t.Fatalf("no-transform retained a copy: br=%d mem=%d diskBr=%d", e.brBytes(), st.memCost.Load(), st.diskBrCost.Load())
			}
			e = refresh(http.Header{"Cache-Control": {"public, max-age=60"}})
			if e.br == nil || e.brBytes() != 0 {
				t.Fatal("expected a fresh compression slot")
			}
			old := e
			e = refresh(http.Header{"Content-Digest": {"sha-256=:digest:"}})
			st.attachBr(old, []byte("late")) // a compressor that started before the 304
			if e.br != nil {
				t.Fatal("a digest now covers the original bytes")
			}
			st.purgeAll()
			if st.memCost.Load() != 0 || st.diskBrCost.Load() != 0 {
				t.Fatalf("unaccounted bytes after purge: mem=%d diskBr=%d", st.memCost.Load(), st.diskBrCost.Load())
			}
		})
	}
}

func TestCacheRefreshHeaderBudget(t *testing.T) {
	st := newCacheStore("", quietLog())
	e := entry("a", "h", "d", cacheBrMin)
	if !st.put(e) {
		t.Fatal("put")
	}
	st.configure(st.memCost.Load()+128, 0, cacheMaxObjectDefault)
	h := e.header.Clone()
	h.Set("Link", strings.Repeat("x", 256))
	st.refresh(e, h, time.Now(), cacheParams{ttl: time.Minute})
	if st.lookup("a", nil) != nil || st.memCost.Load() != 0 {
		t.Fatalf("an oversized refreshed entry survived: mem=%d", st.memCost.Load())
	}
}

func TestCacheTrimDiskBrOnResize(t *testing.T) {
	st := newCacheStore(t.TempDir(), quietLog())
	for _, key := range []string{"a", "b"} {
		e := entry(key, "h", "d", cacheMemoryThreshold+1)
		if !st.put(e) {
			t.Fatal("put")
		}
		st.attachBr(e, make([]byte, 1024))
	}
	st.configure(4096, cacheDiskDefault, cacheMaxObjectDefault)
	a, b := st.lookup("a", nil), st.lookup("b", nil)
	if a == nil || b == nil || a.brBytes() != 0 || b.brBytes() != 1024 || st.diskBrCost.Load() != 1024 || st.memCost.Load() != 1024 {
		t.Fatalf("expected both disk entries and just the newest compressed copy: mem=%d diskBr=%d", st.memCost.Load(), st.diskBrCost.Load())
	}
	st.purgeAll()
	if st.memCost.Load() != 0 || st.diskBrCost.Load() != 0 {
		t.Fatalf("after purge: mem=%d diskBr=%d", st.memCost.Load(), st.diskBrCost.Load())
	}
}

// Responses without a body used to count as nothing: any visitor could grow the shared
// ingress process without limit by varying the query string.
func TestCacheBoundsEntriesWithoutBody(t *testing.T) {
	store, get := brTestServer(t, 16, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("Location", "https://www.example.com"+r.URL.Path)
		w.WriteHeader(http.StatusMovedPermanently)
	})
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before := heap()
	for i := range 60000 {
		if res := get(fmt.Sprintf("/p?utm=%d", i), nil); res.StatusCode != http.StatusMovedPermanently {
			t.Fatal(res.StatusCode)
		}
	}
	grown := heap() - before
	st := store.stats()
	t.Logf("entries %d, evictions %d, heap growth %d MiB for a 16 MiB cache", st.memEntries, st.evictions, grown>>20)
	if st.evictions == 0 || grown > 32<<20 {
		t.Fatalf("a 16 MiB cache holds %d MiB in %d entries", grown>>20, st.memEntries)
	}
}
