package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (s *orgStore) CreateScriptWebhook(ctx context.Context, v *core.ScriptWebhook) error {
	return s.tx(ctx, func(t *orgStore) error {
		svc, err := t.Service(ctx, v.ServiceID)
		if err != nil {
			return err
		}
		env, err := t.Environment(ctx, v.EnvironmentID)
		if err != nil {
			return err
		}
		if svc.ProjectID != v.ProjectID || env.ProjectID != v.ProjectID {
			return core.ErrNotFound
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO script_webhooks(id,org_id,project_id,service_id,environment_id,secret_cipher,secret_nonce,created_at) VALUES(?,?,?,?,?,?,?,?)`, v.ID, t.org, v.ProjectID, v.ServiceID, v.EnvironmentID, v.SecretCipher, v.SecretNonce, ts(v.CreatedAt))
		return mapErr(err, "script webhook")
	})
}
func (s *orgStore) ScriptWebhook(ctx context.Context, id string) (*core.ScriptWebhook, error) {
	v := &core.ScriptWebhook{ID: id}
	var at int64
	err := s.d.q.QueryRowContext(ctx, `SELECT project_id,service_id,environment_id,secret_cipher,secret_nonce,created_at FROM script_webhooks WHERE org_id=? AND id=?`, s.org, id).Scan(&v.ProjectID, &v.ServiceID, &v.EnvironmentID, &v.SecretCipher, &v.SecretNonce, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	v.CreatedAt = fromTS(at)
	return v, err
}

// ScriptWebhooks lists metadata only; signing keys never leave the store here.
func (s *orgStore) ScriptWebhooks(ctx context.Context, project string) ([]core.ScriptWebhook, error) {
	if err := s.scriptScope(ctx, project); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT id,service_id,environment_id,created_at FROM script_webhooks WHERE org_id=? AND project_id=? ORDER BY created_at DESC, id`, s.org, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ScriptWebhook{}
	for rows.Next() {
		v := core.ScriptWebhook{ProjectID: project}
		var at int64
		if err = rows.Scan(&v.ID, &v.ServiceID, &v.EnvironmentID, &at); err != nil {
			return nil, err
		}
		v.CreatedAt = fromTS(at)
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *orgStore) DeleteScriptWebhook(ctx context.Context, id string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM script_deliveries WHERE org_id=? AND webhook_id=?`, t.org, id); err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `DELETE FROM script_webhooks WHERE org_id=? AND id=?`, t.org, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return core.ErrNotFound
		}
		return nil
	})
}
func (s *orgStore) ClaimScriptDelivery(ctx context.Context, id, digest string, now time.Time) (fresh bool, err error) {
	err = s.tx(ctx, func(t *orgStore) error {
		if _, err := t.ScriptWebhook(ctx, id); err != nil {
			return err
		}
		// Signatures expire after five minutes; retain replay hashes longer than that.
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM script_deliveries WHERE org_id=? AND at<?`, t.org, ts(now.Add(-24*time.Hour))); err != nil {
			return err
		}
		res, err := t.d.q.ExecContext(ctx, `INSERT OR IGNORE INTO script_deliveries(org_id,webhook_id,digest,at,done) VALUES(?,?,?,?,0)`, t.org, id, digest, ts(now))
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		fresh = n == 1
		if !fresh {
			var done int
			var at int64
			if err = t.d.q.QueryRowContext(ctx, `SELECT done,at FROM script_deliveries WHERE org_id=? AND webhook_id=? AND digest=?`, t.org, id, digest).Scan(&done, &at); err != nil {
				return err
			}
			if done == 0 {
				// A crashed handler must not reserve a signed delivery forever.
				// Admission uses deterministic deployment IDs, so a late retry
				// cannot create a second deployment after an ambiguous commit.
				if at >= ts(now.Add(-2*time.Minute)) {
					return core.ErrConflict
				}
				_, err = t.d.q.ExecContext(ctx, `UPDATE script_deliveries SET at=? WHERE org_id=? AND webhook_id=? AND digest=? AND done=0`, ts(now), t.org, id, digest)
				fresh = err == nil
				return err
			}
		}
		return nil
	})
	return
}
func (s *orgStore) FinishScriptDelivery(ctx context.Context, id, digest string, claimedAt time.Time, ok bool) error {
	if _, err := s.ScriptWebhook(ctx, id); err != nil {
		return err
	}
	var err error
	if ok {
		_, err = s.d.q.ExecContext(ctx, `UPDATE script_deliveries SET done=1 WHERE org_id=? AND webhook_id=? AND digest=? AND at=?`, s.org, id, digest, ts(claimedAt))
	} else {
		_, err = s.d.q.ExecContext(ctx, `DELETE FROM script_deliveries WHERE org_id=? AND webhook_id=? AND digest=? AND done=0 AND at=?`, s.org, id, digest, ts(claimedAt))
	}
	return err
}
