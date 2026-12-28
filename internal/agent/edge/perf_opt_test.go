package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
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

func TestZeroAllocHeaderScrubbers(t *testing.T) {
	clientCases := []struct {
		name  string
		ident bool
		berth bool
	}{
		{"X-Berth-Client-IP", true, true},
		{"x_berth_client_ip", true, true},
		{"X-Berth-Client-Country", true, true},
		{"X_BERTH_CLIENT_CITY", true, true},
		{"X-Berth-Client-Region", true, true},
		{"X-Berth-Client-Latitude", true, true},
		{"X-Berth-Client-Longitude", true, true},
		{"X-Berth-Client-Other", false, true},
		{http.TrailerPrefix + "X_Berth_Client_Ip", false, true},
		{"X-Berth-User", false, false},
		{"Content-Type", false, false},
		{"", false, false},
	}
	for _, tc := range clientCases {
		if got := isClientIdentityHeader(tc.name); got != tc.ident {
			t.Errorf("isClientIdentityHeader(%q) = %v, want %v", tc.name, got, tc.ident)
		}
		if got := isBerthClientHeader(tc.name); got != tc.berth {
			t.Errorf("isBerthClientHeader(%q) = %v, want %v", tc.name, got, tc.berth)
		}
	}

	h := http.Header{
		"Content-Type":          {"application/json"},
		"Cache-Control":         {"public, max-age=60"},
		"X-Request-Id":          {"abc"},
		"Accept-Encoding":       {"br, gzip"},
		"X-Custom-Header":       {"123"},
		"Authorization":         {"Bearer tok"},
		"X-Forwarded-For":       {"203.0.113.1"},
		"X-Forwarded-Proto":     {"https"},
		"X-Forwarded-Host":      {"example.com"},
		"User-Agent":            {"Mozilla/5.0"},
		"Vary":                  {"Accept-Encoding"},
		"ETag":                  {`"v1"`},
		"Strict-Transport-Sec":  {"max-age=31536000"},
	}
	if testing.AllocsPerRun(100, func() {
		stripBerthHeaders(h)
		stripClientHeaders(h)
		stripSandboxTokenHeader(h)
	}) != 0 {
		t.Fatal("expected 0 allocations from header scrubbers on clean headers")
	}
}

func TestHMACMidStateMatchesReference(t *testing.T) {
	salts := [][]byte{
		nil,
		[]byte("short-salt-16byt"),
		[]byte("0123456789abcdef0123456789abcdef"),
		bytes.Repeat([]byte("long-salt-over-block-size-"), 4), // > 64 bytes
	}
	ips := []string{
		"198.51.100.42",
		"::ffff:203.0.113.7",
		"2001:db8:abcd:1234:5678:9abc:def0:1111",
		"",
	}
	uas := []string{
		"",
		"Mozilla/5.0 Chrome/131.0",
		strings.Repeat("x", 400),
	}
	for _, salt := range salts {
		cs := newCachedDailySalt(1, salt)
		for _, ip := range ips {
			var addr netip.Addr
			fallback := ""
			if ip != "" {
				addr = netip.MustParseAddr(ip)
			}
			for _, ua := range uas {
				want := hashVisitorAddr(salt, addr, fallback, ua)
				got := hashVisitorAddrWithSalt(cs, addr, fallback, ua)
				if got != want {
					t.Fatalf("saltLen=%d ip=%q uaLen=%d: got=%d want=%d", len(salt), ip, len(ua), got, want)
				}
			}
		}
	}
}

func TestEdgeServerSupportsH2C(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello-h2c"))
	}))
	defer backend.Close()

	srv := New(Config{Addr: "127.0.0.1:0", Log: quietLog()})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:     "h2c.example.com",
			Backends: []*agentpb.EdgeBackend{{Url: backend.URL, Weight: 1}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	defer func() {
		cancel()
		<-done
	}()

	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: &http.Transport{Protocols: &p}}
	req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	req.Host = "h2c.example.com"
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("h2c request failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusOK || string(body) != "hello-h2c" {
		t.Fatalf("proto=%s status=%d body=%q", resp.Proto, resp.StatusCode, body)
	}
}

