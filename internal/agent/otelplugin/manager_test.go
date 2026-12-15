package otelplugin

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTokenDeterminismBridgeIsolationAndRebuild(t *testing.T) {
	dir := t.TempDir()
	ts1, err := NewTokenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Verify otel.key exists with 0600 permissions.
	fi, err := os.Stat(filepath.Join(dir, tokenKeyFile))
	if err != nil {
		t.Fatalf("otel.key missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("otel.key mode = %o, want 0600", fi.Mode().Perm())
	}

	tok1 := ts1.RegisterInstance(InstanceIdentity{
		OrgID:        "org_a",
		OrgSlug:      "alpha",
		ProjectID:    "prj_1",
		EnvID:        "env_1",
		ServiceID:    "svc_1",
		DeploymentID: "dep_1",
		InstanceID:   "inst_1",
		Redact:       []string{"db-secret-xyz"},
	})
	if !strings.HasPrefix(tok1, "botel_") || len(tok1) != len("botel_")+64 {
		t.Fatalf("unexpected token format: %q", tok1)
	}

	// Valid bridge succeeds.
	id, code, err := ts1.Authenticate("berth-env_1", "Bearer "+tok1, 100)
	if err != nil || code != http.StatusOK || id.InstanceID != "inst_1" {
		t.Fatalf("valid auth failed: id=%+v code=%d err=%v", id, code, err)
	}

	// Wrong bridge must be rejected (401) even with a valid token!
	if _, code, err := ts1.Authenticate("berth-env_2", "Bearer "+tok1, 100); err == nil || code != http.StatusUnauthorized {
		t.Fatalf("cross-bridge token was not rejected: code=%d err=%v", code, err)
	}

	// Bad token rejected.
	if _, code, err := ts1.Authenticate("berth-env_1", "Bearer botel_deadbeef", 100); err == nil || code != http.StatusUnauthorized {
		t.Fatalf("bad token not rejected: code=%d err=%v", code, err)
	}

	// Reload from disk (simulating berth-agent restart) and rebuild from container labels.
	ts2, err := NewTokenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := ts2.RebuildFromContainers([]ContainerSnapshot{{
		Network: "berth-env_1",
		Labels: map[string]string{
			LabelOtelEnabled:     "1",
			"berth.org":          "org_a",
			LabelOtelOrgSlug:     "alpha",
			"berth.project":      "prj_1",
			"berth.env":          "env_1",
			"berth.service":      "svc_1",
			"berth.deployment":   "dep_1",
			"berth.instance":     "inst_1",
			"berth.redact-env":   "DB_PASS",
		},
		Env: []string{
			"DB_PASS=db-secret-xyz",
			"PORT=8080",
			"OTEL_EXPORTER_OTLP_HEADERS=authorization=Bearer " + tok1,
		},
	}})
	if n != 1 {
		t.Fatalf("rebuilt %d containers, want 1", n)
	}
	// Existing container's token works immediately without container restart!
	id2, code, err := ts2.Authenticate("berth-env_1", "Bearer "+tok1, 100)
	if err != nil || code != http.StatusOK || id2.OrgID != "org_a" {
		t.Fatalf("rebuilt auth failed: id=%+v code=%d err=%v", id2, code, err)
	}
	rm := ts2.RedactMap()["inst_1"]
	foundSecret, foundTok := false, false
	for _, v := range rm {
		if v == "db-secret-xyz" {
			foundSecret = true
		}
		if v == tok1 {
			foundTok = true
		}
	}
	if !foundSecret || !foundTok {
		t.Fatalf("rebuilt redactor missing secret (%v) or token (%v): %v", foundSecret, foundTok, rm)
	}
}

func TestTokenRateLimiting(t *testing.T) {
	ts, err := NewTokenStore("")
	if err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ts.now = func() time.Time { return fixed }

	tok := ts.RegisterInstance(InstanceIdentity{
		OrgID: "org_rl", EnvID: "env_rl", ServiceID: "svc_rl", DeploymentID: "dep_1", InstanceID: "inst_1",
	})

	// Per-instance request burst is 100; 101st request at same instant must return 429.
	for i := range instReqBurst {
		if _, code, err := ts.Authenticate("berth-env_rl", "Bearer "+tok, 10); err != nil || code != 200 {
			t.Fatalf("req %d unexpectedly failed: code=%d err=%v", i, code, err)
		}
	}
	if _, code, err := ts.Authenticate("berth-env_rl", "Bearer "+tok, 10); err == nil || code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after burst, got code=%d err=%v", code, err)
	}
	if ts.RateLimitedCount() != 1 {
		t.Fatalf("rateLimited count = %d, want 1", ts.RateLimitedCount())
	}
}

