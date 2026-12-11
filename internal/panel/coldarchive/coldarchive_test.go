package coldarchive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/otelstore"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/telemetry"
)

type memRemote struct {
	mu       sync.Mutex
	objects  map[string][]byte
	failUp   bool
	failDown bool
	failDel  bool
}

func newMemRemote() *memRemote {
	return &memRemote{objects: map[string][]byte{}}
}

func (r *memRemote) UploadFile(_ context.Context, key, localPath, expectedSHA256 string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failUp {
		return errors.New("simulated s3 outage")
	}
	b, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	if expectedSHA256 != "" {
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != expectedSHA256 {
			return errors.New("upload checksum mismatch")
		}
	}
	r.objects[key] = b
	return nil
}

func (r *memRemote) Download(_ context.Context, key string) (io.ReadCloser, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failDown {
		return nil, errors.New("simulated s3 download outage")
	}
	b, ok := r.objects[key]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return io.NopCloser(bytes.NewReader(cp)), nil
}

func (r *memRemote) Remove(_ context.Context, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failDel {
		return errors.New("simulated s3 delete failure")
	}
	delete(r.objects, key)
	return nil
}

func (r *memRemote) has(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.objects[key]
	return ok
}

func setupColdEnv(t *testing.T, now time.Time) (string, *telemetry.Manager, *otelstore.Store, *Manager, *memRemote) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dataDir, "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	box, err := secrets.Open(filepath.Join(dataDir, "master.key"), db.System())
	if err != nil {
		t.Fatal(err)
	}
	telStore, err := telemetry.Open(dataDir, telemetry.Options{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = telStore.Close() })
	otelStore, err := otelstore.Open(dataDir, otelstore.Options{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otelStore.Close() })

	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: db,
		Store:     telStore,
		Box:       box,
		Now:       func() time.Time { return now },
	})
	remote := newMemRemote()
	coldMgr := New(Config{
		DataDir:   dataDir,
		MainStore: db,
		Telemetry: telMgr,
		OTelStore: otelStore,
		Box:       box,
		RemoteClient: func(_ core.TelemetryColdS3Config, _ telemetry.ColdS3Credentials) (Remote, error) {
			return remote, nil
		},
		Now: func() time.Time { return now },
	})
	telMgr.SetColdArchive(coldMgr)
	otelStore.SetColdArchiveGuard(coldMgr.TracePruneGuard())

	// Seed S3 credentials through the real sealed system-secret path.
	cfg := core.DefaultTelemetryPlatform()
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	cfg.ColdArchive.Datasets = []string{DatasetOTelTraces, DatasetWAFEvents}
	cfg.ColdArchive.RetentionDays = 1095
	cfg.ColdArchive.Encryption = core.ColdArchiveEncEncrypted
	cfg.ColdArchive.OverflowPolicy = core.ColdArchiveOverflowPause
	cfg.ColdArchive.S3 = core.TelemetryColdS3Config{
		Endpoint: "https://r2.example.com",
		Region:   "auto",
		Bucket:   "berth-cold",
		Prefix:   "cold",
	}
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{
		TelemetryPlatform: cfg,
		S3AccessKey:       "AKIA1234567890",
		S3SecretKey:       "secret-cold-key",
	}); err != nil {
		t.Fatal(err)
	}
	return dataDir, telMgr, otelStore, coldMgr, remote
}

