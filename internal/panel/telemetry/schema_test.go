package telemetry

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// The system shards as schema version 2 created them, before headscale_mb.
const (
	systemHotV2 = `
CREATE TABLE IF NOT EXISTS rollup_watermarks (
	dataset      TEXT PRIMARY KEY,
	watermark_ts INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS node_metrics_1m (
	node_id         TEXT NOT NULL,
	at              INTEGER NOT NULL,
	detailed        INTEGER NOT NULL DEFAULT 0,
	mem_total_mb    INTEGER NOT NULL DEFAULT 0,
	mem_used_mb     INTEGER NOT NULL DEFAULT 0,
	workloads_mb    INTEGER NOT NULL DEFAULT 0,
	buildkit_mb     INTEGER NOT NULL DEFAULT 0,
	ingress_mb      INTEGER NOT NULL DEFAULT 0,
	proxies_mb      INTEGER NOT NULL DEFAULT 0,
	registry_mb     INTEGER NOT NULL DEFAULT 0,
	agent_mb        INTEGER NOT NULL DEFAULT 0,
	panel_mb        INTEGER NOT NULL DEFAULT 0,
	system_other_mb INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (node_id, at)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS node_metrics_1h (
	node_id             TEXT NOT NULL,
	hour_utc            INTEGER NOT NULL,
	detailed            INTEGER NOT NULL DEFAULT 0,
	mem_total_mb        INTEGER NOT NULL DEFAULT 0,
	mem_used_mb_avg     INTEGER NOT NULL DEFAULT 0,
	mem_used_mb_max     INTEGER NOT NULL DEFAULT 0,
	workloads_mb_avg    INTEGER NOT NULL DEFAULT 0,
	workloads_mb_max    INTEGER NOT NULL DEFAULT 0,
	buildkit_mb_avg     INTEGER NOT NULL DEFAULT 0,
	ingress_mb_avg      INTEGER NOT NULL DEFAULT 0,
	proxies_mb_avg      INTEGER NOT NULL DEFAULT 0,
	registry_mb_avg     INTEGER NOT NULL DEFAULT 0,
	agent_mb_avg        INTEGER NOT NULL DEFAULT 0,
	panel_mb_avg        INTEGER NOT NULL DEFAULT 0,
	system_other_mb_avg INTEGER NOT NULL DEFAULT 0,
	sample_count        INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (node_id, hour_utc)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS dirty_days (
	dataset TEXT NOT NULL,
	day_utc INTEGER NOT NULL,
	PRIMARY KEY (dataset, day_utc)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS dirty_hours (
	dataset  TEXT NOT NULL,
	hour_utc INTEGER NOT NULL,
	PRIMARY KEY (dataset, hour_utc)
) WITHOUT ROWID;
`
	systemYearV2 = `
CREATE TABLE IF NOT EXISTS node_metrics_1d (
	node_id             TEXT NOT NULL,
	day_utc             INTEGER NOT NULL,
	detailed            INTEGER NOT NULL DEFAULT 0,
	mem_total_mb        INTEGER NOT NULL DEFAULT 0,
	mem_used_mb_avg     INTEGER NOT NULL DEFAULT 0,
	mem_used_mb_max     INTEGER NOT NULL DEFAULT 0,
	workloads_mb_avg    INTEGER NOT NULL DEFAULT 0,
	workloads_mb_max    INTEGER NOT NULL DEFAULT 0,
	buildkit_mb_avg     INTEGER NOT NULL DEFAULT 0,
	ingress_mb_avg      INTEGER NOT NULL DEFAULT 0,
	proxies_mb_avg      INTEGER NOT NULL DEFAULT 0,
	registry_mb_avg     INTEGER NOT NULL DEFAULT 0,
	agent_mb_avg        INTEGER NOT NULL DEFAULT 0,
	panel_mb_avg        INTEGER NOT NULL DEFAULT 0,
	system_other_mb_avg INTEGER NOT NULL DEFAULT 0,
	sample_count        INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (node_id, day_utc)
) WITHOUT ROWID;
`
)

func ddlOf(ddl string) func(context.Context, *sql.DB) error {
	return func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, ddl)
		return err
	}
}

