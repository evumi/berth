package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const apiTokenCols = `id, org_id, project_id, environment_id, name, permissions, prefix, token_hash, created_by, created_at, expires_at,
	last_used_at, revoked_at`

func scanAPIToken(s scanner) (*store.APIToken, error) {
	var t store.APIToken
	var perms string
	var created, expires, used, revoked int64
	if err := s.Scan(&t.ID, &t.OrgID, &t.ProjectID, &t.EnvironmentID, &t.Name, &perms, &t.Prefix, &t.Hash, &t.CreatedBy, &created, &expires,
		&used, &revoked); err != nil {
		return nil, err
	}
	t.Permissions = strings.Fields(perms)
	t.CreatedAt, t.ExpiresAt, t.LastUsedAt, t.RevokedAt = fromTS(created), fromTS(expires), fromTS(used), fromTS(revoked)
	return &t, nil
}

func (s *orgStore) CreateAPIToken(ctx context.Context, t *store.APIToken, max int) error {
	if t.Name == "" || len(t.Hash) == 0 || len(t.Permissions) == 0 {
		return fmt.Errorf("api token: %w", core.ErrInvalid)
	}
	if t.ID == "" {
		t.ID = ids.New("tok")
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		env, err := x.Environment(ctx, t.EnvironmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != t.ProjectID || env.Status == core.EnvDeleted {
			return fmt.Errorf("environment %s: %w", t.EnvironmentID, core.ErrNotFound)
		}
		if max > 0 {
			var n int
			if err := x.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE org_id = ? AND project_id = ? AND revoked_at = 0`,
				x.org, t.ProjectID).Scan(&n); err != nil {
				return mapErr(err, "api tokens")
			}
			if n >= max {
				return fmt.Errorf("at most %d api tokens per project: %w", max, core.ErrQuotaExceeded)
			}
		}
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO api_tokens(`+apiTokenCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,0,0)`,
			t.ID, x.org, t.ProjectID, t.EnvironmentID, t.Name, strings.Join(t.Permissions, " "), t.Prefix, t.Hash, t.CreatedBy,
			ts(t.CreatedAt), ts(t.ExpiresAt))
		if err != nil {
			return mapErr(err, "api token")
		}
		t.OrgID = x.org
		return nil
	})
}

func (s *orgStore) APITokens(ctx context.Context, projectID string) ([]store.APIToken, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+apiTokenCols+` FROM api_tokens WHERE org_id = ? AND project_id = ? AND revoked_at = 0
		ORDER BY created_at DESC, id DESC`, s.org, projectID)
	if err != nil {
		return nil, mapErr(err, "api tokens")
	}
	defer rows.Close()
	out := []store.APIToken{}
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *orgStore) APIToken(ctx context.Context, id string) (*store.APIToken, error) {
	t, err := scanAPIToken(s.d.q.QueryRowContext(ctx, `SELECT `+apiTokenCols+` FROM api_tokens WHERE org_id = ? AND id = ?`, s.org, id))
	return t, mapErr(err, "api token")
}

func (s *orgStore) RevokeAPIToken(ctx context.Context, id string, at time.Time) error {
	if _, err := s.APIToken(ctx, id); err != nil {
		return err
	}
	_, err := s.d.q.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ? WHERE org_id = ? AND id = ? AND revoked_at = 0`, ts(at), s.org, id)
	return mapErr(err, "api token")
}

func (s *orgStore) TouchAPIToken(ctx context.Context, id string, at time.Time) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE org_id = ? AND id = ?`, ts(at), s.org, id)
	return affected(res, err, "api token")
}

func (s *systemStore) APITokenByHash(ctx context.Context, hash []byte) (*store.APIToken, error) {
	t, err := scanAPIToken(s.d.q.QueryRowContext(ctx, `SELECT `+apiTokenCols+` FROM api_tokens WHERE token_hash = ?`, hash))
	return t, mapErr(err, "api token")
}
