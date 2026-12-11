package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/coldarchive"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func TestArchiveAndTelemetryBackupCLI(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	day := time.Date(2026, time.March, 15, 8, 0, 0, 0, time.UTC)

	db, err := sqlite.Open(filepath.Join(dataDir, "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := secrets.Open(filepath.Join(dataDir, "master.key"), db.System())
	if err != nil {
		t.Fatal(err)
	}
	ts, err := telemetry.Open(dataDir, telemetry.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.AddWAFEvents(ctx, "org_cli", "cliorg", []core.WAFEvent{{
		ID: "waf_cli_1", OrgID: "org_cli", ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		At: day, RequestID: "req_cli_1", Host: "cli.test", Method: "GET", Action: "block",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := ts.RollupWAFDaily(ctx, "org_cli", "cliorg", now); err != nil {
		t.Fatal(err)
	}
	telMgr := telemetry.NewManager(telemetry.ManagerConfig{MainStore: db, Store: ts, Box: box, Now: func() time.Time { return now }})
	coldMgr := coldarchive.New(coldarchive.Config{DataDir: dataDir, MainStore: db, Telemetry: telMgr, Box: box, Now: func() time.Time { return now }})
	cfg := core.DefaultTelemetryPlatform()
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	cfg.ColdArchive.Datasets = []string{core.ColdDatasetWAFEvents}
	cfg.ColdArchive.Encryption = core.ColdArchiveEncEncrypted
	if err := coldMgr.RunOrgArchive(ctx, "org_cli", "cliorg", cfg, now); err != nil {
		t.Fatal(err)
	}
	_ = ts.Close()
	_ = db.Close()

	// 1. berth-panel archive status
	var statusBuf bytes.Buffer
	handled, err := recoveryCommand([]string{"archive", "status", "--data-dir", dataDir}, &statusBuf)
	if !handled || err != nil {
		t.Fatalf("archive status handled=%v err=%v", handled, err)
	}
	var stResp struct {
		Orgs []coldarchive.OrgStatus `json:"orgs"`
	}
	if err := json.Unmarshal(statusBuf.Bytes(), &stResp); err != nil || len(stResp.Orgs) != 1 || stResp.Orgs[0].Partitions != 1 {
		t.Fatalf("unexpected archive status: %s err=%v", statusBuf.String(), err)
	}

	// 2. berth-panel archive export -> writes decrypted valid Parquet file
	outDir := filepath.Join(t.TempDir(), "exported")
	var expBuf bytes.Buffer
	handled, err = recoveryCommand([]string{
		"archive", "export",
		"--data-dir", dataDir,
		"--org", "cliorg",
		"--dataset", "waf-events",
		"--from", "2026-03-01",
		"--to", "2026-03-31",
		"--out", outDir,
	}, &expBuf)
	if !handled || err != nil {
		t.Fatalf("archive export handled=%v err=%v", handled, err)
	}
	pqBytes, err := os.ReadFile(filepath.Join(outDir, "cliorg-waf-events-2026-03-15.parquet"))
	if err != nil || !bytes.HasPrefix(pqBytes, []byte("PAR1")) || !bytes.HasSuffix(pqBytes, []byte("PAR1")) {
		t.Fatalf("exported parquet invalid: err=%v len=%d", err, len(pqBytes))
	}

	// 3. berth-panel telemetry-backup & telemetry-restore CLI
	keyFile := filepath.Join(t.TempDir(), "dr.key")
	var keyOut bytes.Buffer
	if _, err := recoveryCommand([]string{"recovery-key", "--key-file", keyFile}, &keyOut); err != nil {
		t.Fatal(err)
	}
	archFile := filepath.Join(t.TempDir(), "tel.bdr")
	var bakOut bytes.Buffer
	if _, err := recoveryCommand([]string{"telemetry-backup", "--data-dir", dataDir, "--key-file", keyFile, "--output", archFile}, &bakOut); err != nil {
		t.Fatalf("telemetry-backup: %v", err)
	}
	restoredDir := t.TempDir()
	var resOut bytes.Buffer
	if _, err := recoveryCommand([]string{"telemetry-restore", "--input", archFile, "--data-dir", restoredDir, "--key-file", keyFile}, &resOut); err != nil {
		t.Fatalf("telemetry-restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(restoredDir, "telemetry", "orgs", "cliorg", "stats-2026.db")); err != nil {
		t.Fatalf("expected restored warm shard: %v", err)
	}
}
