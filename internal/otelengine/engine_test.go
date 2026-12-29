package otelengine

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

func strKV(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func intKV(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

func makeID(n byte, size int) []byte {
	b := make([]byte, size)
	b[size-1] = n
	if n == 0 {
		b[0] = 1
	}
	return b
}

func setStdHeaders(req *http.Request) {
	req.Header.Set(otelwire.HeaderOrgID, "org_1")
	req.Header.Set(otelwire.HeaderOrgSlug, "acme")
	req.Header.Set(otelwire.HeaderProjectID, "prj_1")
	req.Header.Set(otelwire.HeaderProjectSlug, "shop")
	req.Header.Set(otelwire.HeaderEnvID, "env_1")
	req.Header.Set(otelwire.HeaderEnvName, "production")
	req.Header.Set(otelwire.HeaderEnvKind, "production")
	req.Header.Set(otelwire.HeaderServiceID, "svc_1")
	req.Header.Set(otelwire.HeaderServiceSlug, "api")
	req.Header.Set(otelwire.HeaderServiceName, "shop-api")
	req.Header.Set(otelwire.HeaderDeploymentID, "dep_1")
	req.Header.Set(otelwire.HeaderInstanceID, "inst_1")
	req.Header.Set(otelwire.HeaderNodeID, "node_1")
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestHealthAndIngestFormats(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC)
	eng := New(context.Background(), Config{Version: "v1.2.3", Now: func() time.Time { return now }})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID:       "node_1",
		RedactByInst: map[string][]string{"inst_1": {}},
	})
	h := eng.Handler()

	// Health check.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"v1.2.3"`) {
		t.Fatalf("health: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Protobuf traces.
	traceReq := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           makeID(1, 16),
					SpanId:            makeID(1, 8),
					Name:              "GET /items",
					Kind:              tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(now.UnixNano()),
					EndTimeUnixNano:   uint64(now.Add(25 * time.Millisecond).UnixNano()),
					Attributes: []*commonpb.KeyValue{
						strKV("http.request.method", "GET"),
						strKV("http.route", "/items"),
						intKV("http.response.status_code", 200),
					},
				}},
			}},
		}},
	}
	rawPB, err := proto.Marshal(traceReq)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(rawPB))
	req.Header.Set("Content-Type", "application/x-protobuf")
	setStdHeaders(req)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/x-protobuf" {
		t.Fatalf("pb traces: code=%d ct=%s body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}

	// JSON + gzip traces using OTLP/JSON hex traceId/spanId.
	jsonPayload := fmt.Sprintf(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"00000000000000000000000000000002","spanId":"0000000000000002","name":"POST /pay","kind":2,"startTimeUnixNano":"%d","endTimeUnixNano":"%d","status":{"code":2,"message":"boom"}}]}]}]}`,
		now.UnixNano(), now.Add(50*time.Millisecond).UnixNano())
	req = httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(gzipBytes(t, []byte(jsonPayload))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	setStdHeaders(req)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("json+gzip traces: code=%d ct=%s body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}

	// gRPC bridge endpoint (raw protobuf).
	req = httptest.NewRequest(http.MethodPost, "/grpc/traces", bytes.NewReader(rawPB))
	req.Header.Set("Content-Type", "application/x-protobuf")
	setStdHeaders(req)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("grpc traces: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Drain and verify hex traceId from OTLP/JSON was decoded cleanly and error trace retained.
	batch := eng.DrainBatch(1 << 20)
	if len(batch.REDBuckets) != 2 {
		t.Fatalf("expected 2 RED buckets, got %d: %+v", len(batch.REDBuckets), batch.REDBuckets)
	}
	foundErr := false
	for _, tb := range batch.Traces {
		if tb.TraceID == "00000000000000000000000000000002" && tb.Status == "error" {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("expected error trace from OTLP/JSON hex payload, got %+v", batch.Traces)
	}

	// Second drain must be empty (atomic drain).
	batch2 := eng.DrainBatch(1 << 20)
	if len(batch2.REDBuckets) != 0 || len(batch2.Traces) != 0 {
		t.Fatalf("second drain not empty: %+v", batch2)
	}
}

func TestGzipBombRejected413(t *testing.T) {
	eng := New(context.Background(), Config{Version: "v1"})
	defer eng.Close()
	h := eng.Handler()

	// Compress 1.5 MiB of zeros (tiny compressed, > 1 MiB decompressed).
	bomb := gzipBytes(t, bytes.Repeat([]byte("A"), (1<<20)+512*1024))
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(bomb))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	setStdHeaders(req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for gzip bomb, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDepthAndItemLimits400(t *testing.T) {
	eng := New(context.Background(), Config{Version: "v1"})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID:       "node_1",
		RedactByInst: map[string][]string{"inst_1": {}},
	})
	h := eng.Handler()

	// Build nested AnyValue depth = 9 (> 8).
	val := &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "leaf"}}
	for range 9 {
		val = &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{val}}}}
	}
	deepReq := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:    makeID(1, 16),
					SpanId:     makeID(1, 8),
					Name:       "deep",
					Attributes: []*commonpb.KeyValue{{Key: "nested", Value: val}},
				}},
			}},
		}},
	}
	b, _ := proto.Marshal(deepReq)
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for depth > 8, got %d", rec.Code)
	}

	// Build 2049 spans (> 2048).
	spans := make([]*tracepb.Span, maxRequestItems+1)
	for i := range spans {
		spans[i] = &tracepb.Span{TraceId: makeID(1, 16), SpanId: makeID(byte(i%250+1), 8), Name: "s"}
	}
	manyReq := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}},
	}
	b, _ = proto.Marshal(manyReq)
	req = httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >2048 items, got %d", rec.Code)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newHandlerClient(h http.HandlerFunc) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}
}

func TestAttributeLockAndRecursiveRedactionAcrossSignals(t *testing.T) {
	secret := "super-secret-db-pass-999"
	secretB64 := base64.StdEncoding.EncodeToString([]byte(secret))
	bigVal := strings.Repeat("x", maxAttrBytes+500)

	var (
		mu       sync.Mutex
		captured = map[string][]byte{}
	)
	egressClient := newHandlerClient(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Errorf("egress gzip: %v", err)
			w.WriteHeader(500)
			return
		}
		raw, _ := io.ReadAll(gz)
		_ = gz.Close()
		mu.Lock()
		captured[r.Header.Get(otelwire.HeaderSignal)] = raw
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{StatusCode: 200})
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng := New(ctx, Config{
		Version:       "v1",
		EgressClient:  egressClient,
		EgressURL:     "http://egress/send",
		FlushInterval: 25 * time.Millisecond,
	})
	defer eng.Close()

	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "node_1",
		Orgs: []otelwire.OrgConfig{{
			OrgID:   "org_1",
			OrgSlug: "acme",
			Destinations: []otelwire.DestConfig{{
				ID:       "otd_1",
				Protocol: core.OTelProtocolHTTP,
				Signals:  []string{"traces", "metrics", "logs"},
				Enabled:  true,
			}},
			Services: []otelwire.ServicePolicy{{
				ServiceID:        "svc_1",
				EnvironmentID:    "env_1",
				ServiceName:      "locked-svc",
				StoreNormalRatio: 1.0,
				Enabled:          true,
			}},
		}},
		RedactByInst: map[string][]string{
			"inst_1": {secret},
		},
	})
	h := eng.Handler()

	// 1. Trace with spoofed berth.org + secrets in resource, span name, attrs, events, status, links + oversized attr.
	tReq := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
				strKV("berth.org", "spoofed_org"),
				strKV("berth.service", "spoofed_svc"),
				strKV("service.name", "spoofed-name"),
				strKV("custom.res", "leak="+secret),
			}},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId: makeID(7, 16),
					SpanId:  makeID(7, 8),
					Name:    "query " + secret,
					Kind:    tracepb.Span_SPAN_KIND_SERVER,
					Status:  &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "err " + secretB64},
					Attributes: []*commonpb.KeyValue{
						strKV("db.statement", "SELECT "+secret),
						strKV("huge", bigVal),
					},
					Events: []*tracepb.Span_Event{{
						Name:       "exception " + secret,
						Attributes: []*commonpb.KeyValue{strKV("exception.message", "pw="+secret)},
					}},
					Links: []*tracepb.Span_Link{{
						TraceId:    makeID(8, 16),
						SpanId:     makeID(8, 8),
						Attributes: []*commonpb.KeyValue{strKV("link.tok", secret)},
					}},
				}},
			}},
		}},
	}
	b, _ := proto.Marshal(tReq)
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("traces failed: %d", rec.Code)
	}

	// 2. Log with secret in body and attributes.
	lReq := &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strKV("berth.org", "evil")}},
			ScopeLogs: []*logspb.ScopeLogs{{
				LogRecords: []*logspb.LogRecord{{
					Body:       &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "log body " + secret}},
					Attributes: []*commonpb.KeyValue{strKV("hdr", "Bearer "+secretB64)},
				}},
			}},
		}},
	}
	b, _ = proto.Marshal(lReq)
	req = httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(b))
	setStdHeaders(req)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("logs failed: %d", rec.Code)
	}

	// 3. Metric with secret in description, datapoint attribute, exemplar.
	mReq := &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{
			ScopeMetrics: []*metricspb.ScopeMetrics{{
				Metrics: []*metricspb.Metric{{
					Name:        "req_count",
					Description: "desc " + secret,
					Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
						DataPoints: []*metricspb.NumberDataPoint{{
							Attributes: []*commonpb.KeyValue{strKV("user", secret)},
							Exemplars: []*metricspb.Exemplar{{
								FilteredAttributes: []*commonpb.KeyValue{strKV("ex", secretB64)},
							}},
						}},
					}},
				}},
			}},
		}},
	}
	b, _ = proto.Marshal(mReq)
	req = httptest.NewRequest(http.MethodPost, "/v1/metrics", bytes.NewReader(b))
	setStdHeaders(req)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("metrics failed: %d", rec.Code)
	}

	// Wait for egress flush of all 3 signals.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(captured)
		mu.Unlock()
		if n == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("expected 3 egress signals, got %d", len(captured))
	}

	for sig, raw := range captured {
		if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte(secretB64)) {
			t.Fatalf("signal %s leaked secret or base64 variant!", sig)
		}
		if bytes.Contains(raw, []byte("spoofed_org")) || bytes.Contains(raw, []byte("spoofed_svc")) || bytes.Contains(raw, []byte("spoofed-name")) {
			t.Fatalf("signal %s did not lock spoofed resource attributes!", sig)
		}
	}

	var gotT coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(captured["traces"], &gotT); err != nil {
		t.Fatal(err)
	}
	resAttrs := gotT.ResourceSpans[0].Resource.Attributes
	if attrString(resAttrs, "berth.org") != "org_1" || attrString(resAttrs, "berth.service") != "svc_1" || attrString(resAttrs, "service.name") != "locked-svc" || attrString(resAttrs, "service.instance.id") != "inst_1" {
		t.Fatalf("resource attributes not properly locked: %v", resAttrs)
	}
	sp := gotT.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if attrString(sp.Attributes, "berth.truncated") != "true" {
		t.Fatalf("expected berth.truncated=true for oversized attribute")
	}
	if len(attrString(sp.Attributes, "huge")) != maxAttrBytes {
		t.Fatalf("expected huge attr truncated to %d, got %d", maxAttrBytes, len(attrString(sp.Attributes, "huge")))
	}
}

func TestRED40BucketsAndOverflow(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 3, 15, 0, time.UTC)
	eng := New(context.Background(), Config{Version: "v1", Now: func() time.Time { return now }})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID:       "node_1",
		RedactByInst: map[string][]string{"inst_1": {}},
	})
	h := eng.Handler()

	// Ingest 205 distinct operations in one minute: first 200 keep distinct keys, last 5 map to __other__.
	spans := make([]*tracepb.Span, 0, 205)
	for i := range 205 {
		dur := time.Duration(i+1) * time.Millisecond
		status := &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK}
		if i == 0 {
			status.Code = tracepb.Status_STATUS_CODE_ERROR
		}
		spans = append(spans, &tracepb.Span{
			TraceId:           makeID(byte(i%200+1), 16),
			SpanId:            makeID(byte(i%200+1), 8),
			Name:              fmt.Sprintf("op-%03d", i),
			Kind:              tracepb.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: uint64(now.UnixNano()),
			EndTimeUnixNano:   uint64(now.Add(dur).UnixNano()),
			Status:            status,
		})
	}
	b, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("ingest failed: %d", rec.Code)
	}

	batch := eng.DrainBatch(4 << 20)
	if len(batch.REDBuckets) != maxOpsPerSvcMin+1 {
		t.Fatalf("expected %d buckets (200 + __other__), got %d", maxOpsPerSvcMin+1, len(batch.REDBuckets))
	}
	var other *otelwire.REDBucket
	var op0 *otelwire.REDBucket
	for i := range batch.REDBuckets {
		bk := &batch.REDBuckets[i]
		if len(bk.Hist) != otelwire.NumHistBuckets {
			t.Fatalf("hist length = %d, want %d", len(bk.Hist), otelwire.NumHistBuckets)
		}
		if bk.Operation == overflowOpName {
			other = bk
		}
		if bk.Operation == "op-000" {
			op0 = bk
		}
	}
	if other == nil || other.Requests != 5 {
		t.Fatalf("expected __other__ with 5 requests, got %+v", other)
	}
	if op0 == nil || op0.Requests != 1 || op0.Errors != 1 || op0.DurationMaxUS != 1000 {
		t.Fatalf("unexpected op-000 bucket: %+v", op0)
	}
	wantIdx := otelwire.HistBucketIndex(1000)
	if op0.Hist[wantIdx] != 1 {
		t.Fatalf("expected hist[%d]==1, got %v", wantIdx, op0.Hist)
	}
}

func TestSmartTraceRetentionAndTrimming(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	eng := New(context.Background(), Config{Version: "v1", Now: func() time.Time { return now }})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "n1",
		Orgs: []otelwire.OrgConfig{{
			OrgID:   "org_1",
			OrgSlug: "acme",
			Services: []otelwire.ServicePolicy{{
				ServiceID:        "svc_1",
				EnvironmentID:    "env_1",
				SlowThresholdMS:  500,
				StoreNormalRatio: 0.0, // reject all fast normal traces
				Enabled:          true,
			}},
		}},
		RedactByInst: map[string][]string{"inst_1": {}},
	})
	h := eng.Handler()

	// 1. Fast normal trace -> should NOT be retained when StoreNormalRatio=0.0.
	// 2. Slow trace (600ms) -> 100% retained.
	// 3. Error trace with 80 spans + huge attrs + huge exception stack -> retained & trimmed to 64 spans, <=4KiB attrs, <=2KiB events.
	errTraceID := makeID(0xee, 16)
	rootSpanID := makeID(1, 8)
	errSpans := make([]*tracepb.Span, 0, 80)
	var manyAttrs []*commonpb.KeyValue
	for i := range 30 {
		manyAttrs = append(manyAttrs, strKV(fmt.Sprintf("custom.k%02d", i), strings.Repeat("v", 300)))
	}
	manyAttrs = append(manyAttrs, strKV("http.route", "/checkout"))
	errSpans = append(errSpans, &tracepb.Span{
		TraceId:           errTraceID,
		SpanId:            rootSpanID,
		Name:              "root",
		Kind:              tracepb.Span_SPAN_KIND_SERVER,
		StartTimeUnixNano: uint64(now.UnixNano()),
		EndTimeUnixNano:   uint64(now.Add(100 * time.Millisecond).UnixNano()),
		Attributes:        manyAttrs,
		Events: []*tracepb.Span_Event{{
			Name: "exception",
			Attributes: []*commonpb.KeyValue{
				strKV("exception.type", "RuntimeError"),
				strKV("exception.message", "db deadlock"),
				strKV("exception.stacktrace", strings.Repeat("frame()\n", 600)),
			},
		}},
	})
	for i := 2; i <= 80; i++ {
		st := &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK}
		dur := time.Duration(i) * time.Millisecond
		if i == 10 {
			st = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "child fail"}
			dur = 1 * time.Millisecond
		}
		errSpans = append(errSpans, &tracepb.Span{
			TraceId:           errTraceID,
			SpanId:            makeID(byte(i), 8),
			ParentSpanId:      rootSpanID,
			Name:              fmt.Sprintf("child-%d", i),
			Kind:              tracepb.Span_SPAN_KIND_INTERNAL,
			StartTimeUnixNano: uint64(now.Add(time.Duration(i) * time.Millisecond).UnixNano()),
			EndTimeUnixNano:   uint64(now.Add(time.Duration(i)*time.Millisecond + dur).UnixNano()),
			Status:            st,
		})
	}

	allSpans := append([]*tracepb.Span{
		{
			TraceId:           makeID(0xaa, 16),
			SpanId:            makeID(1, 8),
			Name:              "fast-ok",
			Kind:              tracepb.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: uint64(now.UnixNano()),
			EndTimeUnixNano:   uint64(now.Add(10 * time.Millisecond).UnixNano()),
		},
		{
			TraceId:           makeID(0xbb, 16),
			SpanId:            makeID(1, 8),
			Name:              "slow-ok",
			Kind:              tracepb.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: uint64(now.UnixNano()),
			EndTimeUnixNano:   uint64(now.Add(600 * time.Millisecond).UnixNano()),
		},
	}, errSpans...)

	b, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: allSpans}}}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("ingest failed: %d", rec.Code)
	}

	batch := eng.DrainBatch(4 << 20)
	if len(batch.Traces) != 2 {
		t.Fatalf("expected 2 retained traces (slow + error), got %d", len(batch.Traces))
	}
	var errBundle *otelwire.TraceBundle
	for i := range batch.Traces {
		if batch.Traces[i].TraceID == hex.EncodeToString(errTraceID) {
			errBundle = &batch.Traces[i]
		}
	}
	if errBundle == nil {
		t.Fatalf("error trace not retained")
	}
	if errBundle.SpanCount != 80 {
		t.Fatalf("expected original SpanCount=80, got %d", errBundle.SpanCount)
	}
	if len(errBundle.Spans) != maxSpansPerTrace {
		t.Fatalf("expected trimmed spans=%d, got %d", maxSpansPerTrace, len(errBundle.Spans))
	}
	foundRoot, foundErrChild := false, false
	for _, s := range errBundle.Spans {
		if s.ParentSpanID == "" {
			foundRoot = true
			ab, _ := json.Marshal(s.Attributes)
			if len(ab) > maxSpanAttrsBytes {
				t.Fatalf("root span attrs %d > %d", len(ab), maxSpanAttrsBytes)
			}
			if s.Attributes["http.route"] != "/checkout" {
				t.Fatalf("priority attribute http.route dropped")
			}
			eb, _ := json.Marshal(s.Events)
			if len(eb) > maxSpanEventsBytes {
				t.Fatalf("root span events %d > %d", len(eb), maxSpanEventsBytes)
			}
		}
		if s.Name == "child-10" && s.Status == "error" {
			foundErrChild = true
		}
	}
	if !foundRoot || !foundErrChild {
		t.Fatalf("trimmed trace missing root (%v) or error child (%v)", foundRoot, foundErrChild)
	}
}

func TestEgressGRPCFrameRetryAndDropOnCap(t *testing.T) {
	var attempts atomic.Int32
	var gotFrame []byte
	var mu sync.Mutex

	egressClient := newHandlerClient(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get(otelwire.HeaderEncoding) != otelwire.EncodingGRPCFrame {
			t.Errorf("expected grpc-frame encoding, got %q", r.Header.Get(otelwire.HeaderEncoding))
		}
		if n == 1 {
			_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{
				StatusCode: 503, ErrorClass: "unavailable", Retryable: true,
			})
			return
		}
		mu.Lock()
		gotFrame = body
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{StatusCode: 200})
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng := New(ctx, Config{
		Version:             "v1",
		EgressClient:        egressClient,
		EgressURL:           "http://egress/send",
		FlushInterval:       20 * time.Millisecond,
		BackoffBase:         10 * time.Millisecond,
		BackoffMax:          50 * time.Millisecond,
		MaxEgressQueueBytes: 1024, // small cap to test drop-and-count
	})
	defer eng.Close()

	// Verify egress worker channel holds pointers only.
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "n1",
		Orgs: []otelwire.OrgConfig{{
			OrgID: "org_1",
			Destinations: []otelwire.DestConfig{{
				ID:       "otd_grpc",
				Protocol: core.OTelProtocolGRPC,
				Signals:  []string{"traces"},
				Enabled:  true,
			}},
		}},
		RedactByInst: map[string][]string{"inst_1": {}},
	})
	eng.egress.mu.RLock()
	for _, w := range eng.egress.workers {
		if k := reflect.TypeOf(w.ch).Elem().Kind(); k != reflect.Pointer {
			t.Fatalf("egress worker channel element kind = %v, want pointer", k)
		}
	}
	eng.egress.mu.RUnlock()

	h := eng.Handler()
	// Small span fits under 512B cap and retries 503 -> 200.
	small := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{TraceId: makeID(1, 16), SpanId: makeID(1, 8), Name: "ok"}},
		}}}},
	}
	b, _ := proto.Marshal(small)
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	h.ServeHTTP(httptest.NewRecorder(), req)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := len(gotFrame) > 0
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected retry after 503, attempts=%d", attempts.Load())
	}
	mu.Lock()
	frame := gotFrame
	mu.Unlock()
	if len(frame) < 5 || frame[0] != 0 {
		t.Fatalf("invalid gRPC frame header: %x", frame[:min(len(frame), 5)])
	}
	msgLen := binary.BigEndian.Uint32(frame[1:5])
	if int(msgLen) != len(frame)-5 {
		t.Fatalf("gRPC frame length mismatch: header=%d actual=%d", msgLen, len(frame)-5)
	}

	// Oversized span > MaxEgressQueueBytes (512B) must drop-and-count immediately.
	big := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{
				TraceId:    makeID(2, 16),
				SpanId:     makeID(2, 8),
				Name:       "big",
				Attributes: []*commonpb.KeyValue{strKV("pad", strings.Repeat("z", 1000))},
			}},
		}}}},
	}
	b, _ = proto.Marshal(big)
	req = httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	h.ServeHTTP(httptest.NewRecorder(), req)

	st := eng.Status()
	ds := st.Destinations["otd_grpc"]
	if ds.TracesSent < 1 || ds.Dropped < 1 {
		t.Fatalf("expected traces_sent>=1 and dropped>=1, got %+v", ds)
	}
}

func TestEdgeRouterDemuxAndHeaderStripping(t *testing.T) {
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	eng := New(context.Background(), Config{Version: "v1", Now: func() time.Time { return now }})
	defer eng.Close()

	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "node_ingress",
		Orgs: []otelwire.OrgConfig{{
			OrgID:   "org_a",
			OrgSlug: "alpha",
			Services: []otelwire.ServicePolicy{{
				ServiceID:        "svc_web",
				EnvironmentID:    "env_prod",
				StoreNormalRatio: 1.0,
				Enabled:          true,
			}},
		}},
		EdgeRoutes: []otelwire.EdgeRoute{{
			Router:          "r-dom1@file",
			OrgID:           "org_a",
			OrgSlug:         "alpha",
			ProjectID:       "prj_a",
			ProjectSlug:     "web",
			EnvironmentID:   "env_prod",
			EnvironmentName: "production",
			ServiceID:       "svc_web",
			ServiceName:     "frontend",
		}},
	})

	edgeReq := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{
					{
						TraceId:           makeID(0x11, 16),
						SpanId:            makeID(0x11, 8),
						Name:              "GET /home",
						Kind:              tracepb.Span_SPAN_KIND_SERVER,
						StartTimeUnixNano: uint64(now.UnixNano()),
						EndTimeUnixNano:   uint64(now.Add(20 * time.Millisecond).UnixNano()),
						Attributes: []*commonpb.KeyValue{
							strKV("traefik.router.name", "r-dom1@file"),
							strKV("http.request.method", "GET"),
							strKV("http.route", "/home"),
							strKV("http.request.header.authorization", "Bearer top-secret"),
							strKV("http.request.header.cookie", "session=xyz"),
							strKV("http.response.header.set-cookie", "sid=abc"),
						},
					},
					{
						TraceId:           makeID(0x22, 16),
						SpanId:            makeID(0x22, 8),
						Name:              "unmatched",
						Kind:              tracepb.Span_SPAN_KIND_SERVER,
						StartTimeUnixNano: uint64(now.UnixNano()),
						EndTimeUnixNano:   uint64(now.Add(10 * time.Millisecond).UnixNano()),
						Attributes: []*commonpb.KeyValue{
							strKV("traefik.router.name", "r-unknown@file"),
						},
					},
				},
			}},
		}},
	}
	b, _ := protojson.Marshal(edgeReq)
	req := httptest.NewRequest(http.MethodPost, "/edge/v1/traces", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	eng.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("edge traces code=%d body=%s", rec.Code, rec.Body.String())
	}

	batch := eng.DrainBatch(1 << 20)
	if len(batch.Traces) != 1 {
		t.Fatalf("expected 1 matched edge trace, got %d", len(batch.Traces))
	}
	tb := batch.Traces[0]
	if tb.OrgID != "org_a" || tb.ServiceID != "svc_web" || tb.ServiceName != "frontend" {
		t.Fatalf("unexpected edge trace identity: %+v", tb)
	}
	attrs := tb.Spans[0].Attributes
	for _, k := range []string{"http.request.header.authorization", "http.request.header.cookie", "http.response.header.set-cookie"} {
		if _, exists := attrs[k]; exists {
			t.Fatalf("sensitive edge header %q was not stripped", k)
		}
	}
	if st := eng.Status(); st.Dropped != 1 {
		t.Fatalf("expected 1 dropped unmatched edge span, got %d", st.Dropped)
	}
}

func TestFailClosedRedactorAndEmptySecretRegistration(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var egressCalls atomic.Int32
	egressClient := newHandlerClient(func(w http.ResponseWriter, r *http.Request) {
		egressCalls.Add(1)
		_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{StatusCode: 200})
	})
	eng := New(context.Background(), Config{
		Version:       "v1",
		Now:           func() time.Time { return now },
		EgressClient:  egressClient,
		FlushInterval: 20 * time.Millisecond,
	})
	defer eng.Close()

	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "node_1",
		Orgs: []otelwire.OrgConfig{{
			OrgID: "org_1",
			Destinations: []otelwire.DestConfig{{
				ID: "d1", Protocol: core.OTelProtocolHTTP, Signals: []string{"traces", "metrics", "logs"}, Enabled: true,
			}},
		}},
		RedactByInst: map[string][]string{
			"inst_zero_secrets": {},
		},
	})
	h := eng.Handler()

	tPayload, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{
				TraceId:           makeID(1, 16),
				SpanId:            makeID(1, 8),
				Name:              "GET /secret",
				Kind:              tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: uint64(now.UnixNano()),
				EndTimeUnixNano:   uint64(now.Add(10 * time.Millisecond).UnixNano()),
				Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR},
			}},
		}}}},
	})
	mPayload, _ := proto.Marshal(&colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{ScopeMetrics: []*metricspb.ScopeMetrics{{
			Metrics: []*metricspb.Metric{{Name: "m1"}},
		}}}},
	})
	lPayload, _ := proto.Marshal(&collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{
			LogRecords: []*logspb.LogRecord{{Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "hi"}}}},
		}}}},
	})

	// 1. Unsynced instance MUST fail closed with 503 across all HTTP and gRPC signal endpoints.
	for _, tc := range []struct {
		path string
		body []byte
	}{
		{"/v1/traces", tPayload},
		{"/v1/metrics", mPayload},
		{"/v1/logs", lPayload},
		{"/grpc/traces", tPayload},
		{"/grpc/metrics", mPayload},
		{"/grpc/logs", lPayload},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(tc.body))
		setStdHeaders(req)
		req.Header.Set(otelwire.HeaderInstanceID, "inst_unsynced")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s unsynced instance got %d, want 503", tc.path, rec.Code)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if b := eng.DrainBatch(1 << 20); len(b.REDBuckets) != 0 || len(b.Traces) != 0 {
		t.Fatalf("unsynced instance stored telemetry: %+v", b)
	}
	if egressCalls.Load() != 0 {
		t.Fatalf("unsynced instance exported %d batches, want 0", egressCalls.Load())
	}

	// 2. Registered instance with 0 secrets (empty slice) succeeds with 200.
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(tPayload))
	setStdHeaders(req)
	req.Header.Set(otelwire.HeaderInstanceID, "inst_zero_secrets")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("registered 0-secret instance got %d, want 200", rec.Code)
	}

	// 3. browser-rum succeeds without a redactor entry.
	req = httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(tPayload))
	setStdHeaders(req)
	req.Header.Set(otelwire.HeaderInstanceID, "browser-rum")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("browser-rum got %d, want 200", rec.Code)
	}
}

func TestDisabledServicePolicyRejectsAllTelemetry(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var egressCalls atomic.Int32
	egressClient := newHandlerClient(func(w http.ResponseWriter, r *http.Request) {
		egressCalls.Add(1)
		_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{StatusCode: 200})
	})
	eng := New(context.Background(), Config{
		Version:       "v1",
		Now:           func() time.Time { return now },
		EgressClient:  egressClient,
		FlushInterval: 20 * time.Millisecond,
	})
	defer eng.Close()

	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "node_1",
		Orgs: []otelwire.OrgConfig{{
			OrgID: "org_1",
			Destinations: []otelwire.DestConfig{{
				ID: "d1", Protocol: core.OTelProtocolHTTP, Signals: []string{"traces", "metrics", "logs"}, Enabled: true,
			}},
			Services: []otelwire.ServicePolicy{{
				ServiceID:        "svc_1",
				EnvironmentID:    "env_1",
				StoreNormalRatio: 1.0,
				Enabled:          false, // explicitly disabled (mode=off)
			}},
		}},
		EdgeRoutes: []otelwire.EdgeRoute{{
			Router:          "r-off@file",
			OrgID:           "org_1",
			ProjectID:       "prj_1",
			EnvironmentID:   "env_1",
			EnvironmentKind: "production",
			ServiceID:       "svc_1",
			ServiceName:     "api",
		}},
		RedactByInst: map[string][]string{"inst_1": {}},
	})
	h := eng.Handler()

	tPayload, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{
				TraceId:           makeID(9, 16),
				SpanId:            makeID(9, 8),
				Name:              "GET /off",
				Kind:              tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: uint64(now.UnixNano()),
				EndTimeUnixNano:   uint64(now.Add(15 * time.Millisecond).UnixNano()),
				Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR},
				Attributes:        []*commonpb.KeyValue{strKV("traefik.router.name", "r-off@file")},
			}},
		}}}},
	})
	mPayload, _ := proto.Marshal(&colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{ScopeMetrics: []*metricspb.ScopeMetrics{{
			Metrics: []*metricspb.Metric{{Name: "m_off"}},
		}}}},
	})
	lPayload, _ := proto.Marshal(&collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{
			LogRecords: []*logspb.LogRecord{{Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "off"}}}},
		}}}},
	})

	// HTTP, gRPC, and Browser RUM all return 403 for disabled service policy.
	for _, tc := range []struct {
		path string
		inst string
		body []byte
	}{
		{"/v1/traces", "inst_1", tPayload},
		{"/v1/metrics", "inst_1", mPayload},
		{"/v1/logs", "inst_1", lPayload},
		{"/grpc/traces", "inst_1", tPayload},
		{"/grpc/metrics", "inst_1", mPayload},
		{"/grpc/logs", "inst_1", lPayload},
		{"/v1/traces", "browser-rum", tPayload},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(tc.body))
		setStdHeaders(req)
		req.Header.Set(otelwire.HeaderInstanceID, tc.inst)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s inst=%s got %d, want 403", tc.path, tc.inst, rec.Code)
		}
	}

	// Edge trace for disabled service is dropped cleanly (200 to Traefik, zero stored/exported).
	edgeReq := httptest.NewRequest(http.MethodPost, "/edge/v1/traces", bytes.NewReader(tPayload))
	edgeRec := httptest.NewRecorder()
	h.ServeHTTP(edgeRec, edgeReq)
	if edgeRec.Code != http.StatusOK {
		t.Fatalf("edge trace got %d, want 200", edgeRec.Code)
	}

	time.Sleep(60 * time.Millisecond)
	if b := eng.DrainBatch(1 << 20); len(b.REDBuckets) != 0 || len(b.Traces) != 0 {
		t.Fatalf("disabled service stored telemetry: %+v", b)
	}
	if egressCalls.Load() != 0 {
		t.Fatalf("disabled service exported %d batches, want 0", egressCalls.Load())
	}
	if st := eng.Status(); st.Dropped < 8 {
		t.Fatalf("expected dropped >= 8, got %d", st.Dropped)
	}
}

func TestExtendedFieldRedactionUTF8TruncationAndJSONPrecision(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	secret := "top-secret-field-val-777"
	// Multi-byte UTF-8 string exceeding maxAttrBytes (3-byte CJK + 4-byte emoji).
	longUTF8 := strings.Repeat("中", maxAttrBytes/3+10) + strings.Repeat("🎉", 20)

	var (
		mu       sync.Mutex
		captured = map[string][]byte{}
	)
	egressClient := newHandlerClient(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Errorf("gzip: %v", err)
			w.WriteHeader(500)
			return
		}
		raw, _ := io.ReadAll(gz)
		_ = gz.Close()
		mu.Lock()
		captured[r.Header.Get(otelwire.HeaderSignal)] = raw
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{StatusCode: 200})
	})

	eng := New(context.Background(), Config{
		Version:       "v1",
		Now:           func() time.Time { return now },
		EgressClient:  egressClient,
		FlushInterval: 20 * time.Millisecond,
	})
	defer eng.Close()

	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "node_1",
		Orgs: []otelwire.OrgConfig{{
			OrgID: "org_1",
			Destinations: []otelwire.DestConfig{{
				ID: "d1", Protocol: core.OTelProtocolHTTP, Signals: []string{"traces", "metrics", "logs"}, Enabled: true,
			}},
		}},
		RedactByInst: map[string][]string{"inst_1": {secret}},
	})
	h := eng.Handler()

	// Trace with secrets in scope version, kv.Key, nested kvlist key, traceState, link traceState, plus long CJK/emoji string.
	tReq := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{Name: "sc", Version: "v-" + secret},
				Spans: []*tracepb.Span{{
					TraceId:           makeID(5, 16),
					SpanId:            makeID(5, 8),
					Name:              longUTF8,
					TraceState:        "vendor=" + secret,
					Kind:              tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(now.UnixNano()),
					EndTimeUnixNano:   uint64(now.Add(10 * time.Millisecond).UnixNano()),
					Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: longUTF8},
					Attributes: []*commonpb.KeyValue{
						strKV("key_"+secret, "val"),
						{Key: "nested", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{
							KvlistValue: &commonpb.KeyValueList{Values: []*commonpb.KeyValue{strKV("inner_"+secret, longUTF8)}},
						}}},
						strKV("utf8_long", longUTF8),
					},
					Events: []*tracepb.Span_Event{{
						Name:       "exception",
						Attributes: []*commonpb.KeyValue{strKV("exception.stacktrace", longUTF8)},
					}},
					Links: []*tracepb.Span_Link{{
						TraceId:    makeID(6, 16),
						SpanId:     makeID(6, 8),
						TraceState: "link=" + secret,
					}},
				}},
			}},
		}},
	}
	tb, _ := proto.Marshal(tReq)
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(tb))
	setStdHeaders(req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("traces failed: %d", rec.Code)
	}

	// Metric with secret in Name & Unit.
	mReq := &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{ScopeMetrics: []*metricspb.ScopeMetrics{{
			Scope:   &commonpb.InstrumentationScope{Version: "mv-" + secret},
			Metrics: []*metricspb.Metric{{Name: "metric_" + secret, Unit: "unit_" + secret}},
		}}}},
	}
	mb, _ := proto.Marshal(mReq)
	req = httptest.NewRequest(http.MethodPost, "/v1/metrics", bytes.NewReader(mb))
	setStdHeaders(req)
	h.ServeHTTP(httptest.NewRecorder(), req)

	// Log with secret in SeverityText.
	lReq := &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{
			Scope:      &commonpb.InstrumentationScope{Version: "lv-" + secret},
			LogRecords: []*logspb.LogRecord{{SeverityText: "ERR_" + secret}},
		}}}},
	}
	lb, _ := proto.Marshal(lReq)
	req = httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(lb))
	setStdHeaders(req)
	h.ServeHTTP(httptest.NewRecorder(), req)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(captured)
		mu.Unlock()
		if n == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("expected 3 exported signals (valid UTF-8 proto.Marshal), got %d", len(captured))
	}
	for sig, raw := range captured {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("signal %s leaked secret in newly redacted fields!", sig)
		}
	}

	// Verify truncated UTF-8 strings in drained TraceBundle are valid UTF-8.
	batch := eng.DrainBatch(1 << 20)
	if len(batch.Traces) != 1 {
		t.Fatalf("expected 1 retained trace, got %d", len(batch.Traces))
	}
	spWire := batch.Traces[0].Spans[0]
	if !utf8.ValidString(spWire.Name) || !utf8.ValidString(spWire.StatusMessage) {
		t.Fatalf("invalid UTF-8 in span wire name/status")
	}
	for k, v := range spWire.Attributes {
		if !utf8.ValidString(k) || !utf8.ValidString(v) {
			t.Fatalf("invalid UTF-8 in span attr %q=%q", k, v)
		}
	}

	// Verify normalizeOTLPJSONHexIDs preserves 64-bit integer precision via json.Decoder.UseNumber().
	const preciseNano = "1764583230123456789"
	rawJSON := []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"00000000000000000000000000000003","spanId":"0000000000000003","startTimeUnixNano":` + preciseNano + `}]}]}]}`)
	norm := normalizeOTLPJSONHexIDs(rawJSON)
	if !bytes.Contains(norm, []byte(preciseNano)) {
		t.Fatalf("normalizeOTLPJSONHexIDs lost 64-bit integer precision: %s", string(norm))
	}
}

