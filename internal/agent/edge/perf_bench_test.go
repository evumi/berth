package edge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"golang.org/x/time/rate"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/staticbundle"
)

type benchDiscardRW struct {
	hdr  http.Header
	code int
}

func newBenchDiscardRW() *benchDiscardRW {
	return &benchDiscardRW{hdr: make(http.Header, 8)}
}

func (w *benchDiscardRW) Header() http.Header         { return w.hdr }
func (w *benchDiscardRW) WriteHeader(code int)        { w.code = code }
func (w *benchDiscardRW) Write(p []byte) (int, error) { return len(p), nil }

type benchDynamicTransport struct {
	delay time.Duration
	body  []byte
}

func (t *benchDynamicTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.delay > 0 {
		timer := time.NewTimer(t.delay)
		select {
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return nil, r.Context().Err()
		}
	}
	h := make(http.Header, 4)
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "private, no-store")
	h.Add("Set-Cookie", "sid=bench; Path=/; HttpOnly")
	h.Set("Content-Length", strconv.Itoa(len(t.body)))
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(t.body)),
		ContentLength: int64(len(t.body)),
		Request:       r,
	}, nil
}

func buildBenchBundle(b *testing.B, sitesDir, bundleID string, files map[string]string) *staticbundle.PackResult {
	b.Helper()
	srcDir := b.TempDir()
	for rel, content := range files {
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.MkdirAll(sitesDir, 0o755); err != nil {
		b.Fatal(err)
	}
	out := filepath.Join(sitesDir, bundleID+".site")
	res, err := staticbundle.PackDir(srcDir, out, staticbundle.PackOptions{})
	if err != nil {
		b.Fatal(err)
	}
	return res
}

func benchCachedBundle(b *testing.B, body []byte) (*Server, *hostEntry, *cacheEntry) {
	b.Helper()
	now := time.Unix(1_800_000_000, 0)
	s := New(Config{Log: quietLog(), Now: func() time.Time { return now }})
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:       "bench.example.com",
			Deployment: &agentpb.EdgeDeployment{DeploymentId: "dep_1"},
			Backends:   []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}},
		}},
	}); err != nil {
		b.Fatal(err)
	}
	e := s.tab.Load().hosts["bench.example.com"]
	key := cacheKey("bench.example.com", "dep_1", http.MethodGet, "/bundle.js", "")
	ent := &cacheEntry{
		primary:  key,
		host:     "bench.example.com",
		deploy:   "dep_1",
		path:     "/bundle.js",
		status:   http.StatusOK,
		header:   http.Header{"Content-Type": {"application/javascript"}, "Cache-Control": {"public, max-age=3600"}, "Content-Length": {strconv.Itoa(len(body))}},
		body:     body,
		storedAt: now,
		ttl:      time.Hour,
		sie:      -1,
	}
	if !s.cache.st.put(ent) {
		b.Fatal("put failed")
	}
	return s, e, ent
}

func BenchmarkEdgeCacheMemHit(b *testing.B) {
	s, e, _ := benchCachedBundle(b, bytes.Repeat([]byte("a"), 256<<10))

	// Warmup verify
	rw := newBenchDiscardRW()
	req := httptest.NewRequest(http.MethodGet, "https://bench.example.com/bundle.js", nil)
	req.Host = "bench.example.com"
	s.serveCached(rw, req, e, nil, "req0")
	if rw.code != http.StatusOK || rw.hdr.Get(CacheHeader) != cacheHit {
		b.Fatalf("warmup failed: code=%d cache=%q", rw.code, rw.hdr.Get(CacheHeader))
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := newBenchDiscardRW()
		req := httptest.NewRequest(http.MethodGet, "https://bench.example.com/bundle.js", nil)
		req.Host = "bench.example.com"
		for pb.Next() {
			clear(rw.hdr)
			rw.code = 0
			s.serveCached(rw, req, e, nil, "req123")
		}
	})
}

type benchBundleRW struct {
	*benchDiscardRW
	dst io.Writer
}

func (w *benchBundleRW) Write(p []byte) (int, error) { return w.dst.Write(p) }

