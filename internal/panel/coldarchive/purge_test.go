package coldarchive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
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

	// Day 1 (mixed): svc_a trace + svc_b trace WITH a child span from svc_a + WAF events for both.
	// Day 2 (exclusive to svc_a): svc_a only traces & WAF events.
	if _, err := otelSt.IngestBatch(ctx, "org_a", "acme", "b_d1", nil, []otelwire.TraceBundle{
		{OrgID: "org_a", OrgSlug: "acme", TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RequestID: "req_a1", ServiceID: "svc_a", EnvironmentID: "env_1", RootSpanName: "GET /a", Status: "ok", StartedAtNS: day1.UnixNano(), DurationUS: 1000, SpanCount: 1},
		{
			OrgID: "org_a", OrgSlug: "acme", TraceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RequestID: "req_b1",
			ServiceID: "svc_b", EnvironmentID: "env_1", RootSpanName: "GET /b", Status: "ok",
			StartedAtNS: day1.UnixNano(), DurationUS: 2000, SpanCount: 2, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{
				{SpanID: "1111111111111111", ServiceID: "svc_b", EnvironmentID: "env_1", Name: "GET /b", Kind: "server", StartUnixNS: day1.UnixNano(), DurationUS: 2000, Status: "ok"},
				{SpanID: "2222222222222222", ParentSpanID: "1111111111111111", ServiceID: "svc_a", EnvironmentID: "env_1", Name: "CALL /a", Kind: "client", StartUnixNS: day1.UnixNano() + 100, DurationUS: 500, Status: "error"},
			},
		},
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

	day1OldTraceKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "acme", DatasetOTelTraces, "2026-06-01", "part-0001.parquet.berth")
	day1NewTraceKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "acme", DatasetOTelTraces, "2026-06-01", "part-0002.parquet.berth")
	if rem.has(day1OldTraceKey) || !rem.has(day1NewTraceKey) {
		t.Fatalf("expected Case B rewrite to rotate to part-0002 and delete part-0001 on S3 (old=%v new=%v)", rem.has(day1OldTraceKey), rem.has(day1NewTraceKey))
	}
	day1OldLocal := partitionLocalPath(dataDir, "acme", DatasetOTelTraces, "2026-06-01", "part-0001.parquet.berth")
	day1NewLocal := partitionLocalPath(dataDir, "acme", DatasetOTelTraces, "2026-06-01", "part-0002.parquet.berth")
	if _, err := os.Stat(day1OldLocal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("superseded local part-0001 still exists: %v", err)
	}
	if _, err := os.Stat(day1NewLocal); err != nil {
		t.Fatalf("expected rewritten local part-0002 to exist: %v", err)
	}

	parts, err := coldMgr.ListOrgPartitions(ctx, "org_a", "acme", "")
	if err != nil || len(parts) != 2 {
		t.Fatalf("remaining partitions after svc_a purge = %d err=%v, want 2 (day1 traces + day1 waf)", len(parts), err)
	}
	for _, p := range parts {
		if p.DayUTC != "2026-06-01" || p.RowCount != 1 || p.Part != "part-0002.parquet.berth" {
			t.Fatalf("unexpected rewritten partition: %+v", p)
		}
	}

	// Lookup for svc_a returns empty; lookup for svc_b succeeds AND child span from svc_a is scrubbed!
	if rows, err := coldMgr.LookupTrace(ctx, "org_a", "acme", "2026-06-01", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ""); err != nil || len(rows) != 0 {
		t.Fatalf("LookupTrace(svc_a) = %d err=%v, want 0", len(rows), err)
	}
	bRows, err := coldMgr.LookupTrace(ctx, "org_a", "acme", "2026-06-01", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "")
	if err != nil || len(bRows) != 1 {
		t.Fatalf("LookupTrace(svc_b) = %d err=%v, want 1", len(bRows), err)
	}
	if bRows[0].SpanCount != 1 || bRows[0].ErrorSpanCount != 0 || strings.Contains(bRows[0].SpansJSON, "svc_a") {
		t.Fatalf("expected deleted child span from svc_a scrubbed from svc_b trace: %+v", bRows[0])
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

func TestPurgeRejectsCrossOrgRemoteKeyAndSyncDownHonorsPendingPurges(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	day1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	dataDir, telMgr, _, coldMgr, rem := setupColdEnv(t, now)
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

	if err := telMgr.TelemetryStore().AddWAFEvents(ctx, "org_a", "acme", []core.WAFEvent{
		{ID: "waf_1", OrgID: "org_a", ProjectID: "prj_1", ServiceID: "svc_victim", EnvironmentID: "env_1", At: day1, RequestID: "req_1", Action: "block"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := coldMgr.RunOrgArchive(ctx, "org_a", "acme", cfg, now); err != nil {
		t.Fatal(err)
	}

	// 1. Tamper manifest.json to point RemoteKey at another org's S3 object: purge must REFUSE to delete it.
	victimRemoteKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "otherorg", DatasetWAFEvents, "2026-06-01", "part-0001.parquet.berth")
	rem.mu.Lock()
	rem.objects[victimRemoteKey] = []byte("do-not-delete-other-org")
	rem.mu.Unlock()

	mf, err := loadManifest(dataDir, "org_a", "acme")
	if err != nil || len(mf.Partitions) != 1 {
		t.Fatalf("loadManifest: parts=%d err=%v", len(mf.Partitions), err)
	}
	origKey := mf.Partitions[0].RemoteKey
	mf.Partitions[0].RemoteKey = victimRemoteKey
	if err := saveManifest(dataDir, mf); err != nil {
		t.Fatal(err)
	}
	if err := coldMgr.PurgeServiceCold(ctx, "org_a", "acme", "svc_victim"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict for tampered cross-org RemoteKey, got %v", err)
	}
	if !rem.has(victimRemoteKey) {
		t.Fatalf("tampered cross-org S3 object was deleted!")
	}

	// 2. Restore valid RemoteKey in remote manifest WITH pending_purges, clear local archive,
	//    and verify SyncDownOrg applies pending_purges instead of resurrecting deleted rows!
	mf.Partitions[0].RemoteKey = origKey
	mf.PendingPurges = []PendingPurge{{ServiceID: "svc_victim", RequestedAt: now}}
	remoteRaw, err := json.Marshal(mf)
	if err != nil {
		t.Fatal(err)
	}
	rem.mu.Lock()
	rem.objects[manifestRemoteKey(cfg.ColdArchive.S3.Prefix, "acme")] = remoteRaw
	rem.mu.Unlock()
	if err := os.RemoveAll(orgArchiveDir(dataDir, "acme")); err != nil {
		t.Fatal(err)
	}
	if _, err := coldMgr.SyncDownOrg(ctx, "org_a", "acme", cfg); err != nil {
		t.Fatalf("SyncDownOrg: %v", err)
	}
	after, err := loadManifest(dataDir, "org_a", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Partitions) != 0 || len(after.PendingPurges) != 0 {
		t.Fatalf("SyncDownOrg resurrected purged partition: parts=%d pending=%d", len(after.Partitions), len(after.PendingPurges))
	}
}

func TestPurgePendingDeletesDurableRetryAndPostDRPurge(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	day1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	dataDir, telMgr, otelSt, coldMgr, rem := setupColdEnv(t, now)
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

	// Seed a trace rooted in svc_b whose error was promoted from a child span in svc_a.
	if _, err := otelSt.IngestBatch(ctx, "org_a", "acme", "b_err", nil, []otelwire.TraceBundle{
		{OrgID: "org_a", OrgSlug: "acme", TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ServiceID: "svc_a", EnvironmentID: "env_1", RootSpanName: "GET /a", Status: "ok", StartedAtNS: day1.UnixNano(), DurationUS: 1000, SpanCount: 1},
		{
			OrgID: "org_a", OrgSlug: "acme", TraceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ServiceID: "svc_b", EnvironmentID: "env_1",
			RootSpanName: "GET /b", Status: "error", ErrorType: "ChildSecretErr", ErrorMessage: "secret child error",
			StartedAtNS: day1.UnixNano(), DurationUS: 2000, SpanCount: 2, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{
				{SpanID: "1111111111111111", ServiceID: "svc_b", EnvironmentID: "env_1", Name: "GET /b", Kind: "server", StartUnixNS: day1.UnixNano(), DurationUS: 2000, Status: "ok"},
				{SpanID: "2222222222222222", ParentSpanID: "1111111111111111", ServiceID: "svc_a", EnvironmentID: "env_1", Name: "CALL /a", Kind: "client", StartUnixNS: day1.UnixNano() + 100, DurationUS: 500, Status: "error"},
			},
		},
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := coldMgr.RunOrgArchive(ctx, "org_a", "acme", cfg, now); err != nil {
		t.Fatal(err)
	}

	// 1. Fail S3 delete during Case B mixed rewrite: new part-0002 commits, old part-0001 stays
	//    durably tracked in PendingDeletes until S3 recovers!
	rem.mu.Lock()
	rem.failDel = true
	rem.mu.Unlock()
	if err := coldMgr.PurgeServiceCold(ctx, "org_a", "acme", "svc_a"); err == nil {
		t.Fatal("expected error while S3 delete of superseded part-0001 is failing")
	}
	mfMid, err := loadManifest(dataDir, "org_a", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(mfMid.Partitions) != 1 || mfMid.Partitions[0].Part != "part-0002.parquet.berth" {
		t.Fatalf("expected manifest switched to part-0002, got %+v", mfMid.Partitions)
	}
	if len(mfMid.PendingDeletes) != 1 || mfMid.PendingDeletes[0].Part != "part-0001.parquet.berth" {
		t.Fatalf("expected superseded part-0001 tracked in PendingDeletes, got %+v", mfMid.PendingDeletes)
	}
	oldKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "acme", DatasetOTelTraces, "2026-06-01", "part-0001.parquet.berth")
	if !rem.has(oldKey) {
		t.Fatalf("expected old key still present before S3 recovers")
	}

	// Recover S3 -> FlushOrgPendingPurges drains PendingDeletes and clears PendingPurges!
	rem.mu.Lock()
	rem.failDel = false
	rem.mu.Unlock()
	if err := coldMgr.FlushOrgPendingPurges(ctx, "org_a", "acme"); err != nil {
		t.Fatalf("FlushOrgPendingPurges: %v", err)
	}
	if rem.has(oldKey) {
		t.Fatalf("superseded S3 object %s was not deleted after retry", oldKey)
	}
	mfDone, err := loadManifest(dataDir, "org_a", "acme")
	if err != nil || len(mfDone.PendingDeletes) != 0 || len(mfDone.PendingPurges) != 0 {
		t.Fatalf("expected cleared PendingDeletes & PendingPurges, got dels=%+v purges=%+v err=%v", mfDone.PendingDeletes, mfDone.PendingPurges, err)
	}
	// Surviving svc_b trace must have promoted child ErrorType/ErrorMessage/Status cleared!
	rows, err := coldMgr.LookupTrace(ctx, "org_a", "acme", "2026-06-01", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "")
	if err != nil || len(rows) != 1 {
		t.Fatalf("LookupTrace(svc_b) = %d err=%v, want 1", len(rows), err)
	}
	if rows[0].Status != "ok" || rows[0].ErrorType != "" || rows[0].ErrorMessage != "" {
		t.Fatalf("expected promoted error fields from deleted child span cleared, got %+v", rows[0])
	}

	// 2. Post-DR restore scenario with transient S3 outage: local archive dir absent, S3 manifest
	//    download fails transiently. PurgeServiceCold must seed RemoteManifestPending=true and
	//    MUST NOT overwrite remote S3 manifest.json with an empty manifest!
	if err := os.RemoveAll(orgArchiveDir(dataDir, "acme")); err != nil {
		t.Fatal(err)
	}
	newKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "acme", DatasetOTelTraces, "2026-06-01", "part-0002.parquet.berth")
	rem.mu.Lock()
	rem.failDown = true
	rem.mu.Unlock()
	if err := coldMgr.PurgeServiceCold(ctx, "org_a", "acme", "svc_b"); err == nil {
		t.Fatalf("expected error during post-DR purge when S3 manifest download is failing")
	}
	mfPending, err := loadManifest(dataDir, "org_a", "acme")
	if err != nil || !mfPending.RemoteManifestPending || len(mfPending.PendingPurges) == 0 {
		t.Fatalf("expected RemoteManifestPending=true with durable PendingPurges, got %+v err=%v", mfPending, err)
	}
	// Remote S3 manifest must still list part-0002 untouched (not clobbered with empty manifest!).
	mfKey := manifestRemoteKey(cfg.ColdArchive.S3.Prefix, "acme")
	rem.mu.Lock()
	remMFBytes := append([]byte(nil), rem.objects[mfKey]...)
	rem.failDown = false
	rem.mu.Unlock()
	if !bytes.Contains(remMFBytes, []byte("part-0002.parquet.berth")) {
		t.Fatalf("remote S3 manifest was clobbered during transient outage: %s", string(remMFBytes))
	}
	// Once S3 recovers, FlushOrgPendingPurges hydrates remote manifest and scrubs part-0002 cleanly.
	if err := coldMgr.FlushOrgPendingPurges(ctx, "org_a", "acme"); err != nil {
		t.Fatalf("FlushOrgPendingPurges after post-DR S3 recovery: %v", err)
	}
	if rem.has(newKey) {
		t.Fatalf("post-DR purge failed to delete remote S3 object %s after S3 recovery", newKey)
	}
	mfAfterDR, err := loadManifest(dataDir, "org_a", "acme")
	if err != nil || mfAfterDR.RemoteManifestPending || len(mfAfterDR.PendingPurges) != 0 {
		t.Fatalf("expected RemoteManifestPending=false and PendingPurges empty after recovery, got %+v err=%v", mfAfterDR, err)
	}

	// 3. scrubTrace fails closed on malformed SpansJSON and clears promoted error fields even when
	//    both a deleted child span and a surviving span had status="error".
	pm := newPurgeMatcher([]PendingPurge{{ServiceID: "svc_a"}})
	if _, _, drop := pm.scrubTrace(OTelTraceRow{ServiceID: "svc_b", SpansJSON: "{not-json-array"}); !drop {
		t.Fatalf("expected malformed SpansJSON to fail closed (drop=true)")
	}
	dualScrubbed, mod, drop := pm.scrubTrace(OTelTraceRow{
		ServiceID:      "svc_b",
		Status:         "error",
		ErrorType:      "DeletedSvcErr",
		ErrorMessage:   "secret deleted service error",
		SpanCount:      2,
		ErrorSpanCount: 2,
		SpansJSON:      `[{"span_id":"s1","service_id":"svc_b","status":"error"},{"span_id":"s2","service_id":"svc_a","status":"error"}]`,
	})
	if drop || !mod || dualScrubbed.Status != "error" || dualScrubbed.ErrorSpanCount != 1 || dualScrubbed.ErrorType != "" || dualScrubbed.ErrorMessage != "" {
		t.Fatalf("expected deleted child error text cleared while preserving surviving error status, got %+v mod=%v drop=%v", dualScrubbed, mod, drop)
	}
}
