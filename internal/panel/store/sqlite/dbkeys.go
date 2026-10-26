package sqlite

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Database signing keys (libSQL, migration 0012).

func (s *orgStore) DatabaseKey(ctx context.Context, serviceID, envID string) (*store.DatabaseKey, error) {
	var k store.DatabaseKey
	var at int64
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, service_id, environment_id, public_key, key_cipher, key_nonce, created_at
		FROM database_signing_keys WHERE org_id = ? AND service_id = ? AND environment_id = ?`, s.org, serviceID, envID).
		Scan(&k.OrgID, &k.ServiceID, &k.EnvironmentID, &k.PublicKey, &k.KeyCipher, &k.KeyNonce, &at)
	if err != nil {
		return nil, mapErr(err, "database key")
	}
	k.CreatedAt = fromTS(at)
	return &k, nil
}

func (s *orgStore) PutDatabaseKey(ctx context.Context, k *store.DatabaseKey) error {
	if k.ServiceID == "" || k.EnvironmentID == "" || k.PublicKey == "" || len(k.KeyCipher) == 0 || len(k.KeyNonce) == 0 {
		return fmt.Errorf("database key: %w", core.ErrInvalid)
	}
	k.OrgID = s.org
	if k.CreatedAt.IsZero() {
		k.CreatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		svc, err := x.Service(ctx, k.ServiceID)
		if err != nil {
			return err
		}
		env, err := x.Environment(ctx, k.EnvironmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != svc.ProjectID {
			return fmt.Errorf("database key: environment %s: %w", k.EnvironmentID, core.ErrNotFound)
		}
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO database_signing_keys(service_id, environment_id, org_id, public_key, key_cipher,
			key_nonce, created_at) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(service_id, environment_id) DO UPDATE SET public_key=excluded.public_key, key_cipher=excluded.key_cipher,
			key_nonce=excluded.key_nonce, created_at=excluded.created_at
			WHERE database_signing_keys.org_id = excluded.org_id`,
			k.ServiceID, k.EnvironmentID, x.org, k.PublicKey, k.KeyCipher, k.KeyNonce, ts(k.CreatedAt))
		return mapErr(err, "database key")
	})
}
