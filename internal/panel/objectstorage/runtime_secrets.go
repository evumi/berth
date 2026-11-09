package objectstorage

import (
	"context"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// RuntimeSecrets resolves storage bindings before deployment configuration is validated.
// Build resolution stays on Box, so runtime storage credentials never become build secrets.
type RuntimeSecrets struct {
	*secrets.Box
	Storage *Manager
}

func (r RuntimeSecrets) Resolve(ctx context.Context, scoped store.OrgStore, environmentID, serviceID string) (map[string]string, []string, error) {
	values, redact, err := r.Box.Resolve(ctx, scoped, environmentID, serviceID)
	if err != nil || r.Storage == nil || serviceID == "" {
		return values, redact, err
	}
	prepared, err := r.Storage.PrepareRun(ctx, &agentpb.RunContainer{
		Labels: map[string]string{"berth.org": scoped.OrgID(), "berth.service": serviceID, "berth.env": environmentID},
		Env:    values, Redact: redact,
	})
	if err != nil {
		return nil, nil, err
	}
	if prepared == nil {
		return values, redact, nil
	}
	return prepared.Env, prepared.Redact, nil
}
