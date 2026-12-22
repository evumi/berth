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

func brTestServer(t *testing.T, memoryMB int32, app http.HandlerFunc) func(path string, hdr map[string]string) *http.Response {
	t.Helper()
	origin := httptest.NewServer(app)
	t.Cleanup(origin.Close)
	s := New(Config{NodeID: "n", CacheDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := s.Apply(&agentpb.ApplyEdge{Version: "1", Cache: &agentpb.EdgeCacheConfig{Enabled: true, MemoryMb: memoryMB, DiskMb: 64, MaxObjectMb: 8},
		Hosts: []*agentpb.EdgeHost{{Host: "app.example.com", OrgId: "o", EnvId: "e", ServiceId: "s",
			Backends: []*agentpb.EdgeBackend{{Url: origin.URL, Weight: 1}}, Deployment: &agentpb.EdgeDeployment{DeploymentId: "d"}}}}); err != nil {
		t.Fatal(err)
	}
	brServers[t.Name()] = s
	t.Cleanup(func() { delete(brServers, t.Name()) })
	return func(path string, hdr map[string]string) *http.Response {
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

var brServers = map[string]*Server{}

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
	get := brTestServer(t, 64, func(w http.ResponseWriter, r *http.Request) {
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
		if nm := get(path, map[string]string{"Accept-Encoding": browser, "If-None-Match": `W/"v1"`}); nm.StatusCode != http.StatusNotModified || nm.Header.Get("ETag") != `W/"v1"` {
			t.Fatalf("%s: conditional request: %d, ETag %q", path, nm.StatusCode, nm.Header.Get("ETag"))
		}
	}
	for _, path := range []string{"/photo.png", "/fixed.js", "/small.js"} {
		if res := warm(path); res.Header.Get("Content-Encoding") != "" {
			t.Fatalf("%s must be served as stored, got %q", path, res.Header.Get("Content-Encoding"))
		}
	}
	// Accounting returns to zero when everything goes.
	st := brServers[t.Name()].cache.st
	if st.memCost <= 0 || st.diskBrCost <= 0 {
		t.Fatalf("memCost %d, diskBrCost %d", st.memCost, st.diskBrCost)
	}
	st.purgeAll()
	if st.memCost != 0 || st.memBytes != 0 || st.diskBrCost != 0 || st.diskBytes != 0 {
		t.Fatalf("after purge: memCost %d, memBytes %d, diskBrCost %d, diskBytes %d", st.memCost, st.memBytes, st.diskBrCost, st.diskBytes)
	}
}

// Responses without a body used to count as nothing: any visitor could grow the shared
// ingress process without limit by varying the query string.
func TestCacheBoundsEntriesWithoutBody(t *testing.T) {
	get := brTestServer(t, 16, func(w http.ResponseWriter, r *http.Request) {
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
	st := brServers[t.Name()].cache.st.stats()
	t.Logf("entries %d, evictions %d, heap growth %d MiB for a 16 MiB cache", st.memEntries, st.evictions, grown>>20)
	if st.evictions == 0 || grown > 32<<20 {
		t.Fatalf("a 16 MiB cache holds %d MiB in %d entries", grown>>20, st.memEntries)
	}
}
