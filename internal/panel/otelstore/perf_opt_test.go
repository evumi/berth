package otelstore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

func TestOTelStoreDualPoolLazyOpenAndSchemaGate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	st, err := Open(dir, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed both traces.db and metrics.db.
	_, err = st.IngestBatch(ctx, "org_1", "acme", "b:init",
		[]otelwire.REDBucket{{
			OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			BucketUnix: now.Unix(), Operation: "GET /", Requests: 10, DurationSumUS: 5000,
			Hist: histFromUS(500),
		}},
		[]otelwire.TraceBundle{{
			OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			TraceID: "11111111111111111111111111111111", RootSpanName: "GET /", Status: "ok",
			StartedAtNS: now.UnixNano(), DurationUS: 500, SpanCount: 1,
		}},
		now,
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Reopen and run QueryRED only: traces.db must remain lazily unopened.
	st2, err := Open(dir, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	red, err := st2.QueryRED(ctx, "org_1", "acme", "svc_1", "env_1", now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || red.TotalRequests != 10 {
		t.Fatalf("QueryRED = %+v, err=%v", red, err)
	}
	st2.mu.Lock()
	h := st2.bySlug["acme"]
	st2.mu.Unlock()
	if h == nil {
		t.Fatal("expected pooled handle")
	}
	h.dbMu.Lock()
	if h.tracesDB != nil || h.tracesReadDB != nil {
		h.dbMu.Unlock()
		t.Fatal("QueryRED eagerly opened traces.db")
	}
	if h.metricsDB == nil || h.metricsReadDB == nil || h.metricsReadDB.Stats().MaxOpenConnections != 4 {
		h.dbMu.Unlock()
		t.Fatalf("metrics dual pool not configured: w=%v r=%v", h.metricsDB, h.metricsReadDB)
	}
	h.dbMu.Unlock()

	var qonly int
	if err := h.metricsReadDB.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&qonly); err != nil || qonly != 1 {
		t.Fatalf("metricsReadDB query_only = %d, err=%v", qonly, err)
	}
}

func TestExportTracesInRangeDoesNotBlockConcurrentIngest(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return base.Add(time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const total = 300 // > 256 chunk size
	bundles := make([]otelwire.TraceBundle, 0, total)
	for i := range total {
		ts := base.Add(time.Duration(i) * time.Second).UnixNano()
		bundles = append(bundles, otelwire.TraceBundle{
			OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			TraceID: fmt.Sprintf("%032x", i+1), RootSpanName: "GET /", Status: "ok",
			StartedAtNS: ts, DurationUS: 1000, SpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: fmt.Sprintf("%016x", i+1), ServiceID: "svc_1", EnvironmentID: "env_1",
				Name: "GET /", StartUnixNS: ts, DurationUS: 1000, Status: "ok",
			}},
		})
	}
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "b:seed", nil, bundles, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	var exported int
	var wroteConcurrently bool
	err = st.ExportTracesInRange(ctx, "org_1", "acme", base.Unix()-60, base.Add(time.Hour).Unix(), func(row ArchivedTraceRow) error {
		exported++
		if exported == 1 {
			done := make(chan error, 1)
			go func() {
				_, ierr := st.IngestBatch(ctx, "org_1", "acme", "b:live", nil, []otelwire.TraceBundle{{
					OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1",
					TraceID: fmt.Sprintf("%032x", 9999), RootSpanName: "live", Status: "ok",
					StartedAtNS: base.Add(2 * time.Hour).UnixNano(), DurationUS: 500, SpanCount: 1,
				}}, base.Add(2*time.Hour))
				done <- ierr
			}()
			select {
			case ierr := <-done:
				if ierr != nil {
					return ierr
				}
				wroteConcurrently = true
			case <-time.After(5 * time.Second):
				return fmt.Errorf("concurrent IngestBatch blocked by ExportTracesInRange")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ExportTracesInRange: %v", err)
	}
	if exported != total {
		t.Fatalf("exported = %d, want %d", exported, total)
	}
	if !wroteConcurrently {
		t.Fatal("concurrent write did not complete during export callback")
	}
}

func TestServiceMapPreaggStitchedAndLegacyFallback(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return base.Add(5 * time.Minute) }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Cross-node stitched trace where child arrives BEFORE parent (reverse order!).
	t0 := base.UnixNano()
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "b:child", nil, []otelwire.TraceBundle{{
		OrgID: "org_1", ServiceID: "svc_api", ServiceName: "api", EnvironmentID: "env_prod",
		TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RootSpanName: "GET /users", Status: "error",
		StartedAtNS: t0 + 1000, DurationUS: 15_000, SpanCount: 1, ErrorSpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "0002", ParentSpanID: "0001", ServiceID: "svc_api", ServiceName: "api", EnvironmentID: "env_prod",
			Name: "GET /users", StartUnixNS: t0 + 1000, DurationUS: 15_000, Status: "error",
		}},
	}}, base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "b:parent", nil, []otelwire.TraceBundle{{
		OrgID: "org_1", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
		TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RootSpanName: "GET /", Status: "ok",
		StartedAtNS: t0, DurationUS: 30_000, SpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "0001", ParentSpanID: "", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
			Name: "GET /", StartUnixNS: t0, DurationUS: 30_000, Status: "ok",
		}},
	}}, base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	edges, err := st.QueryServiceMap(ctx, "org_1", "acme", nil, "env_prod", base.Add(-time.Minute), base.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) != 1 || edges[0].SourceServiceID != "svc_web" || edges[0].TargetServiceID != "svc_api" || edges[0].Calls != 1 || edges[0].Errors != 1 {
		t.Fatalf("stitched preagg service map = %+v", edges)
	}

	// Simulate legacy DB with empty service_map_1h: QueryServiceMap falls back seamlessly to trace_spans.
	h, release, err := st.acquire(ctx, "org_1", "acme", false)
	if err != nil {
		t.Fatal(err)
	}
	wdb, err := h.getTracesDB(ctx, false, base)
	if err != nil {
		release()
		t.Fatal(err)
	}
	if _, err := wdb.ExecContext(ctx, `DELETE FROM service_map_1h`); err != nil {
		release()
		t.Fatal(err)
	}
	release()

	fallbackEdges, err := st.QueryServiceMap(ctx, "org_1", "acme", nil, "env_prod", base.Add(-time.Minute), base.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(fallbackEdges) != 1 || fallbackEdges[0].SourceServiceID != "svc_web" || fallbackEdges[0].TargetServiceID != "svc_api" || fallbackEdges[0].Calls != 1 || fallbackEdges[0].Errors != 1 {
		t.Fatalf("legacy fallback service map = %+v", fallbackEdges)
	}
}

