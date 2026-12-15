package coldarchive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func buildBenchEdgeParquet(b *testing.B, orgID string, baseTime time.Time, count int) []byte {
	b.Helper()
	rows := make([]EdgeEventRow, count)
	for i := 0; i < count; i++ {
		rows[i] = EdgeEventRow{
			OrgID:         orgID,
			ServiceID:     fmt.Sprintf("svc_acme_%02d", i%16),
			EnvironmentID: "env_prod_01",
			AtNS:          baseTime.Add(time.Duration(i) * time.Millisecond).UnixNano(),
			NodeID:        fmt.Sprintf("nod_ingress_%02d", i%4),
			RequestID:     fmt.Sprintf("req_bench_%08d_abcdef123456", i),
			Host:          fmt.Sprintf("app-%d.example-tenant-domain.com", i%8),
			Method:        "GET",
			Path:          fmt.Sprintf("/api/v2/organizations/acme/projects/shop/orders/%d/items?detail=summary", i),
			RouteKey:      "/api/v2/organizations/:org/projects/:project/orders/:id/items",
			Status:        200,
			Bytes:         int64(4096 + (i%256)*17),
			DurationUS:    int64(12000 + (i%500)*100),
			TrafficClass:  "api",
			ReferrerHost:  "dashboard.example-tenant-domain.com",
			VisitorHash:   fmt.Sprintf("vh_%016x%016x", uint64(i), uint64(i*2654435761)),
		}
	}
	var buf bytes.Buffer
	pw := parquet.NewGenericWriter[EdgeEventRow](
		&buf,
		parquet.Compression(&zstd.Codec{Level: zstd.DefaultLevel}),
		parquet.MaxRowsPerRowGroup(4096),
	)
	if _, err := pw.Write(rows); err != nil {
		b.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		b.Fatal(err)
	}
	return buf.Bytes()
}

func buildBenchTraceParquet(b *testing.B, orgID string, baseTime time.Time, count int) []byte {
	b.Helper()
	spansPayload := `[{"span_id":"1111111111111111","service_id":"svc_api","service_name":"shop-api","environment_id":"env_prod","name":"GET /api/orders","kind":"server","start_ns":1781000000000000000,"duration_us":25000,"status":"ok","attrs":{"http.method":"GET","http.route":"/api/orders","db.system":"postgresql","db.statement":"SELECT id, total, status FROM orders WHERE user_id = $1 ORDER BY created_at DESC LIMIT 50","net.peer.name":"db.internal"}}]`
	rows := make([]OTelTraceRow, count)
	for i := 0; i < count; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Millisecond).UnixNano()
		rows[i] = OTelTraceRow{
			OrgID:          orgID,
			TraceID:        fmt.Sprintf("%032x", i+1),
			RequestID:      fmt.Sprintf("req_trace_%08d", i),
			ServiceID:      fmt.Sprintf("svc_acme_%02d", i%8),
			ServiceName:    "shop-api",
			EnvironmentID:  "env_prod_01",
			DeploymentID:   "dep_bench_0001",
			InstanceID:     "ins_bench_0001",
			RootSpanName:   "GET /api/v2/orders/:id",
			RootKind:       "server",
			HTTPMethod:     "GET",
			HTTPRoute:      "/api/v2/orders/:id",
			HTTPStatus:     200,
			Status:         "ok",
			StartedAtNS:    ts,
			EndedAtNS:      ts + 25_000_000,
			DurationUS:     25_000,
			SpanCount:      4,
			ErrorSpanCount: 0,
			SpansJSON:      spansPayload,
		}
	}
	var buf bytes.Buffer
	pw := parquet.NewGenericWriter[OTelTraceRow](
		&buf,
		parquet.Compression(&zstd.Codec{Level: zstd.DefaultLevel}),
		parquet.MaxRowsPerRowGroup(4096),
	)
	if _, err := pw.Write(rows); err != nil {
		b.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		b.Fatal(err)
	}
	return buf.Bytes()
}

