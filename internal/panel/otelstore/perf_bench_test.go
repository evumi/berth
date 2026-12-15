package otelstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/otelwire"
)

func BenchmarkOTelStoreQueryTraces(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st, err := Open(b.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })

	// Seed 20,000 traces across 20 services with 2 spans each (40,000 trace_spans rows).
	// Target service "svc_rare" appears in ~200 traces (half as root, half as child span).
	const totalTraces = 20000
	const chunk = 500
	for start := 0; start < totalTraces; start += chunk {
		bundles := make([]otelwire.TraceBundle, chunk)
		for i := 0; i < chunk; i++ {
			idx := start + i
			ts := now.Add(-time.Duration(totalTraces-idx) * time.Second).UnixNano()
			rootSvc := fmt.Sprintf("svc_common_%02d", idx%18)
			childSvc := fmt.Sprintf("svc_common_%02d", (idx+1)%18)
			if idx%200 == 0 {
				rootSvc = "svc_rare"
			} else if idx%200 == 100 {
				childSvc = "svc_rare"
			}
			tid := fmt.Sprintf("%032x", idx+1)
			bundles[i] = otelwire.TraceBundle{
				OrgID:         "org_a",
				OrgSlug:       "acme",
				ServiceID:     rootSvc,
				ServiceName:   rootSvc,
				EnvironmentID: "env_prod",
				TraceID:       tid,
				RootSpanName:  "GET /api/items",
				RootKind:      "server",
				HTTPMethod:    "GET",
				HTTPRoute:     "/api/items",
				HTTPStatus:    200,
				Status:        "ok",
				StartedAtNS:   ts,
				DurationUS:    20000,
				SpanCount:     2,
				Spans: []otelwire.SpanWire{
					{
						SpanID:        fmt.Sprintf("%016x", idx*2+1),
						ServiceID:     rootSvc,
						ServiceName:   rootSvc,
						EnvironmentID: "env_prod",
						Name:          "GET /api/items",
						Kind:          "server",
						StartUnixNS:   ts,
						DurationUS:    20000,
						Status:        "ok",
					},
					{
						SpanID:        fmt.Sprintf("%016x", idx*2+2),
						ParentSpanID:  fmt.Sprintf("%016x", idx*2+1),
						ServiceID:     childSvc,
						ServiceName:   childSvc,
						EnvironmentID: "env_prod",
						Name:          "POST /internal/lookup",
						Kind:          "client",
						StartUnixNS:   ts + 1_000_000,
						DurationUS:    10000,
						Status:        "ok",
					},
				},
			}
		}
		if _, err := st.IngestBatch(ctx, "org_a", "acme", fmt.Sprintf("seed:%d", start), nil, bundles, now); err != nil {
			b.Fatal(err)
		}
	}

	b.Run("ServiceAndEnv", func(b *testing.B) {
		f := TraceFilter{
			ServiceID:     "svc_rare",
			EnvironmentID: "env_prod",
			Limit:         50,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, err := st.QueryTraces(ctx, "org_a", "acme", f)
			if err != nil || len(got) != 50 {
				b.Fatalf("QueryTraces failed: len=%d err=%v", len(got), err)
			}
		}
	})

	b.Run("ProjectServices", func(b *testing.B) {
		f := TraceFilter{
			ProjectServiceIDs: []string{"svc_rare", "svc_nonexistent"},
			Limit:             50,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, err := st.QueryTraces(ctx, "org_a", "acme", f)
			if err != nil || len(got) != 50 {
				b.Fatalf("QueryTraces(ProjectServices) failed: len=%d err=%v", len(got), err)
			}
		}
	})
}

