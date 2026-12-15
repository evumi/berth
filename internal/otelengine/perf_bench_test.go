package otelengine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

func makeBenchTraceID(i uint64) []byte {
	b := make([]byte, 16)
	binary.BigEndian.PutUint64(b[0:8], i+1)
	binary.BigEndian.PutUint64(b[8:16], (i+1)*0x9e3779b97f4a7c15)
	return b
}

func makeBenchSpanID(i uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, i+1)
	return b
}

func buildBenchTraceRequest(now time.Time, numTraces, spansPerTrace int) *coltracepb.ExportTraceServiceRequest {
	spans := make([]*tracepb.Span, 0, numTraces*spansPerTrace)
	for t := 0; t < numTraces; t++ {
		tid := makeBenchTraceID(uint64(t))
		rootSID := makeBenchSpanID(uint64(t*spansPerTrace + 1))
		for s := 0; s < spansPerTrace; s++ {
			sid := makeBenchSpanID(uint64(t*spansPerTrace + s + 1))
			var parent []byte
			kind := tracepb.Span_SPAN_KIND_INTERNAL
			if s == 0 {
				kind = tracepb.Span_SPAN_KIND_SERVER
			} else {
				parent = rootSID
			}
			start := uint64(now.Add(time.Duration(s) * time.Millisecond).UnixNano())
			end := start + uint64(15*time.Millisecond)
			spans = append(spans, &tracepb.Span{
				TraceId:           tid,
				SpanId:            sid,
				ParentSpanId:      parent,
				Name:              fmt.Sprintf("GET /api/v1/orders/%d", s),
				Kind:              kind,
				StartTimeUnixNano: start,
				EndTimeUnixNano:   end,
				Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK},
				Attributes: []*commonpb.KeyValue{
					strKV("http.request.method", "GET"),
					strKV("http.route", "/api/v1/orders/:id"),
					intKV("http.response.status_code", 200),
					strKV("url.scheme", "https"),
					strKV("server.address", "api.example.com"),
					strKV("client.address", "198.51.100.42"),
					strKV("user_agent.original", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36"),
					strKV("db.system", "postgresql"),
					strKV("db.name", "shop_production"),
					strKV("db.statement", "SELECT o.id, o.total_cents, o.status FROM orders o WHERE o.customer_id = $1 ORDER BY o.created_at DESC LIMIT 25"),
					strKV("custom.region", "us-east-1"),
					strKV("custom.tenant_tier", "enterprise"),
					strKV("custom.feature_flags", "checkout_v2,fast_search,dark_mode"),
					strKV("custom.request_note", `quoted "value" with newline\nand backslash`),
					strKV("berth.request_id", fmt.Sprintf("req_bench_%06d", t)),
				},
				Events: []*tracepb.Span_Event{
					{
						Name:         "cache.lookup",
						TimeUnixNano: start + uint64(2*time.Millisecond),
						Attributes: []*commonpb.KeyValue{
							strKV("cache.key", fmt.Sprintf("order:v2:%d", t)),
							strKV("cache.hit", "true"),
							strKV("cache.backend", "valkey-primary"),
						},
					},
					{
						Name:         "db.query.complete",
						TimeUnixNano: start + uint64(8*time.Millisecond),
						Attributes: []*commonpb.KeyValue{
							strKV("db.rows_returned", "12"),
							strKV("db.pool_wait_ms", "0.4"),
						},
					},
				},
			})
		}
	}
	return &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					strKV("service.name", "shop-api"),
					strKV("service.version", "2.4.1"),
				},
			},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{Name: "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp", Version: "0.52.0"},
				Spans: spans,
			}},
		}},
	}
}

func BenchmarkOTelEngineIngestSampledTraces(b *testing.B) {
	now := time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC)
	req := buildBenchTraceRequest(now, 100, 10)
	id := verifiedIdentity{
		OrgID:        "org_1",
		OrgSlug:      "acme",
		ProjectID:    "prj_1",
		EnvID:        "env_1",
		ServiceID:    "svc_1",
		ServiceSlug:  "api",
		ServiceName:  "shop-api",
		DeploymentID: "dep_1",
		InstanceID:   "inst_1",
		NodeID:       "node_1",
	}
	pol := otelwire.ServicePolicy{
		ServiceID:        "svc_1",
		EnvironmentID:    "env_1",
		ServiceName:      "shop-api",
		SlowThresholdMS:  1000,
		StoreNormalRatio: 0.10,
		Enabled:          true,
	}

	b.Run("Sample10Pct", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			agg := newAggregator(func() time.Time { return now })
			agg.IngestTraces(req, id, pol, true, "shop-api")
		}
	})

	b.Run("EvictAt2048", func(b *testing.B) {
		agg := newAggregator(func() time.Time { return now })
		// Pre-fill aggregator to maxRetainedTraces (2048) normal traces.
		for k := 0; k < maxRetainedTraces; k++ {
			tk := traceKey{orgID: "org_1", traceID: fmt.Sprintf("%032x", k+1)}
			agg.traces[tk] = &retainedTrace{
				bundle:    otelwire.TraceBundle{OrgID: "org_1", TraceID: tk.traceID},
				updatedAt: int64(k + 1),
			}
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			agg.mu.Lock()
			ok := agg.evictOneTraceLocked(false, false)
			if ok {
				tk := traceKey{orgID: "org_1", traceID: fmt.Sprintf("%032x", maxRetainedTraces+i+1)}
				agg.traces[tk] = &retainedTrace{
					bundle:    otelwire.TraceBundle{OrgID: "org_1", TraceID: tk.traceID},
					updatedAt: int64(maxRetainedTraces + i + 1),
				}
			}
			agg.mu.Unlock()
		}
	})
}

