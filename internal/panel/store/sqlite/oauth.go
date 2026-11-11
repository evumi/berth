package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const oauthGrantCols = `id, user_id, client_id, device_name, resource, scopes, org_ids, high_risk_expires_at, created_at, last_used_at, revoked_at`

func scanOAuthGrant(s scanner) (*store.OAuthGrant, error) {
	var g store.OAuthGrant
	var scopes, orgs string
	var highRisk, created, used, revoked int64
	if err := s.Scan(&g.ID, &g.UserID, &g.ClientID, &g.DeviceName, &g.Resource, &scopes, &orgs, &highRisk, &created, &used, &revoked); err != nil {
		return nil, err
	}
	g.Scopes, g.OrgIDs = strings.Fields(scopes), strings.Fields(orgs)
	g.HighRiskExpiresAt, g.CreatedAt, g.LastUsedAt, g.RevokedAt = fromTS(highRisk), fromTS(created), fromTS(used), fromTS(revoked)
	return &g, nil
}

func (s *systemStore) CreateOAuthGrant(ctx context.Context, g *store.OAuthGrant) error {
	if g.UserID == "" || g.ClientID == "" || len(g.Scopes) == 0 || len(g.OrgIDs) == 0 {
		return fmt.Errorf("oauth grant: %w", core.ErrInvalid)
	}
	switch g.Resource {
	case "cli":
		g.Resource = "" // the general audience has one spelling on disk
	case "", store.OAuthResourceMCP:
	default:
		return fmt.Errorf("oauth grant resource: %w", core.ErrInvalid)
	}
	if g.ID == "" {
		g.ID = ids.New("grt")
	}
	if g.CreatedAt.IsZero() {
		g.CreatedAt = now()
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO oauth_grants(`+oauthGrantCols+`) VALUES (?,?,?,?,?,?,?,?,?,0,0)`,
		g.ID, g.UserID, g.ClientID, g.DeviceName, g.Resource, strings.Join(g.Scopes, " "), strings.Join(g.OrgIDs, " "),
		ts(g.HighRiskExpiresAt), ts(g.CreatedAt))
	return mapErr(err, "oauth grant")
}

func (s *systemStore) OAuthGrant(ctx context.Context, id string) (*store.OAuthGrant, error) {
	g, err := scanOAuthGrant(s.d.q.QueryRowContext(ctx, `SELECT `+oauthGrantCols+` FROM oauth_grants WHERE id = ? AND revoked_at = 0`, id))
	return g, mapErr(err, "oauth grant")
}

func (s *systemStore) OAuthGrants(ctx context.Context, userID string) ([]store.OAuthGrant, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+oauthGrantCols+` FROM oauth_grants WHERE user_id = ? AND revoked_at = 0
		ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, mapErr(err, "oauth grants")
	}
	defer rows.Close()
	out := []store.OAuthGrant{}
	for rows.Next() {
		g, err := scanOAuthGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, rows.Err()
}

func (s *systemStore) RevokeOAuthGrant(ctx context.Context, userID, id string, at time.Time) error {
	return s.d.atomic(ctx, func(d *DB) error {
		res, err := d.q.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at = 0`, ts(at), id, userID)
		if err := affected(res, err, "oauth grant"); err != nil {
			return err
		}
		_, err = d.q.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE grant_id = ?`, id)
		return mapErr(err, "oauth tokens")
	})
}

func (s *systemStore) RevokeUserOAuthGrants(ctx context.Context, userID string, at time.Time) error {
	return revokeUserOAuthGrants(ctx, s.d, userID, at)
}

func revokeUserOAuthGrants(ctx context.Context, d *DB, userID string, at time.Time) error {
	if _, err := d.q.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE grant_id IN (SELECT id FROM oauth_grants WHERE user_id = ?)`, userID); err != nil {
		return mapErr(err, "oauth tokens")
	}
	_, err := d.q.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = ? WHERE user_id = ? AND revoked_at = 0`, ts(at), userID)
	return mapErr(err, "oauth grants")
}

func (s *systemStore) TouchOAuthGrant(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE oauth_grants SET last_used_at = ? WHERE id = ?`, ts(at), id)
	return affected(res, err, "oauth grant")
}

func insertOAuthTokens(ctx context.Context, d *DB, toks []*store.OAuthToken) error {
	for _, t := range toks {
		if len(t.Hash) == 0 || t.GrantID == "" || (t.Kind != store.OAuthAccess && t.Kind != store.OAuthRefresh) || t.ExpiresAt.IsZero() {
			return fmt.Errorf("oauth token: %w", core.ErrInvalid)
		}
		if t.CreatedAt.IsZero() {
			t.CreatedAt = now()
		}
		var live int
		if err := d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_grants WHERE id = ? AND revoked_at = 0`, t.GrantID).Scan(&live); err != nil {
			return mapErr(err, "oauth grant")
		}
		if live == 0 {
			return fmt.Errorf("oauth grant: %w", core.ErrNotFound)
		}
		if _, err := d.q.ExecContext(ctx, `INSERT INTO oauth_tokens(token_hash, grant_id, kind, created_at, expires_at, used_at) VALUES (?,?,?,?,?,0)`,
			t.Hash, t.GrantID, string(t.Kind), ts(t.CreatedAt), ts(t.ExpiresAt)); err != nil {
			return mapErr(err, "oauth token")
		}
	}
	return nil
}

