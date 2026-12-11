package disaster

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/otelstore"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func seedTelemetryAndOTel(t *testing.T, dataDir, orgID, orgSlug string) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)

	ts, err := telemetry.Open(dataDir, telemetry.Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return now },
	})
	must(t, err)
	t.Cleanup(func() { _ = ts.Close() })

	// Seed 2024 (will be sealed 0400) and 2026 (active writable) edge traffic + node metrics.
	day2024 := time.Date(2024, time.November, 15, 10, 0, 0, 0, time.UTC)
	day2026 := time.Date(2026, time.May, 20, 10, 0, 0, 0, time.UTC)
	must(t, ts.MergeEdgeTraffic(ctx, orgID, orgSlug, []core.EdgeTrafficBucket{
		{ServiceID: "svc_1", EnvironmentID: "env_1", Hour: day2024, Requests: 120, Pages: 100, Bytes: 4096},
		{ServiceID: "svc_1", EnvironmentID: "env_1", Hour: day2026, Requests: 340, Pages: 300, Bytes: 8192},
	}))
	must(t, ts.RollupEdgeTrafficDaily(ctx, orgID, orgSlug, now))
	must(t, ts.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "nod_1", At: day2024, Detailed: true, TotalMB: 8192, UsedMB: 2048, WorkloadsMB: 1024},
		{NodeID: "nod_1", At: day2026, Detailed: true, TotalMB: 8192, UsedMB: 3072, WorkloadsMB: 1536},
	}))
	must(t, ts.RollupNodeMetrics(ctx, now))
	// Seal 2024 shards (0400 read-only).
	_, err = ts.SealPastYears(ctx, orgID, orgSlug, now)
	must(t, err)
	_, err = ts.SealSystemPastYears(ctx, now)
	must(t, err)

	// Seed OTel warm shard for 2024 + hot metrics/traces.
	osStore, err := otelstore.Open(dataDir)
	must(t, err)
	t.Cleanup(func() { _ = osStore.Close() })
	hist := make([]uint32, otelwire.NumHistBuckets)
	hist[3] = 42
	_, err = osStore.IngestBatch(ctx, orgID, orgSlug, "batch-1", []otelwire.REDBucket{{
		OrgID: orgID, ServiceID: "svc_1", EnvironmentID: "env_1", Operation: "GET /health",
		BucketUnix: day2024.Unix(), Requests: 42, Errors: 1, DurationSumUS: 420_000, DurationMaxUS: 20_000,
		Hist: hist,
	}}, nil, day2024)
	must(t, err)
	must(t, osStore.RollupWarm(ctx, orgID, orgSlug, now))
	_, err = osStore.PruneOrgWithWarm(ctx, orgID, orgSlug, 90, 1095, 100<<20, now)
	must(t, err)
	// Also seed a cold archive file for --include-cold-archive tests.
	coldDir := filepath.Join(dataDir, "archive", "orgs", orgSlug, "waf-events", "dt=2025-05-01")
	must(t, os.MkdirAll(coldDir, 0o700))
	must(t, os.WriteFile(filepath.Join(coldDir, "part-0001.parquet.berth"), []byte("encrypted-cold-payload"), 0o600))
	must(t, os.WriteFile(filepath.Join(dataDir, "archive", "orgs", orgSlug, "manifest.json"), []byte(`{"version":1,"org_id":"`+orgID+`","org_slug":"`+orgSlug+`","partitions":[]}`), 0o600))
}

func manifestPaths(m Manifest) []string {
	out := make([]string, len(m.Files))
	for i, f := range m.Files {
		out[i] = f.Path
	}
	return out
}

