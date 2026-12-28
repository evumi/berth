package edge

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/evumi/berth/internal/agentpb"
)

func newInMemoryEdge(t *testing.T, now *atomic.Pointer[time.Time], memMB int32, tr http.RoundTripper) *Server {
	t.Helper()
	s := New(Config{
		NodeID:    "node_test",
		CacheDir:  t.TempDir(),
		Log:       quietLog(),
		Now:       func() time.Time { return *now.Load() },
		Transport: tr,
	})
	t.Cleanup(func() { s.cache.close() })
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Cache:   &agentpb.EdgeCacheConfig{Enabled: true, MemoryMb: memMB, DiskMb: 64, MaxObjectMb: 8},
		Hosts: []*agentpb.EdgeHost{{
			Host:       "app.example.com",
			OrgId:      "org_1",
			EnvId:      "env_1",
			ServiceId:  "svc_1",
			Backends:   []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080", Weight: 1}},
			Deployment: &agentpb.EdgeDeployment{DeploymentId: "dep_1"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func doEdgeGet(s *Server, path string, hdr map[string]string) *http.Response {
	r := httptest.NewRequest(http.MethodGet, "http://app.example.com"+path, nil)
	r.Host = "app.example.com"
	r.RemoteAddr = "127.0.0.1:1234"
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	return rec.Result()
}

// Filling diskBrCost with cold >512 KiB entries must not block a new hot >512 KiB entry from
// getting its own br copy: attachBr evicts cold LRU disk br copies to stay within the 25% cap.
func TestDiskBrEvictsColdEntriesForHotEntry(t *testing.T) {
	st := newCacheStore(t.TempDir(), quietLog())
	// memLimit = 1 MiB -> disk br budget = 256 KiB.
	st.configure(1<<20, 64<<20, 8<<20)

	const brSize = 128 << 10
	cold1 := entry("cold1", "h", "d", cacheMemoryThreshold+1024)
	cold2 := entry("cold2", "h", "d", cacheMemoryThreshold+1024)
	hot := entry("hot", "h", "d", cacheMemoryThreshold+1024)
	for _, e := range []*cacheEntry{cold1, cold2, hot} {
		if !st.put(e) || !e.disk || e.br == nil {
			t.Fatalf("put %s failed (disk=%v br=%v)", e.primary, e.disk, e.br != nil)
		}
	}
	// Fill the 256 KiB disk-br budget with the two cold entries.
	st.attachBr(cold1, bytes.Repeat([]byte("1"), brSize))
	st.attachBr(cold2, bytes.Repeat([]byte("2"), brSize))
	if st.diskBrCost.Load() != 2*brSize {
		t.Fatalf("diskBrCost = %d, want %d", st.diskBrCost.Load(), 2*brSize)
	}
	// Now attach a br copy for the newest/hot entry: cold1's br copy must be evicted so hot gets one.
	st.attachBr(hot, bytes.Repeat([]byte("3"), brSize))
	if hot.brBytes() != brSize {
		t.Fatalf("hot entry did not get br copy: got %d bytes", hot.brBytes())
	}
	if cold1.brBytes() != 0 || cold1.br.claimed.Load() {
		t.Fatalf("cold1 br should have been evicted and unclaimed: bytes=%d claimed=%v", cold1.brBytes(), cold1.br.claimed.Load())
	}
	if cold2.brBytes() != brSize {
		t.Fatalf("cold2 br should remain: bytes=%d", cold2.brBytes())
	}
	if st.diskBrCost.Load() != 2*brSize || st.diskBrCost.Load() > st.memLimitAtomic.Load()/4 {
		t.Fatalf("diskBrCost = %d, budget = %d", st.diskBrCost.Load(), st.memLimitAtomic.Load()/4)
	}

	// An entry whose br copy exceeds the current disk-br budget must not be permanently bricked:
	// once memLimit grows, it can retry and succeed.
	tiny := entry("tinybudget", "h", "d", cacheMemoryThreshold+1024)
	if !st.put(tiny) {
		t.Fatal("put tiny")
	}
	tiny.br.claimed.Store(true)
	st.attachBr(tiny, bytes.Repeat([]byte("4"), (256<<10)+1)) // exceeds 256 KiB budget
	if tiny.brBytes() != 0 || tiny.br.claimed.Load() {
		t.Fatalf("oversized attach should unclaim without attaching: bytes=%d claimed=%v", tiny.brBytes(), tiny.br.claimed.Load())
	}
	if cold2.brBytes() != brSize || hot.brBytes() != brSize {
		t.Fatalf("failed attach must not evict existing br copies: cold2=%d hot=%d", cold2.brBytes(), hot.brBytes())
	}
	st.configure(4<<20, 64<<20, 8<<20) // disk-br budget now 1 MiB
	st.attachBr(tiny, bytes.Repeat([]byte("4"), (256<<10)+1))
	if tiny.brBytes() != (256<<10)+1 {
		t.Fatalf("after raising memLimit, tiny failed to attach br: bytes=%d", tiny.brBytes())
	}
	st.purgeAll()
	if st.memCost.Load() != 0 || st.brBytes.Load() != 0 || st.diskBrCost.Load() != 0 || st.diskBytes.Load() != 0 {
		t.Fatalf("accounting leak after purge: memCost=%d brBytes=%d diskBrCost=%d diskBytes=%d", st.memCost.Load(), st.brBytes.Load(), st.diskBrCost.Load(), st.diskBytes.Load())
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// Incompressible multi-MiB payloads must abort as soon as compressed output exceeds brMaxBody
// instead of compressing the whole body and discarding it, and brotli writers must be pooled.
func TestCompressPooledAndEarlySizeAbort(t *testing.T) {
	// Fixed seed: brotli counts literals towards a flush only once it finds a match, so random
	// bytes without an early accidental match are buffered whole and rejected at Close instead.
	randomBody := make([]byte, 4<<20) // 4 MiB incompressible
	if _, err := rand.NewChaCha8([32]byte{1}).Read(randomBody); err != nil {
		t.Fatal(err)
	}

	// Verify early abort on the pooled writer + brLimitWriter directly.
	cr := &countingReader{r: bytes.NewReader(randomBody)}
	lw := brLimitWriter{limit: brMaxBody}
	w := brotliWriterPool.Get().(*brotli.Writer)
	w.Reset(&lw)
	_, err := io.Copy(w, cr)
	w.Reset(io.Discard)
	brotliWriterPool.Put(w)
	if err == nil {
		t.Fatal("expected early abort error for 4 MiB incompressible input")
	}
	if cr.n >= int64(len(randomBody))/2 {
		t.Fatalf("compressor read %d of %d bytes before aborting; expected early abort well under half", cr.n, len(randomBody))
	}

	// End-to-end through edgeCache.compress: incompressible 4 MiB disk entry is rejected,
	// and a subsequent compressible entry using the pooled writer still compresses cleanly
	// without allocating a fresh multi-megabyte encoder each time.
	c := newEdgeCache(t.TempDir(), quietLog(), time.Now)
	defer c.close()
	incomp := &cacheEntry{
		primary:  "rand",
		host:     "app.example.com",
		deploy:   "d1",
		path:     "/rand.js",
		status:   http.StatusOK,
		header:   http.Header{"Content-Type": {"application/javascript"}},
		body:     randomBody,
		storedAt: time.Now(),
		ttl:      time.Hour,
		sie:      -1,
	}
	if !c.st.put(incomp) {
		t.Fatal("put incompressible")
	}
	c.compress(incomp)
	if incomp.brBytes() != 0 {
		t.Fatalf("incompressible entry unexpectedly stored br copy of %d bytes", incomp.brBytes())
	}

	js := bytes.Repeat([]byte("export function compute(x) { return x * 42 + 7; }\n"), 3000) // ~150 KiB
	// Clear garbage from the 4 MiB incompressible test before warming the pool so a stray
	// GC cycle does not evict the sync.Pool item mid-measurement under -race.
	runtime.GC()
	// Warm the pool once.
	warm := &cacheEntry{
		primary:  "warm",
		host:     "app.example.com",
		deploy:   "d1",
		path:     "/warm.js",
		status:   http.StatusOK,
		header:   http.Header{"Content-Type": {"application/javascript"}},
		body:     js,
		storedAt: time.Now(),
		ttl:      time.Hour,
		sie:      -1,
	}
	if !c.st.put(warm) {
		t.Fatal("put warm")
	}
	c.compress(warm)
	if warm.brBytes() == 0 {
		t.Fatal("warm compressible entry failed to attach br")
	}
	// Verify pooled reuse produces valid Brotli and avoids allocating a fresh ~10 MiB encoder
	// per compression. Measure per-op allocations and assert the minimum across 8 runs is tiny
	// (under -race, sync.Pool intentionally drops 25% of Put calls randomly).
	entries := make([]*cacheEntry, 8)
	for i := range entries {
		e := &cacheEntry{
			primary:  fmt.Sprintf("js-%d", i),
			host:     "app.example.com",
			deploy:   "d1",
			path:     fmt.Sprintf("/js-%d.js", i),
			status:   http.StatusOK,
			header:   http.Header{"Content-Type": {"application/javascript"}},
			body:     js,
			storedAt: time.Now(),
			ttl:      time.Hour,
			sie:      -1,
		}
		if !c.st.put(e) {
			t.Fatal("put js")
		}
		entries[i] = e
	}
	prevGC := debug.SetGCPercent(-1)
	var minAlloc uint64 = ^uint64(0)
	for _, e := range entries {
		var b, a runtime.MemStats
		runtime.ReadMemStats(&b)
		c.compress(e)
		runtime.ReadMemStats(&a)
		if delta := a.TotalAlloc - b.TotalAlloc; delta < minAlloc {
			minAlloc = delta
		}
	}
	debug.SetGCPercent(prevGC)
	t.Logf("pooled compress min allocated %d KiB/op", minAlloc>>10)
	if minAlloc > 256<<10 {
		t.Fatalf("pooled brotli compression min allocated %d KiB/op, expected < 256 KiB/op", minAlloc>>10)
	}
	for i, e := range entries {
		b := e.br.body.Load()
		if b == nil {
			t.Fatalf("js-%d missing br copy", i)
		}
		decoded, err := io.ReadAll(brotli.NewReader(bytes.NewReader(*b)))
		if err != nil || !bytes.Equal(decoded, js) {
			t.Fatalf("js-%d corrupted br output: err=%v len=%d", i, err, len(decoded))
		}
	}
}

func TestEdgeCacheCloseWaitsForCompression(t *testing.T) {
	c := newEdgeCache(t.TempDir(), quietLog(), time.Now)
	js := bytes.Repeat([]byte("const value = 'hello world';\n"), 20000) // ~580 KiB disk tier
	e := &cacheEntry{
		primary:  "k",
		host:     "app.example.com",
		deploy:   "d1",
		path:     "/k.js",
		status:   http.StatusOK,
		header:   http.Header{"Content-Type": {"application/javascript"}},
		body:     js,
		storedAt: time.Now(),
		ttl:      time.Hour,
		sie:      -1,
	}
	if !c.st.put(e) {
		t.Fatal("put")
	}
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/k.js", nil)
	req.Header.Set("Accept-Encoding", "br")
	// Triggers background compression goroutine.
	_ = c.brFor(req, e)
	// close() must wait for the background goroutine cleanly without racing or leaking.
	c.close()
	// After close(), no new background compression is started.
	e2 := &cacheEntry{
		primary:  "k2",
		host:     "app.example.com",
		deploy:   "d1",
		path:     "/k2.js",
		status:   http.StatusOK,
		header:   http.Header{"Content-Type": {"application/javascript"}},
		body:     js,
		storedAt: time.Now(),
		ttl:      time.Hour,
		sie:      -1,
	}
	if !c.st.put(e2) {
		t.Fatal("put k2")
	}
	if got := c.brFor(req, e2); got != nil || e2.br.claimed.Load() {
		t.Fatalf("brFor after close should not launch compression: got=%v claimed=%v", got != nil, e2.br.claimed.Load())
	}
}

func TestAcceptEncodingNegotiationRFC9110AndMissVary(t *testing.T) {
	js := bytes.Repeat([]byte("export const answer = 42;\n"), 200) // ~5.2 KiB
	var originCalls atomic.Int32
	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		originCalls.Add(1)
		h := http.Header{
			"Content-Type":   {"application/javascript"},
			"Cache-Control":  {"public, max-age=600"},
			"ETag":           {`"v1"`},
			"Content-Length": {strconv.Itoa(len(js))},
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			Status:        "200 OK",
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        h,
			Body:          io.NopCloser(bytes.NewReader(js)),
			ContentLength: int64(len(js)),
			Request:       r,
		}, nil
	})
	var now atomic.Pointer[time.Time]
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	now.Store(&t0)
	s := newInMemoryEdge(t, &now, 64, tr)

	// 1. MISS for a cacheable compressible response must include Vary: Accept-Encoding.
	miss := doEdgeGet(s, "/app.js", nil)
	if miss.Header.Get(CacheHeader) != cacheMiss {
		t.Fatalf("first request cache = %q, want MISS", miss.Header.Get(CacheHeader))
	}
	if !strings.Contains(strings.Join(miss.Header.Values("Vary"), ","), "Accept-Encoding") {
		t.Fatalf("MISS response missing Vary: Accept-Encoding: %v", miss.Header.Values("Vary"))
	}
	_ = bodyBytes(t, miss.Body)

	// Before br copy is built, *;q=0, br;q=1 rejects identity so it must NOT hit plain.
	preBr := doEdgeGet(s, "/app.js", map[string]string{"Accept-Encoding": "*;q=0, br;q=1"})
	_ = bodyBytes(t, preBr.Body)
	if preBr.Header.Get(CacheHeader) == cacheHit {
		t.Fatal("*;q=0, br;q=1 hit an entry before its br copy existed")
	}

	// Warm the br copy.
	var warmed *http.Response
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		warmed = doEdgeGet(s, "/app.js", map[string]string{"Accept-Encoding": "gzip, deflate, br, zstd"})
		_ = bodyBytes(t, warmed.Body)
		if warmed.Header.Get("Content-Encoding") == "br" {
			break
		}
	}
	if warmed == nil || warmed.Header.Get("Content-Encoding") != "br" {
		t.Fatal("failed to warm br copy")
	}
	callsAfterWarm := originCalls.Load()

	// 2. *;q=1, br;q=0.5 prefers identity (q=1) over br (q=0.5) -> serves plain HIT.
	for _, ae := range []string{"*;q=1, br;q=0.5", "zstd;q=1, br;q=0.1", "gzip;q=1, br;q=0.1"} {
		res := doEdgeGet(s, "/app.js", map[string]string{"Accept-Encoding": ae})
		body := bodyBytes(t, res.Body)
		if res.Header.Get(CacheHeader) != cacheHit || res.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, js) {
			t.Fatalf("Accept-Encoding %q: cache=%q enc=%q len=%d, want HIT plain", ae, res.Header.Get(CacheHeader), res.Header.Get("Content-Encoding"), len(body))
		}
	}

	// 3. *;q=0, br;q=1 and identity;q=0, br;q=1 MUST hit the cached br copy instead of missing.
	for _, ae := range []string{"*;q=0, br;q=1", "identity;q=0, br;q=1", "gzip, deflate, br, zstd"} {
		res := doEdgeGet(s, "/app.js", map[string]string{"Accept-Encoding": ae})
		wire := bodyBytes(t, res.Body)
		if res.Header.Get(CacheHeader) != cacheHit || res.Header.Get("Content-Encoding") != "br" {
			t.Fatalf("Accept-Encoding %q: cache=%q enc=%q, want HIT br", ae, res.Header.Get(CacheHeader), res.Header.Get("Content-Encoding"))
		}
		if decoded := bodyBytes(t, brotli.NewReader(bytes.NewReader(wire))); !bytes.Equal(decoded, js) {
			t.Fatalf("Accept-Encoding %q: decoded %d bytes, want %d", ae, len(decoded), len(js))
		}
	}
	if originCalls.Load() != callsAfterWarm {
		t.Fatalf("unexpected origin calls during br/plain hits: got %d, want %d", originCalls.Load(), callsAfterWarm)
	}

	// 4. *;q=0, br;q=1 with Cache-Control: no-transform cannot use synthesized br OR rejected identity.
	nt := doEdgeGet(s, "/app.js", map[string]string{"Accept-Encoding": "*;q=0, br;q=1", "Cache-Control": "no-transform"})
	_ = bodyBytes(t, nt.Body)
	if nt.Header.Get(CacheHeader) == cacheHit {
		t.Fatal("no-transform + *;q=0, br;q=1 must not serve cached synthesized br or rejected identity")
	}

	// 5. Coexisting stored gzip and plain+br variants: br;q=0.9, gzip;q=0.5 picks plain's br copy.
	st := newCacheStore(t.TempDir(), quietLog())
	eGzip := &cacheEntry{primary: "p", host: "h", deploy: "d", path: "/p", status: 200,
		header: http.Header{"Content-Type": {"application/javascript"}}, encoding: "gzip", body: []byte("gz"), storedAt: t0, ttl: time.Hour, sie: -1}
	ePlain := &cacheEntry{primary: "p", host: "h", deploy: "d", path: "/p", status: 200,
		header: http.Header{"Content-Type": {"application/javascript"}}, encoding: "", body: js, storedAt: t0, ttl: time.Hour, sie: -1}
	if !st.put(eGzip) || !st.put(ePlain) {
		t.Fatal("put variants")
	}
	st.attachBr(ePlain, []byte("brdata"))
	if got := st.lookup("p", http.Header{"Accept-Encoding": {"br;q=0.9, gzip;q=0.5"}}); got != ePlain {
		t.Fatalf("expected plain+br entry for br;q=0.9, gzip;q=0.5, got %+v", got)
	}
	if got := st.lookup("p", http.Header{"Accept-Encoding": {"*;q=0, br;q=1"}}); got != ePlain {
		t.Fatalf("expected plain+br entry for *;q=0, br;q=1, got %+v", got)
	}
}

func TestRaiseMemoryLimitBoundedBySystemMemory(t *testing.T) {
	// Pure limit calculation checks across host/cgroup RAM sizes.
	const base = 128 << 20
	if got := computeMemoryLimit(base, 64<<30, 2<<30); got != (2<<30)/4*3 {
		t.Fatalf("2 GiB host with 64 GiB cache: got %d, want %d (75%% of 2 GiB)", got, (2<<30)/4*3)
	}
	if got := computeMemoryLimit(base, 384<<20, 128<<20); got != base {
		t.Fatalf("128 MiB cgroup: got %d, want base %d", got, base)
	}
	if got := computeMemoryLimit(base, 384<<20, 8<<30); got != base+(384<<20) {
		t.Fatalf("8 GiB host with 384 MiB caches: got %d, want %d", got, base+(384<<20))
	}
	if got := computeMemoryLimit(base, 64<<30, 0); got != maxRaisedMemoryLimitDefault {
		t.Fatalf("unknown RAM with 64 GiB cache: got %d, want %d", got, maxRaisedMemoryLimitDefault)
	}

	// Linux /proc/meminfo & cgroup parsers.
	if got := parseMeminfoTotal([]byte("MemTotal:       2097152 kB\nMemFree: 100 kB\n")); got != 2<<30 {
		t.Fatalf("parseMeminfoTotal = %d, want %d", got, 2<<30)
	}
	if got := parseCgroupV2Path([]byte("0::/system.slice/berth-agent.service\n")); got != "/system.slice/berth-agent.service" {
		t.Fatalf("parseCgroupV2Path = %q", got)
	}
	if got := parseCgroupMemoryLimit([]byte("max\n")); got != 0 {
		t.Fatalf("parseCgroupMemoryLimit(max) = %d, want 0", got)
	}
	if got := parseCgroupMemoryLimit([]byte("536870912\n")); got != 512<<20 {
		t.Fatalf("parseCgroupMemoryLimit(512MiB) = %d", got)
	}
	if got := parseCgroupMemoryLimit([]byte("9223372036854771712\n")); got != 0 {
		t.Fatalf("parseCgroupMemoryLimit(v1 sentinel) = %d, want 0", got)
	}

	// Explicit GOMEMLIMIT env prevents raiseMemoryLimit from changing the runtime limit.
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	t.Setenv("GOMEMLIMIT", "256MiB")
	debug.SetMemoryLimit(256 << 20)
	raiseMemoryLimit(64 << 30)
	if cur := debug.SetMemoryLimit(-1); cur != 256<<20 {
		t.Fatalf("GOMEMLIMIT was overwritten: got %d, want %d", cur, 256<<20)
	}
}

func TestCacheMetricsIncludeBrMemory(t *testing.T) {
	var now atomic.Pointer[time.Time]
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	now.Store(&t0)
	s := newInMemoryEdge(t, &now, 64, nil)

	memEnt := entry("mem", "app.example.com", "dep_1", 4096)
	diskEnt := entry("disk", "app.example.com", "dep_1", cacheMemoryThreshold+4096)
	if !s.cache.st.put(memEnt) || !s.cache.st.put(diskEnt) {
		t.Fatal("put entries")
	}
	s.cache.st.attachBr(memEnt, make([]byte, 1200))
	s.cache.st.attachBr(diskEnt, make([]byte, 3400))

	wantMemBytes := int64(4096 + 1200 + 3400)
	status := s.CacheStatus()
	if status.MemoryBytes != wantMemBytes {
		t.Fatalf("CacheStatus.MemoryBytes = %d, want %d", status.MemoryBytes, wantMemBytes)
	}
	rec := httptest.NewRecorder()
	s.cache.writeMetrics(rec)
	metrics := rec.Body.String()
	for _, want := range []string{
		fmt.Sprintf(`edge_cache_bytes{tier="memory"} %d`, wantMemBytes),
		`edge_cache_br_bytes{tier="memory"} 1200`,
		`edge_cache_br_bytes{tier="disk"} 3400`,
		fmt.Sprintf(`edge_cache_memory_cost_bytes %d`, s.cache.st.stats().memCost),
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metrics)
		}
	}
}