func TestEgressSSRFBlockedAndHeaderInjection(t *testing.T) {
	// 1. External targets resolving to loopback, RFC1918, cloud metadata, or DialDeny MUST be blocked.
	deny := func() ([]netguard.Rule, error) {
		return []netguard.Rule{{Prefix: netip.MustParsePrefix("203.0.113.0/24")}}, nil
	}
	relay := NewEgressRelay(deny)
	defer relay.Close()
	relay.SetConfig(&agentpb.SetOtelConfig{
		Orgs: []*agentpb.OtelOrgConfig{{
			OrgId: "org_1",
			Destinations: []*agentpb.OtelDestConfig{
				{Id: "d_loopback", TargetType: "external", Protocol: "http", Endpoint: "https://127.0.0.1:4318", Enabled: true},
				{Id: "d_rfc1918", TargetType: "external", Protocol: "http", Endpoint: "https://10.0.0.5:4318", Enabled: true},
				{Id: "d_meta", TargetType: "external", Protocol: "http", Endpoint: "https://169.254.169.254", Enabled: true},
				{Id: "d_http_ext", TargetType: "external", Protocol: "http", Endpoint: "http://example.com", Enabled: true},
				{Id: "d_grpc_priv", TargetType: "external", Protocol: "grpc", Endpoint: "https://192.168.1.10:4317", Enabled: true},
			},
		}},
	})

	h := relay.Handler()
	for _, id := range []string{"d_loopback", "d_rfc1918", "d_meta", "d_http_ext", "d_grpc_priv"} {
		req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader([]byte("payload")))
		req.Header.Set(otelwire.HeaderOrgID, "org_1")
		req.Header.Set(otelwire.HeaderDestID, id)
		req.Header.Set(otelwire.HeaderSignal, core.OTelSignalTraces)
		req.Header.Set(otelwire.HeaderEncoding, otelwire.EncodingProtobufGzip)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var er otelwire.EgressResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &er); err != nil {
			t.Fatalf("%s decode: %v", id, err)
		}
		if er.ErrorClass != "blocked" || er.Retryable {
			t.Fatalf("dest %s expected blocked & non-retryable, got %+v", id, er)
		}
	}

	// 2. Positive forwarding check over in-memory transport (attaches secret header in RAM only).
	var gotURL, gotAuth, gotCT, gotCE string
	relay.extHTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotURL = r.URL.String()
		gotAuth = r.Header.Get("X-Api-Key")
		gotCT = r.Header.Get("Content-Type")
		gotCE = r.Header.Get("Content-Encoding")
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})
	relay.SetConfig(&agentpb.SetOtelConfig{
		Orgs: []*agentpb.OtelOrgConfig{{
			OrgId: "org_1",
			Destinations: []*agentpb.OtelDestConfig{{
				Id:         "d_ok",
				TargetType: "external",
				Protocol:   "http",
				Endpoint:   "https://collector.example.com",
				Headers:    map[string]string{"X-Api-Key": "secret-ram-only"},
				Enabled:    true,
			}},
		}},
	})
	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader([]byte("gzbytes")))
	req.Header.Set(otelwire.HeaderOrgID, "org_1")
	req.Header.Set(otelwire.HeaderDestID, "d_ok")
	req.Header.Set(otelwire.HeaderSignal, core.OTelSignalTraces)
	req.Header.Set(otelwire.HeaderEncoding, otelwire.EncodingProtobufGzip)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var er otelwire.EgressResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &er)
	if er.StatusCode != 200 || er.ErrorClass != "" {
		t.Fatalf("expected 200 ok, got %+v", er)
	}
	if gotURL != "https://collector.example.com/v1/traces" || gotAuth != "secret-ram-only" || gotCT != "application/x-protobuf" || gotCE != "gzip" {
		t.Fatalf("unexpected forwarded request: url=%q auth=%q ct=%q ce=%q", gotURL, gotAuth, gotCT, gotCE)
	}
}

