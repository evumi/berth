package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (s *systemStore) ListUsers(ctx context.Context, search string, limit, offset int) ([]core.User, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+userCols+` FROM users WHERE instr(lower(email),lower(?))>0 OR instr(lower(name),lower(?))>0 ORDER BY created_at,id LIMIT ? OFFSET ?`, search, search, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}
func (s *systemStore) PutPasswordReset(ctx context.Context, userID string, hash []byte, expires time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO password_resets(user_id,token_hash,expires_at) VALUES (?,?,?) ON CONFLICT(user_id) DO UPDATE SET token_hash=excluded.token_hash,expires_at=excluded.expires_at`, userID, hash, ts(expires))
	return mapErr(err, "password reset")
}

// The token consumption, password change and session revocation commit together.
func (s *systemStore) ResetPassword(ctx context.Context, tokenHash []byte, passwordHash string, at time.Time) (string, error) {
	var userID string
	err := s.d.atomic(ctx, func(d *DB) error {
		if err := d.q.QueryRowContext(ctx, `SELECT user_id FROM password_resets WHERE token_hash=? AND expires_at>?`, tokenHash, ts(at)).Scan(&userID); err != nil {
			return mapErr(err, "password reset")
		}
		if _, err := d.q.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=?`, passwordHash, userID); err != nil {
			return err
		}
		if _, err := d.q.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, userID); err != nil {
			return err
		}
		if err := revokeUserOAuthGrants(ctx, d, userID, at); err != nil {
			return err
		}
		_, err := d.q.ExecContext(ctx, `DELETE FROM password_resets WHERE user_id=?`, userID)
		return err
	})
	return userID, err
}

const invitationCols = `id,org_id,email,role,token_hash,status,created_at,expires_at`

func scanInvitation(s scanner) (*core.Invitation, error) {
	var i core.Invitation
	var created, expires int64
	err := s.Scan(&i.ID, &i.OrgID, &i.Email, &i.Role, &i.TokenHash, &i.Status, &created, &expires)
	i.CreatedAt = fromTS(created)
	i.ExpiresAt = fromTS(expires)
	return &i, mapErr(err, "invitation")
}
func (s *orgStore) CreateInvitation(ctx context.Context, i *core.Invitation) error {
	i.OrgID = s.org
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO invitations(`+invitationCols+`) VALUES(?,?,?,?,?,?,?,?)`, i.ID, s.org, i.Email, i.Role, i.TokenHash, "pending", ts(i.CreatedAt), ts(i.ExpiresAt))
	return mapErr(err, "invitation")
}
func (s *orgStore) Invitations(ctx context.Context) ([]core.Invitation, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+invitationCols+` FROM invitations WHERE org_id=? AND status='pending' ORDER BY created_at DESC`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Invitation{}
	for rows.Next() {
		i, err := scanInvitation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *i)
	}
	return out, rows.Err()
}
func (s *orgStore) Invitation(ctx context.Context, id string) (*core.Invitation, error) {
	return scanInvitation(s.d.q.QueryRowContext(ctx, `SELECT `+invitationCols+` FROM invitations WHERE org_id=? AND id=?`, s.org, id))
}
func (s *orgStore) InvitationByToken(ctx context.Context, hash []byte, at time.Time) (*core.Invitation, error) {
	return scanInvitation(s.d.q.QueryRowContext(ctx, `SELECT `+invitationCols+` FROM invitations WHERE org_id=? AND token_hash=? AND status='pending' AND expires_at>?`, s.org, hash, ts(at)))
}
func invitationChanged(res sql.Result, err error) error {
	if err != nil {
		return mapErr(err, "invitation")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}
func (s *orgStore) RotateInvitation(ctx context.Context, id string, hash []byte, expires time.Time) error {
	return invitationChanged(s.d.q.ExecContext(ctx, `UPDATE invitations SET token_hash=?,expires_at=? WHERE org_id=? AND id=? AND status='pending'`, hash, ts(expires), s.org, id))
}
func (s *orgStore) FinishInvitation(ctx context.Context, id, status string) error {
	if status != "accepted" && status != "revoked" {
		return core.ErrInvalid
	}
	return invitationChanged(s.d.q.ExecContext(ctx, `UPDATE invitations SET status=? WHERE org_id=? AND id=? AND status='pending'`, status, s.org, id))
}
