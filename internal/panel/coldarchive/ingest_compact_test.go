package coldarchive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

type presignMemRemote struct {
	*memRemote
	presigned map[string]string // url -> key
}

func newPresignMemRemote(base *memRemote) *presignMemRemote {
	return &presignMemRemote{
		memRemote: base,
		presigned: map[string]string{},
	}
}

func (r *presignMemRemote) PresignPut(_ context.Context, key string, _ time.Duration) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failUp {
		return "", errors.New("simulated presign failure")
	}
	u := "https://presigned.example.test/" + key
	r.presigned[u] = key
	return u, nil
}

func (r *presignMemRemote) StatObject(_ context.Context, key string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.objects[key]
	if !ok {
		return 0, core.ErrNotFound
	}
	return int64(len(b)), nil
}

func (r *presignMemRemote) putPresigned(url string, data []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key, ok := r.presigned[url]
	if !ok {
		return errors.New("unknown presigned url")
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	r.objects[key] = cp
	return nil
}

func encodeEdgeRows(t *testing.T, rows []EdgeEventRow) []byte {
	t.Helper()
	var buf bytes.Buffer
	pw := parquet.NewGenericWriter[EdgeEventRow](
		&buf,
		parquet.Compression(&zstd.Codec{Level: zstd.DefaultLevel}),
	)
	if len(rows) > 0 {
		if _, err := pw.Write(rows); err != nil {
			t.Fatal(err)
		}
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func enableEdgeRawIngest(t *testing.T, ctx context.Context, telMgr *telemetry.Manager) {
	t.Helper()
	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Datasets = []string{DatasetOTelTraces, DatasetWAFEvents, DatasetEdgeEvents}
	cfg.RawIngest.Enabled = true
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{TelemetryPlatform: cfg}); err != nil {
		t.Fatal(err)
	}
}

func TestIngestInlineBatchEdgeEventsCrossTenantAndLookup(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, telMgr, _, coldMgr, _ := setupColdEnv(t, now)

	t1 := time.Date(2026, time.June, 10, 11, 0, 0, 0, time.UTC)
	good := encodeEdgeRows(t, []EdgeEventRow{
		{
			OrgID:        "org_a",
			ServiceID:    "svc_web",
			AtNS:         t1.UnixNano(),
			RequestID:    "req_101",
			Host:         "app.example.com",
			Method:       "GET",
			Path:         "/pricing",
			RouteKey:     "/pricing",
			Status:       200,
			TrafficClass: "page",
			DurationUS:   12500,
			ReferrerHost: "google.com",
		},
		{
			OrgID:        "org_a",
			ServiceID:    "svc_web",
			AtNS:         t1.Add(time.Second).UnixNano(),
			RequestID:    "req_102",
			Host:         "app.example.com",
			Method:       "POST",
			Path:         "/api/checkout",
			RouteKey:     "/api/checkout",
			Status:       201,
			TrafficClass: "api",
			DurationUS:   44100,
			ReferrerHost: "(direct)",
		},
	})

	// Disabled raw_ingest / missing edge-events dataset must fail closed with ErrConflict.
	if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", good); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict when raw_ingest is disabled, got %v", err)
	}
	enableEdgeRawIngest(t, ctx, telMgr)

	// Row timestamp outside declared dayUTC must be rejected with ErrInvalid.
	if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-09", good); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for row timestamp outside declared dayUTC, got %v", err)
	}

	part, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", good)
	if err != nil {
		t.Fatalf("IngestInlineBatch failed: %v", err)
	}
	if !part.Encrypted || part.Compacted || part.RowCount != 2 {
		t.Fatalf("unexpected partition meta: %+v", part)
	}

	// Cross-tenant row embedded inside org_a's upload MUST be rejected (Hard Rule 2).
	poison := encodeEdgeRows(t, []EdgeEventRow{
		{OrgID: "org_a", ServiceID: "svc_web", AtNS: t1.UnixNano(), RequestID: "req_ok"},
		{OrgID: "org_b", ServiceID: "svc_evil", AtNS: t1.UnixNano(), RequestID: "req_cross"},
	})
	if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", poison); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for foreign org_id row, got: %v", err)
	}

	// LookupEdgeRequest finds matching row across encrypted local partition.
	found, err := coldMgr.LookupEdgeRequest(ctx, "org_a", "acme", "2026-06-10", "req_102")
	if err != nil {
		t.Fatalf("LookupEdgeRequest failed: %v", err)
	}
	if len(found) != 1 || found[0].Path != "/api/checkout" || found[0].TrafficClass != "api" {
		t.Fatalf("unexpected lookup rows: %+v", found)
	}

	// Cross-tenant lookup returns empty/not found.
	other, err := coldMgr.LookupEdgeRequest(ctx, "org_b", "acme", "2026-06-10", "req_102")
	if err == nil && len(other) != 0 {
		t.Fatalf("expected 0 rows for foreign org lookup, got %+v", other)
	}
}