func TestAggregatorBoundsDurationDedupRootUpgradeAndServiceStats(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 30, 0, time.UTC)
	agg := newAggregator(func() time.Time { return now })

	// 1. Out-of-range timestamps ([now-24h, now+5m]) are rejected in recordRED.
	idA := verifiedIdentity{OrgID: "org_1", ServiceID: "svc_child", EnvID: "env_child"}
	agg.recordRED(idA, parsedSpan{startNS: now.Add(-25 * time.Hour).UnixNano(), operation: "old", isEntry: true})
	agg.recordRED(idA, parsedSpan{startNS: now.Add(10 * time.Minute).UnixNano(), operation: "future", isEntry: true})
	if agg.Dropped() != 2 || len(agg.red) != 0 || len(agg.redOps) != 0 {
		t.Fatalf("out-of-range timestamps not rejected cleanly: dropped=%d red=%d redOps=%d", agg.Dropped(), len(agg.red), len(agg.redOps))
	}

	// 2. Partial Drain prunes redOps when a service-minute's bucket count hits 0.
	agg.recordRED(idA, parsedSpan{startNS: now.Add(-2 * time.Minute).UnixNano(), operation: "op1", isEntry: true})
	agg.recordRED(idA, parsedSpan{startNS: now.Add(-1 * time.Minute).UnixNano(), operation: "op2", isEntry: true})
	// Budget small enough to drain only the first (oldest) RED bucket, leaving the second.
	partial := agg.Drain("n1", 300)
	if len(partial.REDBuckets) != 1 {
		t.Fatalf("expected 1 RED bucket in partial drain, got %d", len(partial.REDBuckets))
	}
	if len(agg.redOps) != 1 || len(agg.redSvcCount) != 1 {
		t.Fatalf("expected drained sb pruned from redOps/redSvcCount, got redOps=%d redSvcCount=%d", len(agg.redOps), len(agg.redSvcCount))
	}
	_ = agg.Drain("n1", 1<<20)

	// 3. retainTrace: earlier root arriving AFTER later child preserves endNS, upgrades ServiceID/Name/Env,
	// and duplicate span retries do NOT double-count SpanCount/ErrorSpanCount.
	t0 := now.UnixNano()
	childSpan := parsedSpan{
		traceID: "000000000000000000000000000000aa", spanID: "0000000000000002", parentSpanID: "0000000000000001",
		serviceName: "child-svc", name: "db", kind: "client",
		startNS: t0 + int64(100*time.Millisecond), endNS: t0 + int64(150*time.Millisecond),
		durationUS: 50_000, status: "error", isError: true,
		wire: otelwire.SpanWire{SpanID: "0000000000000002", ParentSpanID: "0000000000000001", StartUnixNS: t0 + int64(100*time.Millisecond), DurationUS: 50_000, Status: "error"},
	}
	rootSpan := parsedSpan{
		traceID: "000000000000000000000000000000aa", spanID: "0000000000000001", parentSpanID: "",
		serviceName: "root-svc", name: "GET /root", kind: "server",
		startNS: t0, endNS: t0 + int64(60*time.Millisecond),
		durationUS: 60_000, status: "ok", isEntry: true,
		wire: otelwire.SpanWire{SpanID: "0000000000000001", StartUnixNS: t0, DurationUS: 60_000, Status: "ok"},
	}
	agg.retainTrace(idA, childSpan.traceID, []parsedSpan{childSpan}, 500_000, 1.0)
	// Retry exact duplicate childSpan -> must not double-count.
	agg.retainTrace(idA, childSpan.traceID, []parsedSpan{childSpan}, 500_000, 1.0)
	// Now rootSpan arrives from root service with earlier startNS (t0) and earlier endNS (t0+60ms < t0+150ms).
	idRoot := verifiedIdentity{OrgID: "org_1", ServiceID: "svc_root", EnvID: "env_root"}
	agg.retainTrace(idRoot, rootSpan.traceID, []parsedSpan{rootSpan}, 500_000, 1.0)

	b := agg.Drain("n1", 1<<20)
	if len(b.Traces) != 1 {
		t.Fatalf("expected 1 trace, got %d", len(b.Traces))
	}
	tr := b.Traces[0]
	if tr.StartedAtNS != t0 || tr.DurationUS != 150_000 {
		t.Fatalf("merged trace timing wrong: started=%d (want %d) durUS=%d (want 150000)", tr.StartedAtNS, t0, tr.DurationUS)
	}
	if tr.SpanCount != 2 || tr.ErrorSpanCount != 1 {
		t.Fatalf("duplicate retry double-counted: spans=%d errors=%d (want 2/1)", tr.SpanCount, tr.ErrorSpanCount)
	}
	if tr.ServiceID != "svc_root" || tr.ServiceName != "root-svc" || tr.EnvironmentID != "env_root" {
		t.Fatalf("root upgrade did not update service/env: %+v", tr)
	}

	// 4. ServiceStats case 1 returns curMinCount (previous minute's count) after minute rolls over.
	agg.RecordLiveness("svc_live", "env_1", 42)
	now = now.Add(time.Minute)
	stats := agg.ServiceStats()
	if got := stats["svc_live:env_1"].ReceivedLastMin; got != 42 {
		t.Fatalf("ServiceStats after 1 minute rollover = %d, want 42", got)
	}
	now = now.Add(time.Minute)
	stats = agg.ServiceStats()
	if got := stats["svc_live:env_1"].ReceivedLastMin; got != 0 {
		t.Fatalf("ServiceStats after 2 minutes = %d, want 0", got)
	}
}

