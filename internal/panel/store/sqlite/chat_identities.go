package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

func validChatProvider(p string) bool {
	return p == "telegram" || p == "slack" || p == "feishu"
}

func (s *systemStore) CreateChatIdentityPairing(ctx context.Context, p *store.ChatIdentityPairing) error {
	if !validChatProvider(p.Provider) || len(p.CodeHash) == 0 || p.UserID == "" {
		return fmt.Errorf("chat identity pairing: %w", core.ErrInvalid)
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now()
	}
	return s.d.atomic(ctx, func(d *DB) error {
		// Drop stale codes for this user/provider so only the newest pairing code is live.
		if _, err := d.q.ExecContext(ctx, `DELETE FROM chat_identity_pairings WHERE (user_id = ? AND provider = ?) OR expires_at <= ?`,
			p.UserID, p.Provider, ts(p.CreatedAt)); err != nil {
			return err
		}
		_, err := d.q.ExecContext(ctx, `INSERT INTO chat_identity_pairings(code_hash, user_id, provider, expires_at, created_at) VALUES (?,?,?,?,?)`,
			p.CodeHash, p.UserID, p.Provider, ts(p.ExpiresAt), ts(p.CreatedAt))
		return mapErr(err, "chat identity pairing")
	})
}

func (s *systemStore) ConsumeChatIdentityPairing(ctx context.Context, codeHash []byte, provider string, at time.Time) (*store.ChatIdentityPairing, error) {
	if !validChatProvider(provider) || len(codeHash) == 0 {
		return nil, fmt.Errorf("chat identity pairing: %w", core.ErrNotFound)
	}
	var out store.ChatIdentityPairing
	err := s.d.atomic(ctx, func(d *DB) error {
		var exp, cr int64
		if err := d.q.QueryRowContext(ctx, `SELECT code_hash, user_id, provider, expires_at, created_at
			FROM chat_identity_pairings WHERE code_hash = ? AND provider = ? AND expires_at > ?`,
			codeHash, provider, ts(at)).Scan(&out.CodeHash, &out.UserID, &out.Provider, &exp, &cr); err != nil {
			return mapErr(err, "chat identity pairing")
		}
		out.ExpiresAt, out.CreatedAt = fromTS(exp), fromTS(cr)
		res, err := d.q.ExecContext(ctx, `DELETE FROM chat_identity_pairings WHERE code_hash = ?`, codeHash)
		return affected(res, err, "chat identity pairing")
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

const chatIdentityCols = `id, user_id, provider, workspace_id, external_user_id, display_name, created_at`

func scanChatIdentity(sc scanner) (*store.ChatIdentity, error) {
	var c store.ChatIdentity
	var cr int64
	if err := sc.Scan(&c.ID, &c.UserID, &c.Provider, &c.WorkspaceID, &c.ExternalUserID, &c.DisplayName, &cr); err != nil {
		return nil, err
	}
	c.CreatedAt = fromTS(cr)
	return &c, nil
}

func (s *systemStore) PutChatIdentity(ctx context.Context, c *store.ChatIdentity) error {
	if !validChatProvider(c.Provider) || c.UserID == "" || c.ExternalUserID == "" {
		return fmt.Errorf("chat identity: %w", core.ErrInvalid)
	}
	if c.ID == "" {
		c.ID = ids.New("cid")
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now()
	}
	return s.d.atomic(ctx, func(d *DB) error {
		// If this external identity is already bound to a different user, return conflict;
		// propagate any non-ErrNoRows error so Postgres never proceeds inside an aborted tx.
		var existingID, existingUser string
		err := d.q.QueryRowContext(ctx, `SELECT id, user_id FROM user_chat_identities WHERE provider = ? AND workspace_id = ? AND external_user_id = ?`,
			c.Provider, c.WorkspaceID, c.ExternalUserID).Scan(&existingID, &existingUser)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && existingUser != c.UserID {
			return fmt.Errorf("chat identity already linked to another user: %w", core.ErrConflict)
		}
		if err == nil {
			c.ID = existingID
			_, err = d.q.ExecContext(ctx, `UPDATE user_chat_identities SET display_name = ? WHERE id = ? AND user_id = ?`,
				c.DisplayName, existingID, c.UserID)
			return mapErr(err, "chat identity")
		}
		_, err = d.q.ExecContext(ctx, `INSERT INTO user_chat_identities(`+chatIdentityCols+`) VALUES (?,?,?,?,?,?,?)`,
			c.ID, c.UserID, c.Provider, c.WorkspaceID, c.ExternalUserID, c.DisplayName, ts(c.CreatedAt))
		return mapErr(err, "chat identity")
	})
}

func (s *systemStore) ChatIdentitiesForUser(ctx context.Context, userID string) ([]store.ChatIdentity, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+chatIdentityCols+` FROM user_chat_identities WHERE user_id = ? ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.ChatIdentity{}
	for rows.Next() {
		c, err := scanChatIdentity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *systemStore) ChatIdentityByExternal(ctx context.Context, provider, workspaceID, externalUserID string) (*store.ChatIdentity, error) {
	c, err := scanChatIdentity(s.d.q.QueryRowContext(ctx, `SELECT `+chatIdentityCols+` FROM user_chat_identities
		WHERE provider = ? AND workspace_id = ? AND external_user_id = ?`, provider, workspaceID, externalUserID))
	return c, mapErr(err, "chat identity")
}

func (s *systemStore) DeleteChatIdentity(ctx context.Context, userID, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM user_chat_identities WHERE user_id = ? AND id = ?`, userID, id)
	return affected(res, err, "chat identity")
}