func TestBDRv2WarmHotColdAndSealedRestore(t *testing.T) {
	ctx := context.Background()
	f := fixture(t)
	seedTelemetryAndOTel(t, f.dir, f.org, "recovery")

	// 1. Default Create (v2): includes 3-year warm shards (sealed 2024 + active 2026), excludes hot.db, traces.db, archive/.
	archDefault := filepath.Join(t.TempDir(), "default.bdr")
	mDef, err := Create(ctx, f.dir, archDefault, f.key, "v2-test")
	must(t, err)
	if mDef.Format != 2 {
		t.Fatalf("expected Format=2 when telemetry present, got %d", mDef.Format)
	}
	paths := manifestPaths(mDef)
	for _, want := range []string{
		"telemetry/system/stats-2024.db",
		"telemetry/system/stats-2026.db",
		"telemetry/orgs/recovery/stats-2024.db",
		"telemetry/orgs/recovery/stats-2026.db",
		"otel/recovery/stats-2024.db",
		"otel/recovery/warm-state.json",
	} {
		if !slices.Contains(paths, want) {
			t.Fatalf("default backup missing warm shard %s; got %v", want, paths)
		}
	}
	for _, forbid := range []string{
		"telemetry/system/hot.db",
		"telemetry/orgs/recovery/hot.db",
		"otel/recovery/metrics.db",
		"otel/recovery/traces.db",
		"archive/orgs/recovery/manifest.json",
	} {
		if slices.Contains(paths, forbid) {
			t.Fatalf("default backup unexpectedly included %s", forbid)
		}
	}

	// Restore and verify sealed 0400 permissions, Validate(), and queryable 3-year warm data.
	dest := filepath.Join(t.TempDir(), "restored-default")
	mRestored, err := Restore(ctx, archDefault, dest, f.key)
	must(t, err)
	if mRestored.Format != 2 {
		t.Fatalf("restored format = %d, want 2", mRestored.Format)
	}
	must(t, Validate(ctx, dest))

	st2024, err := os.Stat(filepath.Join(dest, "telemetry", "orgs", "recovery", "stats-2024.db"))
	must(t, err)
	if st2024.Mode().Perm() != 0o400 {
		t.Fatalf("restored sealed shard mode = %o, want 0400", st2024.Mode().Perm())
	}

	restoredTS, err := telemetry.Open(dest, telemetry.Options{})
	must(t, err)
	defer restoredTS.Close()
	from := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	edgeDays, err := restoredTS.EdgeTrafficDaily(ctx, f.org, "recovery", "svc_1", "env_1", from, to)
	must(t, err)
	if len(edgeDays) != 2 || edgeDays[0].Requests != 120 || edgeDays[1].Requests != 340 {
		t.Fatalf("unexpected restored 3y edge days: %+v", edgeDays)
	}
	nodeDays, err := restoredTS.NodeMetrics1d(ctx, "nod_1", from, to)
	must(t, err)
	if len(nodeDays) != 2 {
		t.Fatalf("unexpected restored node 1d points: %d", len(nodeDays))
	}

	// 2. Panel-move / --final options: IncludeHotTelemetry includes hot.db & otel metrics.db, still never traces.db.
	archHot := filepath.Join(t.TempDir(), "hot.bdr")
	mHot, err := CreateWithOptions(ctx, f.dir, archHot, f.key, "v2-test", CreateOptions{
		IncludeHotTelemetry: true,
		IncludeColdArchive:  true,
	})
	must(t, err)
	hotPaths := manifestPaths(mHot)
	for _, want := range []string{
		"telemetry/system/hot.db",
		"telemetry/orgs/recovery/hot.db",
		"otel/recovery/metrics.db",
		"archive/orgs/recovery/manifest.json",
		"archive/orgs/recovery/waf-events/dt=2025-05-01/part-0001.parquet.berth",
	} {
		if !slices.Contains(hotPaths, want) {
			t.Fatalf("hot+cold backup missing %s; got %v", want, hotPaths)
		}
	}
	if slices.Contains(hotPaths, "otel/recovery/traces.db") {
		t.Fatalf("traces.db must never be packed into .bdr")
	}
	destHot := filepath.Join(t.TempDir(), "restored-hot")
	_, err = Restore(ctx, archHot, destHot, f.key)
	must(t, err)
	if b, err := os.ReadFile(filepath.Join(destHot, "archive", "orgs", "recovery", "waf-events", "dt=2025-05-01", "part-0001.parquet.berth")); err != nil || string(b) != "encrypted-cold-payload" {
		t.Fatalf("restored cold archive mismatch: err=%v data=%q", err, string(b))
	}

	// 3. ExcludeTelemetry produces Format=1 control-plane-only archive.
	archExcl := filepath.Join(t.TempDir(), "excl.bdr")
	mExcl, err := CreateWithOptions(ctx, f.dir, archExcl, f.key, "v1-compat", CreateOptions{ExcludeTelemetry: true})
	must(t, err)
	if mExcl.Format != 1 {
		t.Fatalf("ExcludeTelemetry format = %d, want 1", mExcl.Format)
	}
	for _, p := range manifestPaths(mExcl) {
		if strings.HasPrefix(p, "telemetry/") || strings.HasPrefix(p, "otel/") {
			t.Fatalf("ExcludeTelemetry unexpectedly included %s", p)
		}
	}
	destExcl := filepath.Join(t.TempDir(), "restored-excl")
	_, err = Restore(ctx, archExcl, destExcl, f.key)
	must(t, err)
}