func TestEgressProjectFilterGRPCGzipAndPreviewEdgeKind(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var (
		mu     sync.Mutex
		frames [][]byte
	)
	egressClient := newHandlerClient(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		frames = append(frames, b)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{StatusCode: 200})
	})

	eng := New(context.Background(), Config{
		Version:       "v1",
		Now:           func() time.Time { return now },
		EgressClient:  egressClient,
		FlushInterval: 20 * time.Millisecond,
	})
	defer eng.Close()

	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "n1",
		Orgs: []otelwire.OrgConfig{{
			OrgID: "org_1",
			Destinations: []otelwire.DestConfig{{
				ID:              "d_grpc",
				Protocol:        core.OTelProtocolGRPC,
				Signals:         []string{"traces"},
				ProjectIDs:      []string{"prj_allowed"},
				IncludePreviews: false,
				Enabled:         true,
			}},
		}},
		EdgeRoutes: []otelwire.EdgeRoute{{
			Router:          "r-prev@file",
			OrgID:           "org_1",
			ProjectID:       "prj_allowed",
			EnvironmentID:   "env_prev",
			EnvironmentKind: string(core.EnvPreview),
			ServiceID:       "svc_1",
			ServiceName:     "web",
		}},
		RedactByInst: map[string][]string{"inst_1": {}},
	})
	h := eng.Handler()

	// 1. Empty ProjectID MUST NOT bypass ProjectIDs filter.
	small, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{TraceId: makeID(1, 16), SpanId: makeID(1, 8), Name: "no-proj"}},
		}}}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(small))
	setStdHeaders(req)
	req.Header.Del(otelwire.HeaderProjectID)
	h.ServeHTTP(httptest.NewRecorder(), req)

	// 2. Preview EdgeRoute MUST be excluded when IncludePreviews == false.
	prevEdge, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{
				TraceId:    makeID(2, 16),
				SpanId:     makeID(2, 8),
				Name:       "edge-prev",
				Attributes: []*commonpb.KeyValue{strKV("traefik.router.name", "r-prev@file")},
			}},
		}}}},
	})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/edge/v1/traces", bytes.NewReader(prevEdge)))

	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	if len(frames) != 0 {
		t.Fatalf("empty project_id or preview edge route bypassed filter: got %d frames", len(frames))
	}
	mu.Unlock()

	// 3. Allowed project payload > 1 KiB uses gzip-compressed gRPC frame (flag=1).
	large, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{
				TraceId:    makeID(3, 16),
				SpanId:     makeID(3, 8),
				Name:       "big-grpc",
				Attributes: []*commonpb.KeyValue{strKV("payload", strings.Repeat("abcdefghij", 200))},
			}},
		}}}},
	})
	req = httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(large))
	setStdHeaders(req)
	req.Header.Set(otelwire.HeaderProjectID, "prj_allowed")
	h.ServeHTTP(httptest.NewRecorder(), req)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(frames)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(frames) != 1 || len(frames[0]) < 5 || frames[0][0] != 1 {
		t.Fatalf("expected 1 gzip-compressed gRPC frame (flag=1), got count=%d", len(frames))
	}
}

