package coldarchive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/otelstore"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/telemetry"
)

type memRemote struct {
	mu      sync.Mutex
	objects map[string][]byte
	failUp  bool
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
