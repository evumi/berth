package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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

// The token consumption, password change and session revocation commit together. A reset is
// account recovery: whoever held the account may have added a passkey or linked their own
// SSO identity, so those go too and the user adds them again.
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
		for _, q := range []string{
			`DELETE FROM passkeys WHERE user_id=?`,
			`DELETE FROM webauthn_handles WHERE user_id=?`,
			`DELETE FROM sso_identities WHERE user_id=?`,
			`DELETE FROM auth_flows WHERE user_id=?`,
			`DELETE FROM password_resets WHERE user_id=?`,
			`DELETE FROM user_chat_identities WHERE user_id=?`,
			`DELETE FROM chat_identity_pairings WHERE user_id=?`,
		} {
			if _, err := d.q.ExecContext(ctx, q, userID); err != nil {
				return err
			}
		}
		return nil
	})
	return userID, err
}

const invitationCols = `id,org_id,email,role,token_hash,status,created_at,expires_at,access_scope,project_grants`

func scanInvitation(s scanner) (*core.Invitation, error) {
	var i core.Invitation
	var role, scope, grantsRaw string
	var created, expires int64
	err := s.Scan(&i.ID, &i.OrgID, &i.Email, &role, &i.TokenHash, &i.Status, &created, &expires, &scope, &grantsRaw)
	if err != nil {
		return nil, mapErr(err, "invitation")
	}
	i.Role = core.NormalizeRole(core.Role(role))
	i.AccessScope = core.NormalizeAccessScope(core.AccessScope(scope))
	if grantsRaw != "" && grantsRaw != "[]" {
		var grants []core.ProjectGrant
		if err := json.Unmarshal([]byte(grantsRaw), &grants); err != nil {
			return nil, fmt.Errorf("invitation grants: %w", err)
		}
		for idx := range grants {
			grants[idx].Role = core.NormalizeRole(grants[idx].Role)
		}
		i.ProjectGrants = grants
	}
	i.CreatedAt = fromTS(created)
	i.ExpiresAt = fromTS(expires)
	return &i, nil
}
func (s *orgStore) CreateInvitation(ctx context.Context, i *core.Invitation) error {
	i.OrgID = s.org
	i.Role = core.NormalizeRole(i.Role)
	i.AccessScope = core.NormalizeAccessScope(i.AccessScope)
	if !core.ValidOrgRole(i.Role) || !core.ValidAccessScope(i.AccessScope) {
		return fmt.Errorf("invitation role or scope: %w", core.ErrInvalid)
	}
	if i.Role == core.RoleOwner && i.AccessScope == core.ScopeSelectedProjects {
		return fmt.Errorf("owners must have all_projects access: %w", core.ErrInvalid)
	}
	grants := make([]core.ProjectGrant, 0, len(i.ProjectGrants))
	for _, g := range i.ProjectGrants {
		r := core.NormalizeRole(g.Role)
		if g.ProjectID == "" || !core.ValidProjectRole(r) {
			return fmt.Errorf("project grant: %w", core.ErrInvalid)
		}
		grants = append(grants, core.ProjectGrant{ProjectID: g.ProjectID, Role: r})
	}
	i.ProjectGrants = grants
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO invitations(`+invitationCols+`) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		i.ID, s.org, i.Email, i.Role, i.TokenHash, "pending", ts(i.CreatedAt), ts(i.ExpiresAt), i.AccessScope, jsonCol(grants))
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
