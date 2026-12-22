package coldarchive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

// A restored panel starts without local cold manifests, or with those of an older backup. Nothing
// it writes may replace the bucket's index with one that forgets the partitions archived before
// the restore.
func TestRestoredPanelKeepsRemoteManifest(t *testing.T) {
	for _, older := range []bool{false, true} {
		t.Run(map[bool]string{false: "no local index", true: "an older one"}[older], func(t *testing.T) { testRestoredPanel(t, older) })
	}
}

func testRestoredPanel(t *testing.T, older bool) {
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	day := time.Date(2026, time.January, 15, 9, 30, 0, 0, time.UTC)

	for _, tc := range []struct {
		name  string
		write func(t *testing.T, m *Manager, cfg core.TelemetryPlatform) error
	}{
		{"sweep", func(t *testing.T, m *Manager, cfg core.TelemetryPlatform) error {
			return m.RunOrgArchive(context.Background(), "org_a", "acme", cfg, now)
		}},
		{"inline batch", func(t *testing.T, m *Manager, cfg core.TelemetryPlatform) error {
			path := filepath.Join(t.TempDir(), "b.parquet")
			row := WAFEventRow{OrgID: "org_a", ServiceID: "svc_b", EventID: "e2", AtNS: day.UnixNano()}
			if _, _, _, err := writeParquetFile[WAFEventRow](path, nil, func(yield func(WAFEventRow) error) error { return yield(row) }); err != nil {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			_, err = m.IngestInlineBatch(context.Background(), "org_a", "acme", DatasetWAFEvents, "2026-01-15", raw)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			// The panel before the loss, and the restored one: same bucket, neither the
			// local manifests nor the hot data (a .bdr carries no hot database by default).
			_, telMgr, _, old, remote := setupColdEnv(t, now)
			_, newTel, _, m, _ := setupColdEnv(t, now)
			m.cfg.RemoteClient = old.cfg.RemoteClient
			var cfg core.TelemetryPlatform
			for _, tm := range []*telemetry.Manager{telMgr, newTel} {
				var err error
				if cfg, err = tm.Settings(ctx); err != nil {
					t.Fatal(err)
				}
				cfg.ColdArchive.Mode = core.ColdArchiveModeS3Only
				cfg.ColdArchive.Encryption = core.ColdArchiveEncPlaintext
				if _, err := tm.PutSettings(ctx, settingsInput(cfg)); err != nil {
					t.Fatal(err)
				}
			}
			archive := func(at time.Time) {
				t.Helper()
				if err := telMgr.TelemetryStore().AddWAFEvents(ctx, "org_a", "acme", []core.WAFEvent{{
					ID: "e" + at.Format("0102"), OrgID: "org_a", ServiceID: "svc_a", At: at, Action: "block", Count: 1,
				}}); err != nil {
					t.Fatal(err)
				}
				if err := old.RunOrgArchive(ctx, "org_a", "acme", cfg, at.Add(24*time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			days := 1
			if older {
				// The backup was made the day before the last partition.
				days = 2
				archive(day.AddDate(0, 0, -1))
				backup, err := loadManifest(old.cfg.DataDir, "org_a", "acme")
				if err != nil {
					t.Fatal(err)
				}
				backup.RemoteManifestPending = true // disaster.Restore
				if err := saveManifest(m.cfg.DataDir, backup); err != nil {
					t.Fatal(err)
				}
			}
			archive(day)
			key := manifestRemoteKey(cfg.ColdArchive.S3.Prefix, "acme")
			remoteParts := func() map[string]bool {
				var mf OrgManifest
				if err := json.Unmarshal(remote.objects[key], &mf); err != nil {
					t.Fatal(err)
				}
				out := map[string]bool{}
				for _, p := range mf.Partitions {
					out[p.Dataset+"/"+p.DayUTC+"/"+p.Part] = true
				}
				return out
			}
			before := remoteParts()
			if len(before) != days {
				t.Fatalf("setup: remote manifest lists %v", before)
			}

			partKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, "acme", DatasetWAFEvents, "2026-01-15", "part-0001.parquet")
			object := string(remote.objects[partKey])
			// While the bucket's index cannot be read, nothing may be written over it.
			remote.failDown = true
			_ = tc.write(t, m, cfg)
			remote.failDown = false
			for k := range before {
				if !remoteParts()[k] {
					t.Fatalf("index unreadable: remote manifest lost %s", k)
				}
			}

			if err := tc.write(t, m, cfg); err != nil {
				t.Fatal(err)
			}
			for k := range before {
				if !remoteParts()[k] {
					t.Fatalf("remote manifest lost %s; now lists %v", k, remoteParts())
				}
			}
			if string(remote.objects[partKey]) != object {
				t.Fatal("the archived object was overwritten")
			}
			if mf, err := loadManifest(m.cfg.DataDir, "org_a", "acme"); err != nil || mf.RemoteManifestPending || len(mf.Partitions) < days {
				t.Fatalf("the panel's own index afterwards: %+v, %v", mf, err)
			}
		})
	}
}

// A new installation can be given the bucket of an old one. It must not write over the old
// archives, and has to say why it archives nothing.
func TestArchiveOfAnotherInstallationIsLeftAlone(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, tel, _, m, remote := setupColdEnv(t, now)
	cfg, err := tel.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3Only
	cfg.ColdArchive.Encryption = core.ColdArchiveEncPlaintext
	if _, err := tel.PutSettings(ctx, settingsInput(cfg)); err != nil {
		t.Fatal(err)
	}
	key := manifestRemoteKey(cfg.ColdArchive.S3.Prefix, "acme")
	old := []byte(`{"org_id":"org_old","org_slug":"acme","partitions":[]}`)
	remote.objects[key] = old
	err = m.RunOrgArchive(ctx, "org_a", "acme", cfg, now)
	if !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), key) {
		t.Fatalf("error %v, want a conflict that names %s", err, key)
	}
	if !bytes.Equal(remote.objects[key], old) {
		t.Fatalf("the old index was replaced by %s", remote.objects[key])
	}
}

func settingsInput(cfg core.TelemetryPlatform) telemetry.PlatformSettingsInput {
	return telemetry.PlatformSettingsInput{TelemetryPlatform: cfg, S3AccessKey: "AKIA1234567890", S3SecretKey: "secret-cold-key"}
}

// Regression test: after a DR restore sets remote_manifest_pending=true on local manifests,
// CompactOrg in local-only mode must clear the flag and compact normally instead of silently
// returning a no-op forever. In S3 mode, CompactOrg must continue to defer until hydration.
func TestLocalModeCompactAfterDRRestoreClearsRemoteManifestPending(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	_, telMgr, _, coldMgr, _ := setupColdEnv(t, now)
	enableEdgeRawIngest(t, ctx, telMgr)

	// Ensure local-only cold archive mode (no remote S3 configured).
	cfg, err := telMgr.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{TelemetryPlatform: cfg}); err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, time.June, 10, 8, 0, 0, 0, time.UTC)
	for i := range 3 {
		raw := encodeEdgeRows(t, []EdgeEventRow{{
			OrgID: "org_a", ServiceID: "svc_web",
			AtNS: base.Add(time.Duration(i) * time.Second).UnixNano(),
			RequestID: "req_" + string(rune('a'+i)), Status: 200,
		}})
		if _, err := coldMgr.IngestInlineBatch(ctx, "org_a", "acme", DatasetEdgeEvents, "2026-06-10", raw); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate disaster.Restore marking remote_manifest_pending=true in manifest.json.
	mf, err := loadManifest(coldMgr.cfg.DataDir, "org_a", "acme")
	if err != nil {
		t.Fatal(err)
	}
	mf.RemoteManifestPending = true
	if err := saveManifest(coldMgr.cfg.DataDir, mf); err != nil {
		t.Fatal(err)
	}

	// In S3 mode, CompactOrg must still defer while remote manifest hydration is pending.
	cfgS3 := cfg
	cfgS3.ColdArchive.Mode = core.ColdArchiveModeS3Only
	if _, err := telMgr.PutSettings(ctx, settingsInput(cfgS3)); err != nil {
		t.Fatal(err)
	}
	repDeferred, err := coldMgr.CompactOrg(ctx, "org_a", "acme", true)
	if err != nil {
		t.Fatalf("CompactOrg (s3 pending) err = %v", err)
	}
	if repDeferred.GroupsCompacted != 0 {
		t.Fatalf("expected S3 mode with RemoteManifestPending=true to defer compaction, got %+v", repDeferred)
	}

	// Switch back to local-only mode: CompactOrg must clear remote_manifest_pending and compact all 3 parts.
	if _, err := telMgr.PutSettings(ctx, telemetry.PlatformSettingsInput{TelemetryPlatform: cfg}); err != nil {
		t.Fatal(err)
	}
	rep, err := coldMgr.CompactOrg(ctx, "org_a", "acme", true)
	if err != nil {
		t.Fatalf("CompactOrg (local after DR) err = %v", err)
	}
	if rep.GroupsCompacted != 1 || rep.SourcePartsMerged != 3 || rep.CompactedPartsWritten != 1 || rep.RowsCompacted != 3 {
		t.Fatalf("unexpected local compaction report after DR restore: %+v", rep)
	}
	afterMF, err := loadManifest(coldMgr.cfg.DataDir, "org_a", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if afterMF.RemoteManifestPending {
		t.Fatal("expected RemoteManifestPending to be cleared in local mode")
	}
	if len(afterMF.Partitions) != 1 || !afterMF.Partitions[0].Compacted {
		t.Fatalf("expected 1 compacted partition, got %+v", afterMF.Partitions)
	}
}