func BenchmarkColdArchiveVerifyParquet(b *testing.B) {
	day := "2026-06-10"
	baseTime := time.Date(2026, time.June, 10, 10, 0, 0, 0, time.UTC)

	edgeRaw := buildBenchEdgeParquet(b, "org_bench", baseTime, 10000)
	traceRaw := buildBenchTraceParquet(b, "org_bench", baseTime, 10000)

	b.Run("EdgeEvents10k", func(b *testing.B) {
		b.SetBytes(int64(len(edgeRaw)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			n, _, _, err := verifyParquetReaderAt(DatasetEdgeEvents, "org_bench", day, bytes.NewReader(edgeRaw), int64(len(edgeRaw)))
			if err != nil || n != 10000 {
				b.Fatalf("verify edge failed: n=%d err=%v", n, err)
			}
		}
	})

	b.Run("OTelTraces10k", func(b *testing.B) {
		b.SetBytes(int64(len(traceRaw)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			n, _, _, err := verifyParquetReaderAt(DatasetOTelTraces, "org_bench", day, bytes.NewReader(traceRaw), int64(len(traceRaw)))
			if err != nil || n != 10000 {
				b.Fatalf("verify traces failed: n=%d err=%v", n, err)
			}
		}
	})
}

func setupBenchColdMgr(b *testing.B, enc string, now time.Time) (string, *Manager) {
	b.Helper()
	ctx := context.Background()
	dataDir := b.TempDir()
	db, err := sqlite.Open(filepath.Join(dataDir, "berth.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	box, err := secrets.Open(filepath.Join(dataDir, "master.key"), db.System())
	if err != nil {
		b.Fatal(err)
	}
	telStore, err := telemetry.Open(dataDir, telemetry.Options{
		Now: func() time.Time { return now },
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = telStore.Close() })
	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: db,
		Store:     telStore,
		Box:       box,
		Now:       func() time.Time { return now },
	})
	cfg := core.DefaultTelemetryPlatform()
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	cfg.ColdArchive.Datasets = []string{DatasetEdgeEvents, DatasetOTelTraces, DatasetWAFEvents}
	cfg.ColdArchive.Encryption = enc
	cfg.RawIngest.Enabled = true
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{TelemetryPlatform: cfg}); err != nil {
		b.Fatal(err)
	}
	coldMgr := New(Config{
		DataDir:   dataDir,
		MainStore: db,
		Telemetry: telMgr,
		Box:       box,
		Now:       func() time.Time { return now },
	})
	return dataDir, coldMgr
}

func BenchmarkColdArchiveStageLocalPartitions(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	day := "2026-06-10"

	for _, tc := range []struct {
		name string
		enc  string
	}{
		{name: "Plaintext8Parts", enc: core.ColdArchiveEncPlaintext},
		{name: "Encrypted8Parts", enc: core.ColdArchiveEncEncrypted},
	} {
		b.Run(tc.name, func(b *testing.B) {
			dataDir, coldMgr := setupBenchColdMgr(b, tc.enc, now)
			for p := 0; p < 8; p++ {
				partStart := time.Date(2026, time.June, 10, p, 0, 0, 0, time.UTC)
				raw := buildBenchEdgeParquet(b, "org_a", partStart, 2000)
				if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, day, raw); err != nil {
					b.Fatal(err)
				}
			}
			tmpBase := filepath.Join(dataDir, "archive", ".ducktmp")
			if err := os.MkdirAll(tmpBase, 0o700); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				dstDir := filepath.Join(tmpBase, fmt.Sprintf("q-%d", i))
				staged, err := coldMgr.StagePartitionsForQuery(ctx, "org_a", "acme", DatasetEdgeEvents, day, day, 256<<20, dstDir)
				if err != nil || staged.PartitionCount != 8 {
					b.Fatalf("stage failed: count=%d err=%v", staged.PartitionCount, err)
				}
				b.StopTimer()
				_ = os.RemoveAll(dstDir)
				b.StartTimer()
			}
		})
	}
}

