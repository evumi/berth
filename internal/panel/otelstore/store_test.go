package otelstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

func histFromUS(durationsUS ...int64) []uint32 {
	h := make([]uint32, otelwire.NumHistBuckets)
	for _, d := range durationsUS {
		h[otelwire.HistBucketIndex(d)]++
	}
	return h
}

func TestCrossTenantIsolationAndSlugValidation(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Invalid slugs are rejected everywhere without touching disk.
	for _, bad := range []string{"", "../evil", "a/b", `a\b`, "UPPER", "-leading", strings.Repeat("a", 64)} {
		if _, err := st.IngestBatch(ctx, "org_1", bad, "b1", nil, nil, time.Now()); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("IngestBatch slug=%q err=%v, want ErrInvalidSlug", bad, err)
		}
		if _, err := st.QueryTraces(ctx, "org_1", bad, TraceFilter{}); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("QueryTraces slug=%q err=%v, want ErrInvalidSlug", bad, err)
		}
		if err := st.DeleteOrg(ctx, bad); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("DeleteOrg slug=%q err=%v, want ErrInvalidSlug", bad, err)
		}
	}

	// Lazy creation: reads/usage/prune on non-existent org return empty and create no directory.
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if traces, err := st.QueryTraces(ctx, "org_a", "org-a", TraceFilter{}); err != nil || len(traces) != 0 {
		t.Fatalf("empty QueryTraces = %v, %v", traces, err)
	}
	if red, err := st.QueryRED(ctx, "org_a", "org-a", "svc_1", "env_1", now.Add(-time.Hour), now); err != nil || red.TotalRequests != 0 {
		t.Fatalf("empty QueryRED = %+v, %v", red, err)
	}
	if _, err := st.GetTrace(ctx, "org_a", "org-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("empty GetTrace err = %v, want ErrNotFound", err)
	}
	if edges, err := st.QueryServiceMap(ctx, "org_a", "org-a", nil, "", now.Add(-time.Hour), now); err != nil || len(edges) != 0 {
		t.Fatalf("empty QueryServiceMap = %v, %v", edges, err)
	}
	if usage, err := st.OrgUsage(ctx, "org_a", "org-a", 100<<20, 90); err != nil || usage.TotalBytes != 0 {
		t.Fatalf("empty OrgUsage = %+v, %v", usage, err)
	}
	if deleted, err := st.PruneOrg(ctx, "org_a", "org-a", 90, 100<<20, now); err != nil || deleted != 0 {
		t.Fatalf("empty PruneOrg = %d, %v", deleted, err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "otel")); !os.IsNotExist(err) {
		t.Fatalf("lazy read created otel directory: err=%v", err)
	}

	// Write separate traces to org-a and org-b.
	traceA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	traceB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if n, err := st.IngestBatch(ctx, "org_a", "org-a", "n1:1", nil, []otelwire.TraceBundle{{
		OrgID: "org_a", OrgSlug: "org-a", ServiceID: "svc_a", ServiceName: "app-a",
		EnvironmentID: "env_a", TraceID: traceA, RootSpanName: "GET /a", Status: "ok",
		StartedAtNS: now.UnixNano(), DurationUS: 5000, SpanCount: 1,
		Spans: []otelwire.SpanWire{{SpanID: "1111111111111111", ServiceID: "svc_a", ServiceName: "app-a", EnvironmentID: "env_a", Name: "GET /a", StartUnixNS: now.UnixNano(), DurationUS: 5000, Status: "ok"}},
	}}, now); err != nil || n != 1 {
		t.Fatalf("ingest org-a: n=%d err=%v", n, err)
	}
	if n, err := st.IngestBatch(ctx, "org_b", "org-b", "n1:2", nil, []otelwire.TraceBundle{{
		OrgID: "org_b", OrgSlug: "org-b", ServiceID: "svc_b", ServiceName: "app-b",
		EnvironmentID: "env_b", TraceID: traceB, RootSpanName: "GET /b", Status: "ok",
		StartedAtNS: now.UnixNano(), DurationUS: 7000, SpanCount: 1,
		Spans: []otelwire.SpanWire{{SpanID: "2222222222222222", ServiceID: "svc_b", ServiceName: "app-b", EnvironmentID: "env_b", Name: "GET /b", StartUnixNS: now.UnixNano(), DurationUS: 7000, Status: "ok"}},
	}}, now); err != nil || n != 1 {
		t.Fatalf("ingest org-b: n=%d err=%v", n, err)
	}

	// Physical isolation: separate files per org, never touching berth.db.
	for _, slug := range []string{"org-a", "org-b"} {
		if _, err := os.Stat(filepath.Join(dataDir, "otel", slug, "traces.db")); err != nil {
			t.Fatalf("missing traces.db for %s: %v", slug, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "berth.db")); !os.IsNotExist(err) {
		t.Fatalf("otelstore must never touch berth.db: err=%v", err)
	}

	// org-a cannot see org-b's trace and vice versa.
	if _, err := st.GetTrace(ctx, "org_a", "org-a", traceB); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("org-a saw org-b trace: err=%v", err)
	}
	if _, err := st.GetTrace(ctx, "org_b", "org-b", traceA); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("org-b saw org-a trace: err=%v", err)
	}

	// Reused slug with mismatched org_id must be refused on both cached and fresh opens!
	if _, err := st.QueryTraces(ctx, "org_impostor", "org-a", TraceFilter{}); !errors.Is(err, ErrOrgMismatch) {
		t.Fatalf("cached slug mismatch err=%v, want ErrOrgMismatch", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, err := st2.QueryTraces(ctx, "org_impostor", "org-a", TraceFilter{}); !errors.Is(err, ErrOrgMismatch) {
		t.Fatalf("reopened slug mismatch read err=%v, want ErrOrgMismatch", err)
	}
	if _, err := st2.IngestBatch(ctx, "org_impostor", "org-a", "x:1", nil, []otelwire.TraceBundle{{
		ServiceID: "svc_x", EnvironmentID: "env_x", TraceID: "cccccccccccccccccccccccccccccccc",
		StartedAtNS: now.UnixNano(), DurationUS: 1000,
	}}, now); !errors.Is(err, ErrOrgMismatch) {
		t.Fatalf("reopened slug mismatch write err=%v, want ErrOrgMismatch", err)
	}

	// DeleteOrg removes the org directory and allows clean reuse by a new org.
	if err := st2.DeleteOrg(ctx, "org-a"); err != nil {
		t.Fatalf("DeleteOrg failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "otel", "org-a")); !os.IsNotExist(err) {
		t.Fatalf("org-a directory still exists after DeleteOrg: err=%v", err)
	}
	if n, err := st2.IngestBatch(ctx, "org_new_a", "org-a", "n2:1", nil, []otelwire.TraceBundle{{
		ServiceID: "svc_new", EnvironmentID: "env_new", TraceID: "dddddddddddddddddddddddddddddddd",
		StartedAtNS: now.UnixNano(), DurationUS: 1000, SpanCount: 1,
	}}, now); err != nil || n != 1 {
		t.Fatalf("fresh org with deleted slug failed: n=%d err=%v", n, err)
	}
}

func TestCrossNodeTraceStitching(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	traceID := "0123456789abcdef0123456789abcdef"

	// Batch 1 arrives FIRST from Node 2 with a child error span on svc_api.
	childStart := base.Add(20 * time.Millisecond).UnixNano()
	n1, err := st.IngestBatch(ctx, "org_1", "acme", "node2:1", nil, []otelwire.TraceBundle{{
		OrgID: "org_1", ServiceID: "svc_api", ServiceName: "api", EnvironmentID: "env_prod",
		TraceID: traceID, RootSpanName: "POST /charge", RootKind: "server",
		Status: "error", StartedAtNS: childStart, DurationUS: 80_000,
		SpanCount: 1, ErrorSpanCount: 1, ErrorType: "PaymentError", ErrorMessage: "card declined",
		Spans: []otelwire.SpanWire{{
			SpanID: "2222222222222222", ParentSpanID: "1111111111111111",
			ServiceID: "svc_api", ServiceName: "api", EnvironmentID: "env_prod",
			Name: "POST /charge", Kind: "server",
			StartUnixNS: childStart, DurationUS: 80_000, Status: "error", StatusMessage: "card declined",
			Attributes: map[string]string{"http.status_code": "502"},
			Events: []core.OTelSpanEvent{{
				Name: "exception", TimeUnixNS: childStart + 50_000_000,
				Attributes: map[string]string{"exception.type": "PaymentError"},
			}},
		}},
	}}, base.Add(time.Second))
	if err != nil || n1 != 1 {
		t.Fatalf("batch 1 failed: n=%d err=%v", n1, err)
	}

	// Batch 2 arrives SECOND from Node 1 with the true root span on svc_web.
	rootStart := base.UnixNano()
	n2, err := st.IngestBatch(ctx, "org_1", "acme", "node1:1", nil, []otelwire.TraceBundle{{
		OrgID: "org_1", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
		DeploymentID: "dep_42", InstanceID: "inst_1",
		TraceID: traceID, RootSpanName: "POST /checkout", RootKind: "server",
		HTTPMethod: "POST", HTTPRoute: "/checkout", HTTPStatus: 500,
		Status: "ok", StartedAtNS: rootStart, DurationUS: 120_000,
		SpanCount: 1, ErrorSpanCount: 0,
		Spans: []otelwire.SpanWire{{
			SpanID: "1111111111111111", ParentSpanID: "",
			ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
			Name: "POST /checkout", Kind: "server",
			StartUnixNS: rootStart, DurationUS: 120_000, Status: "ok",
			Attributes: map[string]string{"http.method": "POST", "http.route": "/checkout"},
		}},
	}}, base.Add(2*time.Second))
	if err != nil || n2 != 1 {
		t.Fatalf("batch 2 failed: n=%d err=%v", n2, err)
	}

	// Re-sending the same span under a new batchID must NOT double-count span_count.
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "node1:dup-retry", nil, []otelwire.TraceBundle{{
		OrgID: "org_1", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
		TraceID: traceID, RootSpanName: "POST /checkout", Status: "ok",
		StartedAtNS: rootStart, DurationUS: 120_000, SpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "1111111111111111", ParentSpanID: "",
			ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
			Name: "POST /checkout", Kind: "server", StartUnixNS: rootStart, DurationUS: 120_000, Status: "ok",
		}},
	}}, base.Add(3*time.Second)); err != nil {
		t.Fatalf("dup span retry failed: %v", err)
	}

	// Verify stitched detail waterfall.
	detail, err := st.GetTrace(ctx, "org_1", "acme", traceID)
	if err != nil {
		t.Fatalf("GetTrace failed: %v", err)
	}
	if detail.Status != "error" {
		t.Errorf("Status = %q, want error", detail.Status)
	}
	if detail.SpanCount != 2 || detail.ErrorCount != 1 {
		t.Errorf("SpanCount=%d ErrorCount=%d, want 2, 1", detail.SpanCount, detail.ErrorCount)
	}
	if detail.DurationMS != 120 {
		t.Errorf("DurationMS = %v, want 120", detail.DurationMS)
	}
	if len(detail.Spans) != 2 || detail.Spans[0].SpanID != "1111111111111111" || detail.Spans[1].SpanID != "2222222222222222" {
		t.Fatalf("unexpected waterfall order: %+v", detail.Spans)
	}
	if len(detail.Spans[1].Events) != 1 || detail.Spans[1].Events[0].Name != "exception" {
		t.Errorf("span events lost: %+v", detail.Spans[1].Events)
	}
	if len(detail.Services) != 2 || detail.Services[0] != "web" || detail.Services[1] != "api" {
		t.Errorf("Services = %v, want [web api]", detail.Services)
	}

	// Verify QueryTraces sees the stitched summary under BOTH svc_web and svc_api,
	// with promoted root HTTP metadata and error status.
	for _, f := range []TraceFilter{
		{ServiceID: "svc_web", EnvironmentID: "env_prod"},
		{ServiceID: "svc_api", EnvironmentID: "env_prod"},
		{ProjectServiceIDs: []string{"svc_api"}, Status: "error", HTTPStatus: 500, Operation: "POST /checkout", MinDurationMS: 100, DeploymentID: "dep_42"},
	} {
		list, err := st.QueryTraces(ctx, "org_1", "acme", f)
		if err != nil {
			t.Fatalf("QueryTraces(%+v) failed: %v", f, err)
		}
		if len(list) != 1 {
			t.Fatalf("QueryTraces(%+v) len=%d, want 1", f, len(list))
		}
		s := list[0]
		if s.ServiceID != "svc_web" || s.RootSpanName != "POST /checkout" || s.HTTPMethod != "POST" || s.HTTPRoute != "/checkout" || s.HTTPStatus != 500 || s.Status != "error" || s.SpanCount != 2 || s.ErrorSpanCount != 1 {
			t.Fatalf("stitched summary mismatch: %+v", s)
		}
	}
}