func (s *systemStore) CreateOAuthTokens(ctx context.Context, toks ...*store.OAuthToken) error {
	return s.d.atomic(ctx, func(d *DB) error { return insertOAuthTokens(ctx, d, toks) })
}

func (s *systemStore) OAuthToken(ctx context.Context, hash []byte, at time.Time) (*store.OAuthToken, error) {
	var t store.OAuthToken
	var kind string
	var created, expires, used int64
	err := s.d.q.QueryRowContext(ctx, `SELECT t.token_hash, t.grant_id, t.kind, t.created_at, t.expires_at, t.used_at
		FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id
		WHERE t.token_hash = ? AND t.expires_at > ? AND g.revoked_at = 0`, hash, ts(at)).
		Scan(&t.Hash, &t.GrantID, &kind, &created, &expires, &used)
	if err != nil {
		return nil, mapErr(err, "oauth token")
	}
	t.Kind = store.OAuthTokenKind(kind)
	t.CreatedAt, t.ExpiresAt, t.UsedAt = fromTS(created), fromTS(expires), fromTS(used)
	return &t, nil
}

func (s *systemStore) RotateOAuthRefresh(ctx context.Context, old []byte, at time.Time, next ...*store.OAuthToken) error {
	replay := false
	err := s.d.atomic(ctx, func(d *DB) error {
		var grantID string
		var used int64
		err := d.q.QueryRowContext(ctx, `SELECT grant_id, used_at FROM oauth_tokens WHERE token_hash = ? AND kind = 'refresh' AND expires_at > ?`,
			old, ts(at)).Scan(&grantID, &used)
		if err != nil {
			return mapErr(err, "refresh token")
		}
		if used != 0 {
			// A rotated refresh token came back: one of the two holders is not the user.
			replay = true
			if _, err := d.q.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE grant_id = ?`, grantID); err != nil {
				return mapErr(err, "oauth tokens")
			}
			_, err := d.q.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = ? WHERE id = ? AND revoked_at = 0`, ts(at), grantID)
			return mapErr(err, "oauth grant")
		}
		if _, err := d.q.ExecContext(ctx, `UPDATE oauth_tokens SET used_at = ? WHERE token_hash = ?`, ts(at), old); err != nil {
			return mapErr(err, "refresh token")
		}
		for _, t := range next {
			if t.GrantID != grantID {
				return fmt.Errorf("oauth token of another grant: %w", core.ErrInvalid)
			}
		}
		return insertOAuthTokens(ctx, d, next)
	})
	if err == nil && replay {
		return fmt.Errorf("refresh token reused: %w", core.ErrConflict)
	}
	return err
}

func (s *systemStore) DeleteOAuthToken(ctx context.Context, hash []byte) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE token_hash = ?`, hash)
	return mapErr(err, "oauth token")
}

func (s *systemStore) PurgeOAuthTokens(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE expires_at <= ?`, ts(before))
	if err != nil {
		return 0, mapErr(err, "oauth tokens")
	}
	return res.RowsAffected()
}

func (s *systemStore) CreateOAuthClient(ctx context.Context, c *store.OAuthClient, max int) error {
	if c.ID == "" || len(c.RedirectURIs) == 0 {
		return fmt.Errorf("oauth client: %w", core.ErrInvalid)
	}
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now()
	}
	return s.d.atomic(ctx, func(d *DB) error {
		var n int
		if err := d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_clients`).Scan(&n); err != nil {
			return mapErr(err, "oauth clients")
		}
		if max > 0 && n >= max {
			return fmt.Errorf("oauth clients: %w", core.ErrQuotaExceeded)
		}
		_, err := d.q.ExecContext(ctx, `INSERT INTO oauth_clients(id, name, client_uri, redirect_uris, created_ip, created_at, last_used_at)
			VALUES (?,?,?,?,?,?,0)`, c.ID, c.Name, c.ClientURI, string(uris), c.CreatedIP, ts(c.CreatedAt))
		return mapErr(err, "oauth client")
	})
}

func (s *systemStore) OAuthClient(ctx context.Context, id string) (*store.OAuthClient, error) {
	var c store.OAuthClient
	var uris string
	var created, used int64
	err := s.d.q.QueryRowContext(ctx, `SELECT id, name, client_uri, redirect_uris, created_ip, created_at, last_used_at
		FROM oauth_clients WHERE id = ?`, id).Scan(&c.ID, &c.Name, &c.ClientURI, &uris, &c.CreatedIP, &created, &used)
	if err != nil {
		return nil, mapErr(err, "oauth client")
	}
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return nil, fmt.Errorf("oauth client redirect uris: %w", err)
	}
	c.CreatedAt, c.LastUsedAt = fromTS(created), fromTS(used)
	return &c, nil
}

func (s *systemStore) TouchOAuthClient(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE oauth_clients SET last_used_at = ? WHERE id = ?`, ts(at), id)
	return affected(res, err, "oauth client")
}

func (s *systemStore) PurgeOAuthClients(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM oauth_clients
		WHERE (last_used_at != 0 AND last_used_at < ?) OR (last_used_at = 0 AND created_at < ?)`, ts(before), ts(before))
	if err != nil {
		return 0, mapErr(err, "oauth clients")
	}
	return res.RowsAffected()
}