func BenchmarkOTelStoreWarmREDQuery(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC)
	st, err := Open(b.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })

	// Populate 60 days of hot hourly RED buckets (60 * 24 = 1,440 hours x 4 ops = 5,760 rows).
	from := now.AddDate(0, 0, -60).Truncate(24 * time.Hour)
	hist := make([]uint32, otelwire.NumHistBuckets)
	hist[4] = 10
	for day := 0; day <= 60; day++ {
		dayTime := from.AddDate(0, 0, day)
		maxHr := 24
		if day == 60 {
			maxHr = now.Hour()
		}
		buckets := make([]otelwire.REDBucket, 0, maxHr*4)
		for hr := 0; hr < maxHr; hr++ {
			ts := dayTime.Add(time.Duration(hr) * time.Hour).Unix()
			for op := 0; op < 4; op++ {
				buckets = append(buckets, otelwire.REDBucket{
					OrgID:         "org_a",
					OrgSlug:       "acme",
					ServiceID:     "svc_api",
					EnvironmentID: "env_prod",
					BucketUnix:    ts,
					Operation:     fmt.Sprintf("GET /api/op-%d", op),
					Requests:      10,
					Errors:        0,
					DurationSumUS: 100000,
					DurationMaxUS: 20000,
					Hist:          hist,
				})
			}
		}
		if len(buckets) > 0 {
			if _, err := st.IngestBatch(ctx, "org_a", "acme", fmt.Sprintf("red:%d", day), buckets, nil, now); err != nil {
				b.Fatal(err)
			}
		}
	}
	// Roll up all completed days to warm yearly shard so watermark == todaySec while hot rows stay retained.
	if err := st.RollupWarm(ctx, "org_a", "acme", now); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := st.QueryRED(ctx, "org_a", "acme", "svc_api", "env_prod", from, now)
		if err != nil || res.TotalRequests == 0 {
			b.Fatalf("QueryRED failed: res=%+v err=%v", res, err)
		}
	}
}

func TestOTelStorePerfInvariants(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, err = st.IngestBatch(ctx, "org_a", "acme", "b_inv", nil, []otelwire.TraceBundle{{
		OrgID: "org_a", OrgSlug: "acme", TraceID: "0102030405060708090a0b0c0d0e0f10",
		ServiceID: "svc_web", EnvironmentID: "env_prod", RootSpanName: "GET /", Status: "ok",
		StartedAtNS: now.UnixNano(), DurationUS: 5000, SpanCount: 2,
		Spans: []otelwire.SpanWire{
			{SpanID: "1111111111111111", ServiceID: "svc_web", EnvironmentID: "env_prod", Name: "GET /", StartUnixNS: now.UnixNano(), DurationUS: 5000, Status: "ok"},
			{SpanID: "2222222222222222", ParentSpanID: "1111111111111111", ServiceID: "svc_db", EnvironmentID: "env_prod", Name: "SELECT", StartUnixNS: now.UnixNano() + 1000, DurationUS: 2000, Status: "ok"},
		},
	}}, now)
	if err != nil {
		t.Fatal(err)
	}

	// 1. DiskUsageBytes matches OrgUsage.TotalBytes and enforces cross-tenant org ownership.
	usage, err := st.OrgUsage(ctx, "org_a", "acme", DefaultMaxBytesPerOrg, DefaultRetentionDays)
	if err != nil {
		t.Fatal(err)
	}
	fastBytes, err := st.DiskUsageBytes("org_a", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if fastBytes != usage.TotalBytes || fastBytes <= 0 {
		t.Fatalf("DiskUsageBytes = %d, OrgUsage.TotalBytes = %d", fastBytes, usage.TotalBytes)
	}
	if _, err := st.DiskUsageBytes("org_other", "acme"); !errors.Is(err, ErrOrgMismatch) {
		t.Fatalf("expected ErrOrgMismatch on cross-tenant DiskUsageBytes, got %v", err)
	}

	// 2. Verify QueryTraces UNION query plan uses indexes on both trace_summaries and trace_spans.
	h, release, err := st.acquire(ctx, "org_a", "acme", false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	db, err := h.getTracesDB(ctx, false, now)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, `EXPLAIN QUERY PLAN
		SELECT ts.id FROM trace_summaries ts
		WHERE ts.id IN (
			SELECT id FROM trace_summaries WHERE service_id = ? AND environment_id = ? AND started_at_ns >= ? AND started_at_ns <= ?
			UNION
			SELECT trace_row_id FROM trace_spans WHERE service_id = ? AND environment_id = ? AND start_ns >= ?
		)
		ORDER BY ts.started_at_ns DESC, ts.id DESC LIMIT 50`,
		"svc_db", "env_prod", now.Add(-time.Hour).UnixNano(), now.UnixNano(),
		"svc_db", "env_prod", now.Add(-time.Hour).UnixNano())
	if err != nil {
		t.Fatal(err)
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
	plan := strings.Join(details, "\n")
	if strings.Contains(plan, "SCAN trace_summaries") || strings.Contains(plan, "SCAN trace_spans") {
		t.Fatalf("expected indexed plan with zero full table scans, got:\n%s", plan)
	}
}