func TestIdempotentBatchReplayAndREDPercentilesAndServiceMap(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return base.Add(5 * time.Minute) }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	min0 := base.Unix()
	min1 := base.Add(time.Minute).Unix()

	// Build known latency distribution for opA: 50 fast (10ms), 45 medium (100ms), 5 slow (1000ms).
	var opADurs []int64
	for i := 0; i < 50; i++ {
		opADurs = append(opADurs, 10_000)
	}
	for i := 0; i < 45; i++ {
		opADurs = append(opADurs, 100_000)
	}
	for i := 0; i < 5; i++ {
		opADurs = append(opADurs, 1_000_000)
	}

	batch1 := []otelwire.REDBucket{
		{
			OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod",
			BucketUnix: min0, Operation: "GET /orders",
			Requests: 50, Errors: 1, DurationSumUS: 50 * 10_000, DurationMaxUS: 10_000,
			Hist: histFromUS(opADurs[:50]...),
		},
		{
			OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod",
			BucketUnix: min0, Operation: "GET /health",
			Requests: 100, Errors: 0, DurationSumUS: 100 * 1_000, DurationMaxUS: 1_000,
			Hist: histFromUS(makeFilledSlice(100, 1_000)...),
		},
	}
	// Node 2 sends the second half of GET /orders for the same minute + next minute.
	batch2 := []otelwire.REDBucket{
		{
			OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod",
			BucketUnix: min0, Operation: "GET /orders",
			Requests: 50, Errors: 4, DurationSumUS: 45*100_000 + 5*1_000_000, DurationMaxUS: 1_000_000,
			Hist: histFromUS(opADurs[50:]...),
		},
		{
			OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod",
			BucketUnix: min1, Operation: "POST /checkout",
			Requests: 20, Errors: 2, DurationSumUS: 20 * 500_000, DurationMaxUS: 500_000,
			Hist: histFromUS(makeFilledSlice(20, 500_000)...),
		},
	}

	if n, err := st.IngestBatch(ctx, "org_1", "acme", "node1:10", batch1, nil, base.Add(2*time.Minute)); err != nil || n != 2 {
		t.Fatalf("ingest batch1: n=%d err=%v", n, err)
	}
	// Replay identical batch_id -> MUST NOT double-count!
	if n, err := st.IngestBatch(ctx, "org_1", "acme", "node1:10", batch1, nil, base.Add(2*time.Minute)); err != nil || n != 0 {
		t.Fatalf("replayed batch1: n=%d err=%v, want 0", n, err)
	}
	if n, err := st.IngestBatch(ctx, "org_1", "acme", "node2:10", batch2, nil, base.Add(2*time.Minute)); err != nil || n != 2 {
		t.Fatalf("ingest batch2: n=%d err=%v", n, err)
	}

	red, err := st.QueryRED(ctx, "org_1", "acme", "svc_api", "env_prod", base.Add(-time.Minute), base.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("QueryRED failed: %v", err)
	}
	if red.TotalRequests != 220 || red.TotalErrors != 7 {
		t.Fatalf("totals = req:%d err:%d, want 220, 7", red.TotalRequests, red.TotalErrors)
	}
	if len(red.Series) != 2 {
		t.Fatalf("Series len = %d, want 2", len(red.Series))
	}
	if len(red.Operations) != 3 {
		t.Fatalf("Operations len = %d, want 3", len(red.Operations))
	}
	// Top Operations sorted by TotalTimeMS desc:
	// 1. POST /checkout (10,000 ms), 2. GET /orders (10,000 ms, tie-break by requests=100 > 20!), 3. GET /health (100 ms).
	if red.Operations[0].Operation != "GET /orders" || red.Operations[1].Operation != "POST /checkout" || red.Operations[2].Operation != "GET /health" {
		t.Fatalf("Operations order = %+v", red.Operations)
	}
	ordersOp := red.Operations[0]
	if ordersOp.Requests != 100 || ordersOp.Errors != 5 {
		t.Fatalf("GET /orders counts = %+v", ordersOp)
	}
	// Quantiles on GET /orders: 50% at <=10ms, 95% at <=100ms, 99% near 1000ms.
	if ordersOp.P50MS < 7 || ordersOp.P50MS > 12 {
		t.Errorf("GET /orders P50MS = %v, want ~10", ordersOp.P50MS)
	}
	if ordersOp.P95MS < 75 || ordersOp.P95MS > 110 {
		t.Errorf("GET /orders P95MS = %v, want ~100", ordersOp.P95MS)
	}
	if ordersOp.P99MS < 750 || ordersOp.P99MS > 1050 {
		t.Errorf("GET /orders P99MS = %v, want ~950-1000", ordersOp.P99MS)
	}

	// Cardinality cap: >200 distinct operations in one minute overflow into "__other__".
	var many []otelwire.REDBucket
	for i := 0; i < 215; i++ {
		many = append(many, otelwire.REDBucket{
			OrgID: "org_1", ServiceID: "svc_card", EnvironmentID: "env_prod",
			BucketUnix: min0, Operation: fmt.Sprintf("GET /item/%d", i),
			Requests: 1, DurationSumUS: 1000, DurationMaxUS: 1000, Hist: histFromUS(1000),
		})
	}
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "node1:card", many, nil, base.Add(2*time.Minute)); err != nil {
		t.Fatalf("cardinality ingest failed: %v", err)
	}
	cardRED, err := st.QueryRED(ctx, "org_1", "acme", "svc_card", "env_prod", base.Add(-time.Minute), base.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if cardRED.TotalRequests != 215 {
		t.Fatalf("card TotalRequests = %d, want 215", cardRED.TotalRequests)
	}
	if len(cardRED.Operations) != MaxOpsPerBucket+1 {
		t.Fatalf("unique ops = %d, want %d (200 + __other__)", len(cardRED.Operations), MaxOpsPerBucket+1)
	}
	if cardRED.Operations[0].Operation != OverflowOperation || cardRED.Operations[0].Requests != 15 {
		t.Fatalf("overflow op = %+v, want __other__ with 15 requests", cardRED.Operations[0])
	}

	// Service Map edges: web -> api (2 calls, 1 error), api -> worker (1 call), intra-service web->web ignored.
	t0 := base.UnixNano()
	traces := []otelwire.TraceBundle{
		{
			OrgID: "org_1", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
			TraceID: "11111111111111111111111111111111", RootSpanName: "GET /", Status: "ok",
			StartedAtNS: t0, DurationUS: 50_000, SpanCount: 4,
			Spans: []otelwire.SpanWire{
				{SpanID: "0001", ParentSpanID: "", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod", Name: "GET /", StartUnixNS: t0, DurationUS: 50_000, Status: "ok"},
				{SpanID: "0002", ParentSpanID: "0001", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod", Name: "render", StartUnixNS: t0 + 1000, DurationUS: 5_000, Status: "ok"},
				{SpanID: "0003", ParentSpanID: "0001", ServiceID: "svc_api", ServiceName: "api", EnvironmentID: "env_prod", Name: "GET /data", StartUnixNS: t0 + 2000, DurationUS: 30_000, Status: "ok"},
				{SpanID: "0004", ParentSpanID: "0003", ServiceID: "svc_wrk", ServiceName: "worker", EnvironmentID: "env_prod", Name: "job", StartUnixNS: t0 + 3000, DurationUS: 10_000, Status: "ok"},
			},
		},
		{
			OrgID: "org_1", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
			TraceID: "22222222222222222222222222222222", RootSpanName: "GET /2", Status: "error",
			StartedAtNS: t0 + 1_000_000, DurationUS: 20_000, SpanCount: 2, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{
				{SpanID: "0011", ParentSpanID: "", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod", Name: "GET /2", StartUnixNS: t0 + 1_000_000, DurationUS: 20_000, Status: "error"},
				{SpanID: "0012", ParentSpanID: "0011", ServiceID: "svc_api", ServiceName: "api", EnvironmentID: "env_prod", Name: "GET /fail", StartUnixNS: t0 + 1_001_000, DurationUS: 10_000, Status: "error"},
			},
		},
	}
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "node1:sm", nil, traces, base.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	edges, err := st.QueryServiceMap(ctx, "org_1", "acme", []string{"svc_web", "svc_api", "svc_wrk"}, "env_prod", base.Add(-time.Minute), base.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) != 2 {
		t.Fatalf("edges = %+v, want 2 edges", edges)
	}
	if edges[0].SourceServiceID != "svc_web" || edges[0].TargetServiceID != "svc_api" || edges[0].Calls != 2 || edges[0].Errors != 1 || edges[0].AvgMS != 20 {
		t.Fatalf("edge[0] = %+v", edges[0])
	}
	if edges[1].SourceServiceID != "svc_api" || edges[1].TargetServiceID != "svc_wrk" || edges[1].Calls != 1 || edges[1].Errors != 0 || edges[1].AvgMS != 10 {
		t.Fatalf("edge[1] = %+v", edges[1])
	}
}

func TestDualTriggerFIFOEvictionAndReclaim(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now.Add(5 * time.Minute) }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Part 1: 90-day TTL eviction (traces >90d gone, 1m RED >7d gone, 1h RED 10d survives & serves QueryRED).
	old95d := now.Add(-95 * 24 * time.Hour)
	old10d := now.Add(-10 * 24 * time.Hour)
	recent1d := now.Add(-24 * time.Hour)

	if _, err := st.IngestBatch(ctx, "org_ttl", "ttl-org", "b:95d",
		[]otelwire.REDBucket{{OrgID: "org_ttl", ServiceID: "svc_1", EnvironmentID: "env_1", BucketUnix: old95d.Unix(), Operation: "old95", Requests: 5, DurationSumUS: 5000, Hist: histFromUS(1000)}},
		[]otelwire.TraceBundle{{OrgID: "org_ttl", ServiceID: "svc_1", EnvironmentID: "env_1", TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RootSpanName: "old95", Status: "ok", StartedAtNS: old95d.UnixNano(), DurationUS: 1000, SpanCount: 1}},
		old95d.Add(time.Minute),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestBatch(ctx, "org_ttl", "ttl-org", "b:10d",
		[]otelwire.REDBucket{{OrgID: "org_ttl", ServiceID: "svc_1", EnvironmentID: "env_1", BucketUnix: old10d.Unix(), Operation: "mid10", Requests: 9, DurationSumUS: 9000, Hist: histFromUS(1000)}},
		nil, old10d.Add(time.Minute),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestBatch(ctx, "org_ttl", "ttl-org", "b:1d",
		nil,
		[]otelwire.TraceBundle{{OrgID: "org_ttl", ServiceID: "svc_1", EnvironmentID: "env_1", TraceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RootSpanName: "recent1d", Status: "ok", StartedAtNS: recent1d.UnixNano(), DurationUS: 1000, SpanCount: 1}},
		recent1d.Add(time.Minute),
	); err != nil {
		t.Fatal(err)
	}

	deleted, err := st.PruneOrg(ctx, "org_ttl", "ttl-org", 90, 100<<20, now)
	if err != nil {
		t.Fatalf("PruneOrg TTL failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	rem, err := st.QueryTraces(ctx, "org_ttl", "ttl-org", TraceFilter{})
	if err != nil || len(rem) != 1 || rem[0].TraceID != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("remaining traces after TTL prune = %+v, err=%v", rem, err)
	}
	// 10d bucket was pruned from 1m (>7d) but survives in 1h (<90d); QueryRED falls back cleanly to 1h.
	red10d, err := st.QueryRED(ctx, "org_ttl", "ttl-org", "svc_1", "env_1", old10d.Add(-2*time.Hour), old10d.Add(2*time.Hour))
	if err != nil || red10d.TotalRequests != 9 {
		t.Fatalf("10d QueryRED fallback = %+v, err=%v", red10d, err)
	}
	red95d, err := st.QueryRED(ctx, "org_ttl", "ttl-org", "svc_1", "env_1", old95d.Add(-2*time.Hour), old95d.Add(2*time.Hour))
	if err != nil || red95d.TotalRequests != 0 {
		t.Fatalf("95d QueryRED should be empty after prune: %+v, err=%v", red95d, err)
	}

	// Part 2: Tiny byte limit evicts oldest traces FIFO, preserves newest traces,
	// protects metrics.db within its 20% quota, and physically reclaims disk space!
	bigAttr := strings.Repeat("x", 3000)
	var batch []otelwire.TraceBundle
	for i := 0; i < 80; i++ {
		ts := now.Add(time.Duration(i) * time.Second).UnixNano()
		tid := fmt.Sprintf("%032x", i+1)
		batch = append(batch, otelwire.TraceBundle{
			OrgID: "org_cap", ServiceID: "svc_big", EnvironmentID: "env_1",
			TraceID: tid, RootSpanName: fmt.Sprintf("op-%02d", i), Status: "ok",
			StartedAtNS: ts, DurationUS: 5000, SpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: fmt.Sprintf("%016x", i+1), ServiceID: "svc_big", EnvironmentID: "env_1",
				Name: fmt.Sprintf("op-%02d", i), StartUnixNS: ts, DurationUS: 5000, Status: "ok",
				Attributes: map[string]string{"payload": bigAttr},
			}},
		})
	}
	if _, err := st.IngestBatch(ctx, "org_cap", "cap-org", "node1:big", nil, batch, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	const byteCap int64 = 96 << 10 // 96 KiB (85% watermark = ~81.6 KiB, above 60 KiB empty schema)
	beforeUsage, err := st.OrgUsage(ctx, "org_cap", "cap-org", byteCap, 90)
	if err != nil {
		t.Fatal(err)
	}
	if beforeUsage.TotalBytes <= byteCap {
		t.Fatalf("expected initial footprint > %d bytes, got %d bytes", byteCap, beforeUsage.TotalBytes)
	}

	evicted, err := st.PruneOrg(ctx, "org_cap", "cap-org", 90, byteCap, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("PruneOrg byte-cap failed: %v", err)
	}
	if evicted == 0 {
		t.Fatal("expected byte-cap prune to evict oldest traces")
	}

	afterUsage, err := st.OrgUsage(ctx, "org_cap", "cap-org", byteCap, 90)
	if err != nil {
		t.Fatal(err)
	}
	if afterUsage.TotalBytes >= beforeUsage.TotalBytes {
		t.Fatalf("disk space was not reclaimed: before=%d after=%d", beforeUsage.TotalBytes, afterUsage.TotalBytes)
	}
	if afterUsage.TotalBytes > byteCap {
		t.Fatalf("expected reclaimed size <= %d bytes, got %d bytes", byteCap, afterUsage.TotalBytes)
	}

	// Verify FIFO ordering: oldest trace (#1) was evicted, newest trace (#80) survived!
	if _, err := st.GetTrace(ctx, "org_cap", "cap-org", fmt.Sprintf("%032x", 1)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("oldest trace should have been evicted: err=%v", err)
	}
	surviving, err := st.QueryTraces(ctx, "org_cap", "cap-org", TraceFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(surviving) == 0 {
		t.Fatal("expected newest traces to survive under 96 KiB cap")
	}
	newestID := fmt.Sprintf("%032x", 80)
	if surviving[0].TraceID != newestID {
		t.Fatalf("newest surviving trace = %q, want %q", surviving[0].TraceID, newestID)
	}

	// Cursor pagination (BeforeID) walks surviving traces cleanly when >=2 survive.
	if len(surviving) >= 2 {
		page2, err := st.QueryTraces(ctx, "org_cap", "cap-org", TraceFilter{Limit: 10, BeforeID: surviving[0].ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(page2) != len(surviving)-1 || page2[0].TraceID != surviving[1].TraceID {
			t.Fatalf("BeforeID pagination mismatch: got %d rows starting %v, want %d starting %s",
				len(page2), page2, len(surviving)-1, surviving[1].TraceID)
		}
	}

	// Even an extreme 72 KiB cap (just above the 68 KiB empty schema) reclaims cleanly without looping.
	if _, err := st.PruneOrg(ctx, "org_cap", "cap-org", 90, 72<<10, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("72 KiB prune failed: %v", err)
	}
	tinyUsage, err := st.OrgUsage(ctx, "org_cap", "cap-org", 72<<10, 90)
	if err != nil {
		t.Fatal(err)
	}
	if tinyUsage.TotalBytes > 72<<10 {
		t.Fatalf("72 KiB cap not met: got %d bytes", tinyUsage.TotalBytes)
	}

	// Part 3: Protected metrics.db quota — pruning over-budget traces preserves RED metrics.
	if _, err := st.IngestBatch(ctx, "org_prot", "prot-org", "node1:prot",
		[]otelwire.REDBucket{{OrgID: "org_prot", ServiceID: "svc_p", EnvironmentID: "env_1", BucketUnix: now.Unix(), Operation: "GET /ok", Requests: 50, DurationSumUS: 50_000, Hist: histFromUS(1000)}},
		batch, now.Add(2*time.Minute),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PruneOrg(ctx, "org_prot", "prot-org", 90, 256<<10, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	protRED, err := st.QueryRED(ctx, "org_prot", "prot-org", "svc_p", "env_1", now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || protRED.TotalRequests != 50 {
		t.Fatalf("protected RED metrics lost during trace eviction: %+v, err=%v", protRED, err)
	}

	// AllOrgUsage lists active orgs and skips non-existent orgs without creating dirs.
	allUsage, err := st.AllOrgUsage(ctx, map[string]string{
		"org_ttl":   "ttl-org",
		"org_cap":   "cap-org",
		"org_prot":  "prot-org",
		"org_empty": "never-created",
	}, 100<<20, 90)
	if err != nil {
		t.Fatal(err)
	}
	if len(allUsage) != 3 {
		t.Fatalf("AllOrgUsage len = %d, want 3: %+v", len(allUsage), allUsage)
	}
}

func TestLRUPoolEvictionAndIdleTTL(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		MaxOpenOrgs: 2,
		IdleTTL:     5 * time.Minute,
		Now:         func() time.Time { return cur },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for i, slug := range []string{"org-1", "org-2", "org-3"} {
		orgID := fmt.Sprintf("id_%d", i+1)
		if _, err := st.IngestBatch(ctx, orgID, slug, fmt.Sprintf("b:%d", i), nil, []otelwire.TraceBundle{{
			ServiceID: "svc", EnvironmentID: "env", TraceID: fmt.Sprintf("%032x", i+1),
			RootSpanName: "GET /", Status: "ok", StartedAtNS: cur.UnixNano(), DurationUS: 1000, SpanCount: 1,
		}}, cur); err != nil {
			t.Fatal(err)
		}
		if st.OpenCount() > 2 {
			t.Fatalf("OpenCount = %d, exceeded MaxOpenOrgs=2", st.OpenCount())
		}
	}

	// Advancing past IdleTTL closes all idle handles on SweepIdle.
	cur = cur.Add(6 * time.Minute)
	st.SweepIdle()
	if got := st.OpenCount(); got != 0 {
		t.Fatalf("OpenCount after SweepIdle = %d, want 0", got)
	}

	// Transparent reopen still reads data cleanly.
	list, err := st.QueryTraces(ctx, "id_1", "org-1", TraceFilter{})
	if err != nil || len(list) != 1 {
		t.Fatalf("reopen QueryTraces = %+v, err=%v", list, err)
	}
}

func TestClockSkewAndConcurrentMultiOrg(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir(), Options{MaxOpenOrgs: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Records >5m in future or >90d in past are dropped without creating files.
	future := now.Add(10 * time.Minute)
	ancient := now.Add(-91 * 24 * time.Hour)
	n, err := st.IngestBatch(ctx, "org_skew", "skew-org", "b:skew",
		[]otelwire.REDBucket{
			{OrgID: "org_skew", ServiceID: "svc", EnvironmentID: "env", BucketUnix: future.Unix(), Operation: "f", Requests: 1, Hist: histFromUS(1000)},
			{OrgID: "org_skew", ServiceID: "svc", EnvironmentID: "env", BucketUnix: ancient.Unix(), Operation: "a", Requests: 1, Hist: histFromUS(1000)},
		},
		[]otelwire.TraceBundle{
			{OrgID: "org_skew", ServiceID: "svc", EnvironmentID: "env", TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", StartedAtNS: future.UnixNano(), DurationUS: 1000},
			{OrgID: "org_skew", ServiceID: "svc", EnvironmentID: "env", TraceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", StartedAtNS: ancient.UnixNano(), DurationUS: 1000},
		},
		now,
	)
	if err != nil || n != 0 {
		t.Fatalf("clock skew batch should drop all records: n=%d err=%v", n, err)
	}
	if st.OpenCount() != 0 {
		t.Fatalf("dropped-only batch should not open org handles: open=%d", st.OpenCount())
	}

	// Concurrent ingest + query across 6 orgs with MaxOpenOrgs=3 (exercises LRU eviction under -race).
	errCh := make(chan error, 6)
	for i := 0; i < 6; i++ {
		i := i
		go func() {
			orgID := fmt.Sprintf("org_%d", i)
			slug := fmt.Sprintf("concurrent-%d", i)
			for j := 0; j < 5; j++ {
				tid := fmt.Sprintf("%016x%016x", i, j+1)
				if _, err := st.IngestBatch(ctx, orgID, slug, fmt.Sprintf("b:%d:%d", i, j),
					[]otelwire.REDBucket{{OrgID: orgID, ServiceID: "svc", EnvironmentID: "env", BucketUnix: now.Unix(), Operation: "GET /x", Requests: 1, DurationSumUS: 1000, Hist: histFromUS(1000)}},
					[]otelwire.TraceBundle{{OrgID: orgID, ServiceID: "svc", EnvironmentID: "env", TraceID: tid, RootSpanName: "GET /x", Status: "ok", StartedAtNS: now.Add(time.Duration(j) * time.Millisecond).UnixNano(), DurationUS: 1000, SpanCount: 1}},
					now,
				); err != nil {
					errCh <- err
					return
				}
				if _, err := st.QueryTraces(ctx, orgID, slug, TraceFilter{}); err != nil {
					errCh <- err
					return
				}
				if _, err := st.QueryRED(ctx, orgID, slug, "svc", "env", now.Add(-time.Hour), now.Add(time.Hour)); err != nil {
					errCh <- err
					return
				}
			}
			errCh <- nil
		}()
	}
	for i := 0; i < 6; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent worker failed: %v", err)
		}
	}
}

func makeFilledSlice(n int, v int64) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestMetricsTrimmedBeforeTracesAndUsageAccurate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	st, err := Open(dataDir, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Create a sizable metrics.db (~300+ KiB) across many minutes & operations,
	// plus a small set of traces (~68 KiB).
	var buckets []otelwire.REDBucket
	for m := 0; m < 150; m++ {
		ts := now.Add(-time.Duration(150-m) * time.Minute).Unix()
		for op := 0; op < 20; op++ {
			buckets = append(buckets, otelwire.REDBucket{
				OrgID: "org_m", ServiceID: "svc_1", EnvironmentID: "env_1",
				BucketUnix: ts, Operation: fmt.Sprintf("GET /resource/%02d/%s", op, strings.Repeat("a", 80)),
				Requests: 3, DurationSumUS: 3000, DurationMaxUS: 1000, Hist: histFromUS(1000, 2000, 5000),
			})
		}
	}
	var traces []otelwire.TraceBundle
	for i := 0; i < 5; i++ {
		ts := now.Add(-time.Duration(5-i) * time.Second).UnixNano()
		traces = append(traces, otelwire.TraceBundle{
			OrgID: "org_m", ServiceID: "svc_1", EnvironmentID: "env_1",
			TraceID: fmt.Sprintf("%032x", i+1), RootSpanName: fmt.Sprintf("op-%d", i),
			Status: "ok", StartedAtNS: ts, DurationUS: 1000, SpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: fmt.Sprintf("%016x", i+1), ServiceID: "svc_1", EnvironmentID: "env_1",
				Name: fmt.Sprintf("op-%d", i), StartUnixNS: ts, DurationUS: 1000, Status: "ok",
			}},
		})
	}
	if _, err := st.IngestBatch(ctx, "org_m", "metrics-heavy", "b:1", buckets, traces, now); err != nil {
		t.Fatal(err)
	}

	before, err := st.OrgUsage(ctx, "org_m", "metrics-heavy", 512<<10, 90)
	if err != nil {
		t.Fatal(err)
	}

	// Read metric_usage before pruning.
	readMetricUsage := func() int64 {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(dataDir, "otel", "metrics-heavy", "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var sum sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT SUM(bytes) FROM metric_usage`).Scan(&sum); err != nil {
			t.Fatal(err)
		}
		return sum.Int64
	}
	usageBefore := readMetricUsage()
	if usageBefore <= 0 {
		t.Fatalf("metric_usage before prune = %d, want > 0", usageBefore)
	}

	// Verify idx_trace_spans_start exists on traces.db.
	tdb, err := sql.Open("sqlite", filepath.Join(dataDir, "otel", "metrics-heavy", "traces.db"))
	if err != nil {
		t.Fatal(err)
	}
	var idxName string
	err = tdb.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name='idx_trace_spans_start'`).Scan(&idxName)
	_ = tdb.Close()
	if err != nil || idxName != "idx_trace_spans_start" {
		t.Fatalf("idx_trace_spans_start missing: name=%q err=%v", idxName, err)
	}

	// Set maxBytes strictly below current totalBytes, but well above tracesBytes + 20% metricsMax
	// so trimming metrics.db FIRST brings totalBytes under maxBytes without evicting any trace!
	capBytes := before.TracesBytes + before.MetricsBytes/2
	if capBytes >= before.TotalBytes {
		t.Fatalf("test setup: capBytes %d >= totalBytes %d", capBytes, before.TotalBytes)
	}
	evictedTraces, err := st.PruneOrg(ctx, "org_m", "metrics-heavy", 90, capBytes, now)
	if err != nil {
		t.Fatalf("PruneOrg: %v", err)
	}
	if evictedTraces != 0 {
		t.Fatalf("evicted %d traces even though trimming metrics.db first should have freed enough space", evictedTraces)
	}
	after, err := st.OrgUsage(ctx, "org_m", "metrics-heavy", capBytes, 90)
	if err != nil {
		t.Fatal(err)
	}
	if after.MetricsBytes >= before.MetricsBytes {
		t.Fatalf("metrics.db was not trimmed: before=%d after=%d", before.MetricsBytes, after.MetricsBytes)
	}
	if after.TraceCount != 5 {
		t.Fatalf("traces lost: got %d, want 5", after.TraceCount)
	}
	usageAfter := readMetricUsage()
	if usageAfter >= usageBefore {
		t.Fatalf("metric_usage did not shrink after pruning: before=%d after=%d", usageBefore, usageAfter)
	}

	// Expiring all metrics drops metric_usage to 0.
	if _, err := st.PruneOrg(ctx, "org_m", "metrics-heavy", 1, 100<<20, now.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := readMetricUsage(); got != 0 {
		t.Fatalf("metric_usage after full expiration = %d, want 0", got)
	}
}

func TestQueryRED7DayBoundaryStraddle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Bucket 1: 7d + 6h ago (will be pruned from service_red_1m, survives in service_red_1h).
	older := now.Add(-7*24*time.Hour - 6*time.Hour).Truncate(time.Hour)
	// Bucket 2: 7d - 6h ago (survives in both service_red_1m and service_red_1h).
	newer := now.Add(-7*24*time.Hour + 6*time.Hour).Truncate(time.Hour)

	if _, err := st.IngestBatch(ctx, "org_7d", "seven-day", "b:old",
		[]otelwire.REDBucket{{
			OrgID: "org_7d", ServiceID: "svc_1", EnvironmentID: "env_1",
			BucketUnix: older.Unix(), Operation: "GET /old", Requests: 10, Errors: 1, DurationSumUS: 10_000, Hist: histFromUS(1000),
		}}, nil, older.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestBatch(ctx, "org_7d", "seven-day", "b:new",
		[]otelwire.REDBucket{{
			OrgID: "org_7d", ServiceID: "svc_1", EnvironmentID: "env_1",
			BucketUnix: newer.Unix(), Operation: "GET /new", Requests: 20, Errors: 2, DurationSumUS: 20_000, Hist: histFromUS(1000),
		}}, nil, newer.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PruneOrg(ctx, "org_7d", "seven-day", 90, 100<<20, now); err != nil {
		t.Fatal(err)
	}

	// Query a 24h (<=48h) window straddling the 7-day boundary: must use 1h table and return BOTH halves (30 requests).
	from := now.Add(-7*24*time.Hour - 12*time.Hour)
	to := now.Add(-7*24*time.Hour + 12*time.Hour)
	red, err := st.QueryRED(ctx, "org_7d", "seven-day", "svc_1", "env_1", from, to)
	if err != nil {
		t.Fatal(err)
	}
	if red.TotalRequests != 30 || red.TotalErrors != 3 {
		t.Fatalf("straddle QueryRED = req:%d err:%d, want 30, 3", red.TotalRequests, red.TotalErrors)
	}
}

func TestDeleteOrgConcurrentWithIngestRace(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{MaxOpenOrgs: 1, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	// Writers hammering the same org slug while Deleters concurrently delete it.
	for w := 0; w < 4; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				tid := fmt.Sprintf("%016x%016x", w+1, i+1)
				if _, err := st.IngestBatch(ctx, "org_race", "race-org", fmt.Sprintf("b:%d:%d", w, i),
					[]otelwire.REDBucket{{
						OrgID: "org_race", ServiceID: "svc_1", EnvironmentID: "env_1",
						BucketUnix: now.Unix(), Operation: "GET /", Requests: 1, DurationSumUS: 1000, Hist: histFromUS(1000),
					}},
					[]otelwire.TraceBundle{{
						OrgID: "org_race", ServiceID: "svc_1", EnvironmentID: "env_1",
						TraceID: tid, RootSpanName: "GET /", Status: "ok",
						StartedAtNS: now.Add(time.Duration(i) * time.Millisecond).UnixNano(), DurationUS: 1000, SpanCount: 1,
					}},
					now,
				); err != nil {
					errCh <- fmt.Errorf("ingest w=%d i=%d: %w", w, i, err)
					return
				}
				if _, err := st.QueryTraces(ctx, "org_race", "race-org", TraceFilter{}); err != nil {
					errCh <- fmt.Errorf("query w=%d i=%d: %w", w, i, err)
					return
				}
			}
		}()
	}

	// Secondary org to trigger LRU eviction concurrently.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			if _, err := st.IngestBatch(ctx, "org_other", "other-org", fmt.Sprintf("o:%d", i), nil,
				[]otelwire.TraceBundle{{
					OrgID: "org_other", ServiceID: "svc_2", EnvironmentID: "env_2",
					TraceID: fmt.Sprintf("ff%030x", i+1), RootSpanName: "GET /o", Status: "ok",
					StartedAtNS: now.UnixNano(), DurationUS: 1000, SpanCount: 1,
				}}, now); err != nil {
				errCh <- fmt.Errorf("other ingest i=%d: %w", i, err)
				return
			}
		}
	}()

	// Concurrent DeleteOrg calls racing with IngestBatch and QueryTraces.
	for d := 0; d < 2; d++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if err := st.DeleteOrg(ctx, "race-org"); err != nil {
					errCh <- fmt.Errorf("DeleteOrg i=%d: %w", i, err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Final delete leaves no directory on disk.
	if err := st.DeleteOrg(ctx, "race-org"); err != nil {
		t.Fatal(err)
	}
	if usage, err := st.OrgUsage(ctx, "org_race", "race-org", 100<<20, 90); err != nil || usage.TotalBytes != 0 {
		t.Fatalf("after final DeleteOrg usage = %+v, err=%v", usage, err)
	}
}

func TestTraceRequestIDCorrelationAndLegacyUpgrade(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)

	// 1. Create a legacy traces.db WITHOUT the request_id column to verify seamless ALTER TABLE migration.
	orgDir := filepath.Join(dataDir, "otel", "legacy-org")
	if err := os.MkdirAll(orgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyDB, err := sql.Open("sqlite", filepath.Join(orgDir, "traces.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacyDB.Exec(`
		CREATE TABLE otel_meta (org_id TEXT PRIMARY KEY, schema_version INTEGER NOT NULL, created_at INTEGER NOT NULL) WITHOUT ROWID;
		INSERT INTO otel_meta (org_id, schema_version, created_at) VALUES ('org_leg', 1, 1700000000);
		CREATE TABLE acked_batches (batch_id TEXT PRIMARY KEY, acked_at INTEGER NOT NULL) WITHOUT ROWID;
		CREATE TABLE trace_summaries (
			id INTEGER PRIMARY KEY,
			trace_id TEXT NOT NULL UNIQUE,
			service_id TEXT NOT NULL,
			service_name TEXT NOT NULL DEFAULT '',
			environment_id TEXT NOT NULL,
			deployment_id TEXT NOT NULL DEFAULT '',
			instance_id TEXT NOT NULL DEFAULT '',
			root_span_name TEXT NOT NULL DEFAULT '',
			root_kind TEXT NOT NULL DEFAULT '',
			has_root INTEGER NOT NULL DEFAULT 0,
			http_method TEXT NOT NULL DEFAULT '',
			http_route TEXT NOT NULL DEFAULT '',
			http_status INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'unset',
			started_at_ns INTEGER NOT NULL,
			ended_at_ns INTEGER NOT NULL,
			duration_us INTEGER NOT NULL,
			span_count INTEGER NOT NULL DEFAULT 0,
			error_span_count INTEGER NOT NULL DEFAULT 0,
			error_type TEXT NOT NULL DEFAULT '',
			error_message TEXT NOT NULL DEFAULT '',
			error_group TEXT NOT NULL DEFAULT '',
			size_bytes INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE trace_spans (
			id INTEGER PRIMARY KEY,
			trace_row_id INTEGER NOT NULL,
			trace_id TEXT NOT NULL,
			span_id TEXT NOT NULL,
			parent_span_id TEXT NOT NULL DEFAULT '',
			service_id TEXT NOT NULL,
			service_name TEXT NOT NULL DEFAULT '',
			environment_id TEXT NOT NULL,
			name TEXT NOT NULL,
			kind TEXT NOT NULL DEFAULT '',
			start_ns INTEGER NOT NULL,
			duration_us INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'unset',
			status_message TEXT NOT NULL DEFAULT '',
			attrs_json TEXT NOT NULL DEFAULT '{}',
			events_json TEXT NOT NULL DEFAULT '[]',
			size_bytes INTEGER NOT NULL DEFAULT 0,
			UNIQUE(trace_id, span_id),
			FOREIGN KEY(trace_row_id) REFERENCES trace_summaries(id) ON DELETE CASCADE
		);
		CREATE TABLE trace_usage (
			service_id TEXT NOT NULL,
			environment_id TEXT NOT NULL,
			bytes INTEGER NOT NULL DEFAULT 0,
			trace_count INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(service_id, environment_id)
		) WITHOUT ROWID;
	`)
	if err != nil {
		legacyDB.Close()
		t.Fatal(err)
	}
	legacyDB.Close()

	st, err := Open(dataDir, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Read-only query against legacy DB must succeed after auto-migrating request_id column.
	if rows, err := st.QueryTraces(ctx, "org_leg", "legacy-org", TraceFilter{RequestID: "none"}); err != nil || len(rows) != 0 {
		t.Fatalf("legacy read query failed: rows=%v err=%v", rows, err)
	}

	// 2. Ingest container span first (no request_id), then stitch edge span carrying RequestID.
	const tid = "feedface00112233445566778899aabb"
	if _, err := st.IngestBatch(ctx, "org_leg", "legacy-org", "n1:1", nil, []otelwire.TraceBundle{{
		OrgID: "org_leg", ServiceID: "svc_api", ServiceName: "frontend-api", EnvironmentID: "env_prod",
		DeploymentID: "dep_1", InstanceID: "inst_1", TraceID: tid,
		RootSpanName: "GET /emit", RootKind: "server", HTTPMethod: "GET", HTTPRoute: "/emit", HTTPStatus: 200,
		Status: "ok", StartedAtNS: now.Add(2 * time.Millisecond).UnixNano(), DurationUS: 12_000, SpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "2222222222222222", ParentSpanID: "1111111111111111", ServiceID: "svc_api", ServiceName: "frontend-api",
			EnvironmentID: "env_prod", Name: "GET /emit", Kind: "server",
			StartUnixNS: now.Add(2 * time.Millisecond).UnixNano(), DurationUS: 12_000, Status: "ok",
		}},
	}}, now); err != nil {
		t.Fatal(err)
	}

	if _, err := st.IngestBatch(ctx, "org_leg", "legacy-org", "n2:1", nil, []otelwire.TraceBundle{{
		OrgID: "org_leg", ServiceID: "svc_api", ServiceName: "frontend-api", EnvironmentID: "env_prod",
		InstanceID: "berth-edge", TraceID: tid, RequestID: "ReqLive9988",
		RootSpanName: "GET /emit", RootKind: "server", HTTPMethod: "GET", HTTPStatus: 200,
		Status: "ok", StartedAtNS: now.UnixNano(), DurationUS: 15_000, SpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "1111111111111111", ServiceID: "svc_api", ServiceName: "frontend-api",
			EnvironmentID: "env_prod", Name: "GET /emit", Kind: "server",
			StartUnixNS: now.UnixNano(), DurationUS: 15_000, Status: "ok",
			Attributes: map[string]string{"berth.edge": "true", "berth.request_id": "ReqLive9988"},
		}},
	}}, now); err != nil {
		t.Fatal(err)
	}

	detail, err := st.GetTrace(ctx, "org_leg", "legacy-org", tid)
	if err != nil {
		t.Fatal(err)
	}
	if detail.RequestID != "ReqLive9988" || len(detail.Spans) != 2 {
		t.Fatalf("stitched GetTrace = %+v, want RequestID=ReqLive9988 and 2 spans", detail)
	}

	// Filter by raw RequestID, full X-Berth-Id, and by TraceID box holding X-Berth-Id.
	for name, f := range map[string]TraceFilter{
		"raw request_id":       {RequestID: "ReqLive9988"},
		"full X-Berth-Id":      {RequestID: "401a9e65::dep_1::ReqLive9988"},
		"trace_id box raw rid": {TraceID: "ReqLive9988"},
		"trace_id box berthId": {TraceID: "401a9e65::dep_1::ReqLive9988"},
		"exact trace_id":       {TraceID: tid},
	} {
		items, err := st.QueryTraces(ctx, "org_leg", "legacy-org", f)
		if err != nil {
			t.Fatalf("%s: err=%v", name, err)
		}
		if len(items) != 1 || items[0].TraceID != tid || items[0].RequestID != "ReqLive9988" {
			t.Fatalf("%s: got %+v", name, items)
		}
	}

	// Malformed or oversized request_id filters must return 0 traces rather than falling back to unfiltered results.
	for _, bad := range []string{"401a9e65::dep_1::", strings.Repeat("a", 200)} {
		items, err := st.QueryTraces(ctx, "org_leg", "legacy-org", TraceFilter{RequestID: bad})
		if err != nil {
			t.Fatalf("bad request_id %q: err=%v", bad, err)
		}
		if len(items) != 0 {
			t.Fatalf("bad request_id %q returned %d unfiltered traces", bad, len(items))
		}
	}
}

func TestIngestNormalizesZeroSpanStartNSAndDiskUsageRejectsEmptyOrgID(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Issue 11: DiskUsageBytes rejects empty orgID with core.ErrInvalid.
	if _, err := st.DiskUsageBytes("", "acme"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("DiskUsageBytes empty orgID = %v, want core.ErrInvalid", err)
	}
	if _, err := st.DiskUsageBytes("   ", "acme"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("DiskUsageBytes whitespace orgID = %v, want core.ErrInvalid", err)
	}

	// Issue 10: Child span with StartUnixNS == 0 is normalized to incomingStart on insert so
	// QueryTraces(ServiceID, From) finds it via the indexed trace_spans range scan.
	const tid = "abcdef0123456789abcdef0123456789"
	if _, err := st.IngestBatch(ctx, "org_a", "acme", "b_zero", nil, []otelwire.TraceBundle{{
		OrgID:         "org_a",
		OrgSlug:       "acme",
		TraceID:       tid,
		ServiceID:     "svc_web",
		ServiceName:   "web",
		EnvironmentID: "env_prod",
		RootSpanName:  "GET /zero",
		Status:        "ok",
		StartedAtNS:   now.UnixNano(),
		DurationUS:    10_000,
		SpanCount:     2,
		Spans: []otelwire.SpanWire{
			{
				SpanID:        "1111111111111111",
				ServiceID:     "svc_web",
				EnvironmentID: "env_prod",
				Name:          "GET /zero",
				Kind:          "server",
				StartUnixNS:   now.UnixNano(),
				DurationUS:    10_000,
				Status:        "ok",
			},
			{
				SpanID:        "2222222222222222",
				ParentSpanID:  "1111111111111111",
				ServiceID:     "svc_db",
				EnvironmentID: "env_prod",
				Name:          "SELECT 1",
				Kind:          "client",
				StartUnixNS:   0, // missing span timestamp -> normalized to incomingStart
				DurationUS:    2_000,
				Status:        "ok",
			},
		},
	}}, now); err != nil {
		t.Fatalf("IngestBatch: %v", err)
	}

	traces, err := st.QueryTraces(ctx, "org_a", "acme", TraceFilter{
		ServiceID:     "svc_db",
		EnvironmentID: "env_prod",
		From:          now.Add(-time.Minute),
		To:            now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("QueryTraces(svc_db, From): %v", err)
	}
	if len(traces) != 1 || traces[0].TraceID != tid {
		t.Fatalf("QueryTraces missed child span with zero StartUnixNS: %+v", traces)
	}
	detail, err := st.GetTrace(ctx, "org_a", "acme", tid)
	if err != nil || len(detail.Spans) != 2 {
		t.Fatalf("GetTrace = %+v err=%v", detail, err)
	}
	for _, sp := range detail.Spans {
		if sp.StartUnixNS != now.UnixNano() {
			t.Fatalf("span %s StartUnixNS = %d, want %d", sp.SpanID, sp.StartUnixNS, now.UnixNano())
		}
	}
}