func TestEgressH2CAndSocketPermissions(t *testing.T) {
	// Verify EgressRelay serves multiplexed HTTP/2 (h2c) requests over a single pre-connected
	// stream (mirroring how cmd/berth-otel uses --egress-fd 4) and creates otel-egress.sock 0600.
	dir, err := os.MkdirTemp("/tmp", "otel-eg-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "otel-egress.sock")
	relay := NewEgressRelay(nil)
	relay.extHTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 202, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	relay.SetConfig(&agentpb.SetOtelConfig{
		Orgs: []*agentpb.OtelOrgConfig{{
			OrgId: "org_1",
			Destinations: []*agentpb.OtelDestConfig{{
				Id: "d1", TargetType: "external", Protocol: "http", Endpoint: "https://otlp.example.com", Enabled: true,
			}},
		}},
	})
	if err := relay.Start(sock); err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	if fi, err := os.Stat(sock); err != nil {
		t.Fatalf("egress socket missing: %v", err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("egress socket mode = %o, want 0600", fi.Mode().Perm())
	}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	go (&http2.Server{}).ServeConn(c2, &http2.ServeConnOpts{Handler: relay.Handler()})

	cc, err := (&http2.Transport{AllowHTTP: true}).NewClientConn(c1)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://egress/send", bytes.NewReader([]byte("data")))
	req.Header.Set(otelwire.HeaderOrgID, "org_1")
	req.Header.Set(otelwire.HeaderDestID, "d1")
	req.Header.Set(otelwire.HeaderSignal, core.OTelSignalMetrics)
	req.Header.Set(otelwire.HeaderEncoding, otelwire.EncodingProtobufGzip)
	resp, err := cc.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var er otelwire.EgressResponse
	if err := json.NewDecoder(resp.Body).Decode(&er); err != nil {
		t.Fatal(err)
	}
	if er.StatusCode != 202 {
		t.Fatalf("expected 202 via h2c, got %+v", er)
	}
}

func TestUplinkAckThrottleAndStatePersistence(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)

	var (
		mu   sync.Mutex
		sent []*agentpb.OtelTelemetryBatch
	)
	u := NewUplink(dir, "node_x", func(_ context.Context, m *agentpb.AgentMessage) bool {
		mu.Lock()
		sent = append(sent, m.GetOtelBatch())
		mu.Unlock()
		return true
	})
	u.now = func() time.Time { return now }

	// Enqueue two batches.
	u.EnqueueBatch(otelwire.UplinkBatch{
		REDBuckets: []otelwire.REDBucket{{OrgID: "o1", ServiceID: "s1", Operation: "GET /a", Requests: 5}},
	})
	u.EnqueueBatch(otelwire.UplinkBatch{
		REDBuckets: []otelwire.REDBucket{{OrgID: "o1", ServiceID: "s1", Operation: "GET /b", Requests: 3}},
	})

	// Flush first batch.
	if !u.FlushOne(context.Background()) {
		t.Fatal("expected first batch to flush")
	}
	mu.Lock()
	if len(sent) != 1 || sent[0].GetBatchId() != "node_x:1" {
		t.Fatalf("unexpected sent[0]: %+v", sent)
	}
	// Verify gzip payload decodes back to UplinkBatch.
	gz, err := gzip.NewReader(bytes.NewReader(sent[0].GetGzipPayload()))
	if err != nil {
		t.Fatal(err)
	}
	var dec otelwire.UplinkBatch
	if err := json.NewDecoder(gz).Decode(&dec); err != nil {
		t.Fatal(err)
	}
	_ = gz.Close()
	if len(dec.REDBuckets) != 1 || dec.REDBuckets[0].Operation != "GET /a" {
		t.Fatalf("decoded batch mismatch: %+v", dec)
	}
	mu.Unlock()

	// Backpressure rejection (accepted=false, throttle_ms=5000) keeps batch 1 queued and throttles.
	u.HandleAck(&agentpb.OtelBatchAck{BatchId: "node_x:1", Accepted: false, ThrottleMs: 5000})
	if u.FlushOne(context.Background()) {
		t.Fatal("should be throttled right after throttle_ms=5000")
	}
	now = now.Add(6 * time.Second)
	if !u.FlushOne(context.Background()) {
		t.Fatal("expected batch 1 to retry after throttle window")
	}
	// Now accept batch 1 with throttle_ms=5000.
	u.HandleAck(&agentpb.OtelBatchAck{BatchId: "node_x:1", Accepted: true, ThrottleMs: 5000})
	if u.FlushOne(context.Background()) {
		t.Fatal("should be throttled right after accepted ack with throttle_ms=5000")
	}

	// Save state while batch 2 is still unacked, then reload into a fresh Uplink (restart recovery).
	u.SaveState()
	u2 := NewUplink(dir, "node_x", func(_ context.Context, m *agentpb.AgentMessage) bool {
		mu.Lock()
		sent = append(sent, m.GetOtelBatch())
		mu.Unlock()
		return true
	})
	u2.now = func() time.Time { return now.Add(6 * time.Second) }

	bSent, _, _, queued := u2.Stats()
	if bSent != 1 || queued != 1 {
		t.Fatalf("restored stats: sent=%d queued=%d, want 1/1", bSent, queued)
	}
	if !u2.FlushOne(context.Background()) {
		t.Fatal("expected restored batch 2 to flush after restart")
	}
	mu.Lock()
	if len(sent) != 3 || sent[2].GetBatchId() != "node_x:2" {
		t.Fatalf("expected node_x:2 as 3rd send, got %+v", sent)
	}
	mu.Unlock()
}

func TestManagerBridgeHTTPAndGRPCForwarding(t *testing.T) {
	dir := t.TempDir()
	m := New(context.Background(), Config{DataDir: dir, Version: "v1.0.0", NodeID: "node_1"})
	defer m.Close()

	var (
		mu       sync.Mutex
		gotPath  string
		gotOrg   string
		gotSvc   string
		gotSpoof string
		gotBody  []byte
	)
	m.mu.Lock()
	m.pluginHTTP.Store(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotPath = r.URL.Path
			gotOrg = r.Header.Get(otelwire.HeaderOrgID)
			gotSvc = r.Header.Get(otelwire.HeaderServiceID)
			gotSpoof = r.Header.Get("X-Berth-Org")
			gotBody = b
			mu.Unlock()
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"application/x-protobuf"}},
				Body:       io.NopCloser(bytes.NewReader([]byte{0x0a, 0x00})),
			}, nil
		}),
	})
	m.mu.Unlock()

	tok := m.RegisterInstance(InstanceIdentity{
		OrgID: "org_real", EnvID: "env_1", ServiceID: "svc_real", DeploymentID: "dep_1", InstanceID: "inst_1",
	})

	// 1. Bridge HTTP forwarding strips spoofed X-Berth-* headers and injects verified ones.
	req := httptest.NewRequest(http.MethodPost, "/v1/otel/v1/traces", bytes.NewReader([]byte("pbdata")))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("X-Berth-Org", "org_spoofed")
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req, "berth-env_1")
	if rec.Code != 200 {
		t.Fatalf("ServeHTTP code=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if gotPath != "/v1/traces" || gotOrg != "org_real" || gotSvc != "svc_real" || gotSpoof != "org_real" {
		t.Fatalf("unexpected forwarded HTTP: path=%q org=%q svc=%q spoof=%q", gotPath, gotOrg, gotSvc, gotSpoof)
	}
	mu.Unlock()

	// 2. Bridge gRPC forwarding unframes 5-byte gRPC frame, posts to /grpc/traces, and reframes response.
	rawMsg := []byte("grpc-proto-bytes")
	frame := make([]byte, 5+len(rawMsg))
	frame[0] = 0
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(rawMsg)))
	copy(frame[5:], rawMsg)

	greq := httptest.NewRequest(http.MethodPost, "/opentelemetry.proto.collector.trace.v1.TraceService/Export", bytes.NewReader(frame))
	greq.Header.Set("Authorization", "Bearer "+tok)
	greq.Header.Set("Content-Type", "application/grpc")
	grec := httptest.NewRecorder()
	m.ServeGRPC(grec, greq, "berth-env_1")
	if grec.Code != 200 || grec.Header().Get("Grpc-Status") != "0" {
		t.Fatalf("ServeGRPC failed: code=%d grpc-status=%q", grec.Code, grec.Header().Get("Grpc-Status"))
	}
	mu.Lock()
	if gotPath != "/grpc/traces" || string(gotBody) != "grpc-proto-bytes" {
		t.Fatalf("unexpected forwarded gRPC: path=%q body=%q", gotPath, string(gotBody))
	}
	mu.Unlock()
	respBytes := grec.Body.Bytes()
	if len(respBytes) != 7 || respBytes[0] != 0 || binary.BigEndian.Uint32(respBytes[1:5]) != 2 {
		t.Fatalf("unexpected gRPC response framing: %x", respBytes)
	}

	// Verify buildPluginConfig NEVER leaks destination endpoint or secret headers.
	m.SetConfig(context.Background(), &agentpb.SetOtelConfig{
		Orgs: []*agentpb.OtelOrgConfig{{
			OrgId: "org_real",
			Destinations: []*agentpb.OtelDestConfig{{
				Id: "otd_1", Protocol: "http", Endpoint: "https://secret-endpoint.example.com",
				Headers: map[string]string{"Authorization": "Bearer super-secret-key"}, Enabled: true,
			}},
		}},
	})
	pcBytes, _ := json.Marshal(m.buildPluginConfig())
	if strings.Contains(string(pcBytes), "secret-endpoint") || strings.Contains(string(pcBytes), "super-secret-key") {
		t.Fatalf("PluginConfig leaked destination credentials: %s", string(pcBytes))
	}
}

