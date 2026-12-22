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

// A restored panel starts without local cold manifests. Nothing it writes may replace the
// bucket's index with one that forgets the partitions archived before the restore.
func TestRestoredPanelKeepsRemoteManifest(t *testing.T) {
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
			if err := telMgr.TelemetryStore().AddWAFEvents(ctx, "org_a", "acme", []core.WAFEvent{{
				ID: "e1", OrgID: "org_a", ServiceID: "svc_a", At: day, Action: "block", Count: 1,
			}}); err != nil {
				t.Fatal(err)
			}
			if err := old.RunOrgArchive(ctx, "org_a", "acme", cfg, now); err != nil {
				t.Fatal(err)
			}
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
			if len(before) != 1 {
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