// Compare the same memory hit and the same Brotli level. A single reusable
// writer models a warm compressor pool without including network or TLS costs.
func BenchmarkEdgeCacheBrotliHit(b *testing.B) {
	var js bytes.Buffer
	for i := 0; js.Len() < 256<<10; i++ {
		fmt.Fprintf(&js, "export const f%d = x => x * %d + %d;\n", i, i+1, i*17)
	}
	for _, tc := range []struct{ name, edgeEncoding string }{
		{"CompressEachHit", ""},
		{"CachedCopy", "br"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s, host, ent := benchCachedBundle(b, js.Bytes())
			req := httptest.NewRequest(http.MethodGet, "https://bench.example.com/bundle.js", nil)
			req.Header.Set("Accept-Encoding", "br")
			var wire bytes.Buffer
			rw := &benchBundleRW{newBenchDiscardRW(), &wire}
			ent.br.claimed.Store(true) // keep asynchronous compression out of both runs
			var writer *brotli.Writer
			if tc.edgeEncoding == "br" {
				s.cache.compress(ent)
			} else {
				writer = brotli.NewWriterLevel(&wire, cacheBrLevel)
				rw.dst = writer
			}
			hit := func() {
				clear(rw.hdr)
				wire.Reset()
				if writer != nil {
					writer.Reset(&wire)
				}
				s.serveCached(rw, req, host, nil, "req1")
				if writer != nil {
					if err := writer.Close(); err != nil {
						b.Fatal(err)
					}
				}
			}
			hit()
			if rw.code != http.StatusOK || rw.hdr.Get(CacheHeader) != cacheHit || rw.hdr.Get("Content-Encoding") != tc.edgeEncoding {
				b.Fatalf("warmup: %d %v", rw.code, rw.hdr)
			}
			decoded, err := io.ReadAll(brotli.NewReader(&wire))
			if err != nil || !bytes.Equal(decoded, js.Bytes()) {
				b.Fatalf("invalid Brotli response: length=%d err=%v", len(decoded), err)
			}
			b.ReportAllocs()
			for b.Loop() {
				hit()
			}
		})
	}
}

func BenchmarkEdgeCacheConcurrentReadDuringDiskWrite(b *testing.B) {
	dir := filepath.Join(b.TempDir(), "edge-cache")
	st := newCacheStore(dir, quietLog())
	st.configure(16<<20, 16<<20, 8<<20)
	now := time.Unix(1_800_000_000, 0)

	hot := &cacheEntry{
		primary:  "hot-key",
		host:     "bench.example.com",
		deploy:   "dep_1",
		path:     "/hot",
		status:   http.StatusOK,
		header:   http.Header{"Content-Type": {"text/plain"}},
		body:     bytes.Repeat([]byte("h"), 1024),
		storedAt: now,
		ttl:      time.Hour,
		sie:      -1,
	}
	if !st.put(hot) {
		b.Fatal("put hot failed")
	}

	payload := bytes.Repeat([]byte("d"), 2<<20)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			k := "disk-" + strconv.Itoa(i%6)
			e := &cacheEntry{
				primary:  k,
				host:     "bench.example.com",
				deploy:   "dep_1",
				path:     "/" + k,
				status:   http.StatusOK,
				header:   http.Header{"Content-Type": {"application/octet-stream"}},
				body:     payload,
				storedAt: now,
				ttl:      time.Hour,
				sie:      -1,
			}
			st.put(e)
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if st.lookup("hot-key", nil) == nil {
				b.Error("hot-key missing")
				return
			}
		}
	})
	b.StopTimer()
	close(stop)
	wg.Wait()
}

