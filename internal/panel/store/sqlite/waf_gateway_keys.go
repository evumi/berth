package sqlite

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const wafGatewayKeyCols = `id, org_id, project_id, environment_id, service_id, secret_cipher, secret_nonce, created_by, created_at`

func scanWAFGatewayKey(s scanner) (store.WAFGatewayKey, error) {
	var k store.WAFGatewayKey
	var created int64
	err := s.Scan(&k.ID, &k.OrgID, &k.ProjectID, &k.EnvironmentID, &k.ServiceID, &k.Cipher, &k.Nonce, &k.CreatedBy, &created)
	k.CreatedAt = fromTS(created)
	return k, err
}

func (s *orgStore) WAFGatewayKeys(ctx context.Context, projectID string) ([]store.WAFGatewayKey, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+wafGatewayKeyCols+` FROM waf_gateway_keys WHERE org_id = ? AND project_id = ? ORDER BY created_at DESC, id DESC`, s.org, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.WAFGatewayKey{}
	for rows.Next() {
		k, err := scanWAFGatewayKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *orgStore) CreateWAFGatewayKey(ctx context.Context, k *store.WAFGatewayKey) error {
	if k.ID == "" || len(k.Cipher) == 0 {
		return fmt.Errorf("gateway key: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, k.EnvironmentID)
		if err != nil {
			return err
		}
		svc, err := t.Service(ctx, k.ServiceID)
		if err != nil {
			return err
		}
		if svc.ProjectID != env.ProjectID {
			return fmt.Errorf("service: %w", core.ErrNotFound)
		}
		if k.CreatedAt.IsZero() {
			k.CreatedAt = now()
		}
		// Counted in the same statement, so two requests at once cannot both take the last place.
		res, err := t.d.q.ExecContext(ctx, `INSERT INTO waf_gateway_keys(`+wafGatewayKeyCols+`)
			SELECT CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT),e.id,CAST(? AS TEXT),?,?,CAST(? AS TEXT),? FROM environments e
			WHERE e.id = ? AND (SELECT COUNT(*) FROM waf_gateway_keys WHERE org_id = ? AND environment_id = ? AND service_id = ?) < ?`,
			k.ID, t.org, env.ProjectID, svc.ID, k.Cipher, k.Nonce, k.CreatedBy, ts(k.CreatedAt), env.ID, t.org, env.ID, svc.ID, core.WAFMaxGatewayKeys)
		if err != nil {
			return mapErr(err, "gateway key")
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("the service has %d gateway keys in this environment: %w", core.WAFMaxGatewayKeys, core.ErrConflict)
		}
		k.OrgID, k.ProjectID = t.org, env.ProjectID
		return nil
	})
}

func (s *orgStore) DeleteWAFGatewayKey(ctx context.Context, projectID, id string) (*store.WAFGatewayKey, error) {
	var out *store.WAFGatewayKey
	err := s.tx(ctx, func(t *orgStore) error {
		k, err := scanWAFGatewayKey(t.d.q.QueryRowContext(ctx, `SELECT `+wafGatewayKeyCols+` FROM waf_gateway_keys WHERE org_id = ? AND project_id = ? AND id = ?`, t.org, projectID, id))
		if err != nil {
			return mapErr(err, "gateway key")
		}
		out = &k
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM waf_gateway_keys WHERE org_id = ? AND id = ?`, t.org, id)
		return affected(res, err, "gateway key")
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
