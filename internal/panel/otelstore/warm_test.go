package otelstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func TestWarmYearlyRollupSeal3YearQueryAndExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 5, 14, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Ingest RED buckets spanning Dec 30-31 2025, Jan 2 2026, and live today (Jan 5 2026).
	dayDec30 := time.Date(2025, 12, 30, 10, 0, 0, 0, time.UTC)
	dayDec31 := time.Date(2025, 12, 31, 22, 0, 0, 0, time.UTC)
	dayJan02 := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
	dayJan05 := time.Date(2026, 1, 5, 13, 0, 0, 0, time.UTC)

	buckets := []otelwire.REDBucket{
		{OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod", BucketUnix: dayDec30.Unix(), Operation: "GET /items", Requests: 100, Errors: 2, DurationSumUS: 500_000, DurationMaxUS: 10_000, Hist: histFromUS(5000)},
		{OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod", BucketUnix: dayDec31.Unix(), Operation: "GET /items", Requests: 200, Errors: 4, DurationSumUS: 1_200_000, DurationMaxUS: 15_000, Hist: histFromUS(6000)},
		{OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod", BucketUnix: dayJan02.Unix(), Operation: "POST /orders", Requests: 50, Errors: 1, DurationSumUS: 400_000, DurationMaxUS: 20_000, Hist: histFromUS(8000)},
		{OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod", BucketUnix: dayJan05.Unix(), Operation: "GET /items", Requests: 25, Errors: 0, DurationSumUS: 100_000, DurationMaxUS: 5_000, Hist: histFromUS(4000)},
	}
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "n1:1", buckets, nil, now); err != nil {
		t.Fatalf("IngestBatch: %v", err)
	}

	// PruneOrgWithWarm rolls up completed days BEFORE hot deletes, and seals 2025 (past Jan 1 + 24h).
	if _, err := st.PruneOrgWithWarm(ctx, "org_1", "acme", 90, 1095, 100<<20, now); err != nil {
		t.Fatalf("PruneOrgWithWarm: %v", err)
	}

	// Verify stats-2025.db is sealed immutable and stats-2026.db is active writable.
	p2025 := filepath.Join(st.orgDir("acme"), "stats-2025.db")
	meta2025, err := telemetry.ReadShardMeta(ctx, p2025)
	if err != nil || !meta2025.Sealed {
		t.Fatalf("2025 meta = %+v, err=%v (want sealed)", meta2025, err)
	}
	p2026 := filepath.Join(st.orgDir("acme"), "stats-2026.db")
	meta2026, err := telemetry.ReadShardMeta(ctx, p2026)
	if err != nil || meta2026.Sealed {
		t.Fatalf("2026 meta = %+v, err=%v (want active unsealed)", meta2026, err)
	}

	// Advance clock 120 days (hot 90d metrics expire!) and prune again.
	now = time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	if _, err := st.PruneOrgWithWarm(ctx, "org_1", "acme", 90, 1095, 100<<20, now); err != nil {
		t.Fatalf("PruneOrgWithWarm +120d: %v", err)
	}

	// QueryRED over 1 year spans both sealed 2025 and 2026 warm shards even though hot 1h rows were pruned!
	sum, err := st.QueryRED(ctx, "org_1", "acme", "svc_api", "env_prod", now.Add(-365*24*time.Hour), now)
	if err != nil {
		t.Fatalf("QueryRED 1y: %v", err)
	}
	if sum.ResolutionSeconds != 86400 {
		t.Fatalf("ResolutionSeconds = %d, want 86400", sum.ResolutionSeconds)
	}
	if sum.TotalRequests != 375 || sum.TotalErrors != 7 {
		t.Fatalf("1y totals = req:%d err:%d, want 375/7", sum.TotalRequests, sum.TotalErrors)
	}
	if len(sum.Series) != 4 {
		t.Fatalf("expected 4 daily series points, got %d", len(sum.Series))
	}

	// Ingest live data for today (2026-05-10) without running RollupWarm yet: 1y query still folds today live!
	liveBucket := []otelwire.REDBucket{
		{OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod", BucketUnix: now.Add(-10 * time.Minute).Unix(), Operation: "GET /items", Requests: 10, Errors: 1, DurationSumUS: 50_000, DurationMaxUS: 8_000, Hist: histFromUS(5000)},
	}
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "n1:2", liveBucket, nil, now); err != nil {
		t.Fatalf("IngestBatch live: %v", err)
	}
	sum2, err := st.QueryRED(ctx, "org_1", "acme", "svc_api", "env_prod", now.Add(-365*24*time.Hour), now)
	if err != nil {
		t.Fatalf("QueryRED 1y + live: %v", err)
	}
	if sum2.TotalRequests != 385 || sum2.TotalErrors != 8 {
		t.Fatalf("1y+live totals = req:%d err:%d, want 385/8", sum2.TotalRequests, sum2.TotalErrors)
	}

	// Late-arriving data for an unsealed past day (2026-05-08) re-rolls cleanly without double counting.
	lateDay := time.Date(2026, 5, 8, 9, 0, 0, 0, time.UTC)
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "n1:3", []otelwire.REDBucket{
		{OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod", BucketUnix: lateDay.Unix(), Operation: "GET /items", Requests: 15, Errors: 0, DurationSumUS: 75_000, Hist: histFromUS(5000)},
	}, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupWarm(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	// Idempotent second rollup must not double-count.
	if err := st.RollupWarm(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	sum3, err := st.QueryRED(ctx, "org_1", "acme", "svc_api", "env_prod", now.Add(-365*24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if sum3.TotalRequests != 400 {
		t.Fatalf("after idempotent late rollup req = %d, want 400", sum3.TotalRequests)
	}

	// OrgUsage reports warm bytes separately from hot TotalBytes.
	u, err := st.OrgUsage(ctx, "org_1", "acme", 100<<20, 90)
	if err != nil || u.WarmBytes == 0 {
		t.Fatalf("OrgUsage warm bytes = %d, err=%v", u.WarmBytes, err)
	}

	// Cross-tenant query on org_2 against acme slug must fail with ErrOrgMismatch.
	if _, err := st.QueryRED(ctx, "org_2", "acme", "svc_api", "env_prod", now.Add(-365*24*time.Hour), now); !errors.Is(err, ErrOrgMismatch) {
		t.Fatalf("cross-tenant warm QueryRED got %v, want ErrOrgMismatch", err)
	}

	// Advance to 2029-05-10 (>3 years after 2025-12-31): stats-2025.db is expired & deleted, stats-2026.db retained!
	now = time.Date(2029, 5, 10, 12, 0, 0, 0, time.UTC)
	if _, err := st.PruneOrgWithWarm(ctx, "org_1", "acme", 90, 1095, 100<<20, now); err != nil {
		t.Fatalf("PruneOrgWithWarm 3y expiry: %v", err)
	}
	if _, err := os.Stat(p2025); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stats-2025.db to be expired and removed, stat err=%v", err)
	}
	if _, err := os.Stat(p2026); err != nil {
		t.Fatalf("expected stats-2026.db to remain within 3y retention: %v", err)
	}

	// Late bucket arriving for an already-pruned day must NOT overwrite warm stats-2026.db!
	latePrunedDay := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	if _, err := st.IngestBatch(ctx, "org_1", "acme", "n1:late-pruned", []otelwire.REDBucket{
		{OrgID: "org_1", ServiceID: "svc_api", EnvironmentID: "env_prod", BucketUnix: latePrunedDay.Unix(), Operation: "POST /orders", Requests: 1, DurationSumUS: 1000, Hist: histFromUS(1000)},
	}, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupWarm(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	sumCheck, err := st.QueryRED(ctx, "org_1", "acme", "svc_api", "env_prod", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if sumCheck.TotalRequests < 50 {
		t.Fatalf("late pruned bucket wiped warm day total: got %d, want >= 50", sumCheck.TotalRequests)
	}
}

func TestPausePruneProtectsTracesOnSizeCapAndQueryREDWithRetention(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pause prune with watermark=0: even under tiny maxBytes (1 byte), unarchived traces MUST NOT be evicted!
	st.SetColdArchiveGuard(func(context.Context, string) (int64, bool) { return 0, true })
	old20d := now.Add(-20 * 24 * time.Hour)
	if _, err := st.IngestBatch(ctx, "org_p", "pauseorg", "b1", []otelwire.REDBucket{{
		OrgID: "org_p", ServiceID: "svc_1", EnvironmentID: "env_1", BucketUnix: old20d.Unix(),
		Operation: "GET /x", Requests: 42, DurationSumUS: 42000, Hist: histFromUS(1000),
	}}, []otelwire.TraceBundle{{
		OrgID: "org_p", OrgSlug: "pauseorg", TraceID: "11111111111111111111111111111111",
		ServiceID: "svc_1", EnvironmentID: "env_1", RootSpanName: "GET /x", Status: "ok",
		StartedAtNS: old20d.UnixNano(), DurationUS: 1000, SpanCount: 1,
	}}, now); err != nil {
		t.Fatal(err)
	}
	// Prune with 14d hot retention, 1095d warm, and 1-byte cap:
	// - Traces stay protected (pause_prune wm=0)
	// - RED 1h for old20d is rolled up into warm 1d BEFORE hot 1h is pruned at 14d!
	deleted, err := st.PruneOrgWithWarm(ctx, "org_p", "pauseorg", 14, 1095, 1, now)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 0 {
		t.Fatalf("pause_prune size cap deleted %d unarchived traces, want 0", deleted)
	}
	// QueryREDWithRetention(hotRetentionDays=14) over 25d (<=30d) MUST route to 1d warm tier and find 42 requests!
	red, err := st.QueryREDWithRetention(ctx, "org_p", "pauseorg", "svc_1", "env_1", now.Add(-25*24*time.Hour), now, 14)
	if err != nil {
		t.Fatal(err)
	}
	if red.ResolutionSeconds != 86400 || red.TotalRequests != 42 {
		t.Fatalf("QueryREDWithRetention(14d) = res:%d req:%d, want res:86400 req:42", red.ResolutionSeconds, red.TotalRequests)
	}
}

func TestSealedYearLateArrivalsPreservedInQueryRED1dAndErrors(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dec31H10 := time.Date(2025, 12, 31, 10, 0, 0, 0, time.UTC)
	dec31H22 := time.Date(2025, 12, 31, 22, 0, 0, 0, time.UTC)

	// 1. Seed initial 2025-12-31 RED & error trace, then roll up + seal 2025.
	if _, err := st.IngestBatch(ctx, "org_s", "sealedotel", "b1", []otelwire.REDBucket{{
		OrgID: "org_s", ServiceID: "svc_api", EnvironmentID: "env_prod",
		BucketUnix: dec31H10.Unix(), Operation: "GET /items",
		Requests: 100, Errors: 2, DurationSumUS: 500_000, DurationMaxUS: 10_000, Hist: histFromUS(5000),
	}}, []otelwire.TraceBundle{{
		OrgID: "org_s", OrgSlug: "sealedotel", TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ServiceID: "svc_api", EnvironmentID: "env_prod", RootSpanName: "GET /items", Status: "error",
		ErrorType: "TimeoutError", ErrorMessage: "db timeout",
		StartedAtNS: dec31H10.UnixNano(), DurationUS: 5000, SpanCount: 1, ErrorSpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "1111111111111111", ServiceID: "svc_api", EnvironmentID: "env_prod",
			Name: "GET /items", Kind: "server", StartUnixNS: dec31H10.UnixNano(), DurationUS: 5000, Status: "error",
			StatusMessage: "db timeout",
		}},
	}}, now); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupWarm(ctx, "org_s", "sealedotel", now); err != nil {
		t.Fatal(err)
	}
	p2025 := filepath.Join(st.orgDir("sealedotel"), "stats-2025.db")
	meta2025, err := telemetry.ReadShardMeta(ctx, p2025)
	if err != nil || !meta2025.Sealed {
		t.Fatalf("expected stats-2025.db sealed, meta=%+v err=%v", meta2025, err)
	}

	// 2. Late-arriving 2025-12-31 RED & error trace arrive while still inside hot retention.
	if _, err := st.IngestBatch(ctx, "org_s", "sealedotel", "b2", []otelwire.REDBucket{{
		OrgID: "org_s", ServiceID: "svc_api", EnvironmentID: "env_prod",
		BucketUnix: dec31H22.Unix(), Operation: "GET /items",
		Requests: 60, Errors: 3, DurationSumUS: 300_000, DurationMaxUS: 12_000, Hist: histFromUS(5000),
	}}, []otelwire.TraceBundle{{
		OrgID: "org_s", OrgSlug: "sealedotel", TraceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ServiceID: "svc_api", EnvironmentID: "env_prod", RootSpanName: "GET /items", Status: "error",
		ErrorType: "TimeoutError", ErrorMessage: "db timeout",
		StartedAtNS: dec31H22.UnixNano(), DurationUS: 6000, SpanCount: 1, ErrorSpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "2222222222222222", ServiceID: "svc_api", EnvironmentID: "env_prod",
			Name: "GET /items", Kind: "server", StartUnixNS: dec31H22.UnixNano(), DurationUS: 6000, Status: "error",
			StatusMessage: "db timeout",
		}},
	}}, now); err != nil {
		t.Fatal(err)
	}

	// Run RollupWarm twice: dirty markers for sealed 2025-12-31 must remain intact while in hot retention.
	for range 2 {
		if err := st.RollupWarm(ctx, "org_s", "sealedotel", now); err != nil {
			t.Fatal(err)
		}
	}

	// 1d QueryRED (>30d window) MUST include late-arriving sealed-year RED counts (100 + 60 = 160).
	sum, err := st.QueryRED(ctx, "org_s", "sealedotel", "svc_api", "env_prod", now.Add(-45*24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.ResolutionSeconds != 86400 || sum.TotalRequests != 160 || sum.TotalErrors != 5 {
		t.Fatalf("QueryRED 1d lost sealed-year late arrival: res=%d req=%d err=%d (want 86400/160/5)",
			sum.ResolutionSeconds, sum.TotalRequests, sum.TotalErrors)
	}

	// 3. Advance past hot retention (90d) and prune: dirty markers clear and QueryRED falls back to sealed warm 100.
	now = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if _, err := st.PruneOrgWithWarm(ctx, "org_s", "sealedotel", 90, 1095, 100<<20, now); err != nil {
		t.Fatal(err)
	}
	sumAfter, err := st.QueryRED(ctx, "org_s", "sealedotel", "svc_api", "env_prod", now.Add(-180*24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if sumAfter.TotalRequests != 100 || sumAfter.TotalErrors != 2 {
		t.Fatalf("QueryRED after hot expiry = req:%d err:%d (want warm fallback 100/2)", sumAfter.TotalRequests, sumAfter.TotalErrors)
	}
}