func TestRedactNumericSecretsInAnyValue(t *testing.T) {
	eng := New(context.Background(), Config{})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID:       "nod_1",
		RedactByInst: map[string][]string{"inst_1": {"123456", "987654.25", "12345678"}},
	})
	eng.stateMu.RLock()
	red, ok := eng.state.redactors["inst_1"]
	eng.stateMu.RUnlock()
	if !ok || red == nil {
		t.Fatal("expected redactor")
	}

	// Matching numeric secrets are replaced with masked string values.
	secretInt := &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 123456}}
	sanitizeAnyValue(secretInt, red)
	if sv, ok := secretInt.Value.(*commonpb.AnyValue_StringValue); !ok || sv.StringValue != "***" {
		t.Fatalf("secret int not redacted: %+v", secretInt.Value)
	}
	secretFloat := &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 987654.25}}
	sanitizeAnyValue(secretFloat, red)
	if sv, ok := secretFloat.Value.(*commonpb.AnyValue_StringValue); !ok || sv.StringValue != "***" {
		t.Fatalf("secret float not redacted: %+v", secretFloat.Value)
	}
	// Large integer stored as IEEE 754 double (e.g. JS/Python OTLP SDK) must also be caught.
	secretLargeDouble := &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 12345678}}
	sanitizeAnyValue(secretLargeDouble, red)
	if sv, ok := secretLargeDouble.Value.(*commonpb.AnyValue_StringValue); !ok || sv.StringValue != "***" {
		t.Fatalf("secret large double not redacted: %+v", secretLargeDouble.Value)
	}

	// Non-matching numbers keep their original numeric protobuf types.
	normalInt := &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 200}}
	sanitizeAnyValue(normalInt, red)
	if iv, ok := normalInt.Value.(*commonpb.AnyValue_IntValue); !ok || iv.IntValue != 200 {
		t.Fatalf("normal int mutated: %+v", normalInt.Value)
	}
	normalFloat := &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 42.5}}
	sanitizeAnyValue(normalFloat, red)
	if dv, ok := normalFloat.Value.(*commonpb.AnyValue_DoubleValue); !ok || dv.DoubleValue != 42.5 {
		t.Fatalf("normal float mutated: %+v", normalFloat.Value)
	}

	// End-to-end span ingest redacts numeric secret attributes before draining to uplink.
	now := time.Now().UTC()
	payload, err := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           makeID(9, 16),
					SpanId:            makeID(9, 8),
					Name:              "POST /verify",
					Kind:              tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(now.UnixNano()),
					EndTimeUnixNano:   uint64(now.Add(15 * time.Millisecond).UnixNano()),
					Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR},
					Attributes: []*commonpb.KeyValue{
						intKV("auth.pin", 123456),
						{Key: "auth.token_num", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 12345678}}},
						intKV("http.response.status_code", 500),
					},
				}},
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(payload))
	setStdHeaders(req)
	rec := httptest.NewRecorder()
	eng.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ingest status=%d body=%s", rec.Code, rec.Body.String())
	}
	batch := eng.DrainBatch(1 << 20)
	if len(batch.Traces) != 1 || len(batch.Traces[0].Spans) != 1 {
		t.Fatalf("expected 1 drained trace with 1 span, got %+v", batch.Traces)
	}
	attrs := batch.Traces[0].Spans[0].Attributes
	if attrs["auth.pin"] != "***" {
		t.Fatalf("expected auth.pin to be ***, got %q", attrs["auth.pin"])
	}
	if attrs["auth.token_num"] != "***" {
		t.Fatalf("expected auth.token_num to be ***, got %q", attrs["auth.token_num"])
	}
	if attrs["http.response.status_code"] != "500" {
		t.Fatalf("expected http.response.status_code=500, got %q", attrs["http.response.status_code"])
	}
}