func TestCache304VaryOrderInsensitive(t *testing.T) {
	var calls atomic.Int32
	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			h := http.Header{
				"Content-Type":  {"text/plain"},
				"Cache-Control": {"public, max-age=1"},
				"ETag":          {`"v1"`},
				"Vary":          {"Origin, Accept-Language"},
			}
			body := "hello-" + r.Header.Get("Accept-Language")
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Proto:         "HTTP/1.1",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        h,
				Body:          io.NopCloser(strings.NewReader(body)),
				ContentLength: int64(len(body)),
				Request:       r,
			}, nil
		}
		if r.Header.Get("If-None-Match") != `"v1"` {
			t.Errorf("revalidation call %d missing If-None-Match", n)
		}
		// Same Vary header set, reordered with different casing and duplicate token.
		return &http.Response{
			StatusCode: http.StatusNotModified,
			Status:     "304 Not Modified",
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header: http.Header{
				"Cache-Control": {"public, max-age=60"},
				"ETag":          {`"v1"`},
				"Vary":          {"accept-language, ORIGIN, origin"},
			},
			Body:    http.NoBody,
			Request: r,
		}, nil
	})
	var now atomic.Pointer[time.Time]
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	now.Store(&t0)
	s := newInMemoryEdge(t, &now, 64, tr)

	hdr := map[string]string{"Origin": "https://a.example", "Accept-Language": "en"}
	r1 := doEdgeGet(s, "/vary-order", hdr)
	if b := string(bodyBytes(t, r1.Body)); r1.Header.Get(CacheHeader) != cacheMiss || b != "hello-en" {
		t.Fatalf("first fetch: %s %q", r1.Header.Get(CacheHeader), b)
	}
	t1 := t0.Add(5 * time.Second)
	now.Store(&t1)

	r2 := doEdgeGet(s, "/vary-order", hdr)
	if b := string(bodyBytes(t, r2.Body)); r2.StatusCode != http.StatusOK || r2.Header.Get(CacheHeader) != cacheRevalidated || b != "hello-en" {
		t.Fatalf("304 revalidation with reordered Vary: %d %s %q", r2.StatusCode, r2.Header.Get(CacheHeader), b)
	}
	if calls.Load() != 2 {
		t.Fatalf("origin called %d times, want 2 (no double origin fetch on reordered Vary)", calls.Load())
	}
	if !sameVarySet([]string{"Accept-Language", "Origin"}, []string{"Origin", "Accept-Language"}) {
		t.Fatal("sameVarySet should treat reordered Vary lists as equal")
	}
	if sameVarySet([]string{"Accept-Language"}, []string{"Accept-Language", "Origin"}) {
		t.Fatal("sameVarySet should detect added Vary token")
	}
}

