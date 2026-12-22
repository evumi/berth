package disaster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

	// Seed OTel warm shard for 2024 + hot metrics/traces (2026 trace creates traces.db + error issue).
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
	_, err = osStore.IngestBatch(ctx, orgID, orgSlug, "batch-2", nil, []otelwire.TraceBundle{{
		OrgID: orgID, OrgSlug: orgSlug, ProjectID: "prj_1", TraceID: "0123456789abcdef0123456789abcdef",
		ServiceID: "svc_1", EnvironmentID: "env_1", RootSpanName: "GET /checkout", Status: "error",
		StartedAtNS: day2026.UnixNano(), DurationUS: 9000, SpanCount: 1, ErrorSpanCount: 1,
		ErrorType: "CheckoutErr", ErrorMessage: "payment gateway timeout",
		Spans: []otelwire.SpanWire{{
			SpanID: "1111111111111111", ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			Name: "GET /checkout", Kind: "server", StartUnixNS: day2026.UnixNano(), DurationUS: 9000, Status: "error",
			Events: []core.OTelSpanEvent{{
				Name:       "exception",
				TimeUnixNS: day2026.UnixNano(),
				Attributes: map[string]string{"exception.type": "CheckoutErr", "exception.message": "payment gateway timeout"},
			}},
		}},
	}}, day2026.Add(time.Minute))
	must(t, err)
	must(t, osStore.RollupWarm(ctx, orgID, orgSlug, now))
	_, err = osStore.PruneOrgWithWarm(ctx, orgID, orgSlug, 90, 1095, 100<<20, now)
	must(t, err)
	// Also seed a valid cold archive partition + matching manifest.json for --include-cold-archive tests.
	coldDir := filepath.Join(dataDir, "archive", "orgs", orgSlug, "waf-events", "dt=2025-05-01")
	must(t, os.MkdirAll(coldDir, 0o700))
	coldPayload := []byte("encrypted-cold-payload")
	coldSum := sha256.Sum256(coldPayload)
	must(t, os.WriteFile(filepath.Join(coldDir, "part-0001.parquet.berth"), coldPayload, 0o600))
	manifestJSON := fmt.Sprintf(`{"version":1,"org_id":%q,"org_slug":%q,"partitions":[{"org_id":%q,"org_slug":%q,"dataset":"waf-events","day_utc":"2025-05-01","part":"part-0001.parquet.berth","encrypted":true,"size_bytes":%d,"sha256":%q,"local_present":true}]}`,
		orgID, orgSlug, orgID, orgSlug, len(coldPayload), hex.EncodeToString(coldSum[:]))
	must(t, os.WriteFile(filepath.Join(dataDir, "archive", "orgs", orgSlug, "manifest.json"), []byte(manifestJSON), 0o600))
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
	if mDef.Telemetry == nil || !mDef.Telemetry.Warm || mDef.Telemetry.Hot || mDef.Telemetry.Cold || mDef.Telemetry.WarmFiles == 0 {
		t.Fatalf("unexpected default Telemetry summary: %+v", mDef.Telemetry)
	}
	if !HasLocalColdArchive(f.dir) {
		t.Fatalf("expected HasLocalColdArchive=true for seeded cold archive")
	}
	if HasLocalColdArchive(t.TempDir()) {
		t.Fatalf("expected HasLocalColdArchive=false for empty dir")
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

	// 2. Panel-move / --final / full-tier options: IncludeHotTelemetry includes hot.db, otel metrics.db, AND traces.db.
	archHot := filepath.Join(t.TempDir(), "hot.bdr")
	mHot, err := CreateWithOptions(ctx, f.dir, archHot, f.key, "v2-test", CreateOptions{
		IncludeHotTelemetry: true,
		IncludeColdArchive:  true,
	})
	must(t, err)
	if mHot.Telemetry == nil || !mHot.Telemetry.Warm || !mHot.Telemetry.Hot || !mHot.Telemetry.Cold {
		t.Fatalf("unexpected hot+cold Telemetry summary: %+v", mHot.Telemetry)
	}
	hotPaths := manifestPaths(mHot)
	for _, want := range []string{
		"telemetry/system/hot.db",
		"telemetry/orgs/recovery/hot.db",
		"otel/recovery/metrics.db",
		"otel/recovery/traces.db",
		"archive/orgs/recovery/manifest.json",
		"archive/orgs/recovery/waf-events/dt=2025-05-01/part-0001.parquet.berth",
	} {
		if !slices.Contains(hotPaths, want) {
			t.Fatalf("hot+cold backup missing %s; got %v", want, hotPaths)
		}
	}
	destHot := filepath.Join(t.TempDir(), "restored-hot")
	mRestoredHot, err := Restore(ctx, archHot, destHot, f.key)
	must(t, err)
	if mRestoredHot.Telemetry == nil || !mRestoredHot.Telemetry.Hot || !mRestoredHot.Telemetry.Cold {
		t.Fatalf("restored hot+cold summary missing tiers: %+v", mRestoredHot.Telemetry)
	}
	must(t, Validate(ctx, destHot))
	if b, err := os.ReadFile(filepath.Join(destHot, "archive", "orgs", "recovery", "waf-events", "dt=2025-05-01", "part-0001.parquet.berth")); err != nil || string(b) != "encrypted-cold-payload" {
		t.Fatalf("restored cold archive mismatch: err=%v data=%q", err, string(b))
	}
	// The bucket may list partitions archived after this backup: the panel has to look first.
	if b, err := os.ReadFile(filepath.Join(destHot, "archive", "orgs", "recovery", "manifest.json")); err != nil || !strings.Contains(string(b), `"remote_manifest_pending":true`) {
		t.Fatalf("restored cold archive index is not marked: err=%v data=%q", err, string(b))
	}
	// Verify restored traces.db preserves error tracking issues & trace detail.
	restoredOTel, err := otelstore.Open(destHot)
	must(t, err)
	defer restoredOTel.Close()
	errIssues, err := restoredOTel.QueryErrors(ctx, f.org, "recovery", otelstore.ErrorFilter{ServiceID: "svc_1", Status: "all"})
	must(t, err)
	if len(errIssues.Items) == 0 {
		t.Fatalf("expected restored traces.db to preserve error issues, got 0")
	}

	// 3. ExcludeTelemetry produces Format=1 control-plane-only archive with nil Telemetry summary.
	archExcl := filepath.Join(t.TempDir(), "excl.bdr")
	mExcl, err := CreateWithOptions(ctx, f.dir, archExcl, f.key, "v1-compat", CreateOptions{ExcludeTelemetry: true})
	must(t, err)
	if mExcl.Format != 1 || mExcl.Telemetry != nil {
		t.Fatalf("ExcludeTelemetry format=%d telemetry=%+v, want 1/nil", mExcl.Format, mExcl.Telemetry)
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

	// Cross-tenant tampered otel/<slug>/traces.db must also be rejected.
	otherOTelDir := t.TempDir()
	otherOTel, err := otelstore.Open(otherOTelDir)
	must(t, err)
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, err = otherOTel.IngestBatch(ctx, "org_other_evil", "otherorg", "evil-b1", nil, []otelwire.TraceBundle{{
		OrgID: "org_other_evil", OrgSlug: "otherorg", ProjectID: "prj_x", TraceID: "abcdef0123456789abcdef0123456789",
		ServiceID: "svc_x", EnvironmentID: "env_x", RootSpanName: "GET /evil", Status: "ok",
		StartedAtNS: now.UnixNano(), DurationUS: 1000, SpanCount: 1,
		Spans: []otelwire.SpanWire{{SpanID: "2222222222222222", ProjectID: "prj_x", ServiceID: "svc_x", EnvironmentID: "env_x", Name: "GET /evil", Kind: "server", StartUnixNS: now.UnixNano(), DurationUS: 1000, Status: "ok"}},
	}}, now)
	must(t, err)
	must(t, otherOTel.Close())
	evilTracesDir := t.TempDir()
	must(t, copyPrivate(filepath.Join(otherOTelDir, "otel", "otherorg", "traces.db"), filepath.Join(evilTracesDir, "otel", "recovery", "traces.db")))
	if err := validateTelemetryTree(ctx, evilTracesDir, map[string]string{"recovery": f.org}); err == nil {
		t.Fatalf("expected validateTelemetryTree to reject cross-org tampered traces.db")
	}

	// Verify strict path allowlist rejects WAL, SHM, unknown otel DBs, traversal, arbitrary filenames.
	for _, bad := range []string{
		"telemetry/orgs/recovery/hot.db-wal",
		"telemetry/orgs/recovery/hot.db-shm",
		"telemetry/orgs/../recovery/stats-2025.db",
		"telemetry/orgs/BAD_SLUG/stats-2025.db",
		"otel/recovery/traces.db-wal",
		"otel/recovery/traces.db-shm",
		"otel/recovery/other.db",
		"archive/orgs/recovery/otel-traces/dt=2025-05-01/evil.sh",
		"archive/orgs/recovery/secret-dataset/dt=2025-05-01/part-0001.parquet",
	} {
		if isTelemetryOrArchivePath(bad) {
			t.Fatalf("isTelemetryOrArchivePath(%q) = true, want false", bad)
		}
	}
}

func TestColdArchiveRestoreIntegrityChecks(t *testing.T) {
	ctx := context.Background()
	orgMap := map[string]string{"acme": "org_1"}

	writeCold := func(dir, manifest string, files map[string][]byte) {
		t.Helper()
		orgDir := filepath.Join(dir, "archive", "orgs", "acme")
		must(t, os.MkdirAll(orgDir, 0o700))
		if manifest != "" {
			must(t, os.WriteFile(filepath.Join(orgDir, "manifest.json"), []byte(manifest), 0o600))
		}
		for rel, data := range files {
			p := filepath.Join(orgDir, filepath.FromSlash(rel))
			must(t, os.MkdirAll(filepath.Dir(p), 0o700))
			must(t, os.WriteFile(p, data, 0o600))
		}
	}

	payload := []byte("valid-cold-bytes")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	// 1. Valid local partition + matching SHA-256 + valid pending_purges passes.
	dOK := t.TempDir()
	writeCold(dOK, fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"org_id":"org_1","org_slug":"acme","dataset":"waf-events","day_utc":"2025-05-01","part":"part-0001.parquet.berth","encrypted":true,"size_bytes":%d,"sha256":%q,"local_present":true}],"pending_purges":[{"service_id":"svc_gone"}]}`, len(payload), hexSum),
		map[string][]byte{"waf-events/dt=2025-05-01/part-0001.parquet.berth": payload})
	must(t, validateTelemetryTree(ctx, dOK, orgMap))

	// 2. S3-only manifest (local_present: false, no local file on disk) passes.
	dS3Only := t.TempDir()
	writeCold(dS3Only, fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"org_id":"org_1","org_slug":"acme","dataset":"otel-traces","day_utc":"2025-05-01","part":"part-0001.parquet.berth","encrypted":true,"size_bytes":%d,"sha256":%q,"local_present":false,"remote_synced":true}]}`, len(payload), hexSum), nil)
	must(t, validateTelemetryTree(ctx, dS3Only, orgMap))

	// 3. Tampered local partition (SHA-256 mismatch) is rejected.
	dTamper := t.TempDir()
	writeCold(dTamper, fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"org_id":"org_1","org_slug":"acme","dataset":"waf-events","day_utc":"2025-05-01","part":"part-0001.parquet.berth","encrypted":true,"size_bytes":%d,"sha256":%q,"local_present":true}]}`, len(payload), hexSum),
		map[string][]byte{"waf-events/dt=2025-05-01/part-0001.parquet.berth": []byte("corrupted-bytes!")})
	if err := validateTelemetryTree(ctx, dTamper, orgMap); err == nil {
		t.Fatalf("expected SHA-256 mismatch to fail validation")
	}

	// 4. Missing file for local_present: true partition is rejected.
	dMissing := t.TempDir()
	writeCold(dMissing, fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"org_id":"org_1","org_slug":"acme","dataset":"waf-events","day_utc":"2025-05-01","part":"part-0001.parquet.berth","encrypted":true,"size_bytes":%d,"sha256":%q,"local_present":true}]}`, len(payload), hexSum), nil)
	if err := validateTelemetryTree(ctx, dMissing, orgMap); err == nil {
		t.Fatalf("expected missing local_present file to fail validation")
	}

	// 5. Unlisted partition file not in manifest.json is rejected.
	dExtra := t.TempDir()
	writeCold(dExtra, `{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[]}`,
		map[string][]byte{"waf-events/dt=2025-05-01/part-0001.parquet.berth": payload})
	if err := validateTelemetryTree(ctx, dExtra, orgMap); err == nil {
		t.Fatalf("expected unlisted cold partition file to fail validation")
	}

	// 6. Partition file without manifest.json is rejected.
	dNoManifest := t.TempDir()
	writeCold(dNoManifest, "", map[string][]byte{"waf-events/dt=2025-05-01/part-0001.parquet.berth": payload})
	if err := validateTelemetryTree(ctx, dNoManifest, orgMap); err == nil {
		t.Fatalf("expected cold partition without manifest.json to fail validation")
	}

	// 7. Invalid pending_purges entry (empty service_id and project_id) is rejected.
	dBadPurge := t.TempDir()
	writeCold(dBadPurge, `{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[],"pending_purges":[{}]}`, nil)
	if err := validateTelemetryTree(ctx, dBadPurge, orgMap); err == nil {
		t.Fatalf("expected empty pending_purges entry to fail validation")
	}

	// 8. Cross-org tampered remote_key is rejected.
	dBadRemoteKey := t.TempDir()
	writeCold(dBadRemoteKey, fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"org_id":"org_1","org_slug":"acme","dataset":"waf-events","day_utc":"2025-05-01","part":"part-0001.parquet.berth","encrypted":true,"size_bytes":%d,"sha256":%q,"local_present":false,"remote_synced":true,"remote_key":"cold/orgs/evilorg/waf-events/dt=2025-05-01/part-0001.parquet.berth"}]}`, len(payload), hexSum), nil)
	if err := validateTelemetryTree(ctx, dBadRemoteKey, orgMap); err == nil {
		t.Fatalf("expected cross-org remote_key to fail validation")
	}

	// 9. Valid org-scoped remote_key passes.
	dGoodRemoteKey := t.TempDir()
	writeCold(dGoodRemoteKey, fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"org_id":"org_1","org_slug":"acme","dataset":"waf-events","day_utc":"2025-05-01","part":"part-0001.parquet.berth","encrypted":true,"size_bytes":%d,"sha256":%q,"local_present":false,"remote_synced":true,"remote_key":"cold/orgs/acme/waf-events/dt=2025-05-01/part-0001.parquet.berth"}]}`, len(payload), hexSum), nil)
	must(t, validateTelemetryTree(ctx, dGoodRemoteKey, orgMap))

	// 10. Cross-org tampered pending_deletes remote_key is rejected.
	dBadPendingDel := t.TempDir()
	writeCold(dBadPendingDel, `{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[],"pending_deletes":[{"dataset":"waf-events","day_utc":"2025-05-01","part":"part-0001.parquet.berth","remote_key":"cold/orgs/evilorg/waf-events/dt=2025-05-01/part-0001.parquet.berth"}]}`, nil)
	if err := validateTelemetryTree(ctx, dBadPendingDel, orgMap); err == nil {
		t.Fatalf("expected cross-org pending_deletes remote_key to fail validation")
	}

	// 11. otel/<unknown-org>/warm-state.json is rejected during control-plane restore.
	dUnknownWarmState := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dUnknownWarmState, "otel", "ghostorg"), 0o700))
	must(t, os.WriteFile(filepath.Join(dUnknownWarmState, "otel", "ghostorg", "warm-state.json"), []byte(`{"red_watermark":0}`), 0o600))
	if err := validateTelemetryTree(ctx, dUnknownWarmState, orgMap); err == nil {
		t.Fatalf("expected unknown org otel warm-state.json to fail validation")
	}

	// 12. Encrypted flag mismatch against .parquet.berth extension is rejected.
	dBadEnc := t.TempDir()
	writeCold(dBadEnc, fmt.Sprintf(`{"version":1,"org_id":"org_1","org_slug":"acme","partitions":[{"org_id":"org_1","org_slug":"acme","dataset":"waf-events","day_utc":"2025-05-01","part":"part-0001.parquet.berth","encrypted":false,"size_bytes":%d,"sha256":%q,"local_present":true}]}`, len(payload), hexSum),
		map[string][]byte{"waf-events/dt=2025-05-01/part-0001.parquet.berth": payload})
	if err := validateTelemetryTree(ctx, dBadEnc, orgMap); err == nil {
		t.Fatalf("expected encrypted flag mismatch to fail validation")
	}
}

