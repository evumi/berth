package memstore

import (
	"context"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Database signing keys, mirroring store/sqlite/dbkeys.go. Rows of deleted services or
// environments are ignored, as the cascade would drop them.

func cpKey(k *store.DatabaseKey) *store.DatabaseKey {
	c := *k
	c.KeyCipher = append([]byte(nil), k.KeyCipher...)
	c.KeyNonce = append([]byte(nil), k.KeyNonce...)
	return &c
}

func (o *orgStore) DatabaseKey(ctx context.Context, serviceID, envID string) (*store.DatabaseKey, error) {
	defer o.lock()()
	if _, err := o.svc(serviceID); err != nil {
		return nil, notFound("database key", serviceID)
	}
	if e, ok := o.s.envs[envID]; !ok || e.OrgID != o.org {
		return nil, notFound("database key", envID)
	}
	k, ok := o.s.dbKeys[serviceID+"|"+envID]
	if !ok || k.OrgID != o.org {
		return nil, notFound("database key", serviceID)
	}
	return cpKey(k), nil
}

func (o *orgStore) PutDatabaseKey(ctx context.Context, k *store.DatabaseKey) error {
	defer o.lock()()
	if k.ServiceID == "" || k.EnvironmentID == "" || k.PublicKey == "" || len(k.KeyCipher) == 0 || len(k.KeyNonce) == 0 {
		return fmt.Errorf("database key: %w", core.ErrInvalid)
	}
	svc, err := o.svc(k.ServiceID)
	if err != nil {
		return err
	}
	e, ok := o.s.envs[k.EnvironmentID]
	if !ok || e.OrgID != o.org || e.ProjectID != svc.ProjectID {
		return notFound("environment", k.EnvironmentID)
	}
	k.OrgID = o.org
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	if o.s.dbKeys == nil {
		o.s.dbKeys = map[string]*store.DatabaseKey{}
	}
	o.s.dbKeys[k.ServiceID+"|"+k.EnvironmentID] = cpKey(k)
	return nil
}