func TestPresignMicroBatchAndCommitVerification(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, telMgr, _, coldMgr, baseRemote := setupColdEnv(t, now)
	enableEdgeRawIngest(t, ctx, telMgr)
	pr := newPresignMemRemote(baseRemote)
	coldMgr.cfg.RemoteClient = func(_ core.TelemetryColdS3Config, _ telemetry.ColdS3Credentials) (Remote, error) {
		return pr, nil
	}

	t1 := time.Date(2026, time.June, 10, 10, 0, 0, 0, time.UTC)
	raw := encodeEdgeRows(t, []EdgeEventRow{
		{OrgID: "org_a", ServiceID: "svc_1", AtNS: t1.UnixNano(), RequestID: "req_ps_1", Status: 200, Path: "/"},
	})
	sum := sha256.Sum256(raw)
	sumHex := hex.EncodeToString(sum[:])

	// 1) Local + encrypted mode must decline presigned URL and instruct panel relay upload.
	grant, err := coldMgr.PresignMicroBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", int64(len(raw)), sumHex)
	if err != nil {
		t.Fatalf("PresignMicroBatch (local): %v", err)
	}
	if !grant.UsePanelUpload || grant.URL != "" {
		t.Fatalf("expected UsePanelUpload=true in local/encrypted mode, got %+v", grant)
	}

	// Switch to S3 + plaintext mode so direct presigned PUT is active.
	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3
	cfg.ColdArchive.Encryption = core.ColdArchiveEncPlaintext
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{TelemetryPlatform: cfg}); err != nil {
		t.Fatal(err)
	}

	// 2) Valid presign + upload + commit succeeds.
	grant, err = coldMgr.PresignMicroBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", int64(len(raw)), sumHex)
	if err != nil {
		t.Fatalf("PresignMicroBatch (s3 plaintext): %v", err)
	}
	if grant.UsePanelUpload || grant.GrantID == "" || grant.URL == "" {
		t.Fatalf("expected active presigned grant, got %+v", grant)
	}
	if err := pr.putPresigned(grant.URL, raw); err != nil {
		t.Fatal(err)
	}
	part, err := coldMgr.CommitPresignedBatch(ctx, "org_a", "acme", grant.GrantID)
	if err != nil {
		t.Fatalf("CommitPresignedBatch failed: %v", err)
	}
	if !part.RemoteSynced || !part.LocalPresent || part.RowCount != 1 {
		t.Fatalf("unexpected committed part: %+v", part)
	}

	// Reusing the same grant ID must fail (single-use).
	if _, err := coldMgr.CommitPresignedBatch(ctx, "org_a", "acme", grant.GrantID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on grant replay, got %v", err)
	}

	// 3) Tampered checksum upload must fail commit AND delete the untrusted S3 object.
	grant2, err := coldMgr.PresignMicroBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", int64(len(raw)), sumHex)
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), raw...)
	tampered[0] ^= 0xff
	if err := pr.putPresigned(grant2.URL, tampered); err != nil {
		t.Fatal(err)
	}
	if _, err := coldMgr.CommitPresignedBatch(ctx, "org_a", "acme", grant2.GrantID); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid on tampered upload, got %v", err)
	}
	if baseRemote.has(grant2.RemoteKey) {
		t.Fatalf("expected tampered S3 object %s to be deleted", grant2.RemoteKey)
	}

	// 4) Foreign org_id row uploaded with valid checksum must fail commit AND delete S3 object.
	poison := encodeEdgeRows(t, []EdgeEventRow{
		{OrgID: "org_other", ServiceID: "svc_x", AtNS: t1.UnixNano(), RequestID: "req_poison"},
	})
	psum := sha256.Sum256(poison)
	grant3, err := coldMgr.PresignMicroBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", int64(len(poison)), hex.EncodeToString(psum[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := pr.putPresigned(grant3.URL, poison); err != nil {
		t.Fatal(err)
	}
	if _, err := coldMgr.CommitPresignedBatch(ctx, "org_a", "acme", grant3.GrantID); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid on foreign org upload, got %v", err)
	}
	if baseRemote.has(grant3.RemoteKey) {
		t.Fatalf("expected cross-tenant S3 object %s to be deleted", grant3.RemoteKey)
	}
}