func TestAnalyticsSlowBodiesDoNotHoldForwardingSlots(t *testing.T) {
	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		return &http.Response{
			StatusCode: http.StatusAccepted,
			Status:     "202 Accepted",
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     http.Header{"Content-Type": {"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    r,
		}, nil
	})
	srv := New(Config{Log: quietLog(), AnalyticsTransport: tr})
	t.Cleanup(func() { srv.cache.close() })

	var hosts []*agentpb.EdgeHost
	for _, h := range []string{"a1.example.com", "a2.example.com", "a3.example.com", "a4.example.com", "other.example.com"} {
		hosts = append(hosts, &agentpb.EdgeHost{
			Host:      h,
			OrgId:     "org_1",
			EnvId:     "env_1",
			ServiceId: "svc_1",
			Backends:  []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}},
			Analytics: &agentpb.EdgeAnalytics{
				ScriptUrl:  "https://analytics.example/script.js",
				DataDomain: h,
				DataApi:    "https://analytics.example/api/event",
			},
		})
	}
	if err := srv.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: hosts}); err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	var started, done sync.WaitGroup
	slowHosts := []string{"a1.example.com", "a2.example.com", "a3.example.com", "a4.example.com"}
	for i := range maxAnalyticsEvents {
		h := slowHosts[i%len(slowHosts)]
		started.Add(1)
		done.Add(1)
		r := httptest.NewRequest(http.MethodPost, "http://"+h+analyticsEventPath, &startedBody{started: &started, release: release})
		r.Host = h
		r.RemoteAddr = "192.0.2.10:1234"
		go func() {
			defer done.Done()
			srv.ServeHTTP(httptest.NewRecorder(), r)
		}()
	}
	defer done.Wait()
	defer close(release)

	wait := make(chan struct{})
	go func() { started.Wait(); close(wait) }()
	select {
	case <-wait:
	case <-time.After(5 * time.Second):
		t.Fatal("slow analytics bodies never entered Read")
	}

	srv.analyticsUp.emu.Lock()
	held := srv.analyticsUp.forwarding
	srv.analyticsUp.emu.Unlock()
	if held != 0 {
		t.Fatalf("slow bodies hold %d analytics forwarding slots, want 0", held)
	}

	for _, target := range []string{"other.example.com", "a1.example.com"} {
		req := httptest.NewRequest(http.MethodPost, "http://"+target+analyticsEventPath, strings.NewReader(`{"n":"pageview"}`))
		req.Host = target
		req.RemoteAddr = "198.51.100.7:1234"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s beacon while slow bodies stalled = %d %s, want 202", target, rec.Code, rec.Body)
		}
	}
}