func TestBatchPreAggregationAndQueryIndexPlans(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Duplicate RED buckets in one batch and duplicate error fingerprints in one batch.
	redBatch := make([]otelwire.REDBucket, 20)
	for i := range redBatch {
		redBatch[i] = otelwire.REDBucket{
			OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			BucketUnix: now.Add(-time.Duration(i%5) * time.Minute).Unix(),
			Operation:  "GET /items", Requests: 3, Errors: 1, DurationSumUS: 3000, DurationMaxUS: int64(1000 + i*10),
			Hist: histFromUS(1000),
		}
	}
	errTraces := make([]otelwire.TraceBundle, 15)
	for i := range errTraces {
		ts := now.Add(-time.Duration(i) * time.Second).UnixNano()
		errTraces[i] = otelwire.TraceBundle{
			OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			TraceID: fmt.Sprintf("%032x", i+1), RootSpanName: "GET /boom", Status: "error",
			StartedAtNS: ts, DurationUS: 5000, SpanCount: 1, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: fmt.Sprintf("%016x", i+1), ServiceID: "svc_1", EnvironmentID: "env_1",
				Name: "GET /boom", StartUnixNS: ts, DurationUS: 5000, Status: "error",
				Events: []core.OTelSpanEvent{{
					Name:       "exception",
					TimeUnixNS: ts,
					Attributes: map[string]string{
						"exception.type":    "RuntimeError",
						"exception.message": "db pool exhausted",
					},
				}},
			}},
		}
	}
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "b:agg", redBatch, errTraces, now); err != nil {
		t.Fatal(err)
	}

	red, err := st.QueryRED(ctx, "org_1", "acme", "svc_1", "env_1", now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || red.TotalRequests != 60 || red.TotalErrors != 20 {
		t.Fatalf("pre-aggregated RED = %+v, err=%v", red, err)
	}
	errs, err := st.QueryErrors(ctx, "org_1", "acme", ErrorFilter{ServiceID: "svc_1", EnvironmentID: "env_1"})
	if err != nil || len(errs.Items) != 1 || errs.Items[0].TotalCount != 15 {
		t.Fatalf("pre-aggregated errors = %+v, err=%v", errs, err)
	}
	usage, err := st.OrgUsage(ctx, "org_1", "acme", 100<<20, 90)
	if err != nil || usage.TraceCount != 15 || usage.OldestTraceAt == nil {
		t.Fatalf("OrgUsage = %+v, err=%v", usage, err)
	}

	// Verify EXPLAIN QUERY PLAN uses covering span index and error retention indexes.
	h, release, err := st.acquire(ctx, "org_1", "acme", false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	rdb, err := h.getTracesReadDB(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	checkPlan := func(name, query string, wantSubstr string, args ...any) {
		t.Helper()
		rows, err := rdb.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("%s explain err: %v", name, err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		joined := strings.Join(details, " | ")
		if !strings.Contains(joined, wantSubstr) {
			t.Errorf("%s plan = %s, want %q", name, joined, wantSubstr)
		}
	}
	checkPlan("trace_spans covering index",
		`SELECT trace_row_id FROM trace_spans WHERE service_id = ? AND environment_id = ? AND start_ns >= ? AND start_ns <= ?`,
		"COVERING INDEX idx_trace_spans_svc_env_time_row", "svc_1", "env_1", int64(0), now.UnixNano())
	checkPlan("error_buckets_1h org_ts index",
		`SELECT issue_id, bucket_ts FROM error_buckets_1h WHERE org_id = ? AND bucket_ts < ? LIMIT 2000`,
		"idx_error_buckets_org_ts", "org_1", now.UnixMilli())
	checkPlan("error_issues last_seen index",
		`SELECT id FROM error_issues WHERE last_seen_at < ? ORDER BY last_seen_at ASC LIMIT 500`,
		"idx_error_issues_last_seen", now.UnixMilli())
	checkPlan("error_issues status_last_seen index",
		`SELECT id, last_seen_at FROM error_issues WHERE status IN ('resolved', 'ignored') ORDER BY last_seen_at ASC LIMIT 200`,
		"idx_error_issues_status_last_seen")
}

func BenchmarkOTelStoreIngestBatchAndServiceMap(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	st, err := Open(b.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()

	// Seed 200 cross-service traces so QueryServiceMap benchmarks pre-aggregated path.
	for round := range 20 {
		var traces []otelwire.TraceBundle
		for i := range 10 {
			id := round*10 + i + 1
			ts := now.Add(-time.Duration(id) * time.Second).UnixNano()
			traces = append(traces, otelwire.TraceBundle{
				OrgID: "org_b", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod",
				TraceID: fmt.Sprintf("%032x", id), RootSpanName: "GET /", Status: "ok",
				StartedAtNS: ts, DurationUS: 10_000, SpanCount: 2,
				Spans: []otelwire.SpanWire{
					{SpanID: "0001", ServiceID: "svc_web", ServiceName: "web", EnvironmentID: "env_prod", Name: "GET /", StartUnixNS: ts, DurationUS: 10_000, Status: "ok"},
					{SpanID: "0002", ParentSpanID: "0001", ServiceID: "svc_api", ServiceName: "api", EnvironmentID: "env_prod", Name: "GET /data", StartUnixNS: ts + 100, DurationUS: 5_000, Status: "ok"},
				},
			})
		}
		if _, err := st.IngestBatch(ctx, "org_b", "bench", fmt.Sprintf("seed:%d", round), nil, traces, now); err != nil {
			b.Fatal(err)
		}
	}

	b.Run("QueryServiceMap", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			edges, err := st.QueryServiceMap(ctx, "org_b", "bench", nil, "env_prod", now.Add(-time.Hour), now)
			if err != nil || len(edges) != 1 {
				b.Fatalf("QueryServiceMap = %+v, %v", edges, err)
			}
		}
	})

	b.Run("IngestDuplicateREDAndErrors", func(b *testing.B) {
		red := make([]otelwire.REDBucket, 60)
		for i := range red {
			red[i] = otelwire.REDBucket{
				OrgID: "org_b", ServiceID: "svc_web", EnvironmentID: "env_prod",
				BucketUnix: now.Add(-time.Duration(i) * time.Minute).Unix(),
				Operation:  "GET /", Requests: 5, Errors: 1, DurationSumUS: 5000,
				Hist: histFromUS(1000),
			}
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := st.IngestBatch(ctx, "org_b", "bench", fmt.Sprintf("red:%d", i), red, nil, now); err != nil {
				b.Fatal(err)
			}
		}
	})
}