func TestStripClientBerthAttributesAndCorrelateEdgeRequestID(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	var (
		egressMu     sync.Mutex
		egressTraces []*coltracepb.ExportTraceServiceRequest
		egressLogs   []*collogspb.ExportLogsServiceRequest
		egressMets   []*colmetricspb.ExportMetricsServiceRequest
	)
	egressClient := newHandlerClient(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get(otelwire.HeaderEncoding) == otelwire.EncodingProtobufGzip {
			gz, err := gzip.NewReader(bytes.NewReader(body))
			if err == nil {
				body, _ = io.ReadAll(gz)
				_ = gz.Close()
			}
		}
		egressMu.Lock()
		switch r.Header.Get(otelwire.HeaderSignal) {
		case core.OTelSignalTraces:
			var req coltracepb.ExportTraceServiceRequest
			if proto.Unmarshal(body, &req) == nil {
				egressTraces = append(egressTraces, &req)
			}
		case core.OTelSignalLogs:
			var req collogspb.ExportLogsServiceRequest
			if proto.Unmarshal(body, &req) == nil {
				egressLogs = append(egressLogs, &req)
			}
		case core.OTelSignalMetrics:
			var req colmetricspb.ExportMetricsServiceRequest
			if proto.Unmarshal(body, &req) == nil {
				egressMets = append(egressMets, &req)
			}
		}
		egressMu.Unlock()
		_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{StatusCode: 200})
	})

	eng := New(context.Background(), Config{
		Version:       "v1",
		Now:           func() time.Time { return now },
		EgressClient:  egressClient,
		FlushInterval: 20 * time.Millisecond,
	})
	defer eng.Close()

	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "node_1",
		Orgs: []otelwire.OrgConfig{{
			OrgID:   "org_1",
			OrgSlug: "acme",
			Services: []otelwire.ServicePolicy{{
				ServiceID:        "svc_1",
				EnvironmentID:    "env_1",
				ServiceName:      "frontend-api",
				StoreNormalRatio: 1.0,
				Enabled:          true,
			}},
			Destinations: []otelwire.DestConfig{{
				ID:       "otd_1",
				Protocol: core.OTelProtocolHTTP,
				Signals:  []string{"traces", "metrics", "logs"},
				Enabled:  true,
			}},
		}},
		RedactByInst: map[string][]string{"inst_1": {}},
	})

	traceID := makeID(0xab, 16)
	edgeSpanID := makeID(0x01, 8)
	appSpanID := makeID(0x02, 8)

	// 1. Container trace carrying spoofed berth.* attributes across resource, span, event, link
	//    plus an oversized attribute to verify legitimate berth.truncated survives.
	appReq := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
				strKV("berth.org_id", "org_evil"),
			}},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           traceID,
					SpanId:            appSpanID,
					ParentSpanId:      edgeSpanID,
					Name:              "GET /emit",
					Kind:              tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(now.Add(2 * time.Millisecond).UnixNano()),
					EndTimeUnixNano:   uint64(now.Add(22 * time.Millisecond).UnixNano()),
					Attributes: []*commonpb.KeyValue{
						strKV("berth.org_id", "org_evil"),
						strKV("Berth.Service_Id", "svc_evil"),
						strKV("berth.request_id", "spoofed_rid"),
						strKV("berth.edge", "true"),
						strKV("http.request.method", "GET"),
						strKV("http.route", "/emit"),
						strKV("huge.note", strings.Repeat("x", maxAttrBytes+100)),
					},
					Events: []*tracepb.Span_Event{{
						Name:       "note",
						Attributes: []*commonpb.KeyValue{strKV("berth.org_id", "org_evil"), strKV("ok", "1")},
					}},
					Links: []*tracepb.Span_Link{{
						TraceId:    traceID,
						SpanId:     edgeSpanID,
						Attributes: []*commonpb.KeyValue{strKV("berth.service_id", "svc_evil"), strKV("keep", "yes")},
					}},
				}},
			}},
		}},
	}
	b, _ := proto.Marshal(appReq)
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	rec := httptest.NewRecorder()
	eng.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("app trace ingest = %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Spoofed berth.* on Logs and Metrics must also be stripped.
	logB, _ := proto.Marshal(&collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{
			ScopeLogs: []*logspb.ScopeLogs{{
				LogRecords: []*logspb.LogRecord{{
					Body:       &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "hello"}},
					Attributes: []*commonpb.KeyValue{strKV("berth.org_id", "org_evil"), strKV("app.k", "v")},
				}},
			}},
		}},
	})
	logReq := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(logB))
	setStdHeaders(logReq)
	eng.Handler().ServeHTTP(httptest.NewRecorder(), logReq)

	metB, _ := proto.Marshal(&colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{
			ScopeMetrics: []*metricspb.ScopeMetrics{{
				Metrics: []*metricspb.Metric{{
					Name: "req.count",
					Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
						DataPoints: []*metricspb.NumberDataPoint{{
							Attributes: []*commonpb.KeyValue{strKV("berth.org_id", "org_evil"), strKV("env", "prod")},
							Value:      &metricspb.NumberDataPoint_AsInt{AsInt: 1},
						}},
					}},
				}},
			}},
		}},
	})
	metReq := httptest.NewRequest(http.MethodPost, "/v1/metrics", bytes.NewReader(metB))
	setStdHeaders(metReq)
	eng.Handler().ServeHTTP(httptest.NewRecorder(), metReq)

	// 3. Verified Berth Edge root span shares traceID and carries X-Berth-Request-Id / X-Berth-Id.
	edgePayload, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           traceID,
					SpanId:            edgeSpanID,
					Name:              "GET /emit",
					Kind:              tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(now.UnixNano()),
					EndTimeUnixNano:   uint64(now.Add(25 * time.Millisecond).UnixNano()),
					Attributes: []*commonpb.KeyValue{
						strKV("http.request.method", "GET"),
						intKV("http.response.status_code", 200),
					},
				}},
			}},
		}},
	})
	edgeHTTP := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(edgePayload))
	setStdHeaders(edgeHTTP)
	edgeHTTP.Header.Set(otelwire.HeaderInstanceID, "berth-edge")
	edgeHTTP.Header.Set(otelwire.HeaderRequestID, "ReqEdge7788")
	edgeHTTP.Header.Set(otelwire.HeaderBerthID, "a1b2c3d4::dep_1::ReqEdge7788")
	rec = httptest.NewRecorder()
	eng.Handler().ServeHTTP(rec, edgeHTTP)
	if rec.Code != http.StatusOK {
		t.Fatalf("edge trace ingest = %d body=%s", rec.Code, rec.Body.String())
	}

	// Verify drained batch: 1 trace (stitched), RequestID == "ReqEdge7788", RED count == 1 (no double-count!).
	batch := eng.DrainBatch(1 << 20)
	if len(batch.Traces) != 1 {
		t.Fatalf("traces = %d, want 1", len(batch.Traces))
	}
	tb := batch.Traces[0]
	if tb.RequestID != "ReqEdge7788" {
		t.Fatalf("trace RequestID = %q, want ReqEdge7788", tb.RequestID)
	}
	if len(tb.Spans) != 2 {
		t.Fatalf("spans = %d, want 2 (edge + app)", len(tb.Spans))
	}
	if len(batch.REDBuckets) != 1 || batch.REDBuckets[0].Requests != 1 {
		t.Fatalf("RED buckets = %+v, want single bucket with Requests=1 (no edge double-count)", batch.REDBuckets)
	}

	for _, sp := range tb.Spans {
		if sp.SpanID == hex.EncodeToString(appSpanID) {
			for _, bad := range []string{"berth.org_id", "Berth.Service_Id", "berth.request_id", "berth.edge"} {
				if _, ok := sp.Attributes[bad]; ok {
					t.Fatalf("spoofed container span attr %q leaked: %v", bad, sp.Attributes)
				}
			}
			if sp.Attributes["berth.truncated"] != "true" {
				t.Fatalf("expected berth.truncated=true on app span, got %v", sp.Attributes)
			}
		}
		if sp.SpanID == hex.EncodeToString(edgeSpanID) {
			if sp.Attributes["berth.edge"] != "true" || sp.Attributes["berth.request_id"] != "ReqEdge7788" || sp.Attributes["berth.id"] != "a1b2c3d4::dep_1::ReqEdge7788" {
				t.Fatalf("missing verified edge attrs: %v", sp.Attributes)
			}
		}
	}

	// Wait briefly for egress flush and verify spoofed berth.* is absent from exported traces/logs/metrics.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		egressMu.Lock()
		done := len(egressTraces) > 0 && len(egressLogs) > 0 && len(egressMets) > 0
		egressMu.Unlock()
		if done {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	egressMu.Lock()
	defer egressMu.Unlock()
	if len(egressTraces) == 0 || len(egressLogs) == 0 || len(egressMets) == 0 {
		t.Fatalf("egress incomplete: traces=%d logs=%d metrics=%d", len(egressTraces), len(egressLogs), len(egressMets))
	}
	for _, tr := range egressTraces {
		for _, rs := range tr.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				for _, sp := range ss.GetSpans() {
					if bytes.Equal(sp.SpanId, appSpanID) {
						for _, kv := range sp.GetAttributes() {
							if kv.Key == "berth.org_id" || kv.Key == "Berth.Service_Id" || kv.Key == "berth.request_id" {
								t.Fatalf("spoofed attr %q leaked to trace egress", kv.Key)
							}
						}
						for _, ev := range sp.GetEvents() {
							for _, kv := range ev.GetAttributes() {
								if isReservedBerthKey(kv.Key) {
									t.Fatalf("spoofed event attr %q leaked to trace egress", kv.Key)
								}
							}
						}
						for _, ln := range sp.GetLinks() {
							for _, kv := range ln.GetAttributes() {
								if isReservedBerthKey(kv.Key) {
									t.Fatalf("spoofed link attr %q leaked to trace egress", kv.Key)
								}
							}
						}
					}
				}
			}
		}
	}
	for _, lr := range egressLogs[0].GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords() {
		for _, kv := range lr.GetAttributes() {
			if isReservedBerthKey(kv.Key) {
				t.Fatalf("spoofed log attr %q leaked to log egress", kv.Key)
			}
		}
	}
	for _, dp := range egressMets[0].GetResourceMetrics()[0].GetScopeMetrics()[0].GetMetrics()[0].GetSum().GetDataPoints() {
		for _, kv := range dp.GetAttributes() {
			if isReservedBerthKey(kv.Key) {
				t.Fatalf("spoofed metric attr %q leaked to metric egress", kv.Key)
			}
		}
	}
}