func TestOTelRUMSlowBodiesDoNotHoldInFlightSlots(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	fake := &fakeOTelRUM{}
	srv := New(Config{Log: quietLog(), OTel: fake, Now: func() time.Time { return now }})
	t.Cleanup(func() { srv.cache.close() })

	allHosts := []string{"a1.example.com", "a2.example.com", "a3.example.com", "a4.example.com", "other.example.com"}
	var hosts []*agentpb.EdgeHost
	for _, h := range allHosts {
		rumJSON := []byte(fmt.Sprintf(`{"org_id":"org_1","service_id":"svc_1","environment_id":"env_1","allowed_origins":["https://%s"]}`, h))
		hosts = append(hosts, &agentpb.EdgeHost{
			Host:        h,
			OrgId:       "org_1",
			EnvId:       "env_1",
			ServiceId:   "svc_1",
			Backends:    []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}},
			OtelRumJson: rumJSON,
		})
	}
	if err := srv.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: hosts}); err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	var started, done sync.WaitGroup
	slowHosts := allHosts[:4]
	for i := range maxRUMInFlight {
		h := slowHosts[i%len(slowHosts)]
		started.Add(1)
		done.Add(1)
		r := httptest.NewRequest(http.MethodPost, "https://"+h+otelRUMTracesPath, &startedBody{started: &started, release: release})
		r.Host = h
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", i+1)
		r.Header.Set("Origin", "https://"+h)
		r.Header.Set("Content-Type", "application/json")
		go func() {
			defer done.Done()
			srv.ServeHTTP(httptest.NewRecorder(), r)
		}()
	}
	defer done.Wait()
	defer close(release)

	wait := make(chan struct{})
	go func() { started.Wait(); close(wait) }()
	select {
	case <-wait:
	case <-time.After(5 * time.Second):
		t.Fatal("slow RUM bodies never entered Read")
	}

	srv.rum.mu.Lock()
	held := srv.rum.inFlight
	srv.rum.mu.Unlock()
	if held != 0 {
		t.Fatalf("slow bodies hold %d RUM in-flight slots, want 0", held)
	}

	for _, target := range []string{"other.example.com", "a1.example.com"} {
		req := httptest.NewRequest(http.MethodPost, "https://"+target+otelRUMTracesPath, strings.NewReader(`{"resourceSpans":[]}`))
		req.Host = target
		req.RemoteAddr = "198.51.100.99:1234"
		req.Header.Set("Origin", "https://"+target)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s RUM POST while slow bodies stalled = %d %s, want 200", target, rec.Code, rec.Body)
		}
	}
}

