package duckquery

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/coldarchive"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func BenchmarkDuckQueryStageTimeWindow(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 23, 59, 0, 0, time.UTC)
	day := "2026-06-10"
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
	telStore, err := telemetry.Open(dataDir, telemetry.Options{Now: func() time.Time { return now }})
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
	cfg.ColdArchive.Datasets = []string{core.ColdDatasetEdgeEvents}
	cfg.ColdArchive.Encryption = core.ColdArchiveEncEncrypted
	cfg.RawIngest.Enabled = true
	cfg.DuckDBQuery.Enabled = true
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{TelemetryPlatform: cfg}); err != nil {
		b.Fatal(err)
	}

	coldMgr := coldarchive.New(coldarchive.Config{
		DataDir:   dataDir,
		MainStore: db,
		Telemetry: telMgr,
		Box:       box,
		Now:       func() time.Time { return now },
	})

	// Create 24 hourly encrypted partitions across 2026-06-10.
	for hr := 0; hr < 24; hr++ {
		base := time.Date(2026, time.June, 10, hr, 0, 0, 0, time.UTC)
		rows := make([]coldarchive.EdgeEventRow, 500)
		for i := range rows {
			rows[i] = coldarchive.EdgeEventRow{
				OrgID:         "org_a",
				ServiceID:     "svc_web",
				EnvironmentID: "env_prod",
				AtNS:          base.Add(time.Duration(i) * time.Second).UnixNano(),
				RequestID:     fmt.Sprintf("req_%02d_%04d", hr, i),
				Host:          "app.example.com",
				Method:        "GET",
				Path:          "/api/items",
				RouteKey:      "/api/items",
				Status:        200,
				Bytes:         2048,
				DurationUS:    15000,
				TrafficClass:  "api",
			}
		}
		var buf bytes.Buffer
		pw := parquet.NewGenericWriter[coldarchive.EdgeEventRow](
			&buf,
			parquet.Compression(&zstd.Codec{Level: zstd.DefaultLevel}),
		)
		if _, err := pw.Write(rows); err != nil {
			b.Fatal(err)
		}
		if err := pw.Close(); err != nil {
			b.Fatal(err)
		}
		if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", core.ColdDatasetEdgeEvents, day, buf.Bytes()); err != nil {
			b.Fatal(err)
		}
	}

	fakeBin := filepath.Join(dataDir, "fake-duckdb")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		b.Fatal(err)
	}
	mgr := New(Config{
		DataDir:             dataDir,
		BinaryPath:          fakeBin,
		DisableSystemLookup: true,
		Telemetry:           fakeSettings{cfg: cfg},
		Stager:              coldMgr,
		Now:                 func() time.Time { return now },
		Exec: func(_ context.Context, _, _, _, _ string) ([]byte, []byte, error) {
			return []byte(`[{"total_requests":500}]`), nil, nil
		},
	})

	req := QueryRequest{
		Dataset: core.ColdDatasetEdgeEvents,
		From:    "2026-06-10T10:00:00Z",
		To:      "2026-06-10T10:59:59Z",
		Mode:    ModeSummary,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := mgr.Query(ctx, "org_a", "acme", req)
		if err != nil || res.Partitions == 0 {
			b.Fatalf("query failed: res=%+v err=%v", res, err)
		}
	}
}