type fakeDRRemote struct {
	uploaded map[string][]byte
}

func (r *fakeDRRemote) Upload(_ context.Context, key, file string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if r.uploaded == nil {
		r.uploaded = map[string][]byte{}
	}
	r.uploaded[key] = b
	return nil
}

func (r *fakeDRRemote) List(_ context.Context, prefix string) ([]Object, error) {
	var out []Object
	for k := range r.uploaded {
		if strings.HasPrefix(k, prefix) {
			out = append(out, Object{Key: k, Modified: time.Now().UTC()})
		}
	}
	return out, nil
}

func (r *fakeDRRemote) Remove(_ context.Context, key string) error {
	delete(r.uploaded, key)
	return nil
}

func TestScheduledDRBackupOnceInvokesBeforeBackupAndIncludesColdArchive(t *testing.T) {
	ctx := context.Background()
	f := fixture(t)
	seedTelemetryAndOTel(t, f.dir, f.org, "recovery")

	keyFile := filepath.Join(t.TempDir(), "dr.key")
	must(t, os.WriteFile(keyFile, f.key, 0o600))

	beforeCalls := 0
	rem := &fakeDRRemote{}
	cfg := Config{
		DataDir:             f.dir,
		KeyFile:             keyFile,
		Version:             "dr-test",
		Prefix:              "berth-dr",
		Interval:            time.Hour,
		Retention:           24 * time.Hour,
		IncludeHotTelemetry: true,
		IncludeColdArchive:  true,
		BeforeBackup: func(context.Context) error {
			beforeCalls++
			// Simulate a non-fatal warning (e.g. transient cold S3 outage): must NOT abort DR backup.
			return errors.New("transient cold purge retry deferred")
		},
		Remote: rem,
	}
	objKey, err := cfg.BackupOnce(ctx)
	must(t, err)
	if beforeCalls != 1 {
		t.Fatalf("BeforeBackup calls = %d, want 1", beforeCalls)
	}
	raw, ok := rem.uploaded[objKey]
	if !ok || len(raw) == 0 {
		t.Fatalf("expected uploaded DR archive at %q", objKey)
	}
	downloaded := filepath.Join(t.TempDir(), "downloaded.bdr")
	must(t, os.WriteFile(downloaded, raw, 0o600))
	restored := filepath.Join(t.TempDir(), "restored")
	m, err := Restore(ctx, downloaded, restored, f.key)
	must(t, err)
	if m.Telemetry == nil || !m.Telemetry.Warm || !m.Telemetry.Hot || !m.Telemetry.Cold {
		t.Fatalf("scheduled DR manifest missing expected tiers: %+v", m.Telemetry)
	}
	if _, err := os.Stat(filepath.Join(restored, "otel", "recovery", "traces.db")); err != nil {
		t.Fatalf("expected traces.db in restored DR archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(restored, "archive", "orgs", "recovery", "waf-events", "dt=2025-05-01", "part-0001.parquet.berth")); err != nil {
		t.Fatalf("expected cold archive partition in restored DR archive: %v", err)
	}

	// Contradictory ExcludeTelemetry && IncludeHotTelemetry is rejected.
	if _, err := CreateWithOptions(ctx, f.dir, filepath.Join(t.TempDir(), "conflict.bdr"), f.key, "test", CreateOptions{
		ExcludeTelemetry:    true,
		IncludeHotTelemetry: true,
	}); err == nil {
		t.Fatalf("expected ExcludeTelemetry && IncludeHotTelemetry to fail")
	}

	// Control-plane-only DR backup (ExcludeTelemetry=true, IncludeColdArchive=false) skips BeforeBackup.
	cfgExcl := cfg
	cfgExcl.ExcludeTelemetry = true
	cfgExcl.IncludeHotTelemetry = false
	cfgExcl.IncludeColdArchive = false
	beforeCalls = 0
	if _, err := cfgExcl.BackupOnce(ctx); err != nil {
		t.Fatalf("ExcludeTelemetry BackupOnce: %v", err)
	}
	if beforeCalls != 0 {
		t.Fatalf("expected BeforeBackup skipped when ExcludeTelemetry && !IncludeColdArchive, got %d calls", beforeCalls)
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

	// Orphaned / pending-delete cold partition on disk not listed in manifest.json must NOT
	// break backup creation with IncludeColdArchive and must NOT be packaged into the archive.
	orphanPath := filepath.Join(srcDir, "archive", "orgs", "pgteam", "waf-events", "dt=2025-05-01", "part-0099.parquet.berth")
	must(t, os.WriteFile(orphanPath, []byte("orphan-pending-delete-part"), 0o600))
	cleanArch := filepath.Join(t.TempDir(), "clean-cold.bdr")
	cleanM, err := CreateTelemetryArchive(ctx, srcDir, cleanArch, key, "pg-test", CreateOptions{
		IncludeColdArchive: true,
	})
	must(t, err)
	cleanPaths := map[string]bool{}
	for _, p := range manifestPaths(cleanM) {
		cleanPaths[p] = true
	}
	if cleanPaths["archive/orgs/pgteam/waf-events/dt=2025-05-01/part-0099.parquet.berth"] {
		t.Fatalf("orphan cold partition not in manifest should not be archived: %v", cleanPaths)
	}
	if !cleanPaths["archive/orgs/pgteam/waf-events/dt=2025-05-01/part-0001.parquet.berth"] {
		t.Fatalf("manifest-listed cold partition missing from archive: %v", cleanPaths)
	}
}
