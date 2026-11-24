package sqlite

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *systemStore) TOTP(ctx context.Context, userID string) (*store.TOTP, error) {
	var t store.TOTP
	var enabled int
	var created, enabledAt int64
	err := s.d.q.QueryRowContext(ctx, `SELECT user_id, secret, nonce, enabled, last_step, created_at, enabled_at FROM user_totp WHERE user_id = ?`, userID).
		Scan(&t.UserID, &t.Secret, &t.Nonce, &enabled, &t.LastStep, &created, &enabledAt)
	if err != nil {
		return nil, mapErr(err, "two-factor enrollment")
	}
	t.Enabled, t.CreatedAt, t.EnabledAt = enabled != 0, fromTS(created), fromTS(enabledAt)
	return &t, nil
}

func (s *systemStore) BeginTOTP(ctx context.Context, t *store.TOTP) error {
	if t.UserID == "" || len(t.Secret) == 0 || len(t.Nonce) == 0 {
		return fmt.Errorf("two-factor enrollment: %w", core.ErrInvalid)
	}
	res, err := s.d.q.ExecContext(ctx, `INSERT INTO user_totp(user_id, secret, nonce, enabled, last_step, created_at) VALUES (?,?,?,0,0,?)
		ON CONFLICT(user_id) DO UPDATE SET secret = excluded.secret, nonce = excluded.nonce, created_at = excluded.created_at WHERE user_totp.enabled = 0`,
		t.UserID, t.Secret, t.Nonce, ts(t.CreatedAt))
	if err != nil {
		return mapErr(err, "two-factor enrollment")
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("two-factor is already enabled: %w", core.ErrConflict)
	}
	return nil
}

func (s *systemStore) EnableTOTP(ctx context.Context, userID string, step int64, recoveryHashes [][]byte, at time.Time) error {
	return s.d.atomic(ctx, func(d *DB) error {
		res, err := d.q.ExecContext(ctx, `UPDATE user_totp SET enabled = 1, last_step = ?, enabled_at = ? WHERE user_id = ? AND enabled = 0`, step, ts(at), userID)
		if err != nil {
			return mapErr(err, "two-factor enrollment")
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			var enabled int
			if err := d.q.QueryRowContext(ctx, `SELECT enabled FROM user_totp WHERE user_id = ?`, userID).Scan(&enabled); err != nil {
				return mapErr(err, "two-factor enrollment")
			}
			return fmt.Errorf("two-factor is already enabled: %w", core.ErrConflict)
		}
		return replaceRecoveryCodes(ctx, d, userID, recoveryHashes)
	})
}

func (s *systemStore) DisableTOTP(ctx context.Context, userID string) error {
	return s.d.atomic(ctx, func(d *DB) error {
		if _, err := d.q.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID); err != nil {
			return err
		}
		return rowsChanged("two-factor enrollment")(d.q.ExecContext(ctx, `DELETE FROM user_totp WHERE user_id = ?`, userID))
	})
}

func (s *systemStore) AcceptTOTPStep(ctx context.Context, userID string, step int64) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE user_totp SET last_step = ? WHERE user_id = ? AND enabled = 1 AND last_step < ?`, step, userID, step)
	if err := affected(res, err, "two-factor enrollment"); err == nil {
		return nil
	} else if !errors.Is(err, core.ErrNotFound) {
		return err
	}
	// Nothing changed: either two-factor is off (not found) or the step was spent already.
	var enabled int
	if err := s.d.q.QueryRowContext(ctx, `SELECT enabled FROM user_totp WHERE user_id = ?`, userID).Scan(&enabled); err != nil {
		return mapErr(err, "two-factor enrollment")
	}
	if enabled == 0 {
		return fmt.Errorf("two-factor enrollment: %w", core.ErrNotFound)
	}
	return fmt.Errorf("code already used: %w", core.ErrConflict)
}

func (s *systemStore) ReplaceRecoveryCodes(ctx context.Context, userID string, hashes [][]byte) error {
	return s.d.atomic(ctx, func(d *DB) error { return replaceRecoveryCodes(ctx, d, userID, hashes) })
}

func replaceRecoveryCodes(ctx context.Context, d *DB, userID string, hashes [][]byte) error {
	if _, err := d.q.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID); err != nil {
		return err
	}
	for _, h := range hashes {
		if _, err := d.q.ExecContext(ctx, `INSERT INTO user_recovery_codes(user_id, code_hash, used_at) VALUES (?,?,0)`, userID, h); err != nil {
			return mapErr(err, "recovery code")
		}
	}
	return nil
}

func (s *systemStore) UseRecoveryCode(ctx context.Context, userID string, hash []byte, at time.Time) error {
	// The lookup is by the code's hash: a timing difference reveals nothing about the code.
	return rowsChanged("recovery code")(s.d.q.ExecContext(ctx, `UPDATE user_recovery_codes SET used_at = ? WHERE user_id = ? AND code_hash = ? AND used_at = 0`, ts(at), userID, hash))
}

func (s *systemStore) RecoveryCodesRemaining(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.d.q.QueryRowContext(ctx, `SELECT count(*) FROM user_recovery_codes WHERE user_id = ? AND used_at = 0`, userID).Scan(&n)
	return n, err
}

func (s *systemStore) TOTPEnabledUsers(ctx context.Context, userIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(userIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(userIDs))
	for i, id := range userIDs {
		args[i] = id
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT user_id FROM user_totp WHERE enabled = 1 AND user_id IN (?`+strings.Repeat(",?", len(userIDs)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
