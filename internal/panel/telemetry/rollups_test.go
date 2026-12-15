package telemetry

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestEdgeTrafficRollupAnd3YearQuery(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 2, 10, 15, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dec31 := time.Date(2025, 12, 31, 20, 0, 0, 0, time.UTC)
	jan05 := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	today := time.Date(2026, 2, 10, 14, 0, 0, 0, time.UTC)

	hll := core.AddHLL(nil, 0x1122334455667788)
	if err := st.MergeEdgeTraffic(ctx, "org_1", "acme", []core.EdgeTrafficBucket{
		{ServiceID: "svc_web", EnvironmentID: "env_prod", Hour: dec31, Requests: 120, Pages: 80, Errors: 2, Bytes: 50000, VisitorHLL: hll, TopPages: []core.EdgeTrafficCount{{Key: "/", Count: 80}}},
		{ServiceID: "svc_web", EnvironmentID: "env_prod", Hour: jan05, Requests: 200, Pages: 150, Errors: 1, Bytes: 90000, VisitorHLL: hll, TopPages: []core.EdgeTrafficCount{{Key: "/pricing", Count: 150}}},
		{ServiceID: "svc_web", EnvironmentID: "env_prod", Hour: today, Requests: 30, Pages: 20, Errors: 0, Bytes: 12000, VisitorHLL: hll, TopPages: []core.EdgeTrafficCount{{Key: "/", Count: 20}}},
	}); err != nil {
		t.Fatalf("MergeEdgeTraffic: %v", err)
	}

	// Prune hot edge traffic (>30d) rolls up completed days FIRST and deletes Dec 31 + Jan 5 from hot.db.
	if err := st.PruneEdgeTraffic(ctx, "org_1", "acme", 30, now); err != nil {
		t.Fatalf("PruneEdgeTraffic: %v", err)
	}
	hot, err := st.EdgeTrafficHourly(ctx, "org_1", "acme", "svc_web", "env_prod", dec31.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(hot) != 1 || hot[0].Requests != 30 {
		t.Fatalf("expected only today in hot.db after 30d prune, got %+v", hot)
	}

	// Seal 2025.
	if sealed, err := st.SealPastYears(ctx, "org_1", "acme", now); err != nil || len(sealed) != 1 || sealed[0] != 2025 {
		t.Fatalf("SealPastYears = %v, %v", sealed, err)
	}

	// Daily query spans sealed 2025 + active 2026 + live today from hot.db!
	daily, err := st.EdgeTrafficDaily(ctx, "org_1", "acme", "svc_web", "env_prod", now.Add(-365*24*time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("EdgeTrafficDaily: %v", err)
	}
	if len(daily) != 3 {
		t.Fatalf("expected 3 daily buckets (Dec31, Jan05, today), got %d: %+v", len(daily), daily)
	}
	totalReq := daily[0].Requests + daily[1].Requests + daily[2].Requests
	if totalReq != 350 {
		t.Fatalf("total daily requests = %d, want 350", totalReq)
	}
}

func TestServiceNodeHTTPAndWAFRollups(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Service resource metrics across two instances on yesterday (2026-03-01).
	yest := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if err := st.PutServiceMetrics(ctx, "org_1", "acme", []ServiceMetricSample{
		{InstanceID: "ins_1", ServiceID: "svc_a", EnvironmentID: "env_p", NodeID: "n1", At: yest, CPUMilli: 100, MemoryMB: 128, NetRxBytes: 1000, NetTxBytes: 500},
		{InstanceID: "ins_2", ServiceID: "svc_a", EnvironmentID: "env_p", NodeID: "n1", At: yest, CPUMilli: 200, MemoryMB: 256, NetRxBytes: 2000, NetTxBytes: 1000},
		{InstanceID: "ins_1", ServiceID: "svc_a", EnvironmentID: "env_p", NodeID: "n1", At: yest.Add(time.Minute), CPUMilli: 300, MemoryMB: 200, NetRxBytes: 1500, NetTxBytes: 800},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupServiceMetrics(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	s1h, err := st.ServiceMetrics1h(ctx, "org_1", "acme", "svc_a", "env_p", yest.Add(-time.Hour), now)
	if err != nil || len(s1h) != 1 || s1h[0].ReplicasMax != 2 || s1h[0].CPUMilliMax != 300 {
		t.Fatalf("ServiceMetrics1h = %+v, err=%v", s1h, err)
	}
	s1d, err := st.ServiceMetrics1d(ctx, "org_1", "acme", "svc_a", "env_p", yest.Add(-24*time.Hour), now)
	if err != nil || len(s1d) != 1 || s1d[0].CPUMilliMax != 300 || s1d[0].NetRxBytes != 500 {
		t.Fatalf("ServiceMetrics1d = %+v, err=%v (want NetRxBytes=500 delta)", s1d, err)
	}

	// 2. Node memory metrics.
	if err := st.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "nod_1", At: yest, Detailed: true, TotalMB: 4096, UsedMB: 1000, WorkloadsMB: 500},
		{NodeID: "nod_1", At: yest.Add(time.Minute), Detailed: true, TotalMB: 4096, UsedMB: 1400, WorkloadsMB: 700},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupNodeMetrics(ctx, now); err != nil {
		t.Fatal(err)
	}
	n1d, err := st.NodeMetrics1d(ctx, "nod_1", yest.Add(-24*time.Hour), now)
	if err != nil || len(n1d) != 1 || n1d[0].UsedMBMax != 1400 || n1d[0].UsedMBAvg != 1200 {
		t.Fatalf("NodeMetrics1d = %+v, err=%v", n1d, err)
	}

	// 3. HTTP router metrics.
	if err := st.PutHTTPMetrics(ctx, "org_1", "acme", []store.HTTPMetric{
		{ServiceID: "svc_a", EnvironmentID: "env_p", NodeID: "n1", Router: "r1", At: yest, LastSample: yest, Seconds: 60, Statuses: map[int]int64{200: 120, 502: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupHTTPMetrics(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	h1d, err := st.HTTPMetrics1d(ctx, "org_1", "acme", "svc_a", "env_p", yest.Add(-24*time.Hour), now)
	if err != nil || len(h1d) != 1 || h1d[0].Requests != 123 || h1d[0].Status2xx != 120 || h1d[0].Status5xx != 3 {
		t.Fatalf("HTTPMetrics1d = %+v, err=%v", h1d, err)
	}

	// 4. WAF events -> daily stats + Archive-Before-Prune cold watermark guard.
	if err := st.AddWAFEvents(ctx, "org_1", "acme", []core.WAFEvent{
		{ID: "waf_1", OrgID: "org_1", ProjectID: "prj_1", ServiceID: "svc_a", EnvironmentID: "env_p", At: yest, Action: "block", Matches: []core.WAFMatch{{RuleID: 942100}}},
		{ID: "waf_2", OrgID: "org_1", ProjectID: "prj_1", ServiceID: "svc_a", EnvironmentID: "env_p", At: yest.Add(time.Minute), Action: "log", Matches: []core.WAFMatch{{RuleID: 941100}}},
	}); err != nil {
		t.Fatal(err)
	}
	// In pause_prune mode with coldWatermarkSec == 0 (never archived), pruning MUST skip deletion!
	if err := st.PruneWAFEvents(ctx, "org_1", "acme", now, 0, true, now); err != nil {
		t.Fatal(err)
	}
	keptZero, err := st.WAFEvents(ctx, "org_1", "acme", core.WAFEventFilter{ProjectID: "prj_1", Limit: 10})
	if err != nil || len(keptZero) != 2 {
		t.Fatalf("pause_prune with wm=0 failed to protect WAF events: %d, err=%v", len(keptZero), err)
	}
	// Prune with coldWatermarkSec older than yest must keep hot waf_events unpruned while still writing warm daily stats!
	if err := st.PruneWAFEvents(ctx, "org_1", "acme", now, yest.Add(-time.Hour).Unix(), true, now); err != nil {
		t.Fatal(err)
	}
	kept, err := st.WAFEvents(ctx, "org_1", "acme", core.WAFEventFilter{ProjectID: "prj_1", Limit: 10})
	if err != nil || len(kept) != 2 {
		t.Fatalf("cold watermark failed to protect unarchived WAF events: %d, err=%v", len(kept), err)
	}
	// Once coldWatermark advances past yest, prune removes hot events while warm daily stats persist.
	if err := st.PruneWAFEvents(ctx, "org_1", "acme", now, now.Unix(), true, now); err != nil {
		t.Fatal(err)
	}
	afterPrune, err := st.WAFEvents(ctx, "org_1", "acme", core.WAFEventFilter{ProjectID: "prj_1", Limit: 10})
	if err != nil || len(afterPrune) != 0 {
		t.Fatalf("expected hot WAF events pruned, got %d", len(afterPrune))
	}
	trend, err := st.WAFDailyTrend(ctx, "org_1", "acme", "prj_1", "", "", yest.Add(-24*time.Hour), now)
	if err != nil || len(trend) != 4 {
		t.Fatalf("WAFDailyTrend = %+v, err=%v (want 4 rows: 2 totals + 2 rules)", trend, err)
	}
}

func TestLateEventsPrunedBeforeDirtyHoursAndConcurrentReads(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 4, 15, 10, 5, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Verify SealGrace defaulted to DefaultSealGrace even when Options{Now: ...} was passed.
	if st.sealGrace != DefaultSealGrace {
		t.Fatalf("sealGrace = %v, want %v", st.sealGrace, DefaultSealGrace)
	}

	// 1. Late edge traffic event for an already-pruned day MUST NOT wipe out warm daily totals.
	oldDay := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	if err := st.MergeEdgeTraffic(ctx, "org_p", "pruned", []core.EdgeTrafficBucket{
		{ServiceID: "svc_1", EnvironmentID: "env_1", Hour: oldDay, Requests: 1000, Pages: 900, Bytes: 50000},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneEdgeTraffic(ctx, "org_p", "pruned", 30, now); err != nil {
		t.Fatal(err)
	}
	// Late replay arrives for oldDay (which is now pruned from hot.db).
	if err := st.MergeEdgeTraffic(ctx, "org_p", "pruned", []core.EdgeTrafficBucket{
		{ServiceID: "svc_1", EnvironmentID: "env_1", Hour: oldDay.Add(time.Hour), Requests: 5},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupEdgeTrafficDaily(ctx, "org_p", "pruned", now); err != nil {
		t.Fatal(err)
	}
	daily, err := st.EdgeTrafficDaily(ctx, "org_p", "pruned", "svc_1", "env_1", oldDay.Add(-24*time.Hour), now)
	if err != nil || len(daily) != 1 || daily[0].Requests < 1000 {
		t.Fatalf("late event after hot prune clobbered warm edge traffic: %+v err=%v", daily, err)
	}

	// 2. Dirty hours + 2-minute hour grace + 24h net counter lookback.
	hPrev := time.Date(2026, 4, 14, 10, 0, 0, 0, time.UTC)
	hCur := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC) // 2 hours later (outside old 5m lookback)
	if err := st.PutServiceMetrics(ctx, "org_p", "pruned", []ServiceMetricSample{
		{InstanceID: "ins_1", ServiceID: "svc_1", EnvironmentID: "env_1", At: hPrev, CPUMilli: 100, MemoryMB: 128, NetRxBytes: 10000},
		{InstanceID: "ins_1", ServiceID: "svc_1", EnvironmentID: "env_1", At: hCur, CPUMilli: 200, MemoryMB: 256, NetRxBytes: 10600},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupServiceMetrics(ctx, "org_p", "pruned", now); err != nil {
		t.Fatal(err)
	}
	// Late sample for hCur:59 arrives after RollupServiceMetrics already advanced svc_metrics_1h watermark!
	if err := st.PutServiceMetrics(ctx, "org_p", "pruned", []ServiceMetricSample{
		{InstanceID: "ins_1", ServiceID: "svc_1", EnvironmentID: "env_1", At: hCur.Add(59 * time.Minute), CPUMilli: 900, MemoryMB: 512, NetRxBytes: 11000},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupServiceMetrics(ctx, "org_p", "pruned", now); err != nil {
		t.Fatal(err)
	}
	s1d, err := st.ServiceMetrics1d(ctx, "org_p", "pruned", "svc_1", "env_1", hPrev.Add(-24*time.Hour), now)
	if err != nil || len(s1d) != 1 || s1d[0].CPUMilliMax != 900 || s1d[0].NetRxBytes != 1000 {
		t.Fatalf("dirty_hours + 24h net lookback failed: %+v err=%v (want CPUMilliMax=900 NetRxBytes=1000)", s1d, err)
	}

	// 3. Concurrent readers racing with writers/rollups under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := st.EdgeTrafficDaily(ctx, "org_p", "pruned", "svc_1", "env_1", oldDay.Add(-24*time.Hour), now); err != nil {
					t.Errorf("concurrent EdgeTrafficDaily: %v", err)
				}
				if _, err := st.ServiceMetrics1d(ctx, "org_p", "pruned", "svc_1", "env_1", hPrev.Add(-24*time.Hour), now); err != nil {
					t.Errorf("concurrent ServiceMetrics1d: %v", err)
				}
			}
		}()
	}
	for j := 0; j < 5; j++ {
		if err := st.RollupServiceMetrics(ctx, "org_p", "pruned", now); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()

	// 4. SealShard interrupted-seal recovery: sealed=1 with lingering -wal file completes checkpoint instead of unlinking WAL.
	shardPath := filepath.Join(t.TempDir(), "stats-2024.db")
	meta := ShardMeta{Scope: ScopeOrg, OrgID: "org_p", ShardKind: ShardKindStatsYear, ShardYear: 2024}
	db, err := OpenWritableShard(ctx, shardPath, meta, true, initOrgYearSchema, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO service_metrics_1d(service_id, environment_id, day_utc, cpu_milli_avg, cpu_milli_max, memory_mb_avg, memory_mb_max, sample_count) VALUES ('s', 'e', 1704067200, 10, 20, 30, 40, 1)`); err != nil {
		t.Fatal(err)
	}
	// Simulate crash right after marking sealed=1 while WAL is still active (before checkpoint).
	if _, err := db.ExecContext(ctx, `UPDATE telemetry_meta SET sealed = 1, sealed_at = ?`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := SealShard(ctx, shardPath, meta, now); err != nil {
		t.Fatalf("SealShard recovery failed: %v", err)
	}
	roDB, gotMeta, err := OpenReadOnlyShard(ctx, shardPath, meta)
	if err != nil || !gotMeta.Sealed {
		t.Fatalf("reopen sealed shard failed: meta=%+v err=%v", gotMeta, err)
	}
	defer roDB.Close()
	var cnt int
	if err := roDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM service_metrics_1d`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("data lost during interrupted SealShard recovery: cnt=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(shardPath + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected -wal cleaned up after SealShard recovery, err=%v", err)
	}

	// 5. ExpireWarmOverBytes evicts oldest completed prior year while preserving current year.
	dir5 := t.TempDir()
	now5 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st5, err := Open(dir5, Options{Now: func() time.Time { return now5 }})
	if err != nil {
		t.Fatal(err)
	}
	defer st5.Close()
	if err := st5.MergeEdgeTraffic(ctx, "org_q", "quota", []core.EdgeTrafficBucket{
		{ServiceID: "s", EnvironmentID: "e", Hour: time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC), Requests: 10},
		{ServiceID: "s", EnvironmentID: "e", Hour: time.Date(2025, 5, 1, 10, 0, 0, 0, time.UTC), Requests: 20},
		{ServiceID: "s", EnvironmentID: "e", Hour: time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC), Requests: 30},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st5.RollupEdgeTrafficDaily(ctx, "org_q", "quota", now5); err != nil {
		t.Fatal(err)
	}
	evicted, err := st5.ExpireWarmOverBytes(ctx, "org_q", "quota", 1, now5)
	if err != nil || len(evicted) != 2 || evicted[0] != 2024 || evicted[1] != 2025 {
		t.Fatalf("ExpireWarmOverBytes = %v err=%v, want [2024 2025]", evicted, err)
	}
	// Current year 2026 MUST still exist!
	u5, err := st5.OrgUsage(ctx, "org_q", "quota")
	if err != nil || len(u5.WarmYears) != 1 || u5.WarmYears[0] != 2026 {
		t.Fatalf("expected current year 2026 preserved, got %+v err=%v", u5, err)
	}
}

func TestSealedYearLateArrivalsPreservedAcrossRollupAndPrunedOnExpiry(t *testing.T) {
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

	// 1. Seed initial 2025-12-31 rows across all 4 telemetry datasets, roll up, and seal 2025.
	if err := st.MergeEdgeTraffic(ctx, "org_s", "sealedorg", []core.EdgeTrafficBucket{
		{ServiceID: "svc_1", EnvironmentID: "env_1", Hour: dec31H10, Requests: 100, Pages: 60},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutServiceMetrics(ctx, "org_s", "sealedorg", []ServiceMetricSample{
		{InstanceID: "ins_1", ServiceID: "svc_1", EnvironmentID: "env_1", NodeID: "nod_1", At: dec31H10, CPUMilli: 150, MemoryMB: 128},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "nod_1", At: dec31H10, Detailed: true, TotalMB: 4096, UsedMB: 1000, WorkloadsMB: 400},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutHTTPMetrics(ctx, "org_s", "sealedorg", []store.HTTPMetric{
		{ServiceID: "svc_1", EnvironmentID: "env_1", NodeID: "nod_1", Router: "r1", At: dec31H10, LastSample: dec31H10, Seconds: 60, Statuses: map[int]int64{200: 100}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.RollupEdgeTrafficDaily(ctx, "org_s", "sealedorg", now); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupServiceMetrics(ctx, "org_s", "sealedorg", now); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupNodeMetrics(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupHTTPMetrics(ctx, "org_s", "sealedorg", now); err != nil {
		t.Fatal(err)
	}
	if sealed, err := st.SealPastYears(ctx, "org_s", "sealedorg", now); err != nil || len(sealed) != 1 || sealed[0] != 2025 {
		t.Fatalf("SealPastYears = %v, %v", sealed, err)
	}
	if sealed, err := st.SealSystemPastYears(ctx, now); err != nil || len(sealed) != 1 || sealed[0] != 2025 {
		t.Fatalf("SealSystemPastYears = %v, %v", sealed, err)
	}

	// 2. Late-arriving 2025-12-31 rows arrive AFTER stats-2025.db is sealed, while still inside hot retention.
	if err := st.MergeEdgeTraffic(ctx, "org_s", "sealedorg", []core.EdgeTrafficBucket{
		{ServiceID: "svc_1", EnvironmentID: "env_1", Hour: dec31H22, Requests: 55, Pages: 30},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutServiceMetrics(ctx, "org_s", "sealedorg", []ServiceMetricSample{
		{InstanceID: "ins_1", ServiceID: "svc_1", EnvironmentID: "env_1", NodeID: "nod_1", At: dec31H22, CPUMilli: 750, MemoryMB: 512},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "nod_1", At: dec31H22, Detailed: true, TotalMB: 4096, UsedMB: 2800, WorkloadsMB: 1600},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutHTTPMetrics(ctx, "org_s", "sealedorg", []store.HTTPMetric{
		{ServiceID: "svc_1", EnvironmentID: "env_1", NodeID: "nod_1", Router: "r1", At: dec31H22, LastSample: dec31H22, Seconds: 60, Statuses: map[int]int64{200: 45, 500: 5}},
	}); err != nil {
		t.Fatal(err)
	}

	// Run rollups twice after late arrivals: dirty markers for sealed 2025-12-31 MUST NOT be deleted!
	for range 2 {
		if err := st.RollupEdgeTrafficDaily(ctx, "org_s", "sealedorg", now); err != nil {
			t.Fatal(err)
		}
		if err := st.RollupServiceMetrics(ctx, "org_s", "sealedorg", now); err != nil {
			t.Fatal(err)
		}
		if err := st.RollupNodeMetrics(ctx, now); err != nil {
			t.Fatal(err)
		}
		if err := st.RollupHTTPMetrics(ctx, "org_s", "sealedorg", now); err != nil {
			t.Fatal(err)
		}
	}

	from := time.Date(2025, 12, 30, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)

	edgeDaily, err := st.EdgeTrafficDaily(ctx, "org_s", "sealedorg", "svc_1", "env_1", from, to)
	if err != nil || len(edgeDaily) != 1 || edgeDaily[0].Requests != 155 {
		t.Fatalf("EdgeTrafficDaily lost sealed-year late arrival: %+v err=%v (want Requests=155)", edgeDaily, err)
	}
	svcDaily, err := st.ServiceMetrics1d(ctx, "org_s", "sealedorg", "svc_1", "env_1", from, to)
	if err != nil || len(svcDaily) != 1 || svcDaily[0].CPUMilliMax != 750 {
		t.Fatalf("ServiceMetrics1d lost sealed-year late arrival: %+v err=%v (want CPUMilliMax=750)", svcDaily, err)
	}
	nodeDaily, err := st.NodeMetrics1d(ctx, "nod_1", from, to)
	if err != nil || len(nodeDaily) != 1 || nodeDaily[0].UsedMBMax != 2800 {
		t.Fatalf("NodeMetrics1d lost sealed-year late arrival: %+v err=%v (want UsedMBMax=2800)", nodeDaily, err)
	}
	httpDaily, err := st.HTTPMetrics1d(ctx, "org_s", "sealedorg", "svc_1", "env_1", from, to)
	if err != nil || len(httpDaily) != 1 || httpDaily[0].Requests != 150 || httpDaily[0].Status5xx != 5 {
		t.Fatalf("HTTPMetrics1d lost sealed-year late arrival: %+v err=%v (want Requests=150 Status5xx=5)", httpDaily, err)
	}

	// 3. Once hot retention prunes past 2025-12-31, dirty_days is cleaned up and queries fall back
	// cleanly to the sealed 2025 warm shard.
	now = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if err := st.PruneEdgeTraffic(ctx, "org_s", "sealedorg", 30, now); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneServiceMetrics(ctx, "org_s", "sealedorg", 7, 90, now); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneNodeMetrics(ctx, 7, 90, now); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneHTTPMetrics(ctx, "org_s", "sealedorg", 7, 90, now); err != nil {
		t.Fatal(err)
	}

	edgeAfter, err := st.EdgeTrafficDaily(ctx, "org_s", "sealedorg", "svc_1", "env_1", from, to)
	if err != nil || len(edgeAfter) != 1 || edgeAfter[0].Requests != 100 {
		t.Fatalf("EdgeTrafficDaily after hot expiry = %+v err=%v (want warm fallback 100)", edgeAfter, err)
	}
	svcAfter, err := st.ServiceMetrics1d(ctx, "org_s", "sealedorg", "svc_1", "env_1", from, to)
	if err != nil || len(svcAfter) != 1 || svcAfter[0].CPUMilliMax != 150 {
		t.Fatalf("ServiceMetrics1d after hot expiry = %+v err=%v (want warm fallback 150)", svcAfter, err)
	}
	nodeAfter, err := st.NodeMetrics1d(ctx, "nod_1", from, to)
	if err != nil || len(nodeAfter) != 1 || nodeAfter[0].UsedMBMax != 1000 {
		t.Fatalf("NodeMetrics1d after hot expiry = %+v err=%v (want warm fallback 1000)", nodeAfter, err)
	}
	httpAfter, err := st.HTTPMetrics1d(ctx, "org_s", "sealedorg", "svc_1", "env_1", from, to)
	if err != nil || len(httpAfter) != 1 || httpAfter[0].Requests != 100 {
		t.Fatalf("HTTPMetrics1d after hot expiry = %+v err=%v (want warm fallback 100)", httpAfter, err)
	}
}