func TestBDRv2RejectsCrossTenantTamperedShardAndInvalidPaths(t *testing.T) {
	ctx := context.Background()
	f := fixture(t)

	// Create a valid shard belonging to org_other, then copy it under org "recovery"'s directory.
	otherDir := t.TempDir()
	tsOther, err := telemetry.Open(otherDir, telemetry.Options{})
	must(t, err)
	must(t, tsOther.MergeEdgeTraffic(ctx, "org_other_evil", "otherorg", []core.EdgeTrafficBucket{
		{ServiceID: "svc_x", EnvironmentID: "env_x", Hour: time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC), Requests: 9},
	}))
	must(t, tsOther.RollupEdgeTrafficDaily(ctx, "org_other_evil", "otherorg", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	must(t, tsOther.Close())

	evilSrc := filepath.Join(otherDir, "telemetry", "orgs", "otherorg", "stats-2025.db")
	tamperDst := filepath.Join(f.dir, "telemetry", "orgs", "recovery", "stats-2025.db")
	must(t, copyPrivate(evilSrc, tamperDst))

	if _, err := Create(ctx, f.dir, filepath.Join(t.TempDir(), "tampered.bdr"), f.key, "test"); err == nil {
		t.Fatalf("expected backup to reject cross-org tampered shard")
	}

	// Verify strict path allowlist rejects WAL, traces.db, traversal, arbitrary filenames.
	for _, bad := range []string{
		"telemetry/orgs/recovery/hot.db-wal",
		"telemetry/orgs/recovery/hot.db-shm",
		"telemetry/orgs/../recovery/stats-2025.db",
		"telemetry/orgs/BAD_SLUG/stats-2025.db",
		"otel/recovery/traces.db",
		"archive/orgs/recovery/otel-traces/dt=2025-05-01/evil.sh",
		"archive/orgs/recovery/secret-dataset/dt=2025-05-01/part-0001.parquet",
	} {
		if isTelemetryOrArchivePath(bad) {
			t.Fatalf("isTelemetryOrArchivePath(%q) = true, want false", bad)
		}
	}
}

func TestStandaloneTelemetryArchiveForPostgres(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir() // No berth.db, no master.key, no ca/ (simulates PostgreSQL panel --data-dir)
	seedTelemetryAndOTel(t, srcDir, "org_pg", "pgteam")

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	arch := filepath.Join(t.TempDir(), "telemetry-pg.bdr")
	m, err := CreateTelemetryArchive(ctx, srcDir, arch, key, "pg-test", CreateOptions{IncludeHotTelemetry: true})
	must(t, err)
	if m.Format != 2 || m.Kind != manifestKindTelemetry || len(m.Files) == 0 {
		t.Fatalf("unexpected telemetry archive manifest: %+v", m)
	}

	// Passing a standalone telemetry archive to full control-plane Restore must fail safely.
	if _, err := Restore(ctx, arch, filepath.Join(t.TempDir(), "wrong-restore"), key); err == nil {
		t.Fatalf("expected control-plane Restore to reject telemetry-only archive")
	}

	// Restore into a fresh PostgreSQL panel --data-dir.
	destDir := t.TempDir()
	_, err = RestoreTelemetryArchive(ctx, arch, destDir, key, false)
	must(t, err)

	// Refuses overwrite when overwrite=false.
	if _, err := RestoreTelemetryArchive(ctx, arch, destDir, key, false); err == nil {
		t.Fatalf("expected RestoreTelemetryArchive(overwrite=false) to refuse existing target")
	}
	// Succeeds when overwrite=true (including replacing 0400 sealed shards).
	_, err = RestoreTelemetryArchive(ctx, arch, destDir, key, true)
	must(t, err)

	st, err := os.Stat(filepath.Join(destDir, "telemetry", "orgs", "pgteam", "stats-2024.db"))
	must(t, err)
	if st.Mode().Perm() != 0o400 {
		t.Fatalf("sealed shard perm after telemetry restore = %o, want 0400", st.Mode().Perm())
	}

	// RestoreTelemetryArchive MUST refuse while a live panel holds Lock(destDir).
	release, err := Lock(destDir)
	must(t, err)
	if _, err := RestoreTelemetryArchive(ctx, arch, destDir, key, true); err == nil {
		release()
		t.Fatalf("expected RestoreTelemetryArchive to refuse while dataDir lock is held")
	}
	release()

	// Overwrite restore removes stale -wal/-shm sidecars alongside replaced shards.
	hotPath := filepath.Join(destDir, "telemetry", "orgs", "pgteam", "hot.db")
	must(t, os.WriteFile(hotPath+"-wal", []byte("stale-wal"), 0o600))
	must(t, os.WriteFile(hotPath+"-shm", []byte("stale-shm"), 0o600))
	_, err = RestoreTelemetryArchive(ctx, arch, destDir, key, true)
	must(t, err)
	if _, err := os.Stat(hotPath + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected stale -wal removed on overwrite restore, err=%v", err)
	}
	if _, err := os.Stat(hotPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("expected stale -shm removed on overwrite restore, err=%v", err)
	}

	// validateTelemetryTree rejects unknown org directory not present in berth.db orgIDBySlug map.
	if err := validateTelemetryTree(ctx, destDir, map[string]string{"other": "org_other"}); err == nil {
		t.Fatalf("expected validateTelemetryTree to reject shard for org slug absent from berth.db")
	}
}