func TestCompactOrgAndStagePartitionsForQuery(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, telMgr, _, coldMgr, _ := setupColdEnv(t, now)
	enableEdgeRawIngest(t, ctx, telMgr)

	base := time.Date(2026, time.June, 10, 8, 0, 0, 0, time.UTC)
	// Ingest 3 out-of-order micro-batches containing 2 services (one of which will be purged).
	batches := [][]EdgeEventRow{
		{
			{OrgID: "org_a", ServiceID: "svc_b", AtNS: base.Add(30 * time.Second).UnixNano(), RequestID: "r3", Status: 200},
			{OrgID: "org_a", ServiceID: "svc_deleted", AtNS: base.Add(5 * time.Second).UnixNano(), RequestID: "r_del", Status: 200},
		},
		{
			{OrgID: "org_a", ServiceID: "svc_a", AtNS: base.Add(20 * time.Second).UnixNano(), RequestID: "r2", Status: 500},
		},
		{
			{OrgID: "org_a", ServiceID: "svc_a", AtNS: base.Add(10 * time.Second).UnixNano(), RequestID: "r1", Status: 200},
		},
	}
	for _, b := range batches {
		if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", encodeEdgeRows(t, b)); err != nil {
			t.Fatal(err)
		}
	}

	// Queue a pending service purge in the manifest so compaction scrubs svc_deleted rows.
	mf, err := loadManifest(coldMgr.cfg.DataDir, "org_a", "acme")
	if err != nil {
		t.Fatal(err)
	}
	mf.PendingPurges = append(mf.PendingPurges, PendingPurge{ServiceID: "svc_deleted", RequestedAt: now})
	if err := saveManifest(coldMgr.cfg.DataDir, mf); err != nil {
		t.Fatal(err)
	}

	// Non-forced compaction with default min_parts=8 on today's partitions should be a no-op.
	repNoop, err := coldMgr.CompactOrg(ctx, "org_a", "acme", false)
	if err != nil {
		t.Fatal(err)
	}
	if repNoop.GroupsCompacted != 0 {
		t.Fatalf("expected 0 groups compacted before threshold, got %+v", repNoop)
	}

	// Forced compaction merges all 3 micro-parts into 1 sorted, scrubbed compacted part.
	rep, err := coldMgr.CompactOrg(ctx, "org_a", "acme", true)
	if err != nil {
		t.Fatalf("CompactOrg(force=true) failed: %v", err)
	}
	if rep.GroupsCompacted != 1 || rep.SourcePartsMerged != 3 || rep.CompactedPartsWritten != 1 || rep.RowsCompacted != 3 {
		t.Fatalf("unexpected compaction report: %+v", rep)
	}

	parts, err := coldMgr.ListOrgPartitions(ctx, "org_a", "acme", DatasetEdgeEvents)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || !parts[0].Compacted || parts[0].RowCount != 3 {
		t.Fatalf("expected 1 compacted part with 3 rows, got %+v", parts)
	}

	// StagePartitionsForQuery enforces maxScanBytes cap.
	stageDir := filepath.Join(t.TempDir(), "stage")
	if _, err := coldMgr.StagePartitionsForQuery(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", "2026-06-10", 1, stageDir); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid when exceeding maxScanBytes, got %v", err)
	}

	// StagePartitionsForQuery succeeds with ample budget and outputs decrypted, sorted Parquet.
	staged, err := coldMgr.StagePartitionsForQuery(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", "2026-06-10", 64<<20, stageDir)
	if err != nil {
		t.Fatalf("StagePartitionsForQuery failed: %v", err)
	}
	if staged.PartitionCount != 1 || len(staged.Files) != 1 || staged.TotalRows != 3 {
		t.Fatalf("unexpected staged result: %+v", staged)
	}

	var rows []EdgeEventRow
	if err := readParquetRows[EdgeEventRow](staged.Files[0], func(r EdgeEventRow) error {
		rows = append(rows, r)
		return nil
	}); err != nil {
		t.Fatalf("read staged parquet failed: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows in staged parquet, got %d", len(rows))
	}
	// Verify deterministic sort order (service_id, at_ns) and purge removal of svc_deleted.
	wantOrder := []string{"r1", "r2", "r3"}
	for i, want := range wantOrder {
		if rows[i].RequestID != want {
			t.Fatalf("row[%d] request_id = %s, want %s (full: %+v)", i, rows[i].RequestID, want, rows)
		}
	}
}