func BenchmarkEdgeCacheDynamicGETSingleflight(b *testing.B) {
	now := time.Unix(1_800_000_000, 0)
	tr := &benchDynamicTransport{delay: 1 * time.Millisecond, body: []byte(`{"user":"alice","ok":true}`)}
	s := New(Config{Log: quietLog(), Now: func() time.Time { return now }, Transport: tr})
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:       "app.example.com",
			Deployment: &agentpb.EdgeDeployment{DeploymentId: "dep_1"},
			Backends:   []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:8080"}},
		}},
	}); err != nil {
		b.Fatal(err)
	}
	e := s.tab.Load().hosts["app.example.com"]

	// Warmup request (steady-state dynamic route).
	rw0 := newBenchDiscardRW()
	req0 := httptest.NewRequest(http.MethodGet, "https://app.example.com/api/me", nil)
	req0.Host = "app.example.com"
	req0.Header.Set("Cookie", "session=user-0")
	s.serveCached(rw0, req0, e, nil, "req0")
	if rw0.code != http.StatusOK || rw0.hdr.Get(CacheHeader) != cacheBypass {
		b.Fatalf("warmup failed: code=%d cache=%q", rw0.code, rw0.hdr.Get(CacheHeader))
	}

	b.ReportAllocs()
	b.SetParallelism(4)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := newBenchDiscardRW()
		for pb.Next() {
			clear(rw.hdr)
			rw.code = 0
			req := httptest.NewRequest(http.MethodGet, "https://app.example.com/api/me", nil)
			req.Host = "app.example.com"
			req.Header.Set("Cookie", "session=user-123")
			s.serveCached(rw, req, e, nil, "req1")
		}
	})
}

func BenchmarkEdgeTrafficClassifyBrowser(b *testing.B) {
	const chromeUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	hdrs := trafficRequestHeaders{
		userAgent:      chromeUA,
		secFetchDest:   "document",
		secFetchMode:   "navigate",
		secFetchSite:   "cross-site",
		secCHUA:        `"Chromium";v="131", "Not_A Brand";v="24"`,
		accept:         "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		acceptLanguage: "en-US,en;q=0.9",
		isHTTPS:        true,
	}
	lowerUA := strings.ToLower(chromeUA)

	b.ReportAllocs()
	b.ResetTimer()
	var sinkClass trafficClass
	var sinkMeta bool
	for i := 0; i < b.N; i++ {
		sinkClass = classifyTrafficRequest("/pricing", http.MethodGet, "text/html; charset=utf-8", hdrs)
		sinkMeta = requiresHTTPSFetchMetadata(lowerUA)
	}
	if sinkClass != classPage || !sinkMeta {
		b.Fatalf("unexpected classification: class=%v meta=%v", sinkClass, sinkMeta)
	}
}

func BenchmarkEdgeLatencyTrackerParallel(b *testing.B) {
	tr := newEdgeLatencyTracker(time.Now)
	svcs := make([]string, 8)
	for i := range svcs {
		svcs[i] = "svc_" + strconv.Itoa(i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := 0
		for pb.Next() {
			done := tr.begin(svcs[idx&7], "env_prod")
			done()
			idx++
		}
	})
}

func BenchmarkEdgeStaticInjectHTML(b *testing.B) {
	dir := b.TempDir()
	htmlBody := "<!doctype html><html><head><title>Bench Static</title></head><body>" +
		strings.Repeat("<p>Welcome to Berth static site performance benchmark content block.</p>\n", 300) +
		"</body></html>"
	res := buildBenchBundle(b, dir, "bench_site", map[string]string{
		"index.html": htmlBody,
	})
	now := time.Unix(1_800_000_000, 0)
	s := New(Config{SitesDir: dir, Log: quietLog(), Now: func() time.Time { return now }})
	defer s.staticPool.close()
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:    "static-bench.example.com",
			Toolbar: true,
			Static: &agentpb.EdgeStatic{
				BundleId: "bench_site",
				Sha256:   res.SHA256,
			},
			Analytics: &agentpb.EdgeAnalytics{
				ScriptUrl:  "https://analytics.example/script.js",
				DataApi:    "https://analytics.example/api/event",
				DataDomain: "static-bench.example.com",
			},
		}},
	}); err != nil {
		b.Fatal(err)
	}

	// Warmup verify
	rec := httptest.NewRecorder()
	wreq := httptest.NewRequest(http.MethodGet, "https://static-bench.example.com/", nil)
	wreq.Host = "static-bench.example.com"
	wreq.Header.Set("Accept", "text/html")
	wreq.Header.Set("X-Forwarded-Proto", "https")
	s.ServeHTTP(rec, wreq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), Snippet) || !strings.Contains(rec.Body.String(), "data-berth></script>") {
		b.Fatalf("warmup failed: code=%d len=%d", rec.Code, rec.Body.Len())
	}

	b.ReportAllocs()
	b.ResetTimer()
	rw := newBenchDiscardRW()
	req := httptest.NewRequest(http.MethodGet, "https://static-bench.example.com/", nil)
	req.Host = "static-bench.example.com"
	req.Header.Set("Accept", "text/html")
	req.Header.Set("X-Forwarded-Proto", "https")
	for i := 0; i < b.N; i++ {
		clear(rw.hdr)
		rw.code = 0
		s.ServeHTTP(rw, req)
	}
}