func TestColdArchiveEncryptedRoundTripLookupAndPausePrune(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	day1 := time.Date(2026, time.January, 15, 9, 30, 0, 0, time.UTC) // > 90d old!
	_, telMgr, otelStore, coldMgr, _ := setupColdEnv(t, now)

	// Ingest one OTel trace and one WAF event on day1 (>90d ago).
	_, err := otelStore.IngestBatch(ctx, "org_a", "acme", "b1", nil, []otelwire.TraceBundle{{
		OrgID:         "org_a",
		OrgSlug:       "acme",
		TraceID:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		RequestID:     "req_trace_1",
		ServiceID:     "svc_api",
		ServiceName:   "api",
		EnvironmentID: "env_prod",
		RootSpanName:  "GET /orders",
		RootKind:      "server",
		HTTPMethod:    "GET",
		HTTPRoute:     "/orders",
		HTTPStatus:    200,
		Status:        "ok",
		StartedAtNS:   day1.UnixNano(),
		DurationUS:    45_000,
		SpanCount:     1,
		Spans: []otelwire.SpanWire{{
			SpanID:        "1111111111111111",
			ServiceID:     "svc_api",
			ServiceName:   "api",
			EnvironmentID: "env_prod",
			Name:          "GET /orders",
			Kind:          "server",
			StartUnixNS:   day1.UnixNano(),
			DurationUS:    45_000,
			Status:        "ok",
		}},
	}}, day1)
	if err != nil {
		t.Fatal(err)
	}
	if err := telMgr.TelemetryStore().AddWAFEvents(ctx, "org_a", "acme", []core.WAFEvent{{
		ID:            "waf_evt_1",
		OrgID:         "org_a",
		ProjectID:     "prj_1",
		ServiceID:     "svc_api",
		EnvironmentID: "env_prod",
		At:            day1,
		RequestID:     "req_waf_1",
		Host:          "api.example.com",
		Method:        "POST",
		ClientIP:      "203.0.113.10",
		Action:        "block",
		Count:         2,
		Matches:       []core.WAFMatch{{RuleID: 942100}},
	}}); err != nil {
		t.Fatal(err)
	}

	// Because overflow_policy=pause_prune and cold watermark is still 0, pruning MUST hold back day1 trace!
	deleted, err := otelStore.PruneOrgWithWarm(ctx, "org_a", "acme", 90, 1095, 100<<20, now)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 0 {
		t.Fatalf("pause_prune deleted %d traces before cold archive ran, want 0", deleted)
	}

	// Run cold archive for org_a.
	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := coldMgr.RunOrgArchive(ctx, "org_a", "acme", cfg, now); err != nil {
		t.Fatal(err)
	}
	// Idempotent second run must not duplicate partitions.
	if err := coldMgr.RunOrgArchive(ctx, "org_a", "acme", cfg, now); err != nil {
		t.Fatal(err)
	}

	parts, err := coldMgr.ListOrgPartitions(ctx, "org_a", "acme", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 2 {
		t.Fatalf("expected 2 cold partitions (otel-traces + waf-events), got %d: %+v", len(parts), parts)
	}
	for _, p := range parts {
		if !p.Encrypted || !p.LocalPresent || p.RowCount != 1 || p.DayUTC != "2026-01-15" {
			t.Fatalf("unexpected partition: %+v", p)
		}
	}

	// Watermark is now past day1 -> pruning hot >90d trace now succeeds!
	deleted, err = otelStore.PruneOrgWithWarm(ctx, "org_a", "acme", 90, 1095, 100<<20, now)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 hot trace pruned after cold archive watermark advanced, got %d", deleted)
	}

	// Single-day lookup decrypts .parquet.berth and finds both the OTel trace and WAF event!
	traces, err := coldMgr.LookupTrace(ctx, "org_a", "acme", "2026-01-15", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "")
	if err != nil || len(traces) != 1 || traces[0].HTTPRoute != "/orders" || traces[0].RequestID != "req_trace_1" {
		t.Fatalf("LookupTrace = %+v err=%v", traces, err)
	}
	wafRows, err := coldMgr.LookupWAFRequest(ctx, "org_a", "acme", "2026-01-15", "req_waf_1")
	if err != nil || len(wafRows) != 1 || wafRows[0].Action != "block" || wafRows[0].ClientIP != "203.0.113.10" {
		t.Fatalf("LookupWAFRequest = %+v err=%v", wafRows, err)
	}

	// Export decrypted Parquet and verify PAR1 magic header & trailer!
	var buf bytes.Buffer
	fname, err := coldMgr.ExportPartition(ctx, "org_a", "acme", DatasetOTelTraces, "2026-01-15", "", true, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if fname != "acme-otel-traces-2026-01-15.parquet" {
		t.Fatalf("unexpected export filename: %q", fname)
	}
	if !bytes.HasPrefix(buf.Bytes(), []byte("PAR1")) || !bytes.HasSuffix(buf.Bytes(), []byte("PAR1")) {
		t.Fatalf("exported stream is not a valid Parquet file (len=%d)", buf.Len())
	}
}

func TestColdArchiveS3OnlySyncDownAnd3YearExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	day1 := time.Date(2026, time.May, 1, 8, 0, 0, 0, time.UTC)
	dataDir, telMgr, _, coldMgr, remote := setupColdEnv(t, now)

	if err := telMgr.TelemetryStore().AddWAFEvents(ctx, "org_b", "beta", []core.WAFEvent{{
		ID: "waf_s3_1", OrgID: "org_b", ProjectID: "prj_b", ServiceID: "svc_b", EnvironmentID: "env_b",
		At: day1, RequestID: "req_s3_1", Host: "beta.test", Method: "GET", Action: "block",
	}}); err != nil {
		t.Fatal(err)
	}

	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3Only
	cfg.ColdArchive.Encryption = core.ColdArchiveEncPlaintext
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{TelemetryPlatform: cfg}); err != nil {
		t.Fatal(err)
	}

	// Simulate S3 outage first: watermark MUST NOT advance past unsynced day1!
	remote.failUp = true
	_ = coldMgr.RunOrgArchive(ctx, "org_b", "beta", cfg, now)
	if wm := coldMgr.ColdWatermarkSec("beta", DatasetWAFEvents); wm > day1.Unix() {
		t.Fatalf("watermark advanced to %d despite S3 upload failure", wm)
	}

	// Recover S3: upload succeeds, local file removed (s3_only), remote holds object + manifest.
	remote.failUp = false
	if err := coldMgr.RunOrgArchive(ctx, "org_b", "beta", cfg, now); err != nil {
		t.Fatal(err)
	}
	parts, err := coldMgr.ListOrgPartitions(ctx, "org_b", "beta", DatasetWAFEvents)
	if err != nil || len(parts) != 1 {
		t.Fatalf("parts = %+v err=%v", parts, err)
	}
	p := parts[0]
	if p.Encrypted || p.LocalPresent || !p.RemoteSynced || !remote.has(p.RemoteKey) {
		t.Fatalf("expected plaintext s3_only synced partition, got %+v", p)
	}

	// On-demand remote lookup still works transparently when LocalPresent == false!
	rows, err := coldMgr.LookupWAFRequest(ctx, "org_b", "beta", "2026-05-01", "req_s3_1")
	if err != nil || len(rows) != 1 || rows[0].EventID != "waf_s3_1" {
		t.Fatalf("remote LookupWAFRequest = %+v err=%v", rows, err)
	}

	// SyncDownOrg restores missing local Parquet copy cleanly.
	n, err := coldMgr.SyncDownOrg(ctx, "org_b", "beta", cfg)
	if err != nil || n != 1 {
		t.Fatalf("SyncDownOrg = %d, err=%v", n, err)
	}
	if _, err := os.Stat(partitionLocalPath(dataDir, "beta", DatasetWAFEvents, "2026-05-01", p.Part)); err != nil {
		t.Fatalf("expected local synced file: %v", err)
	}

	// Advance clock 3 years + 10 days (past 1095d retention): both local and remote objects expire!
	future := now.AddDate(0, 0, 1150)
	if err := coldMgr.RunOrgArchive(ctx, "org_b", "beta", cfg, future); err != nil {
		t.Fatal(err)
	}
	partsAfter, err := coldMgr.ListOrgPartitions(ctx, "org_b", "beta", DatasetWAFEvents)
	if err != nil || len(partsAfter) != 0 {
		t.Fatalf("expected 3y expired partition removed, got %+v err=%v", partsAfter, err)
	}
	if remote.has(p.RemoteKey) {
		t.Fatalf("expected expired remote S3 object removed")
	}
}