func TestExtractBerthRequestIDFromArrayValueHeaders(t *testing.T) {
	arr := func(k string, vals ...string) *commonpb.KeyValue {
		elems := make([]*commonpb.AnyValue, 0, len(vals))
		for _, v := range vals {
			elems = append(elems, &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}})
		}
		return &commonpb.KeyValue{
			Key:   k,
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: elems}}},
		}
	}
	if got := extractBerthRequestID([]*commonpb.KeyValue{arr("http.response.header.x-berth-id", "401a9e65::dep_1::Fjwmxyhgzoc")}, ""); got != "Fjwmxyhgzoc" {
		t.Fatalf("array x-berth-id got %q, want Fjwmxyhgzoc", got)
	}
	if got := extractBerthRequestID([]*commonpb.KeyValue{arr("http.request.header.x_berth_request_id", "ReqArr99")}, ""); got != "ReqArr99" {
		t.Fatalf("array x_berth_request_id got %q, want ReqArr99", got)
	}
}

func TestExceptionStacktracePreservedAndRedacted(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	eng := New(context.Background(), Config{Now: func() time.Time { return now }})
	defer eng.Close()
	secret := "sk_live_super_secret_token_987654"
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "nod_1",
		Orgs: []otelwire.OrgConfig{{
			OrgID:   "org_1",
			OrgSlug: "acme",
			Services: []otelwire.ServicePolicy{{
				ServiceID:        "svc_1",
				EnvironmentID:    "env_1",
				ServiceName:      "api",
				StoreNormalRatio: 0, // even with 0 normal retention, exception traces are retained
				Enabled:          true,
			}},
		}},
		RedactByInst: map[string][]string{"inst_1": {secret}},
	})
	// 8 KiB stacktrace containing a secret — must be redacted AND preserved well beyond old 1 KiB cap.
	var sb strings.Builder
	sb.WriteString("TypeError: bad token=" + secret + "\n")
	for i := range 120 {
		fmt.Fprintf(&sb, "    at handler%d (/app/src/orders/handler.ts:%d:11)\n", i, 10+i)
	}
	stack := sb.String()
	if len(stack) < 5000 {
		t.Fatalf("expected test stack > 5 KiB, got %d", len(stack))
	}

	b, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           makeID(0x71, 16),
					SpanId:            makeID(0x72, 8),
					Name:              "POST /v1/orders",
					Kind:              tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(now.UnixNano()),
					EndTimeUnixNano:   uint64(now.Add(15 * time.Millisecond).UnixNano()),
					Events: []*tracepb.Span_Event{{
						Name:         "exception",
						TimeUnixNano: uint64(now.Add(5 * time.Millisecond).UnixNano()),
						Attributes: []*commonpb.KeyValue{
							strKV("exception.type", "TypeError"),
							strKV("exception.message", "bad token="+secret),
							strKV("exception.stacktrace", stack),
						},
					}},
				}},
			}},
		}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(b))
	setStdHeaders(req)
	req.Header.Set(otelwire.HeaderDeploymentID, "dep_42")
	rec := httptest.NewRecorder()
	eng.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("ingest status = %d", rec.Code)
	}

	batch := eng.DrainBatch(4 << 20)
	if len(batch.Traces) != 1 || len(batch.Traces[0].Spans) != 1 {
		t.Fatalf("expected 1 retained trace/span, got %+v", batch.Traces)
	}
	sp := batch.Traces[0].Spans[0]
	if sp.DeploymentID != "dep_42" {
		t.Fatalf("span DeploymentID = %q, want dep_42", sp.DeploymentID)
	}
	if len(sp.Events) != 1 {
		t.Fatalf("expected 1 event, got %+v", sp.Events)
	}
	gotStack := sp.Events[0].Attributes["exception.stacktrace"]
	if strings.Contains(gotStack, secret) || !strings.Contains(gotStack, "***") {
		t.Fatalf("stacktrace secret not redacted: %q", gotStack[:min(200, len(gotStack))])
	}
	if len(gotStack) < 4000 || !strings.Contains(gotStack, "handler119") {
		t.Fatalf("stacktrace truncated too aggressively: len=%d", len(gotStack))
	}
}

