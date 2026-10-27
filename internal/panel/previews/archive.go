package previews

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// archive retains the environment identity, variables, config, domains and PR link. Only
// runtime data is discarded. Archiving is durable: an offline node keeps it in that state
// until every queued removal is acknowledged, so resume never reuses an uncleared volume.
func (m *Manager) archive(ctx context.Context, orgID, envID string, idleBefore time.Time) error {
	os := m.d.Store.Org(orgID)
	env, err := m.previewEnv(ctx, os, envID)
	if err != nil {
		return err
	}
	unlock := m.lockLifecycle(env.ProjectID)
	defer unlock()
	env, err = m.previewEnv(ctx, os, envID)
	if err != nil {
		return err
	}
	if env.Status == core.EnvArchived {
		return nil
	}
	if env.Status == core.EnvDeleted {
		return ErrState
	}
	mark := func(ctx context.Context) error {
		return m.d.Store.Tx(ctx, func(st store.Store) error {
			tos := st.Org(orgID)
			cur, err := tos.Environment(ctx, envID)
			if err != nil {
				return err
			}
			if cur.Status == core.EnvArchiving {
				return nil
			}
			if cur.Status.RemovesData() || idleBefore.IsZero() || cur.LastActive.After(idleBefore) || cur.CreatedAt.After(idleBefore) {
				return core.ErrConflict
			}
			svcs, err := tos.Services(ctx, cur.ProjectID)
			if err != nil {
				return err
			}
			for _, svc := range svcs {
				ds, err := tos.Deployments(ctx, svc.ID, envID, 1)
				if err != nil {
					return err
				}
				if len(ds) > 0 && (!ds[0].Status.Terminal() || ds[0].CreatedAt.After(idleBefore)) {
					return core.ErrConflict
				}
			}
			return tos.UpdateEnvironmentStatus(ctx, envID, cur.Status, core.EnvArchiving, cur.HeadSHA, time.Time{})
		})
	}
	if m.d.Stopper != nil {
		if err := m.d.Stopper.TeardownEnvironment(ctx, orgID, envID, mark); err != nil {
			return err
		}
	} else if err := mark(ctx); err != nil {
		return err
	}
	m.routesChanged(ctx)
	if cleaner, ok := m.d.Config.(interface {
		Reclaim(context.Context, string, string) error
	}); ok {
		if err := cleaner.Reclaim(ctx, orgID, envID); err != nil {
			return err
		}
	}
	removals, err := m.d.Store.System().Removals(ctx, "")
	if err != nil {
		return err
	}
	for _, r := range removals {
		if r.OrgID == orgID && r.EnvironmentID == envID {
			return nil
		}
	}
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return err
	}
	for _, svc := range svcs {
		live, err := os.ServiceInstances(ctx, svc.ID, envID)
		if err != nil {
			return err
		}
		for _, i := range live {
			if i.State == core.InstanceHealthy || i.State == core.InstanceStarting || i.State == core.InstanceDraining {
				return nil
			}
		}
	}
	if err := os.UpdateEnvironmentStatus(ctx, envID, core.EnvArchiving, core.EnvArchived, "", time.Time{}); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil
		} // a PR close took precedence
		return fmt.Errorf("finish preview cleanup: %w", err)
	}
	m.routesChanged(ctx)
	m.notify(orgID, envID)
	return nil
}