func TestColdArchivePerfInvariants(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)

	// 1. S3 client cache reuses identical client/transport and isolates differing creds.
	s3Cfg := core.TelemetryColdS3Config{
		Endpoint: "https://r2.example.test",
		Region:   "auto",
		Bucket:   "berth-cold",
	}
	r1, err := NewS3Remote(s3Cfg, telemetry.ColdS3Credentials{AccessKey: "AK1", SecretKey: "SK1"}, false)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := NewS3Remote(s3Cfg, telemetry.ColdS3Credentials{AccessKey: "AK1", SecretKey: "SK1"}, false)
	if err != nil {
		t.Fatal(err)
	}
	r3, err := NewS3Remote(s3Cfg, telemetry.ColdS3Credentials{AccessKey: "AK2", SecretKey: "SK2"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if r1.(*s3Remote).client != r2.(*s3Remote).client {
		t.Fatal("expected identical S3 config/creds to reuse cached minio.Client")
	}
	if r1.(*s3Remote).client == r3.(*s3Remote).client {
		t.Fatal("expected differing S3 creds to NOT share cached minio.Client")
	}

	// 2. StagePartitionsForRange prunes by MinTime/MaxTime, caches decrypted parts, and evicts on DeleteOrgCold.
	_, telMgr, _, coldMgr, _ := setupColdEnv(t, now)
	enableEdgeRawIngest(t, ctx, telMgr)
	day := "2026-06-10"
	for h := 0; h < 6; h++ {
		t0 := time.Date(2026, time.June, 10, h, 5, 0, 0, time.UTC)
		raw := encodeEdgeRows(t, []EdgeEventRow{
			{OrgID: "org_a", ServiceID: "svc_1", AtNS: t0.UnixNano(), RequestID: fmt.Sprintf("r_%d", h), Status: 200},
		})
		if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, day, raw); err != nil {
			t.Fatal(err)
		}
	}
	qFrom := time.Date(2026, time.June, 10, 2, 0, 0, 0, time.UTC)
	qTo := time.Date(2026, time.June, 10, 3, 59, 59, 0, time.UTC)
	dst1 := filepath.Join(t.TempDir(), "s1")
	staged1, err := coldMgr.StagePartitionsForRange(ctx, "org_a", "acme", DatasetEdgeEvents, qFrom, qTo, 64<<20, dst1)
	if err != nil {
		t.Fatalf("StagePartitionsForRange(1): %v", err)
	}
	if staged1.PartitionCount != 2 || len(staged1.Files) != 2 {
		t.Fatalf("expected 2 pruned partitions for [02:00,03:59], got %+v", staged1)
	}
	// Second call hits decrypted LRU cache and yields identical rows.
	dst2 := filepath.Join(t.TempDir(), "s2")
	staged2, err := coldMgr.StagePartitionsForRange(ctx, "org_a", "acme", DatasetEdgeEvents, qFrom, qTo, 64<<20, dst2)
	if err != nil || staged2.PartitionCount != 2 {
		t.Fatalf("StagePartitionsForRange(2): staged=%+v err=%v", staged2, err)
	}
	coldMgr.plainCache.mu.Lock()
	cachedCount := len(coldMgr.plainCache.entries)
	coldMgr.plainCache.mu.Unlock()
	if cachedCount != 2 {
		t.Fatalf("expected 2 decrypted cache entries, got %d", cachedCount)
	}
	if err := coldMgr.DeleteOrgCold(ctx, "acme"); err != nil {
		t.Fatalf("DeleteOrgCold: %v", err)
	}
	coldMgr.plainCache.mu.Lock()
	afterEvict := len(coldMgr.plainCache.entries)
	coldMgr.plainCache.mu.Unlock()
	if afterEvict != 0 {
		t.Fatalf("expected DeleteOrgCold to evict org cache entries, got %d", afterEvict)
	}

	// 3. Columnar verifyParquetReaderAt rejects foreign org_id and out-of-day timestamps.
	badOrg := encodeEdgeRows(t, []EdgeEventRow{
		{OrgID: "org_a", ServiceID: "svc_1", AtNS: qFrom.UnixNano()},
		{OrgID: "org_b", ServiceID: "svc_1", AtNS: qFrom.UnixNano()},
	})
	if _, _, _, err := verifyParquetPayload(DatasetEdgeEvents, "org_a", day, badOrg); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for foreign org_id, got %v", err)
	}
	badDay := encodeEdgeRows(t, []EdgeEventRow{
		{OrgID: "org_a", ServiceID: "svc_1", AtNS: qFrom.Add(24 * time.Hour).UnixNano()},
	})
	if _, _, _, err := verifyParquetPayload(DatasetEdgeEvents, "org_a", day, badDay); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for out-of-day timestamp, got %v", err)
	}
}