func TestExceptionEventTimestampClampingAndEvictionPriority(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	agg := newAggregator(func() time.Time { return now })
	id := verifiedIdentity{
		OrgID:       "org_1",
		OrgSlug:     "acme",
		ProjectID:   "prj_1",
		ServiceID:   "svc_1",
		ServiceSlug: "api",
		EnvID:       "env_1",
	}
	pol := otelwire.ServicePolicy{
		ServiceID:        "svc_1",
		EnvironmentID:    "env_1",
		ServiceName:      "api",
		StoreNormalRatio: 1.0,
		Enabled:          true,
	}

	// Fill aggregator capacity with normal (non-error, non-slow) traces.
	for i := range maxRetainedTraces {
		tid := make([]byte, 16)
		tid[0] = 0x01
		tid[14] = byte(i >> 8)
		tid[15] = byte(i)
		sid := make([]byte, 8)
		sid[0] = 0x01
		sid[6] = byte(i >> 8)
		sid[7] = byte(i)
		agg.IngestTraces(&coltracepb.ExportTraceServiceRequest{
			ResourceSpans: []*tracepb.ResourceSpans{{
				ScopeSpans: []*tracepb.ScopeSpans{{
					Spans: []*tracepb.Span{{
						TraceId:           tid,
						SpanId:            sid,
						Name:              "GET /health",
						Kind:              tracepb.Span_SPAN_KIND_SERVER,
						StartTimeUnixNano: uint64(now.Add(-time.Minute).UnixNano()),
						EndTimeUnixNano:   uint64(now.Add(-time.Minute + 2*time.Millisecond).UnixNano()),
					}},
				}},
			}},
		}, id, pol, true, "api")
	}

	// Ingest an exception-only trace (span status OK, not slow) whose event timestamps are
	// wildly in the future (+365d) and ancient (-365d): it MUST evict a normal trace to be
	// retained (P2 #1) AND clamp out-of-window event timestamps back to spanStartNS (P1 #1).
	spanStart := now.Add(-10 * time.Second)
	exTraceID := makeID(0xee, 16)
	agg.IngestTraces(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           exTraceID,
					SpanId:            makeID(0xef, 8),
					Name:              "POST /v1/charge",
					Kind:              tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(spanStart.UnixNano()),
					EndTimeUnixNano:   uint64(spanStart.Add(5 * time.Millisecond).UnixNano()),
					Events: []*tracepb.Span_Event{
						{
							Name:         "exception",
							TimeUnixNano: uint64(now.Add(365 * 24 * time.Hour).UnixNano()),
							Attributes: []*commonpb.KeyValue{
								strKV("exception.type", "FutureError"),
								strKV("exception.message", "clock skewed future"),
							},
						},
						{
							Name:         "exception",
							TimeUnixNano: uint64(now.Add(-365 * 24 * time.Hour).UnixNano()),
							Attributes: []*commonpb.KeyValue{
								strKV("exception.type", "AncientError"),
								strKV("exception.message", "clock skewed past"),
							},
						},
					},
				}},
			}},
		}},
	}, id, pol, true, "api")

	batch := agg.Drain("nod_1", 16<<20)
	var found *otelwire.TraceBundle
	wantHex := hex.EncodeToString(exTraceID)
	for i := range batch.Traces {
		if batch.Traces[i].TraceID == wantHex {
			found = &batch.Traces[i]
			break
		}
	}
	if found == nil {
		t.Fatal("exception-only trace was dropped instead of evicting a lower-priority normal trace")
	}
	if len(found.Spans) != 1 || len(found.Spans[0].Events) != 2 {
		t.Fatalf("unexpected exception span/events: %+v", found.Spans)
	}
	for i, ev := range found.Spans[0].Events {
		if ev.TimeUnixNS != spanStart.UnixNano() {
			t.Fatalf("event[%d].TimeUnixNS = %d, want clamped to spanStart %d", i, ev.TimeUnixNS, spanStart.UnixNano())
		}
	}
}

