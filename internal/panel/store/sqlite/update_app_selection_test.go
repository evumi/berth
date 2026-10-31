package sqlite

import (
	"context"
	"github.com/evumi/berth/internal/panel/updates"
	"path/filepath"
	"testing"
)

func TestPublicUpdateMigrationClearsOnlyUpgradeCredentials(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "updates.db")
	db, err := Open(path)
	must(t, err)
	defer db.Close()
	must(t, db.SaveUpdateSettings(ctx, updates.Settings{AutoUpgrade: true, WindowStart: "02:00", WindowEnd: "04:00", Prerelease: true}))
	_, err = db.q.ExecContext(ctx, `UPDATE update_settings SET token_cipher=x'1234',token_nonce=x'5678',token_last4='old!',app_installation_id=42,app_repo_id=75 WHERE id=1`)
	must(t, err)
	body, err := migrationFS.ReadFile("migrations/0050_public_release_updates.sql")
	must(t, err)
	_, err = db.q.ExecContext(ctx, string(body))
	must(t, err)
	var cipher, nonce []byte
	var last string
	var app, repo int64
	must(t, db.q.QueryRowContext(ctx, `SELECT token_cipher,token_nonce,token_last4,app_installation_id,app_repo_id FROM update_settings WHERE id=1`).Scan(&cipher, &nonce, &last, &app, &repo))
	if len(cipher) != 0 || len(nonce) != 0 || last != "" || app != 0 || repo != 0 {
		t.Fatal("retired credentials survived migration")
	}
	got, err := db.UpdateSettings(ctx)
	must(t, err)
	if !got.AutoUpgrade || !got.Prerelease || got.WindowStart != "02:00" || got.WindowEnd != "04:00" {
		t.Fatalf("upgrade preferences changed: %+v", got)
	}
	must(t, db.Close())
	db, err = Open(path)
	must(t, err)
	defer db.Close()
	got, err = db.UpdateSettings(ctx)
	must(t, err)
	if !got.AutoUpgrade || got.WindowStart != "02:00" {
		t.Fatal("settings did not survive reopen")
	}
}
