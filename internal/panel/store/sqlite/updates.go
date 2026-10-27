package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/evumi/berth/internal/panel/updates"
)

// UpdateSettings reads the self-update settings (defaults when never saved).
func (d *DB) UpdateSettings(ctx context.Context) (updates.Settings, error) {
	s := updates.Settings{WindowStart: updates.DefaultWindowStart, WindowEnd: updates.DefaultWindowEnd}
	var auto, pre int
	err := d.q.QueryRowContext(ctx, `SELECT auto_upgrade, window_start, window_end, prerelease, token_cipher, token_nonce, token_last4, app_installation_id, app_repo_id
		FROM update_settings WHERE id = 1`).Scan(&auto, &s.WindowStart, &s.WindowEnd, &pre, &s.TokenCipher, &s.TokenNonce, &s.TokenLast4, &s.AppInstallationID, &s.AppRepoID)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("update settings: %w", err)
	}
	s.AutoUpgrade, s.Prerelease = auto != 0, pre != 0
	return s, nil
}

// SaveUpdateSettings replaces the self-update settings.
func (d *DB) SaveUpdateSettings(ctx context.Context, s updates.Settings) error {
	_, err := d.q.ExecContext(ctx, `INSERT INTO update_settings
		(id, auto_upgrade, window_start, window_end, prerelease, token_cipher, token_nonce, token_last4, app_installation_id, app_repo_id, updated_at)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET auto_upgrade = excluded.auto_upgrade, window_start = excluded.window_start,
			window_end = excluded.window_end, prerelease = excluded.prerelease, token_cipher = excluded.token_cipher,
			token_nonce = excluded.token_nonce, token_last4 = excluded.token_last4, app_installation_id = excluded.app_installation_id, app_repo_id = excluded.app_repo_id, updated_at = excluded.updated_at`,
		b2i(s.AutoUpgrade), s.WindowStart, s.WindowEnd, b2i(s.Prerelease), s.TokenCipher, s.TokenNonce, s.TokenLast4, s.AppInstallationID, s.AppRepoID,
		time.Now().UnixNano())
	if err != nil {
		return fmt.Errorf("save update settings: %w", err)
	}
	return nil
}

// VacuumInto writes a consistent, compacted copy of the database to path (which must not
// exist), while the panel keeps running: the pre-upgrade backup.
func (d *DB) VacuumInto(ctx context.Context, path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("backup %s already exists", path)
	}
	if _, err := d.db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("vacuum into: %w", err)
	}
	return nil
}