type failingSystemSettingStore struct {
	store.Store
	sys store.SystemStore
}

func (f *failingSystemSettingStore) System() store.SystemStore { return f.sys }

type failingSystemStore struct {
	store.SystemStore
	err error
}

func (f *failingSystemStore) SystemSetting(context.Context, string) ([]byte, error) {
	return nil, f.err
}

func TestColdArchiveSecurityHardening(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	day1 := time.Date(2026, time.May, 1, 8, 0, 0, 0, time.UTC)
	dataDir, telMgr, _, coldMgr, remote := setupColdEnv(t, now)

	// 1. ensureDataKey MUST fail (never overwrite key) on transient DB errors.
	badMgr := New(Config{
		DataDir: dataDir,
		MainStore: &failingSystemSettingStore{
			sys: &failingSystemStore{err: errors.New("database is locked")},
		},
		Box: coldMgr.cfg.Box,
	})
	if _, err := badMgr.ensureDataKey(ctx, true); err == nil || errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected transient DB error from ensureDataKey, got %v", err)
	}

	// 2. Per-partition HMAC key binding prevents cross-org ciphertext replay.
	if err := telMgr.TelemetryStore().AddWAFEvents(ctx, "org_a", "alpha", []core.WAFEvent{{
		ID: "waf_sec_1", OrgID: "org_a", ProjectID: "prj_a", ServiceID: "svc_a", EnvironmentID: "env_a",
		At: day1, RequestID: "req_sec_1", Host: "alpha.test", Method: "GET", Action: "block",
	}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	cfg.ColdArchive.Encryption = core.ColdArchiveEncEncrypted
	if err := coldMgr.RunOrgArchive(ctx, "org_a", "alpha", cfg, now); err != nil {
		t.Fatal(err)
	}
	parts, err := coldMgr.ListOrgPartitions(ctx, "org_a", "alpha", DatasetWAFEvents)
	if err != nil || len(parts) != 1 {
		t.Fatalf("ListOrgPartitions alpha = %+v err=%v", parts, err)
	}
	srcFile := partitionLocalPath(dataDir, "alpha", DatasetWAFEvents, "2026-05-01", parts[0].Part)
	cipherBytes, err := os.ReadFile(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	// Replay alpha's encrypted partition into beta's directory and manifest claiming org_b.
	dstFile := partitionLocalPath(dataDir, "beta", DatasetWAFEvents, "2026-05-01", parts[0].Part)
	if err := os.MkdirAll(filepath.Dir(dstFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstFile, cipherBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	forgedPart := parts[0]
	forgedPart.OrgID = "org_b"
	forgedPart.OrgSlug = "beta"
	if err := saveManifest(dataDir, &OrgManifest{
		Version:    manifestVersion,
		OrgID:      "org_b",
		OrgSlug:    "beta",
		UpdatedAt:  now,
		Watermarks: map[string]int64{},
		Partitions: []core.ColdArchivePartition{forgedPart},
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := coldMgr.ExportPartition(ctx, "org_b", "beta", DatasetWAFEvents, "2026-05-01", forgedPart.Part, true, &out); err == nil {
		t.Fatal("expected decryption failure when org_a ciphertext is replayed under org_b")
	}

	// 3. loadManifest rejects existing manifest with empty org_id.
	emptyOrgManifestPath := manifestPath(dataDir, "emptyorg")
	if err := os.MkdirAll(filepath.Dir(emptyOrgManifestPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyOrgManifestPath, []byte(`{"version":1,"org_id":"","org_slug":"emptyorg","watermarks":{},"partitions":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadManifest(dataDir, "org_x", "emptyorg"); err == nil {
		t.Fatal("expected loadManifest to reject existing manifest with empty org_id")
	}

	// 4. SyncDownOrg rejects path traversal, wrong org_id, and forged remote_key in remote manifest.
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3
	badManifests := []OrgManifest{
		{
			Version: 1, OrgID: "org_wrong", OrgSlug: "gamma",
			Partitions: []core.ColdArchivePartition{},
		},
		{
			Version: 1, OrgID: "org_g", OrgSlug: "gamma",
			Partitions: []core.ColdArchivePartition{{
				OrgID: "org_g", OrgSlug: "gamma", Dataset: DatasetWAFEvents,
				DayUTC: "2026-05-01", Part: "../../../etc/passwd",
				SHA256: parts[0].SHA256, RemoteSynced: true,
				RemoteKey: partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "gamma", DatasetWAFEvents, "2026-05-01", "part-0001.parquet"),
			}},
		},
		{
			Version: 1, OrgID: "org_g", OrgSlug: "gamma",
			Partitions: []core.ColdArchivePartition{{
				OrgID: "org_g", OrgSlug: "gamma", Dataset: DatasetWAFEvents,
				DayUTC: "2026-05-01", Part: "part-0001.parquet",
				SHA256: parts[0].SHA256, RemoteSynced: true,
				RemoteKey: "cold/orgs/alpha/waf-events/dt=2026-05-01/part-0001.parquet",
			}},
		},
	}
	for idx, bm := range badManifests {
		raw, _ := json.Marshal(bm)
		remote.mu.Lock()
		remote.objects[manifestRemoteKey(cfg.ColdArchive.S3.Prefix, "gamma")] = raw
		remote.mu.Unlock()
		if _, err := coldMgr.SyncDownOrg(ctx, "org_g", "gamma", cfg); err == nil {
			t.Fatalf("case %d: expected SyncDownOrg to reject malicious remote manifest", idx)
		}
	}

	// 5. SSRF guard blocks private/loopback/metadata IPs on S3 transport.
	for _, addr := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.5", "192.168.1.1", "::1"} {
		ip := netip.MustParseAddr(addr)
		if !blockedColdS3IP(ip, nil) {
			t.Fatalf("expected private/non-public IP %s to be blocked", addr)
		}
	}
	if blockedColdS3IP(netip.MustParseAddr("1.1.1.1"), nil) {
		t.Fatal("expected public IP 1.1.1.1 to be allowed")
	}
}

func TestColdArchiveLifecycleAndMultiPartLookup(t *testing.T) {
	ctx := context.Background()
	day1 := time.Date(2026, time.May, 1, 23, 55, 0, 0, time.UTC)
	justAfterMidnight := time.Date(2026, time.May, 2, 0, 1, 0, 0, time.UTC)
	afterGrace := time.Date(2026, time.May, 2, 0, 3, 0, 0, time.UTC)
	dataDir, telMgr, otelStore, coldMgr, remote := setupColdEnv(t, justAfterMidnight)

	// 1. 2-minute midnight grace holds back yesterday until 00:02 UTC.
	if _, err := otelStore.IngestBatch(ctx, "org_l", "life", "b1", nil, []otelwire.TraceBundle{{
		OrgID: "org_l", OrgSlug: "life", TraceID: "abcdef0123456789abcdef0123456789", RequestID: "req_p1",
		ServiceID: "svc_1", EnvironmentID: "env_1", RootSpanName: "GET /one", Status: "ok",
		StartedAtNS: day1.UnixNano(), DurationUS: 1000, SpanCount: 1,
	}}, day1); err != nil {
		t.Fatal(err)
	}
	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	cfg.ColdArchive.Encryption = core.ColdArchiveEncEncrypted
	if err := coldMgr.RunOrgArchive(ctx, "org_l", "life", cfg, justAfterMidnight); err != nil {
		t.Fatal(err)
	}
	if parts, _ := coldMgr.ListOrgPartitions(ctx, "org_l", "life", DatasetOTelTraces); len(parts) != 0 {
		t.Fatalf("archived day before 2m midnight grace: %+v", parts)
	}
	if err := coldMgr.RunOrgArchive(ctx, "org_l", "life", cfg, afterGrace); err != nil {
		t.Fatal(err)
	}
	parts, err := coldMgr.ListOrgPartitions(ctx, "org_l", "life", DatasetOTelTraces)
	if err != nil || len(parts) != 1 {
		t.Fatalf("expected 1 archived partition after grace, got %+v err=%v", parts, err)
	}

	// 2. Multi-part lookup + case-insensitive trace_id + ExportPartitionToFile private tmp dir.
	rootKey, err := coldMgr.ensureDataKey(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	part2Name := "part-0002.parquet.berth"
	part2Key := derivePartitionKey(rootKey, "org_l", DatasetOTelTraces, "2026-05-01", part2Name)
	part2Path := partitionLocalPath(dataDir, "life", DatasetOTelTraces, "2026-05-01", part2Name)
	rowsCount, sizeBytes, sumHex, err := writeParquetFile[OTelTraceRow](part2Path, part2Key, func(yield func(OTelTraceRow) error) error {
		return yield(OTelTraceRow{
			OrgID: "org_l", TraceID: "deadbeef00000000deadbeef00000000", RequestID: "req_p2",
			ServiceID: "svc_1", EnvironmentID: "env_1", RootSpanName: "POST /two", Status: "ok",
			StartedAtNS: day1.UnixNano(), DurationUS: 2000, SpanCount: 1,
		})
	})
	if err != nil || rowsCount != 1 {
		t.Fatalf("write part-0002 failed: rows=%d err=%v", rowsCount, err)
	}
	mf, err := loadManifest(dataDir, "org_l", "life")
	if err != nil {
		t.Fatal(err)
	}
	mf.Partitions = append(mf.Partitions, core.ColdArchivePartition{
		OrgID: "org_l", OrgSlug: "life", Dataset: DatasetOTelTraces, DayUTC: "2026-05-01",
		Part: part2Name, Encrypted: true, RowCount: rowsCount, SizeBytes: sizeBytes, SHA256: sumHex,
		LocalPresent: true, CreatedAt: afterGrace,
	})
	if err := saveManifest(dataDir, mf); err != nil {
		t.Fatal(err)
	}
	// Uppercase trace_id residing in part-0002 MUST be found!
	found, err := coldMgr.LookupTrace(ctx, "org_l", "life", "2026-05-01", "DEADBEEF00000000DEADBEEF00000000", "")
	if err != nil || len(found) != 1 || found[0].RequestID != "req_p2" {
		t.Fatalf("multi-part case-insensitive LookupTrace = %+v err=%v", found, err)
	}
	fname, tmpPath, sz, cleanup, err := coldMgr.ExportPartitionToFile(ctx, "org_l", "life", DatasetOTelTraces, "2026-05-01", part2Name, true)
	if err != nil {
		t.Fatal(err)
	}
	if fname != "life-otel-traces-2026-05-01-part-0002.parquet" || sz <= 8 {
		cleanup()
		t.Fatalf("unexpected ExportPartitionToFile filename=%q size=%d", fname, sz)
	}
	if !strings.HasPrefix(filepath.Clean(tmpPath), filepath.Clean(filepath.Join(dataDir, "archive", ".tmp"))+string(filepath.Separator)) {
		cleanup()
		t.Fatalf("expected temp file inside private archive/.tmp dir, got %q", tmpPath)
	}
	cleanup()
	if _, err := os.Stat(tmpPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cleanup to remove temp file %q", tmpPath)
	}

	// 3. S3 mode + fifo_with_alert MUST NOT FIFO-delete unsynced local partitions during S3 outage.
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3
	cfg.ColdArchive.OverflowPolicy = core.ColdArchiveOverflowFIFO
	cfg.ColdArchive.MaxLocalMBOrg = 1 // 1 MiB, simulate partition exceeding quota
	mf, _ = loadManifest(dataDir, "org_l", "life")
	mf.Partitions[0].SizeBytes = 2 << 20
	_ = saveManifest(dataDir, mf)
	remote.failUp = true
	_ = coldMgr.RunOrgArchive(ctx, "org_l", "life", cfg, afterGrace)
	if partsAfterOutage, _ := coldMgr.ListOrgPartitions(ctx, "org_l", "life", DatasetOTelTraces); len(partsAfterOutage) != 2 {
		t.Fatalf("S3 outage + FIFO deleted unsynced partitions: got %d, want 2", len(partsAfterOutage))
	}

	// 4. Remote expiry failure retains manifest entry so remote delete retries cleanly next sweep.
	remote.failUp = false
	cfg.ColdArchive.MaxLocalMBOrg = 512
	if err := coldMgr.RunOrgArchive(ctx, "org_l", "life", cfg, afterGrace); err != nil {
		t.Fatal(err)
	}
	remote.failDel = true
	future := afterGrace.AddDate(0, 0, 1200)
	if err := coldMgr.RunOrgArchive(ctx, "org_l", "life", cfg, future); err != nil {
		t.Fatal(err)
	}
	partsRetry, _ := coldMgr.ListOrgPartitions(ctx, "org_l", "life", DatasetOTelTraces)
	if len(partsRetry) != 2 || partsRetry[0].LocalPresent || !partsRetry[0].RemoteSynced {
		t.Fatalf("expected failed remote delete to retain manifest entries for retry, got %+v", partsRetry)
	}
	remote.failDel = false
	if err := coldMgr.RunOrgArchive(ctx, "org_l", "life", cfg, future); err != nil {
		t.Fatal(err)
	}
	if partsDone, _ := coldMgr.ListOrgPartitions(ctx, "org_l", "life", DatasetOTelTraces); len(partsDone) != 0 {
		t.Fatalf("expected remote retry to finish expiry, got %+v", partsDone)
	}
}