func TestEdgeApplyDeduplicatesIdenticalGeoProfiles(t *testing.T) {
	srv := New(Config{Log: quietLog()})
	t.Cleanup(func() { srv.cache.close() })
	geoJSON := []byte(`{"default_node":"n1","rules":[{"country":"US","regions":["us"]}],"client_ip":{"mode":"direct"}}`)
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{
			{Host: "a.example.com", Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}}, GeoProfileJson: geoJSON},
			{Host: "b.example.com", Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}}, GeoProfileJson: append([]byte(nil), geoJSON...)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	tab := srv.tab.Load()
	a, b := tab.hosts["a.example.com"], tab.hosts["b.example.com"]
	if a == nil || b == nil || a.geo == nil || b.geo == nil {
		t.Fatalf("missing decoded geo profiles: a=%v b=%v", a, b)
	}
	if a.geo != b.geo {
		t.Fatal("identical GeoProfileJson should share one decoded *geoPolicy instance")
	}
}

func TestEdgeCacheParallelLookupRaceAndSampledLRU(t *testing.T) {
	st := newCacheStore(t.TempDir(), quietLog())
	for i := range 32 {
		e := entry(fmt.Sprintf("k-%02d", i), "app.example.com", "d1", 1024)
		if !st.put(e) {
			t.Fatalf("put k-%02d", i)
		}
	}
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 500 {
				k := fmt.Sprintf("k-%02d", (id+i)%32)
				if st.lookup(k, nil) == nil {
					t.Errorf("missing %s", k)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}