func BenchmarkOTelEngineTraefikDemux(b *testing.B) {
	now := time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC)
	eng := New(context.Background(), Config{Version: "v1.0.0", Now: func() time.Time { return now }})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{
		NodeID: "node_1",
		Orgs: []otelwire.OrgConfig{{
			OrgID:   "org_1",
			OrgSlug: "acme",
			Services: []otelwire.ServicePolicy{{
				ServiceID:        "svc_1",
				EnvironmentID:    "env_1",
				ServiceName:      "shop-api",
				SlowThresholdMS:  1000,
				StoreNormalRatio: 0.10,
				Enabled:          true,
			}},
		}},
		EdgeRoutes: []otelwire.EdgeRoute{
			{
				Router:          "dom-shop@file",
				OrgID:           "org_1",
				OrgSlug:         "acme",
				ProjectID:       "prj_1",
				ProjectSlug:     "shop",
				EnvironmentID:   "env_1",
				EnvironmentName: "production",
				EnvironmentKind: "production",
				ServiceID:       "svc_1",
				ServiceName:     "shop-api",
			},
		},
	})

	spans := make([]*tracepb.Span, 200)
	for i := 0; i < 200; i++ {
		start := uint64(now.Add(time.Duration(i) * time.Millisecond).UnixNano())
		spans[i] = &tracepb.Span{
			TraceId:           makeBenchTraceID(uint64(i)),
			SpanId:            makeBenchSpanID(uint64(i)),
			Name:              "GET /products",
			Kind:              tracepb.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: start,
			EndTimeUnixNano:   start + uint64(20*time.Millisecond),
			Attributes: []*commonpb.KeyValue{
				strKV("traefik.router.name", "dom-shop@file"),
				strKV("http.request.method", "GET"),
				strKV("http.route", "/products"),
				intKV("http.response.status_code", 200),
				strKV("http.request.header.authorization", "Bearer super-secret"),
				strKV("http.request.header.user-agent", "curl/8.7.1"),
			},
		}
	}
	reqPB := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					strKV("service.name", "traefik"),
					strKV("service.version", "3.2.0"),
					strKV("host.name", "ingress-01"),
					strKV("deployment.environment", "production"),
					strKV("telemetry.sdk.name", "opentelemetry"),
					strKV("telemetry.sdk.language", "go"),
				},
			},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{
					Name:    "github.com/traefik/traefik/v3",
					Version: "3.2.0",
					Attributes: []*commonpb.KeyValue{
						strKV("component", "entrypoint"),
					},
				},
				Spans: spans,
			}},
		}},
	}
	rawPB, err := proto.Marshal(reqPB)
	if err != nil {
		b.Fatal(err)
	}
	handler := eng.Handler()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/edge/v1/traces", bytes.NewReader(rawPB))
		req.Header.Set("Content-Type", "application/x-protobuf")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
		}
		b.StopTimer()
		eng.DrainBatch(4 << 20)
		b.StartTimer()
	}
}

func BenchmarkOTelEngineApplyConfig(b *testing.B) {
	eng := New(context.Background(), Config{Version: "v1.0.0"})
	defer eng.Close()

	redactMap := make(map[string][]string, 50)
	for i := 0; i < 50; i++ {
		redactMap[fmt.Sprintf("inst_%03d", i)] = []string{
			fmt.Sprintf("sk_live_secret_token_%03d_abcdef123456", i),
			fmt.Sprintf("postgres://user:pass_%03d_secret@db.internal:5432/app", i),
			fmt.Sprintf("jwt_signing_key_%03d_9876543210abcdef", i),
			fmt.Sprintf("aws_secret_access_key_%03d_xyz987654321", i),
			fmt.Sprintf("webhook_signing_secret_%03d_0011223344", i),
		}
	}
	cfg := otelwire.PluginConfig{
		NodeID:       "node_1",
		RedactByInst: redactMap,
	}
	eng.ApplyConfig(cfg)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eng.ApplyConfig(cfg)
	}
}

