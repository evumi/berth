package memstore

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (o *orgStore) WAFGatewayKeys(ctx context.Context, projectID string) ([]store.WAFGatewayKey, error) {
	if _, err := o.Project(ctx, projectID); err != nil {
		return nil, err
	}
	defer o.lock()()
	out := []store.WAFGatewayKey{}
	for _, k := range slices.Backward(o.s.wafGatewayKeys) {
		if k.OrgID == o.org && k.ProjectID == projectID {
			out = append(out, k)
		}
	}
	return out, nil
}

func (o *orgStore) CreateWAFGatewayKey(ctx context.Context, k *store.WAFGatewayKey) error {
	if k.ID == "" || len(k.Cipher) == 0 {
		return core.ErrInvalid
	}
	env, err := o.Environment(ctx, k.EnvironmentID)
	if err != nil {
		return err
	}
	svc, err := o.Service(ctx, k.ServiceID)
	if err != nil {
		return err
	}
	if svc.ProjectID != env.ProjectID {
		return notFound("service", k.ServiceID)
	}
	defer o.lock()()
	n := 0
	for _, x := range o.s.wafGatewayKeys {
		if x.EnvironmentID == env.ID && x.ServiceID == svc.ID {
			n++
		}
	}
	if n >= core.WAFMaxGatewayKeys {
		return fmt.Errorf("the service has %d gateway keys in this environment: %w", n, core.ErrConflict)
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	k.OrgID, k.ProjectID = o.org, env.ProjectID
	o.s.wafGatewayKeys = append(o.s.wafGatewayKeys, *k)
	return nil
}

func (o *orgStore) DeleteWAFGatewayKey(_ context.Context, projectID, id string) (*store.WAFGatewayKey, error) {
	defer o.lock()()
	for i, k := range o.s.wafGatewayKeys {
		if k.ID == id && k.OrgID == o.org && k.ProjectID == projectID {
			o.s.wafGatewayKeys = slices.Delete(slices.Clone(o.s.wafGatewayKeys), i, i+1)
			return &k, nil
		}
	}
	return nil, notFound("gateway key", id)
}