func TestOversizedPythonTracebackPreservesTailThroughEngineIngest(t *testing.T) {
	var pyBuf strings.Builder
	pyBuf.WriteString("Traceback (most recent call last):\n")
	for i := 0; i < 320; i++ {
		fmt.Fprintf(&pyBuf, "  File \"/usr/lib/python3.12/site-packages/middleware/layer_%03d.py\", line %d, in dispatch\n    return nxt(req)\n", i, i+10)
	}
	pyBuf.WriteString("  File \"/app/billing/charge.py\", line 88, in charge_card\n    raise ValueError('declined')\nValueError: declined\n")
	rawPy := pyBuf.String()
	if len(rawPy) <= maxAttrBytes {
		t.Fatalf("fixture too short: len=%d, want > %d", len(rawPy), maxAttrBytes)
	}

	now := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	eng := New(context.Background(), Config{Now: func() time.Time { return now }})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "nod_py",
		Orgs: []otelwire.OrgConfig{{
			OrgID:   "org_1",
			OrgSlug: "acme",
			Services: []otelwire.ServicePolicy{{
				ServiceID:     "svc_1",
				EnvironmentID: "env_1",
				ServiceName:   "py-api",
				Enabled:       true,
			}},
		}},
		RedactByInst: map[string][]string{"inst_1": {"dummy-secret-val"}},
	})

	reqPB := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           makeID(77, 16),
					SpanId:            makeID(77, 8),
					Name:              "POST /charge",
					Kind:              tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(now.UnixNano()),
					EndTimeUnixNano:   uint64(now.Add(15 * time.Millisecond).UnixNano()),
					Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR},
					Events: []*tracepb.Span_Event{{
						Name:         "exception",
						TimeUnixNano: uint64(now.Add(5 * time.Millisecond).UnixNano()),
						Attributes: []*commonpb.KeyValue{
							strKV("exception.type", "ValueError"),
							strKV("exception.message", "declined"),
							strKV("exception.stacktrace", rawPy),
						},
					}},
				}},
			}},
		}},
	}
	body, err := proto.Marshal(reqPB)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	setStdHeaders(req)
	req.Header.Set("Content-Type", "application/x-protobuf")
	rec := httptest.NewRecorder()
	eng.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ingest status=%d body=%s", rec.Code, rec.Body.String())
	}

	batch := eng.DrainBatch(16 << 20)
	if len(batch.Traces) != 1 || len(batch.Traces[0].Spans) != 1 || len(batch.Traces[0].Spans[0].Events) != 1 {
		t.Fatalf("unexpected drained traces: %+v", batch.Traces)
	}
	gotStack := batch.Traces[0].Spans[0].Events[0].Attributes["exception.stacktrace"]
	if !strings.Contains(gotStack, "/app/billing/charge.py") || !strings.Contains(gotStack, "charge_card") {
		t.Fatalf("oversized Python traceback lost innermost culprit through otelengine: tail=%q", gotStack[max(0, len(gotStack)-200):])
	}
	if len(gotStack) > maxAttrBytes {
		t.Fatalf("stacktrace exceeded maxAttrBytes: len=%d", len(gotStack))
	}
}

func TestJSONStringBytesMatchesEncodingJSON(t *testing.T) {
	// Check every single byte 0x00..0xFF (controls including \b/\f, HTML escapes, and invalid UTF-8 bytes).
	for b := 0; b < 256; b++ {
		s := string([]byte{byte(b)})
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(0x%02x): %v", b, err)
		}
		if got := jsonStringBytes(s); got != len(raw) {
			t.Fatalf("byte 0x%02x: jsonStringBytes=%d, len(json.Marshal)=%d (%s)", b, got, len(raw), string(raw))
		}
	}
	// Check mixed valid/invalid UTF-8, truncated multibyte sequences, line/paragraph separators, and valid U+FFFD.
	samples := []string{
		"",
		"plain ascii 123",
		`"quotes" \backslash\ <script>&</script>`,
		"\x00\x01\b\f\t\n\r\x1f",
		"valid\ufffdreplacement",
		"invalid\xff\xfe\x80bytes",
		"truncated\xc3\xe2\x80\xf0\x9f\x98",
		"sep\u2028and\u2029emoji🎉中",
	}
	for _, s := range samples {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", s, err)
		}
		if got := jsonStringBytes(s); got != len(raw) {
			t.Fatalf("sample %q: jsonStringBytes=%d, len(json.Marshal)=%d (%s)", s, got, len(raw), string(raw))
		}
	}
}

// One request from the edge carries many requests' spans: each keeps the id it names. A
// container naming one is ignored.
func TestRequestIDFromSpanAttributesOnlyForEdge(t *testing.T) {
	for _, tc := range []struct {
		name, instance, header string
		want                   []string
	}{
		{"edge batch", "berth-edge", "", []string{"req-1", "req-2"}},
		{"header wins", "berth-edge", "req-header", []string{"req-header", "req-header"}},
		{"container", "inst_1", "", []string{"", ""}},
		{"container with header", "inst_1", "req-header", []string{"", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
			eng := New(context.Background(), Config{Version: "v1", Now: func() time.Time { return now }})
			defer eng.Close()
			eng.ApplyConfig(otelwire.PluginConfig{
				NodeID: "node_1",
				Orgs: []otelwire.OrgConfig{{OrgID: "org_1", Services: []otelwire.ServicePolicy{
					{ServiceID: "svc_1", EnvironmentID: "env_1", ServiceName: "web", StoreNormalRatio: 1, Enabled: true},
				}}},
				RedactByInst: map[string][]string{"inst_1": {}},
			})
			var spans []*tracepb.Span
			for i := range tc.want {
				spans = append(spans, &tracepb.Span{
					TraceId: makeID(byte(i+1), 16), SpanId: makeID(byte(i+1), 8), Name: "GET /", Kind: tracepb.Span_SPAN_KIND_SERVER,
					StartTimeUnixNano: uint64(now.UnixNano()), EndTimeUnixNano: uint64(now.Add(time.Millisecond).UnixNano()),
					Attributes: []*commonpb.KeyValue{strKV("berth.request_id", fmt.Sprintf("req-%d", i+1)), strKV("berth.id", fmt.Sprintf("id-%d", i+1))},
				})
			}
			body, err := proto.Marshal(&coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}}})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
			setStdHeaders(req)
			req.Header.Set(otelwire.HeaderInstanceID, tc.instance)
			if tc.header != "" {
				req.Header.Set(otelwire.HeaderRequestID, tc.header)
			}
			rec := httptest.NewRecorder()
			eng.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("ingest = %d %s", rec.Code, rec.Body)
			}
			var got []string
			for _, tr := range eng.DrainBatch(1 << 20).Traces {
				got = append(got, tr.RequestID)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("request ids = %q, want %q", got, tc.want)
			}
		})
	}
}