func TestEgressServiceGRPCH2CStatusAndPartialSuccess(t *testing.T) {
	// Start a plaintext h2c backend server representing an in-Berth OTLP/gRPC service.
	var mode sync.Mutex
	sendMode := "partial"
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{
		Protocols: p,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			mode.Lock()
			m := sendMode
			mode.Unlock()
			w.Header().Set("Content-Type", "application/grpc")
			switch m {
			case "partial":
				// ExportTraceServiceResponse{partial_success: {rejected_spans: 3}}
				// field 1 (bytes len 2) -> field 1 (varint 3)
				pb := []byte{0x0a, 0x02, 0x08, 0x03}
				frame := make([]byte, 5+len(pb))
				binary.BigEndian.PutUint32(frame[1:5], uint32(len(pb)))
				copy(frame[5:], pb)
				w.Header().Set("Trailer", "Grpc-Status")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(frame)
				w.Header().Set("Grpc-Status", "0")
			case "missing_status":
				// HTTP 200 with NO Grpc-Status header or trailer.
				w.WriteHeader(http.StatusOK)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	relay := NewEgressRelay(nil)
	defer relay.Close()
	relay.SetConfig(&agentpb.SetOtelConfig{
		Orgs: []*agentpb.OtelOrgConfig{{
			OrgId: "org_1",
			Destinations: []*agentpb.OtelDestConfig{{
				Id:         "d_svc_grpc",
				TargetType: core.OTelTargetService,
				Protocol:   core.OTelProtocolGRPC,
				Endpoint:   "http://" + ln.Addr().String(),
				Enabled:    true,
			}},
		}},
	})

	// Also exercise real Unix socket + DialFile + stdlib h2c server (Start).
	dir, err := os.MkdirTemp("/tmp", "otel-eg-h2c-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := relay.Start(filepath.Join(dir, "otel-egress.sock")); err != nil {
		t.Fatal(err)
	}
	df, err := relay.DialFile()
	if err != nil {
		t.Fatal(err)
	}
	fc, err := net.FileConn(df)
	_ = df.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()
	cc, err := (&http2.Transport{AllowHTTP: true}).NewClientConn(fc)
	if err != nil {
		t.Fatal(err)
	}

	callRelay := func() otelwire.EgressResponse {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://egress/send", bytes.NewReader([]byte{0, 0, 0, 0, 0}))
		req.Header.Set(otelwire.HeaderOrgID, "org_1")
		req.Header.Set(otelwire.HeaderDestID, "d_svc_grpc")
		req.Header.Set(otelwire.HeaderSignal, core.OTelSignalTraces)
		req.Header.Set(otelwire.HeaderEncoding, otelwire.EncodingGRPCFrame)
		resp, err := cc.RoundTrip(req)
		if err != nil {
			t.Fatalf("relay h2c call failed: %v", err)
		}
		defer resp.Body.Close()
		var er otelwire.EgressResponse
		if err := json.NewDecoder(resp.Body).Decode(&er); err != nil {
			t.Fatalf("decode relay response: %v", err)
		}
		return er
	}

	// 1. Plaintext h2c service gRPC succeeds and extracts partial_success.rejected_spans=3.
	er := callRelay()
	if er.StatusCode != 200 || er.ErrorClass != "" || er.RejectedCount != 3 {
		t.Fatalf("expected 200 with rejected_count=3 over h2c, got %+v", er)
	}

	// 2. Missing Grpc-Status MUST be rejected as non-2xx / unavailable (retryable).
	mode.Lock()
	sendMode = "missing_status"
	mode.Unlock()
	er = callRelay()
	if er.StatusCode < 500 || er.ErrorClass != "unavailable" || !er.Retryable {
		t.Fatalf("missing Grpc-Status must fail as unavailable/retryable, got %+v", er)
	}
}

func TestManagerSyncRedactorGRPCPortRUMAndEdgeTracing(t *testing.T) {
	dir := t.TempDir()
	var (
		edgeMu  sync.Mutex
		edgeLog []string
	)
	m := New(context.Background(), Config{
		DataDir:        dir,
		Version:        "v1.0.0",
		NodeID:         "node_1",
		GRPCPort:       -1, // explicitly disabled on this node
		EdgeListenAddr: "127.0.0.1:0",
	})
	defer m.Close()
	m.SetOnEdgeTracing(func(ep string) {
		edgeMu.Lock()
		edgeLog = append(edgeLog, ep)
		edgeMu.Unlock()
	})

	var (
		mu          sync.Mutex
		pushedCfgs  []otelwire.PluginConfig
		gotRUMKind  string
		grpcRespSt  = 200
	)
	m.mu.Lock()
	m.status = core.OTelPluginStatus{State: "running", Version: "v1.0.0"}
	m.desired = &agentpb.SetOtelPlugin{Enabled: true, GrpcPort: 7302}
	m.pluginHTTP.Store(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			defer mu.Unlock()
			switch r.URL.Path {
			case "/config":
				var pc otelwire.PluginConfig
				if err := json.Unmarshal(b, &pc); err == nil {
					pushedCfgs = append(pushedCfgs, pc)
				}
				return &http.Response{StatusCode: 204, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			case "/v1/traces":
				gotRUMKind = r.Header.Get(otelwire.HeaderEnvKind)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			case "/grpc/traces":
				return &http.Response{StatusCode: grpcRespSt, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			default:
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		}),
	})
	m.mu.Unlock()

	// 1. RegisterInstance MUST push /config synchronously before returning!
	tok := m.RegisterInstance(InstanceIdentity{
		OrgID: "org_1", EnvID: "env_1", ServiceID: "svc_1", DeploymentID: "dep_1", InstanceID: "inst_sync",
	})
	mu.Lock()
	if len(pushedCfgs) == 0 {
		mu.Unlock()
		t.Fatal("RegisterInstance did not synchronously push /config before returning")
	}
	lastCfg := pushedCfgs[len(pushedCfgs)-1]
	mu.Unlock()
	if _, ok := lastCfg.RedactByInst["inst_sync"]; !ok {
		t.Fatalf("pushed PluginConfig missing RedactByInst[inst_sync]: %+v", lastCfg.RedactByInst)
	}

	// 2. Status().GRPCPort MUST remain 0 when cfg.GRPCPort <= 0 (never overwritten by desired.GrpcPort).
	if st := m.Status(); st.GRPCPort != 0 {
		t.Fatalf("Status().GRPCPort = %d, want 0 when disabled in node config", st.GRPCPort)
	}

	// 3. IngestRUM propagates EnvironmentKind into X-Berth-Env-Kind header.
	code, _, _, err := m.IngestRUM(context.Background(), &core.OTelRUMProfile{
		OrgID:           "org_1",
		ProjectID:       "prj_1",
		EnvironmentID:   "env_prev",
		Environment:     "pr-42",
		EnvironmentKind: string(core.EnvPreview),
		ServiceID:       "svc_web",
		ServiceName:     "web",
	}, "application/json", "", []byte(`{}`))
	if err != nil || code != 200 {
		t.Fatalf("IngestRUM failed: code=%d err=%v", code, err)
	}
	mu.Lock()
	kind := gotRUMKind
	mu.Unlock()
	if kind != string(core.EnvPreview) {
		t.Fatalf("IngestRUM EnvKind = %q, want %q", kind, core.EnvPreview)
	}

	// 4. ServeGRPC maps HTTP 403 from berth-otel (disabled service policy) to gRPC status 7.
	mu.Lock()
	grpcRespSt = http.StatusForbidden
	mu.Unlock()
	greq := httptest.NewRequest(http.MethodPost, "/opentelemetry.proto.collector.trace.v1.TraceService/Export", bytes.NewReader([]byte{0, 0, 0, 0, 0}))
	greq.Header.Set("Authorization", "Bearer "+tok)
	grec := httptest.NewRecorder()
	m.ServeGRPC(grec, greq, "berth-env_1")
	if got := grec.Header().Get("Grpc-Status"); got != "7" {
		t.Fatalf("ServeGRPC HTTP 403 mapped to Grpc-Status=%q, want 7", got)
	}

	// 5. SetConfig with EdgeRoutes starts edge listener, fires OnEdgeTracing, and maps EnvironmentKind.
	if err := m.SetConfig(context.Background(), &agentpb.SetOtelConfig{
		EdgeRoutes: []*agentpb.OtelEdgeRoute{{
			Router:          "r1@file",
			OrgId:           "org_1",
			EnvironmentId:   "env_prev",
			EnvironmentKind: string(core.EnvPreview),
			ServiceId:       "svc_web",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	pc := m.buildPluginConfig()
	if len(pc.EdgeRoutes) != 1 || pc.EdgeRoutes[0].EnvironmentKind != string(core.EnvPreview) {
		t.Fatalf("EdgeRoute EnvironmentKind not mapped: %+v", pc.EdgeRoutes)
	}
	edgeMu.Lock()
	if len(edgeLog) == 0 || !strings.HasSuffix(edgeLog[len(edgeLog)-1], "/v1/traces") {
		edgeMu.Unlock()
		t.Fatalf("OnEdgeTracing not called on start: %v", edgeLog)
	}
	edgeMu.Unlock()

	// Clearing EdgeRoutes stops listener and fires OnEdgeTracing("").
	if err := m.SetConfig(context.Background(), &agentpb.SetOtelConfig{}); err != nil {
		t.Fatal(err)
	}
	edgeMu.Lock()
	if len(edgeLog) < 2 || edgeLog[len(edgeLog)-1] != "" {
		edgeMu.Unlock()
		t.Fatalf("OnEdgeTracing not called with empty string on stop: %v", edgeLog)
	}
	edgeMu.Unlock()
}

func TestUplinkConcurrentRacesEvictInflightAndSplitting(t *testing.T) {
	dir := t.TempDir()
	u := NewUplink(dir, "node_r", func(_ context.Context, _ *agentpb.AgentMessage) bool { return true })

	// 1. Race check: concurrent SetSender, FlushOne, HandleAck, SaveState.
	u.EnqueueBatch(otelwire.UplinkBatch{
		REDBuckets: []otelwire.REDBucket{{OrgID: "o1", ServiceID: "s1", Operation: "GET /x", Requests: 1}},
	})
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for range 50 {
			u.mu.Lock()
			u.send = func(_ context.Context, _ *agentpb.AgentMessage) bool { return true }
			u.mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			u.FlushOne(context.Background())
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			u.HandleAck(&agentpb.OtelBatchAck{BatchId: "node_r:1", Accepted: false, ThrottleMs: 1})
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			u.SaveState()
		}
	}()
	wg.Wait()

	// 2. Evicting sole in-flight batch MUST clear inflightID so the next batch can flush immediately.
	u2 := NewUplink("", "node_e", func(_ context.Context, _ *agentpb.AgentMessage) bool { return true })
	u2.mu.Lock()
	u2.queue = []*queuedBatch{{
		BatchID:     "node_e:1",
		NodeID:      "node_e",
		GzipPayload: bytes.Repeat([]byte("a"), maxUplinkQueueBytes-10),
		Priority:    1,
	}}
	u2.queueBytes = maxUplinkQueueBytes - 10
	u2.inflightID = "node_e:1"
	u2.inflightAt = time.Now()
	if !u2.evictOneLocked(2) {
		u2.mu.Unlock()
		t.Fatal("expected sole lower-priority inflight batch to be evicted")
	}
	gotInflight := u2.inflightID
	u2.mu.Unlock()
	if gotInflight != "" {
		t.Fatalf("inflightID = %q after evicting inflight batch, want empty", gotInflight)
	}

	// 3. Oversized single trace increments dropped counter cleanly; multi-trace batch splits linearly.
	u3 := NewUplink("", "node_s", nil)
	// Generate a single trace that compresses to > 1 KiB and split with maxBytes=512.
	incompressible := make([]byte, 4096)
	for i := range incompressible {
		incompressible[i] = byte((i*73 + 19) ^ (i >> 3))
	}
	bigTB := otelwire.TraceBundle{
		TraceID:      "00000000000000000000000000000001",
		RootSpanName: string(bytes.Map(func(r rune) rune { return 'a' + (r % 26) }, incompressible)),
	}
	parts, dropped := splitAndCompressBatch(otelwire.UplinkBatch{
		Version: 1,
		NodeID:  "node_s",
		Traces:  []otelwire.TraceBundle{bigTB},
	}, 256)
	if len(parts) != 0 || dropped != 1 {
		t.Fatalf("oversized single trace: parts=%d dropped=%d, want 0/1", len(parts), dropped)
	}

	// Many traces with distinct content split cleanly into multiple <= 2 KiB parts without O(N^2) blowup.
	traces := make([]otelwire.TraceBundle, 120)
	var state uint64 = 0x123456789abcdef
	for i := range traces {
		buf := make([]byte, 128)
		for j := range buf {
			state = state*6364136223846793005 + 1442695040888963407
			buf[j] = 'a' + byte((state>>33)%26)
		}
		traces[i] = otelwire.TraceBundle{
			TraceID:      "00000000000000000000000000000001",
			RootSpanName: string(buf),
			Status:       "ok",
		}
	}
	parts, dropped = splitAndCompressBatch(otelwire.UplinkBatch{
		Version: 1,
		NodeID:  "node_s",
		Traces:  traces,
	}, 2048)
	if dropped != 0 || len(parts) < 2 {
		t.Fatalf("expected multi-part split with 0 drops, got parts=%d dropped=%d", len(parts), dropped)
	}
	for i, p := range parts {
		if len(p.payload) > 2048 {
			t.Fatalf("part %d size %d > 2048", i, len(p.payload))
		}
	}
	_ = u3
}
