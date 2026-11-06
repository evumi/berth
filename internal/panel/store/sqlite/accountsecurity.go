package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *systemStore) UpdateUserEmail(ctx context.Context, userID, email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	return rowsChanged("user")(s.d.q.ExecContext(ctx, `UPDATE users SET email = ? WHERE id = ?`, email, userID))
}

func (s *systemStore) HasPendingInvitation(ctx context.Context, email string, at time.Time) (bool, error) {
	var n int
	err := s.d.q.QueryRowContext(ctx, `SELECT count(*) FROM invitations WHERE lower(email) = ? AND status = 'pending' AND expires_at > ?`,
		strings.ToLower(strings.TrimSpace(email)), ts(at)).Scan(&n)
	return n > 0, err
}

func (s *systemStore) UpdateUserName(ctx context.Context, userID, name string) error {
	return rowsChanged("user")(s.d.q.ExecContext(ctx, `UPDATE users SET name = ? WHERE id = ?`, name, userID))
}

func (s *systemStore) ChangePassword(ctx context.Context, userID, oldHash, newHash string, keepSession []byte, revokeOthers bool, at time.Time) error {
	return s.d.atomic(ctx, func(d *DB) error {
		res, err := d.q.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ? AND password_hash = ?`, newHash, userID, oldHash)
		if err := affected(res, err, "user"); err != nil {
			return fmt.Errorf("password changed meanwhile: %w", core.ErrConflict)
		}
		// A pending reset link would otherwise still set a password the user did not choose now.
		if _, err := d.q.ExecContext(ctx, `DELETE FROM password_resets WHERE user_id = ?`, userID); err != nil {
			return err
		}
		if !revokeOthers {
			return nil
		}
		if _, err := d.q.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, userID, keepSession); err != nil {
			return err
		}
		return revokeUserOAuthGrants(ctx, d, userID, at)
	})
}

func (s *systemStore) SessionAuthAt(ctx context.Context, tokenHash []byte) (time.Time, error) {
	var authAt, created int64
	err := s.d.q.QueryRowContext(ctx, `SELECT auth_at, created_at FROM sessions WHERE token_hash = ?`, tokenHash).Scan(&authAt, &created)
	if err != nil {
		return time.Time{}, mapErr(err, "session")
	}
	if authAt == 0 {
		authAt = created
	}
	return fromTS(authAt), nil
}

func (s *systemStore) MarkSessionAuthenticated(ctx context.Context, tokenHash []byte, at time.Time) error {
	return rowsChanged("session")(s.d.q.ExecContext(ctx, `UPDATE sessions SET auth_at = ? WHERE token_hash = ?`, ts(at), tokenHash))
}

func (s *systemStore) WebAuthnHandle(ctx context.Context, userID string, candidate []byte) ([]byte, error) {
	if len(candidate) == 0 {
		return nil, fmt.Errorf("webauthn handle: %w", core.ErrInvalid)
	}
	var h []byte
	err := s.d.atomic(ctx, func(d *DB) error {
		if _, err := d.q.ExecContext(ctx, `INSERT INTO webauthn_handles(user_id, handle) VALUES (?, ?) ON CONFLICT(user_id) DO NOTHING`, userID, candidate); err != nil {
			return mapErr(err, "webauthn handle")
		}
		return mapErr(d.q.QueryRowContext(ctx, `SELECT handle FROM webauthn_handles WHERE user_id = ?`, userID).Scan(&h), "webauthn handle")
	})
	return h, err
}

func (s *systemStore) UserByWebAuthnHandle(ctx context.Context, handle []byte) (*core.User, error) {
	u, err := scanUser(s.d.q.QueryRowContext(ctx, `SELECT u.id, u.email, u.name, u.password_hash, u.created_at
		FROM webauthn_handles h JOIN users u ON u.id = h.user_id WHERE h.handle = ?`, handle))
	return u, mapErr(err, "user")
}

const passkeyCols = `id, user_id, credential_id, name, rp_id, credential, sign_count, transports, backup_eligible, backup_state, created_at, last_used_at`

func scanPasskey(sc scanner) (*store.Passkey, error) {
	var p store.Passkey
	var transports string
	var be, bs int
	var created, used int64
	if err := sc.Scan(&p.ID, &p.UserID, &p.CredentialID, &p.Name, &p.RPID, &p.Credential, &p.SignCount, &transports, &be, &bs, &created, &used); err != nil {
		return nil, err
	}
	if transports != "" {
		p.Transports = strings.Split(transports, ",")
	}
	p.BackupEligible, p.BackupState = be == 1, bs == 1
	p.CreatedAt, p.LastUsedAt = fromTS(created), fromTS(used)
	return &p, nil
}

func (s *systemStore) Passkeys(ctx context.Context, userID string) ([]store.Passkey, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+passkeyCols+` FROM passkeys WHERE user_id = ? ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.Passkey{}
	for rows.Next() {
		p, err := scanPasskey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *systemStore) CreatePasskey(ctx context.Context, p *store.Passkey) error {
	if p.ID == "" || p.UserID == "" || len(p.CredentialID) == 0 || len(p.Credential) == 0 {
		return fmt.Errorf("passkey: %w", core.ErrInvalid)
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now()
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO passkeys(`+passkeyCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.UserID, p.CredentialID, p.Name, p.RPID, p.Credential, p.SignCount, strings.Join(p.Transports, ","),
		b2i(p.BackupEligible), b2i(p.BackupState), ts(p.CreatedAt), ts(p.LastUsedAt))
	return mapErr(err, "passkey")
}

func (s *systemStore) RenamePasskey(ctx context.Context, userID, id, name string) error {
	return rowsChanged("passkey")(s.d.q.ExecContext(ctx, `UPDATE passkeys SET name = ? WHERE user_id = ? AND id = ?`, name, userID, id))
}

func (s *systemStore) DeletePasskey(ctx context.Context, userID, id string) error {
	return rowsChanged("passkey")(s.d.q.ExecContext(ctx, `DELETE FROM passkeys WHERE user_id = ? AND id = ?`, userID, id))
}

func (s *systemStore) UpdatePasskeyUse(ctx context.Context, p *store.Passkey) error {
	return rowsChanged("passkey")(s.d.q.ExecContext(ctx, `UPDATE passkeys SET credential = ?, sign_count = ?, backup_state = ?, last_used_at = ?
		WHERE user_id = ? AND id = ?`, p.Credential, p.SignCount, b2i(p.BackupState), ts(p.LastUsedAt), p.UserID, p.ID))
}

const ssoCols = `id, user_id, provider, issuer, subject, email, created_at, last_used_at`

func scanSSOIdentity(sc scanner) (*store.SSOIdentity, error) {
	var i store.SSOIdentity
	var created, used int64
	if err := sc.Scan(&i.ID, &i.UserID, &i.Provider, &i.Issuer, &i.Subject, &i.Email, &created, &used); err != nil {
		return nil, err
	}
	i.CreatedAt, i.LastUsedAt = fromTS(created), fromTS(used)
	return &i, nil
}

func (s *systemStore) SSOIdentities(ctx context.Context, userID string) ([]store.SSOIdentity, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+ssoCols+` FROM sso_identities WHERE user_id = ? ORDER BY provider`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.SSOIdentity{}
	for rows.Next() {
		i, err := scanSSOIdentity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *i)
	}
	return out, rows.Err()
}

func (s *systemStore) SSOIdentityBySubject(ctx context.Context, provider, issuer, subject string) (*store.SSOIdentity, error) {
	i, err := scanSSOIdentity(s.d.q.QueryRowContext(ctx, `SELECT `+ssoCols+` FROM sso_identities WHERE provider = ? AND issuer = ? AND subject = ?`, provider, issuer, subject))
	return i, mapErr(err, "sso identity")
}

func (s *systemStore) CreateSSOIdentity(ctx context.Context, i *store.SSOIdentity) error {
	if i.ID == "" || i.UserID == "" || i.Issuer == "" || i.Subject == "" {
		return fmt.Errorf("sso identity: %w", core.ErrInvalid)
	}
	if i.CreatedAt.IsZero() {
		i.CreatedAt = now()
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO sso_identities(`+ssoCols+`) VALUES (?,?,?,?,?,?,?,?)`,
		i.ID, i.UserID, i.Provider, i.Issuer, i.Subject, i.Email, ts(i.CreatedAt), ts(i.LastUsedAt))
	return mapErr(err, "sso identity")
}

func (s *systemStore) DeleteSSOIdentity(ctx context.Context, userID, provider string) error {
	return rowsChanged("sso identity")(s.d.q.ExecContext(ctx, `DELETE FROM sso_identities WHERE user_id = ? AND provider = ?`, userID, provider))
}

func (s *systemStore) TouchSSOIdentity(ctx context.Context, id string, at time.Time) error {
	return rowsChanged("sso identity")(s.d.q.ExecContext(ctx, `UPDATE sso_identities SET last_used_at = ? WHERE id = ?`, ts(at), id))
}

func (s *systemStore) PutAuthFlow(ctx context.Context, f *store.AuthFlow) error {
	if len(f.IDHash) == 0 || f.Kind == "" || f.ExpiresAt.IsZero() {
		return fmt.Errorf("auth flow: %w", core.ErrInvalid)
	}
	return s.d.atomic(ctx, func(d *DB) error {
		if _, err := d.q.ExecContext(ctx, `DELETE FROM auth_flows WHERE expires_at <= ?`, ts(now())); err != nil {
			return err
		}
		_, err := d.q.ExecContext(ctx, `INSERT INTO auth_flows(id_hash, kind, user_id, session_hash, binding_hash, data, expires_at) VALUES (?,?,?,?,?,?,?)`,
			f.IDHash, f.Kind, f.UserID, f.SessionHash, f.BindingHash, f.Data, ts(f.ExpiresAt))
		return mapErr(err, "auth flow")
	})
}

// ConsumeAuthFlow is one DELETE ... RETURNING, so a flow cannot be finished twice.
func (s *systemStore) ConsumeAuthFlow(ctx context.Context, kind string, idHash []byte, at time.Time) (*store.AuthFlow, error) {
	var f store.AuthFlow
	var expires int64
	err := s.d.q.QueryRowContext(ctx, `DELETE FROM auth_flows WHERE id_hash = ? AND kind = ? AND expires_at > ?
		RETURNING id_hash, kind, user_id, session_hash, binding_hash, data, expires_at`, idHash, kind, ts(at)).
		Scan(&f.IDHash, &f.Kind, &f.UserID, &f.SessionHash, &f.BindingHash, &f.Data, &expires)
	if err != nil {
		return nil, mapErr(err, "auth flow")
	}
	f.ExpiresAt = fromTS(expires)
	return &f, nil
}

// rowsChanged adapts affected to ExecContext's two results.
func rowsChanged(what string) func(sql.Result, error) error {
	return func(res sql.Result, err error) error { return affected(res, err, what) }
}