func TestParquetMayContainPurgePruningAndFailClosed(t *testing.T) {
	dir := t.TempDir()

	// Multi-row-group sorted edge events: RG0 has svc_alpha, RG1 has svc_zeta.
	edgePath := filepath.Join(dir, "edge.parquet")
	if _, _, _, err := writeParquetFileWithRowGroup[EdgeEventRow](edgePath, nil, 2, func(yield func(EdgeEventRow) error) error {
		rows := []EdgeEventRow{
			{OrgID: "org_a", ServiceID: "svc_alpha", AtNS: 1, RequestID: "r1", Status: 200},
			{OrgID: "org_a", ServiceID: "svc_alpha", AtNS: 2, RequestID: "r2", Status: 200},
			{OrgID: "org_a", ServiceID: "svc_zeta", AtNS: 3, RequestID: "r3", Status: 200},
			{OrgID: "org_a", ServiceID: "svc_zeta", AtNS: 4, RequestID: "r4", Status: 200},
		}
		for _, r := range rows {
			if err := yield(r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if parquetMayContainPurge(edgePath, DatasetEdgeEvents, newPurgeMatcher(nil)) {
		t.Fatal("empty matcher must return false")
	}
	if parquetMayContainPurge(edgePath, DatasetEdgeEvents, newPurgeMatcher([]PendingPurge{{ProjectID: "prj_a"}})) {
		t.Fatal("project-only purge must return false for edge-events")
	}
	for _, miss := range []string{"svc_000", "svc_mid", "svc_zzz"} {
		if parquetMayContainPurge(edgePath, DatasetEdgeEvents, newPurgeMatcher([]PendingPurge{{ServiceID: miss}})) {
			t.Fatalf("expected disjoint edge service %q to be pruned via RowGroup metadata", miss)
		}
	}
	for _, hit := range []string{"svc_alpha", "svc_zeta"} {
		if !parquetMayContainPurge(edgePath, DatasetEdgeEvents, newPurgeMatcher([]PendingPurge{{ServiceID: hit}})) {
			t.Fatalf("expected present edge service %q NOT to be pruned", hit)
		}
	}

	// WAF events check both service_id and project_id.
	wafPath := filepath.Join(dir, "waf.parquet")
	if _, _, _, err := writeParquetFile[WAFEventRow](wafPath, nil, func(yield func(WAFEventRow) error) error {
		return yield(WAFEventRow{
			OrgID:     "org_a",
			ProjectID: "prj_keep",
			ServiceID: "svc_keep",
			EventID:   "evt_1",
			AtNS:      1,
			Action:    "block",
			Count:     1,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if parquetMayContainPurge(wafPath, DatasetWAFEvents, newPurgeMatcher([]PendingPurge{{ServiceID: "svc_other", ProjectID: "prj_other"}})) {
		t.Fatal("expected disjoint WAF service+project to be pruned")
	}
	if !parquetMayContainPurge(wafPath, DatasetWAFEvents, newPurgeMatcher([]PendingPurge{{ProjectID: "prj_keep"}})) {
		t.Fatal("expected matching WAF project_id NOT to be pruned")
	}
	if !parquetMayContainPurge(wafPath, DatasetWAFEvents, newPurgeMatcher([]PendingPurge{{ServiceID: "svc_keep"}})) {
		t.Fatal("expected matching WAF service_id NOT to be pruned")
	}

	// Fail-closed guarantees: OTel traces (nested spans_json) and unreadable/corrupt paths.
	if !parquetMayContainPurge(edgePath, DatasetOTelTraces, newPurgeMatcher([]PendingPurge{{ServiceID: "svc_zzz"}})) {
		t.Fatal("OTel traces must fail closed")
	}
	if !parquetMayContainPurge(filepath.Join(dir, "missing.parquet"), DatasetEdgeEvents, newPurgeMatcher([]PendingPurge{{ServiceID: "svc_zzz"}})) {
		t.Fatal("missing parquet path must fail closed")
	}

	// End-to-end PurgeServiceCold + StagePartitionsForQuery preserves untouched partition and removes target.
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, telMgr, _, coldMgr, _ := setupColdEnv(t, now)
	enableEdgeRawIngest(t, ctx, telMgr)

	pKeep, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", encodeEdgeRows(t, []EdgeEventRow{
		{OrgID: "org_a", ServiceID: "svc_keep", AtNS: now.UnixNano(), RequestID: "r_keep", Status: 200},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", encodeEdgeRows(t, []EdgeEventRow{
		{OrgID: "org_a", ServiceID: "svc_drop", AtNS: now.UnixNano(), RequestID: "r_drop", Status: 200},
	})); err != nil {
		t.Fatal(err)
	}

	// Purging a service not present in either partition keeps both intact and clears PendingPurges.
	if err := coldMgr.PurgeServiceCold(ctx, "org_a", "acme", "svc_never_seen"); err != nil {
		t.Fatalf("PurgeServiceCold(absent): %v", err)
	}
	parts, err := coldMgr.ListOrgPartitions(ctx, "org_a", "acme", DatasetEdgeEvents)
	if err != nil || len(parts) != 2 {
		t.Fatalf("expected 2 partitions after absent purge, got %d err=%v", len(parts), err)
	}

	// Purging svc_drop deletes only svc_drop's partition and leaves pKeep untouched (same Part & SHA256).
	if err := coldMgr.PurgeServiceCold(ctx, "org_a", "acme", "svc_drop"); err != nil {
		t.Fatalf("PurgeServiceCold(svc_drop): %v", err)
	}
	parts, err = coldMgr.ListOrgPartitions(ctx, "org_a", "acme", DatasetEdgeEvents)
	if err != nil || len(parts) != 1 || parts[0].Part != pKeep.Part || parts[0].SHA256 != pKeep.SHA256 {
		t.Fatalf("expected untouched pKeep after svc_drop purge, got %+v err=%v", parts, err)
	}
}
