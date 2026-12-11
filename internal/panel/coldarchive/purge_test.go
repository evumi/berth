package coldarchive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func TestPurgeServiceColdRewritesMixedDeletesExclusiveAndRetriesOfflineS3(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	day1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)

	dataDir, telMgr, otelSt, coldMgr, rem := setupColdEnv(t, now)

	// Enable encrypted S3 mode so both local files and S3 objects are exercised.
	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3
	cfg.ColdArchive.Encryption = core.ColdArchiveEncEncrypted
	cfg.ColdArchive.S3.Endpoint = "https://s3.example.test"
	cfg.ColdArchive.S3.Bucket = "cold-bucket"
	cfg.ColdArchive.S3.Prefix = "cold"
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{
		TelemetryPlatform: cfg,
		S3AccessKey:       "AKIATEST123456789012",
		S3SecretKey:       "secret-test-key-value",
	}); err != nil {
		t.Fatal(err)
	}
	cfg, err = telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Day 1 (mixed): svc_a + svc_b traces & WAF events.
	// Day 2 (exclusive to svc_a): svc_a only traces & WAF events.
	if _, err := otelSt.IngestBatch(ctx, "org_a", "acme", "b_d1", nil, []otelwire.TraceBundle{
		{OrgID: "org_a", OrgSlug: "acme", TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RequestID: "req_a1", ServiceID: "svc_a", EnvironmentID: "env_1", RootSpanName: "GET /a", Status: "ok", StartedAtNS: day1.UnixNano(), DurationUS: 1000, SpanCount: 1},
		{OrgID: "org_a", OrgSlug: "acme", TraceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RequestID: "req_b1", ServiceID: "svc_b", EnvironmentID: "env_1", RootSpanName: "GET /b", Status: "ok", StartedAtNS: day1.UnixNano(), DurationUS: 2000, SpanCount: 1},
		{OrgID: "org_a", OrgSlug: "acme", TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa02", RequestID: "req_a2", ServiceID: "svc_a", EnvironmentID: "env_1", RootSpanName: "GET /a2", Status: "ok", StartedAtNS: day2.UnixNano(), DurationUS: 1500, SpanCount: 1},
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := telMgr.TelemetryStore().AddWAFEvents(ctx, "org_a", "acme", []core.WAFEvent{
		{ID: "waf_a1", OrgID: "org_a", ProjectID: "prj_1", ServiceID: "svc_a", EnvironmentID: "env_1", At: day1, RequestID: "req_a1", Action: "block"},
		{ID: "waf_b1", OrgID: "org_a", ProjectID: "prj_1", ServiceID: "svc_b", EnvironmentID: "env_1", At: day1, RequestID: "req_b1", Action: "block"},
		{ID: "waf_a2", OrgID: "org_a", ProjectID: "prj_1", ServiceID: "svc_a", EnvironmentID: "env_1", At: day2, RequestID: "req_a2", Action: "block"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := coldMgr.RunOrgArchive(ctx, "org_a", "acme", cfg, now); err != nil {
		t.Fatalf("RunOrgArchive: %v", err)
	}

	day2TraceKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "acme", DatasetOTelTraces, "2026-06-02", "part-0001.parquet.berth")
	day2WAFKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "acme", DatasetWAFEvents, "2026-06-02", "part-0001.parquet.berth")
	if !rem.has(day2TraceKey) || !rem.has(day2WAFKey) {
		t.Fatalf("expected day2 partitions uploaded to S3 before purge")
	}

	// 1. Purge svc_a:
	//    - Day 1 mixed partitions rewritten (local + S3) with only svc_b (1 row each)
	//    - Day 2 exclusive partitions deleted completely (local + S3 + manifest)
	if err := coldMgr.PurgeServiceCold(ctx, "org_a", "acme", "svc_a"); err != nil {
		t.Fatalf("PurgeServiceCold(svc_a): %v", err)
	}

	if rem.has(day2TraceKey) || rem.has(day2WAFKey) {
		t.Fatalf("day2 exclusive S3 objects still exist after PurgeServiceCold(svc_a)")
	}
	day2LocalTrace := partitionLocalPath(dataDir, "acme", DatasetOTelTraces, "2026-06-02", "part-0001.parquet.berth")
	if _, err := os.Stat(day2LocalTrace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("day2 local trace partition still exists: %v", err)
	}

	parts, err := coldMgr.ListOrgPartitions(ctx, "org_a", "acme", "")
	if err != nil || len(parts) != 2 {
		t.Fatalf("remaining partitions after svc_a purge = %d err=%v, want 2 (day1 traces + day1 waf)", len(parts), err)
	}
	for _, p := range parts {
		if p.DayUTC != "2026-06-01" || p.RowCount != 1 {
			t.Fatalf("unexpected rewritten partition: %+v", p)
		}
	}

	// Lookup for svc_a returns empty; lookup for svc_b still succeeds from rewritten encrypted Parquet!
	if rows, err := coldMgr.LookupTrace(ctx, "org_a", "acme", "2026-06-01", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ""); err != nil || len(rows) != 0 {
		t.Fatalf("LookupTrace(svc_a) = %d err=%v, want 0", len(rows), err)
	}
	if rows, err := coldMgr.LookupTrace(ctx, "org_a", "acme", "2026-06-01", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ""); err != nil || len(rows) != 1 {
		t.Fatalf("LookupTrace(svc_b) = %d err=%v, want 1", len(rows), err)
	}
	if rows, err := coldMgr.LookupWAFRequest(ctx, "org_a", "acme", "2026-06-01", "req_b1"); err != nil || len(rows) != 1 {
		t.Fatalf("LookupWAFRequest(svc_b) = %d err=%v, want 1", len(rows), err)
	}

	// 2. Simulate transient S3 outage during PurgeServiceCold(svc_b):
	//    - Durable PendingPurge is saved in manifest.json
	//    - LookupTrace & ExportPartition IMMEDIATELY hide svc_b rows even before S3 recovers!
	//    - Once S3 recovers, next RunOrgArchive deletes remote objects & clears PendingPurges!
	rem.mu.Lock()
	rem.failDel = true
	rem.mu.Unlock()
	if err := coldMgr.PurgeServiceCold(ctx, "org_a", "acme", "svc_b"); err == nil {
		t.Fatal("expected error while S3 delete is failing")
	}

	mf, err := loadManifest(dataDir, "org_a", "acme")
	if err != nil || len(mf.PendingPurges) != 1 || mf.PendingPurges[0].ServiceID != "svc_b" {
		t.Fatalf("expected durable PendingPurge for svc_b, got %+v err=%v", mf.PendingPurges, err)
	}
	if rows, err := coldMgr.LookupTrace(ctx, "org_a", "acme", "2026-06-01", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ""); err != nil || len(rows) != 0 {
		t.Fatalf("LookupTrace(svc_b) must filter pending purge immediately: got %d err=%v", len(rows), err)
	}
	var expBuf bytes.Buffer
	if _, err := coldMgr.ExportPartition(ctx, "org_a", "acme", DatasetOTelTraces, "2026-06-01", "", true, &expBuf); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("ExportPartition with all rows pending-purged = %v, want ErrNotFound", err)
	}

	// Restore S3 and run sweep -> pending purges finish cleanly!
	rem.mu.Lock()
	rem.failDel = false
	rem.mu.Unlock()
	if err := coldMgr.RunOrgArchive(ctx, "org_a", "acme", cfg, now); err != nil {
		t.Fatalf("RunOrgArchive retry after S3 recovery: %v", err)
	}
	mf2, err := loadManifest(dataDir, "org_a", "acme")
	if err != nil || len(mf2.PendingPurges) != 0 || len(mf2.Partitions) != 0 {
		t.Fatalf("expected empty partitions & cleared pending purges after retry, got parts=%d purges=%d err=%v",
			len(mf2.Partitions), len(mf2.PendingPurges), err)
	}
}