func TestEdgeSpanMicroBatching(t *testing.T) {
	var batches atomic.Int64
	var totalSpans atomic.Int64
	tracer := &batchRecordingEdgeTracer{
		onIngest: func(_ *core.OTelRUMProfile, rid, berthID string, body []byte) {
			batches.Add(1)
			var doc struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []struct {
							Attributes []struct {
								Key   string `json:"key"`
								Value struct {
									StringValue string `json:"stringValue"`
								} `json:"value"`
							} `json:"attributes"`
						} `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Errorf("unmarshal batch: %v", err)
				return
			}
			for _, rs := range doc.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					totalSpans.Add(int64(len(ss.Spans)))
					for _, sp := range ss.Spans {
						hasRID, hasBID := false, false
						for _, a := range sp.Attributes {
							if a.Key == "berth.request_id" && a.Value.StringValue != "" {
								hasRID = true
							}
							if a.Key == "berth.id" && a.Value.StringValue != "" {
								hasBID = true
							}
						}
						if !hasRID || !hasBID {
							t.Errorf("span missing per-span correlation attrs: %+v", sp.Attributes)
						}
					}
				}
			}
		},
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st := newOTelRUMState(func() time.Time { return now })
	prof := &core.OTelRUMProfile{
		OrgID:         "org_1",
		ProjectID:     "prj_1",
		EnvironmentID: "env_prod",
		ServiceID:     "svc_web",
		ServiceName:   "web",
		EdgeTracing:   true,
	}
	// Enqueue 30 spans within the per-host burst of 40 and flush via close(): should collapse
	// into 1 HTTP POST batch instead of 30 goroutines + 30 HTTP POSTs.
	for i := range 30 {
		if !st.enqueueEdgeSpan(edgeSpanEntry{
			tracer:  tracer,
			profile: prof,
			host:    "app.example.com",
			rid:     fastRequestID(),
			berthID: "node::dep::" + fastRequestID(),
			traceID: randHex(16),
			spanID:  randHex(8),
			method:  http.MethodGet,
			path:    "/items",
			status:  http.StatusOK,
			startNS: now.UnixNano() + int64(i),
			endNS:   now.UnixNano() + int64(i) + 1000,
		}) {
			t.Fatalf("enqueue %d rejected", i)
		}
	}
	st.close()
	if got := totalSpans.Load(); got != 30 {
		t.Fatalf("totalSpans = %d, want 30", got)
	}
	if b := batches.Load(); b > 2 {
		t.Fatalf("expected micro-batching (<=2 batches), got %d batches for 30 spans", b)
	}
}

type batchRecordingEdgeTracer struct {
	onIngest func(p *core.OTelRUMProfile, rid, berthID string, body []byte)
}

func (f *batchRecordingEdgeTracer) IngestRUM(context.Context, *core.OTelRUMProfile, string, string, []byte) (int, string, []byte, error) {
	return http.StatusOK, "application/json", []byte(`{}`), nil
}

func (f *batchRecordingEdgeTracer) IngestEdgeSpan(_ context.Context, p *core.OTelRUMProfile, rid, berthID string, body []byte) error {
	f.onIngest(p, rid, berthID, body)
	return nil
}

func TestCacheStoreShardedConcurrentStress(t *testing.T) {
	st := newCacheStore("", quietLog())
	st.configure(512<<10, 0, 64<<10)
	now := time.Now()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				k := "host\x00dep\x00GET\x00/item/" + string(rune('a'+(i%26))) + "/" + string(rune('0'+(id%10)))
				e := &cacheEntry{
					primary:  k,
					host:     "h",
					deploy:   "d",
					path:     "/item",
					status:   200,
					header:   http.Header{"Content-Type": {"text/plain"}},
					body:     bytes.Repeat([]byte("x"), 1024),
					storedAt: now,
					ttl:      time.Minute,
				}
				st.put(e)
				_ = st.lookup(k, nil)
			}
		}(g)
	}
	wg.Wait()
	st.purgeAll()
	snap := st.stats()
	if snap.memCost != 0 || snap.memBytes != 0 || snap.memEntries != 0 {
		t.Fatalf("non-zero accounting after concurrent stress + purge: %+v", snap)
	}
}

func TestLatencySlotNeverRollsBackEpoch(t *testing.T) {
	sl := &serviceLatency{}
	s10 := sl.slotFor(10)
	if s10 == nil || s10.epoch != 10 {
		t.Fatalf("slotFor(10) = %+v", s10)
	}
	// Same ring index (10 % 6 == 4; 16 % 6 == 4): advancing to 16 succeeds,
	// while a late goroutine requesting epoch 10 must NOT roll slot 4 back to 10.
	s16 := sl.slotFor(16)
	if s16 == nil || s16.epoch != 16 {
		t.Fatalf("slotFor(16) = %+v", s16)
	}
	if old := sl.slotFor(10); old != nil {
		t.Fatalf("stale epoch 10 rolled back slot 16: got %+v", old)
	}
	if cur := sl.loadSlot(16); cur != s16 {
		t.Fatalf("slot 16 lost after stale request")
	}
}

func TestOTelRUMCloseIdempotentAndGroupsByDeploymentID(t *testing.T) {
	var mu sync.Mutex
	var seenDeployments []string
	tracer := &batchRecordingEdgeTracer{
		onIngest: func(p *core.OTelRUMProfile, _, _ string, _ []byte) {
			mu.Lock()
			seenDeployments = append(seenDeployments, p.DeploymentID)
			mu.Unlock()
		},
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st := newOTelRUMState(func() time.Time { return now })
	for _, dep := range []string{"dep_1", "dep_2"} {
		st.enqueueEdgeSpan(edgeSpanEntry{
			tracer: tracer,
			profile: &core.OTelRUMProfile{
				OrgID: "org_1", ProjectID: "prj_1", EnvironmentID: "env_prod",
				ServiceID: "svc_web", DeploymentID: dep, ServiceName: "web", EdgeTracing: true,
			},
			host: "app.example.com", rid: fastRequestID(), berthID: "n::" + dep + "::r",
			traceID: randHex(16), spanID: randHex(8), method: "GET", path: "/", status: 200,
			startNS: now.UnixNano(), endNS: now.UnixNano() + 1000,
		})
	}
	// Double close must be idempotent and never panic or deadlock.
	st.close()
	st.close()

	mu.Lock()
	defer mu.Unlock()
	if len(seenDeployments) != 2 || seenDeployments[0] == seenDeployments[1] {
		t.Fatalf("expected 2 separate batches by DeploymentID, got %v", seenDeployments)
	}
}

func TestCustomTransportNilResponseRequestDoesNotPanic(t *testing.T) {
	srv := New(Config{
		Log: quietLog(),
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			// Custom transport intentionally leaves Response.Request == nil.
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    nil,
			}, nil
		}),
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:     "nilreq.example.com",
			CacheOff: true,
			Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", Weight: 1}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://nilreq.example.com/", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestPoolFallbackAdvancesRROnce(t *testing.T) {
	b1 := &backend{addr: "10.0.0.1:80", weight: 3}
	b2 := &backend{addr: "10.0.0.2:80", weight: 1}
	p := newPool([]*backend{b1, b2}, "/health")
	p.setHealthy(b1, false)
	now := time.Now()
	before := p.allRing.rr.Load()
	for range 10 {
		if got := p.pick(now, nil); got != b2 {
			t.Fatalf("got %v, want b2", got)
		}
	}
	if delta := p.allRing.rr.Load() - before; delta != 10 {
		t.Fatalf("rr advanced %d times for 10 picks with 1 unhealthy backend, want exactly 10", delta)
	}
}
