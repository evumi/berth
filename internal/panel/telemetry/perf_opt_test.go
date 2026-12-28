package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestTelemetryDualPoolAndSchemaVersionGate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "hot.db")
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	var initCalls atomic.Int32
	initFn := func(ctx context.Context, db *sql.DB) error {
		initCalls.Add(1)
		return initOrgHotSchema(ctx, db)
	}
	expected := ShardMeta{Scope: ScopeOrg, OrgID: "org_1", ShardKind: ShardKindHot}

	wdb, rdb, meta, err := OpenWritableShardPair(ctx, path, expected, true, initFn, now)
	if err != nil {
		t.Fatal(err)
	}
	if initCalls.Load() != 1 {
		t.Fatalf("initCalls on create = %d, want 1", initCalls.Load())
	}
	if meta.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("schema_version = %d, want %d", meta.SchemaVersion, CurrentSchemaVersion)
	}
	if wdb.Stats().MaxOpenConnections != 1 {
		t.Fatalf("writer MaxOpenConnections = %d, want 1", wdb.Stats().MaxOpenConnections)
	}
	if rdb.Stats().MaxOpenConnections != 4 {
		t.Fatalf("reader MaxOpenConnections = %d, want 4", rdb.Stats().MaxOpenConnections)
	}
	var qonly int
	if err := rdb.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&qonly); err != nil || qonly != 1 {
		t.Fatalf("reader query_only = %d, err=%v", qonly, err)
	}
	_ = rdb.Close()
	_ = wdb.Close()

	// Reopening an up-to-date shard skips initSchema completely.
	wdb, rdb, _, err = OpenWritableShardPair(ctx, path, expected, false, initFn, now)
	if err != nil {
		t.Fatal(err)
	}
	if initCalls.Load() != 1 {
		t.Fatalf("initCalls after reopen = %d, want 1 (gated by schema_version)", initCalls.Load())
	}
	// Simulate an older v1 shard: reopening runs initSchema once and upgrades to CurrentSchemaVersion.
	if _, err := wdb.ExecContext(ctx, `UPDATE telemetry_meta SET schema_version = 1`); err != nil {
		t.Fatal(err)
	}
	_ = rdb.Close()
	_ = wdb.Close()

	wdb, rdb, meta, err = OpenWritableShardPair(ctx, path, expected, false, initFn, now)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	defer wdb.Close()
	if initCalls.Load() != 2 || meta.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("migration from v1: initCalls=%d ver=%d", initCalls.Load(), meta.SchemaVersion)
	}

	// Verify new WAF lookup/covering indexes exist.
	for _, idx := range []string{"idx_waf_events_proj_action", "idx_waf_events_proj_at", "idx_waf_events_svc"} {
		var name string
		if err := rdb.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil {
			t.Fatalf("missing index %s: %v", idx, err)
		}
	}
}

func TestExportWAFEventsDoesNotBlockConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return base.Add(2 * time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Insert 600 events (> 256 chunk size) with duplicate timestamps to test keyset pagination.
	const total = 600
	batch := make([]core.WAFEvent, 0, total)
	for i := range total {
		batch = append(batch, core.WAFEvent{
			ID:            fmt.Sprintf("waf_%05d", i),
			OrgID:         "org_1",
			ProjectID:     "prj_1",
			EnvironmentID: "env_1",
			ServiceID:     "svc_1",
			At:            base.Add(time.Duration(i/3) * time.Second), // 3 events per timestamp
			Action:        "block",
			RequestID:     fmt.Sprintf("req_%05d", i),
		})
	}
	if err := st.AddWAFEvents(ctx, "org_1", "acme", batch); err != nil {
		t.Fatal(err)
	}

	var exported int
	var wroteInsideCallback bool
	err = st.ExportWAFEventsInRange(ctx, "org_1", "acme", base.Unix()-60, base.Add(time.Hour).Unix(), func(ev core.WAFEvent) error {
		exported++
		if exported == 1 {
			// Must NOT deadlock: writeMu.RLock() is not held across fn.
			writeDone := make(chan error, 1)
			go func() {
				writeDone <- st.AddWAFEvents(ctx, "org_1", "acme", []core.WAFEvent{{
					ID:            "waf_live_concurrent",
					OrgID:         "org_1",
					ProjectID:     "prj_1",
					EnvironmentID: "env_1",
					ServiceID:     "svc_1",
					At:            base.Add(2 * time.Hour),
					Action:        "log",
				}})
			}()
			select {
			case werr := <-writeDone:
				if werr != nil {
					return werr
				}
				wroteInsideCallback = true
			case <-time.After(5 * time.Second):
				return fmt.Errorf("concurrent AddWAFEvents blocked by ExportWAFEventsInRange")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ExportWAFEventsInRange: %v", err)
	}
	if exported != total {
		t.Fatalf("exported = %d, want %d", exported, total)
	}
	if !wroteInsideCallback {
		t.Fatal("concurrent write did not run inside callback")
	}
}

func TestRollupServiceMetricsCarryForwardAndChunkedPrune(t *testing.T) {
	ctx := context.Background()
	day0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	now := day0.Add(40 * 24 * time.Hour)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed 2500 1m samples across 42 contiguous hours (> telemetryPruneChunk=2000) with
	// monotonic network counters and one counter reset in hour 10.
	samples := make([]ServiceMetricSample, 0, 2500)
	var rx, tx int64
	for i := range 2500 {
		if i == 600 {
			// Simulate container restart counter reset.
			rx, tx = 0, 0
		}
		rx += 100
		tx += 50
		samples = append(samples, ServiceMetricSample{
			InstanceID:    "ins_1",
			ServiceID:     "svc_1",
			EnvironmentID: "env_1",
			NodeID:        "nod_1",
			At:            day0.Add(time.Duration(i) * time.Minute),
			CPUMilli:      200,
			MemoryMB:      128,
			NetRxBytes:    rx,
			NetTxBytes:    tx,
		})
	}
	if err := st.PutServiceMetrics(ctx, "org_1", "acme", samples); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupServiceMetrics(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	pts, err := st.ServiceMetrics1h(ctx, "org_1", "acme", "svc_1", "env_1", day0, day0.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 42 {
		t.Fatalf("hourly points = %d, want 42", len(pts))
	}
	// Hour 0: first sample is baseline (0 delta), remaining 59 samples * 100 = 5900.
	if pts[0].NetRxBytes != 5900 || pts[0].NetTxBytes != 2950 {
		t.Fatalf("hour 0 net = (%d, %d), want (5900, 2950)", pts[0].NetRxBytes, pts[0].NetTxBytes)
	}
	// Hour 1 (carried-forward baseline from hour 0): all 60 samples * 100 = 6000.
	if pts[1].NetRxBytes != 6000 || pts[1].NetTxBytes != 3000 {
		t.Fatalf("hour 1 net = (%d, %d), want (6000, 3000)", pts[1].NetRxBytes, pts[1].NetTxBytes)
	}
	// Hour 10 (reset at sample 600 -> rx=100 < prev=60000 -> delta=100, plus 59*100 = 6000).
	if pts[10].NetRxBytes != 6000 {
		t.Fatalf("hour 10 net rx after reset = %d, want 6000", pts[10].NetRxBytes)
	}

	// Chunked prune removes all 2500 old 1m rows across >1 chunk.
	if err := st.PruneServiceMetrics(ctx, "org_1", "acme", 7, 30, now); err != nil {
		t.Fatal(err)
	}
	rem, err := st.ServiceMetrics1m(ctx, "org_1", "acme", []string{"ins_1"}, day0.Add(-time.Hour))
	if err != nil || len(rem) != 0 {
		t.Fatalf("remaining 1m rows after chunked prune = %d, err=%v", len(rem), err)
	}
}

func BenchmarkTelemetryPutServiceMetrics(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st, err := Open(b.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	samples := make([]ServiceMetricSample, 200)
	for i := range samples {
		samples[i] = ServiceMetricSample{
			InstanceID:    fmt.Sprintf("ins_%d", i%20),
			ServiceID:     fmt.Sprintf("svc_%d", i%5),
			EnvironmentID: "env_prod",
			NodeID:        "nod_1",
			At:            now.Add(-time.Duration(i/20) * time.Minute),
			CPUMilli:      150,
			MemoryMB:      256,
			NetRxBytes:    int64(i * 1024),
			NetTxBytes:    int64(i * 512),
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := st.PutServiceMetrics(ctx, "org_bench", "bench", samples); err != nil {
			b.Fatal(err)
		}
	}
}
