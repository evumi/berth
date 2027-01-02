package memstore

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (o *orgStore) WAFEventKeys(ctx context.Context, projectID string) ([]store.WAFEventKey, error) {
	if _, err := o.Project(ctx, projectID); err != nil {
		return nil, err
	}
	defer o.lock()()
	out := []store.WAFEventKey{}
	for _, k := range slices.Backward(o.s.wafEventKeys) {
		if k.OrgID == o.org && k.ProjectID == projectID {
			out = append(out, k)
		}
	}
	return out, nil
}

func (o *orgStore) CreateWAFEventKey(ctx context.Context, k *store.WAFEventKey) error {
	if k.ID == "" || len(k.Cipher) == 0 {
		return core.ErrInvalid
	}
	env, err := o.Environment(ctx, k.EnvironmentID)
	if err != nil {
		return err
	}
	defer o.lock()()
	n := 0
	for _, x := range o.s.wafEventKeys {
		if x.EnvironmentID == env.ID {
			n++
		}
	}
	if n >= core.WAFMaxEventKeys {
		return fmt.Errorf("the environment has %d security event keys: %w", n, core.ErrConflict)
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	k.OrgID, k.ProjectID = o.org, env.ProjectID
	o.s.wafEventKeys = append(o.s.wafEventKeys, *k)
	return nil
}

func (o *orgStore) DeleteWAFEventKey(_ context.Context, projectID, id string) (*store.WAFEventKey, error) {
	defer o.lock()()
	for i, k := range o.s.wafEventKeys {
		if k.ID == id && k.OrgID == o.org && k.ProjectID == projectID {
			o.s.wafEventKeys = slices.Delete(slices.Clone(o.s.wafEventKeys), i, i+1)
			return &k, nil
		}
	}
	return nil, notFound("security event key", id)
}
