package capabilities

import (
	"context"
	"errors"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

// CFQueue is a queue of the environment for the panel's Cloudflare-compatible queue API
// (internal/queues/cfcompat), run through the Valkey's agent as the admin user like the
// management routes, always inside the environment's prefix. Refusals are *cfcompat.Error.
func (m *Manager) CFQueue(ctx context.Context, orgID, projectID, envID, name string) (*cfcompat.Queue, error) {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityQueues)
	var ce *Error
	switch {
	case errors.As(err, &ce) && ce.Code == "capability_disabled":
		return nil, cfcompat.ErrDisabled
	case errors.Is(err, core.ErrNotFound):
		return nil, cfcompat.ErrBadToken // the token's environment is gone
	case err != nil:
		return nil, err
	}
	if isPlatformName(name) {
		return nil, cfcompat.ErrNoQueue
	}
	q, err := m.loadQueue(ctx, sc, name)
	if errors.Is(err, errQueueNotFound) {
		return nil, cfcompat.ErrNoQueue
	}
	if err != nil {
		return nil, err
	}
	ex, err := m.valkey(ctx, sc)
	if err != nil {
		if errors.Is(err, ErrNotReady) || errors.Is(err, core.ErrNotFound) {
			return nil, cfcompat.ErrUnavailable
		}
		m.log().Warn("cloudflare queues: the project's Valkey", "environment", envID, "err", err)
		return nil, cfcompat.ErrUnavailable
	}
	key, err := envsecrets.Key(ctx, m.Box, sc.os, sc.env.ID, store.SecretQueueKey)
	if err != nil {
		return nil, err
	}
	return &cfcompat.Queue{Def: sc.def(q), Exec: ex, Key: key, PerDay: m.queueMessagesPerDay(), Node: "panel",
		AAD: func(id string) queues.AAD { return m.aad(sc, q.Name, id) }}, nil
}