func BenchmarkEdgeRawIngestDayBucket(b *testing.B) {
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	sink := RawParquetSinkFunc(func(_ context.Context, _ RawParquetBatch) error {
		time.Sleep(500 * time.Microsecond)
		return nil
	})
	in := newEdgeRawIngestor(edgeRawIngestConfig{
		NodeID: "nod_bench",
		Sink:   sink,
		Now:    func() time.Time { return base },
		Log:    quietLog(),
	})
	in.enabled.Store(true)
	in.flushMaxRows.Store(1 << 20)

	const totalEvents = 1000
	orgs := []string{"org_a", "org_b", "org_c", "org_d"}
	events := make([]core.EdgeTrafficEvent, totalEvents)
	for i := range events {
		dayOffset := time.Duration(i%2) * 24 * time.Hour
		events[i] = core.EdgeTrafficEvent{
			OrgID:         orgs[i%len(orgs)],
			ServiceID:     "svc_" + strconv.Itoa(i%4),
			EnvironmentID: "env_prod",
			AtNS:          base.Add(dayOffset + time.Duration(i)*time.Millisecond).UnixNano(),
			RequestID:     "req_" + strconv.Itoa(i),
			Host:          "bench.example.com",
			Method:        "GET",
			Path:          "/docs/page",
			RouteKey:      "/docs/:slug",
			Status:        200,
			Bytes:         1024,
			DurationUS:    1200,
			TrafficClass:  "page",
			ReferrerHost:  "(direct)",
			VisitorHash:   "0123456789abcdef",
		}
	}

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range events {
			in.Enqueue(events[j])
		}
		if err := in.FlushNow(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEdgeRUMRateLimitHighIP(b *testing.B) {
	baseNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	curNow := baseNow
	st := newOTelRUMState(func() time.Time { return curNow })

	// Populate > 2,500 active IPs across 6 hosts (> maxRUMIPBucketsTotal/2 = 2048).
	for h := 0; h < 6; h++ {
		host := fmt.Sprintf("tenant-%d.example.com", h)
		m := make(map[string]*rumBucket, 450)
		for i := 0; i < 450; i++ {
			ip := fmt.Sprintf("198.51.%d.%d", i/250, i%250+1)
			m[ip] = &rumBucket{
				lim:      rate.NewLimiter(rate.Limit(rumIPReqPerSec), rumIPBurst),
				lastSeen: baseNow,
			}
			st.totalIPCount++
		}
		st.ipByHost[host] = m
		st.hostLimit[host] = &rumBucket{
			lim:      rate.NewLimiter(rate.Limit(rumHostReqPerSec), rumHostBurst),
			lastSeen: baseNow,
		}
	}
	const targetHost = "bench.example.com"
	const targetIP = "203.0.113.10"
	st.hostLimit[targetHost] = &rumBucket{
		lim:      rate.NewLimiter(rate.Inf, 1000),
		lastSeen: baseNow,
	}
	st.ipByHost[targetHost] = map[string]*rumBucket{
		targetIP: {
			lim:      rate.NewLimiter(rate.Inf, 1000),
			lastSeen: baseNow,
		},
	}
	st.totalIPCount++

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		curNow = curNow.Add(10 * time.Microsecond)
		rel, ok := st.allowAndAcquire(targetHost, targetIP)
		if !ok {
			b.Fatal("expected allowAndAcquire to succeed")
		}
		rel()
	}
}