// writeV2 creates a version 2 system shard under dataDir and runs the statements on it.
func writeV2(t *testing.T, dataDir string, meta ShardMeta, ddl string, now time.Time, stmts ...string) string {
	t.Helper()
	ctx := context.Background()
	name := "hot.db"
	if meta.ShardYear != 0 {
		name = YearFileName(meta.ShardYear)
	}
	path := filepath.Join(dataDir, "telemetry", "system", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	meta.Scope, meta.SchemaVersion = ScopeSystem, 2
	db, err := OpenWritableShard(ctx, path, meta, true, ddlOf(ddl), now)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range stmts {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func intp(v int) *int { return &v }

func TestOldSystemShardsGetTheHeadscaleColumn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	yest := now.Add(-24 * time.Hour).Truncate(time.Hour)
	at := func(ts time.Time) string { return ts.UTC().Format("2006-01-02 15:04:05") }
	hot := writeV2(t, dir, ShardMeta{ShardKind: ShardKindHot}, systemHotV2, now,
		`INSERT INTO node_metrics_1m(node_id, at, detailed, mem_used_mb) VALUES ('n', unixepoch('`+at(yest)+`') * 1000000000, 1, 1000)`,
		`INSERT INTO node_metrics_1h(node_id, hour_utc, detailed, mem_used_mb_avg, sample_count) VALUES ('n', unixepoch('`+at(yest.Add(-48*time.Hour))+`'), 1, 900, 60)`)
	year := writeV2(t, dir, ShardMeta{ShardKind: ShardKindStatsYear, ShardYear: 2026}, systemYearV2, now,
		`INSERT INTO node_metrics_1d(node_id, day_utc, detailed, mem_used_mb_avg, sample_count) VALUES ('n', unixepoch('2026-03-01'), 1, 800, 1440)`)

	st, err := Open(dir, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Before anything is written this year, the yearly shard is only read.
	d, err := st.NodeMetrics1d(ctx, "n", now.Add(-200*24*time.Hour), now)
	if err != nil || len(d) == 0 || d[0].UsedMBAvg != 800 || d[0].HeadscaleMBAvg != nil {
		t.Fatalf("read before the upgrade: %+v, %v", d, err)
	}

	// Two minutes of yesterday's hour: one from before the column, one with Headscale.
	if err := st.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "n", At: yest.Add(time.Minute), Detailed: true, UsedMB: 1000, HeadscaleMB: intp(40)},
		{NodeID: "plain", At: yest.Add(time.Minute), Detailed: true, UsedMB: 1000},
	}); err != nil {
		t.Fatal(err)
	}
	pts, err := st.NodeMetrics1m(ctx, "n", yest)
	if err != nil || len(pts) != 2 || pts[0].HeadscaleMB != nil || pts[1].HeadscaleMB == nil || *pts[1].HeadscaleMB != 40 {
		t.Fatalf("1m: %+v, %v", pts, err)
	}
	latest, err := st.LatestNodeMetrics(ctx, yest)
	if err != nil || latest["n"].HeadscaleMB == nil || latest["plain"].HeadscaleMB != nil {
		t.Fatalf("latest: %+v, %v", latest, err)
	}
	if err := st.RollupNodeMetrics(ctx, now); err != nil {
		t.Fatal(err)
	}
	check := func(what string, got []core.NodeMetricRollupPoint, err error, used int64, want *int64) {
		t.Helper()
		if err != nil || len(got) == 0 {
			t.Fatalf("%s: %+v, %v", what, got, err)
		}
		p := got[len(got)-1]
		if p.UsedMBAvg != used || (p.HeadscaleMBAvg == nil) != (want == nil) || (want != nil && *p.HeadscaleMBAvg != *want) {
			t.Fatalf("%s: %+v (headscale %v)", what, p, p.HeadscaleMBAvg)
		}
	}
	// Over both samples, like every other part, so that the stack still adds up.
	want := int64(20)
	h, err := st.NodeMetrics1h(ctx, "n", yest, now)
	check("1h", h, err, 1000, &want)
	d, err = st.NodeMetrics1d(ctx, "n", yest, now)
	check("1d", d, err, 1000, &want)
	h, err = st.NodeMetrics1h(ctx, "plain", yest, now)
	check("1h without Headscale", h, err, 1000, nil)
	d, err = st.NodeMetrics1d(ctx, "plain", yest, now)
	check("1d without Headscale", d, err, 1000, nil)

	for _, p := range []string{hot, year} {
		if m, err := ReadShardMeta(ctx, p); err != nil || m.SchemaVersion != CurrentSchemaVersion {
			t.Fatalf("%s: version %d, %v", filepath.Base(p), m.SchemaVersion, err)
		}
	}
}

// A sealed year is never altered: it reads as "not reported".
func TestSealedOldYearReadsWithoutTheColumn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	meta := ShardMeta{ShardKind: ShardKindStatsYear, ShardYear: 2025}
	path := writeV2(t, dir, meta, systemYearV2, now,
		`INSERT INTO node_metrics_1d(node_id, day_utc, detailed, mem_used_mb_avg, workloads_mb_avg, sample_count) VALUES ('n', unixepoch('2025-12-01'), 1, 800, 300, 1440)`)
	meta.Scope = ScopeSystem
	if err := SealShard(ctx, path, meta, now); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := Open(dir, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got, err := st.NodeMetrics1d(ctx, "n", time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC), now)
	if err != nil || len(got) != 1 || got[0].UsedMBAvg != 800 || got[0].WorkloadsMBAvg != 300 || got[0].HeadscaleMBAvg != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatalf("the sealed archive changed (%v)", err)
	}
}

func TestShardUpgradeIsSafeConcurrently(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	path := writeV2(t, dir, ShardMeta{ShardKind: ShardKindHot}, systemHotV2, now)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			db, err := OpenWritableShard(ctx, path, ShardMeta{Scope: ScopeSystem, ShardKind: ShardKindHot}, false, initSystemHotSchema, now)
			if err != nil {
				t.Error(err)
				return
			}
			defer db.Close()
			// Again on an upgraded shard, as after a crash between the columns and the version.
			if err := initSystemHotSchema(ctx, db); err != nil {
				t.Error(err)
			}
			if have, err := hasColumn(ctx, db, "node_metrics_1h", "headscale_mb_avg"); err != nil || !have {
				t.Errorf("column missing (%v)", err)
			}
		})
	}
	wg.Wait()
}
