package sqlite

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const wafEventKeyCols = `id, org_id, project_id, environment_id, secret_cipher, secret_nonce, created_by, created_at`

func scanWAFEventKey(s scanner) (store.WAFEventKey, error) {
	var k store.WAFEventKey
	var created int64
	err := s.Scan(&k.ID, &k.OrgID, &k.ProjectID, &k.EnvironmentID, &k.Cipher, &k.Nonce, &k.CreatedBy, &created)
	k.CreatedAt = fromTS(created)
	return k, err
}

func (s *orgStore) WAFEventKeys(ctx context.Context, projectID string) ([]store.WAFEventKey, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+wafEventKeyCols+` FROM waf_event_keys WHERE org_id = ? AND project_id = ? ORDER BY created_at DESC, id DESC`, s.org, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.WAFEventKey{}
	for rows.Next() {
		k, err := scanWAFEventKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *orgStore) CreateWAFEventKey(ctx context.Context, k *store.WAFEventKey) error {
	if k.ID == "" || len(k.Cipher) == 0 {
		return fmt.Errorf("security event key: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, k.EnvironmentID)
		if err != nil {
			return err
		}
		if k.CreatedAt.IsZero() {
			k.CreatedAt = now()
		}
		// Counted in the same statement, so two requests at once cannot both take the last place.
		res, err := t.d.q.ExecContext(ctx, `INSERT INTO waf_event_keys(`+wafEventKeyCols+`)
			SELECT CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT),e.id,?,?,CAST(? AS TEXT),? FROM environments e
			WHERE e.id = ? AND (SELECT COUNT(*) FROM waf_event_keys WHERE org_id = ? AND environment_id = ?) < ?`,
			k.ID, t.org, env.ProjectID, k.Cipher, k.Nonce, k.CreatedBy, ts(k.CreatedAt), env.ID, t.org, env.ID, core.WAFMaxEventKeys)
		if err != nil {
			return mapErr(err, "security event key")
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("the environment has %d security event keys: %w", core.WAFMaxEventKeys, core.ErrConflict)
		}
		k.OrgID, k.ProjectID = t.org, env.ProjectID
		return nil
	})
}

func (s *orgStore) DeleteWAFEventKey(ctx context.Context, projectID, id string) (*store.WAFEventKey, error) {
	var out *store.WAFEventKey
	err := s.tx(ctx, func(t *orgStore) error {
		k, err := scanWAFEventKey(t.d.q.QueryRowContext(ctx, `SELECT `+wafEventKeyCols+` FROM waf_event_keys WHERE org_id = ? AND project_id = ? AND id = ?`, t.org, projectID, id))
		if err != nil {
			return mapErr(err, "security event key")
		}
		out = &k
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM waf_event_keys WHERE org_id = ? AND id = ?`, t.org, id)
		return affected(res, err, "security event key")
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