func BenchmarkOTelEngineDecodeOTLPJSON(b *testing.B) {
	now := time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC)
	var buf bytes.Buffer
	buf.WriteString(`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"shop-api"}}]},"scopeSpans":[{"spans":[`)
	for i := 0; i < 50; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, `{"traceId":"%032x","spanId":"%016x","parentSpanId":"%016x","name":"GET /items/%d","kind":2,"startTimeUnixNano":"%d","endTimeUnixNano":"%d","attributes":[{"key":"http.request.method","value":{"stringValue":"GET"}},{"key":"http.route","value":{"stringValue":"/items/:id"}}]}`,
			i+1, i*2+2, i*2+1, i, now.UnixNano(), now.Add(15*time.Millisecond).UnixNano())
	}
	buf.WriteString(`]}]}]}`)
	payload := buf.Bytes()

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var req coltracepb.ExportTraceServiceRequest
		if err := decodeOTLPMessage(payload, true, &req); err != nil {
			b.Fatal(err)
		}
	}
}

func TestOTelEnginePerfInvariants(t *testing.T) {
	// 1. jsonStringBytes / jsonMapBytes / jsonSpanEventBytes match json.Marshal byte-for-byte.
	strCases := []string{
		"",
		"plain ascii 123",
		`quotes " and \ backslashes`,
		"lines\n\r\t\b\f\x00\x01\x1f",
		"<script>a & b > c</script>",
		"utf8 日本語 🚀",
		"seps \u2028 and \u2029 end",
		string([]byte{'a', 0xff, 0xfe, 'b'}),
	}
	for _, s := range strCases {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := jsonStringBytes(s); got != len(b) {
			t.Fatalf("jsonStringBytes(%q) = %d, want %d (json=%s)", s, got, len(b), string(b))
		}
	}
	mapCases := []map[string]string{
		{},
		{"a": "b"},
		{"k<1>": "v&1\n", "k2\"": "日本語\u2028", "ctl\x00": "\x07"},
	}
	for _, m := range mapCases {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if got := jsonMapBytes(m); got != len(b) {
			t.Fatalf("jsonMapBytes(%v) = %d, want %d (json=%s)", m, got, len(b), string(b))
		}
	}
	for _, ts := range []int64{math.MinInt64, -123456, -1, 0, 1, 9, 10, 1781000000123456789, math.MaxInt64} {
		for _, attrs := range []map[string]string{nil, {"exception.type": "ValueError", "exception.message": "<bad>&\n"}} {
			ev := core.OTelSpanEvent{Name: "exception\"<>&", TimeUnixNS: ts, Attributes: attrs}
			b, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			if got := jsonSpanEventBytes(ev); got != len(b) {
				t.Fatalf("jsonSpanEventBytes(ts=%d) = %d, want %d (json=%s)", ts, got, len(b), string(b))
			}
		}
	}

	// 2. normalizeOTLPJSONHexIDs ignores escaped embedded strings and skips copy when already base64.
	alreadyB64 := []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"AQEBAQEBAQEBAQEBAQEBAQ==","spanId":"AgICAgICAgI=","name":"msg \"traceId\":\"0102030405060708090a0b0c0d0e0f10\""}]}]}]}`)
	normB64 := normalizeOTLPJSONHexIDs(alreadyB64)
	if !bytes.Equal(normB64, alreadyB64) {
		t.Fatalf("expected already-base64 payload with escaped traceId substring untouched, got %s", string(normB64))
	}
	if &normB64[0] != &alreadyB64[0] {
		t.Fatalf("expected zero-copy return when no hex IDs converted")
	}

	// 3. ApplyConfig caches compiled Redactor by secret fingerprint and invalidates on secret change.
	eng := New(context.Background(), Config{Version: "v1"})
	defer eng.Close()
	eng.ApplyConfig(otelwire.PluginConfig{
		RedactByInst: map[string][]string{
			"inst_a": {"secret_one_12345", "secret_two_67890"},
			"inst_b": {"secret_two_67890", "secret_one_12345"}, // same set, reversed order
		},
	})
	eng.stateMu.RLock()
	redA1 := eng.state.redactors["inst_a"]
	redB1 := eng.state.redactors["inst_b"]
	eng.stateMu.RUnlock()
	if redA1 == nil || redA1 != redB1 {
		t.Fatalf("expected identical secret sets to share compiled Redactor")
	}
	eng.ApplyConfig(otelwire.PluginConfig{
		RedactByInst: map[string][]string{
			"inst_a": {"secret_one_12345", "secret_two_67890"},
			"inst_c": {"brand_new_secret_999"},
		},
	})
	eng.stateMu.RLock()
	redA2 := eng.state.redactors["inst_a"]
	redC2 := eng.state.redactors["inst_c"]
	eng.stateMu.RUnlock()
	if redA2 != redA1 {
		t.Fatalf("expected unchanged container to reuse compiled Redactor across ApplyConfig")
	}
	if redC2 == nil || redC2 == redA1 || redC2.String("brand_new_secret_999") != "***" {
		t.Fatalf("expected new container secret to compile fresh working Redactor")
	}
}
