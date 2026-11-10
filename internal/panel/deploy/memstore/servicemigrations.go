package memstore

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"github.com/evumi/berth/internal/core"
)

func cpMigration(m *core.ServiceMigration) core.ServiceMigration {
	c := *m
	c.Volumes = append([]string{}, m.Volumes...)
	return c
}

func (o *orgStore) CreateServiceMigration(ctx context.Context, m *core.ServiceMigration) error {
	defer o.lock()()
	svc, ok := o.s.services[m.ServiceID]
	env, ok2 := o.s.envs[m.EnvironmentID]
	if !ok || !ok2 || svc.OrgID != o.org || env.OrgID != o.org {
		return notFound("service", m.ServiceID)
	}
	for _, x := range o.s.migrations {
		if x.ID == m.ID || (m.State == core.MigrationMoving && x.State == core.MigrationMoving && x.ServiceID == m.ServiceID && x.EnvironmentID == m.EnvironmentID) {
			return fmt.Errorf("service migration: %w", core.ErrConflict)
		}
	}
	m.OrgID = o.org
	o.s.migrations = append(o.s.migrations, cpMigration(m))
	return nil
}

func (o *orgStore) UpdateServiceMigration(ctx context.Context, m *core.ServiceMigration) error {
	defer o.lock()()
	for i, x := range o.s.migrations {
		if x.ID == m.ID && x.OrgID == o.org {
			c := cpMigration(m)
			// As in sqlite: only the progress columns are written.
			c.OrgID, c.ServiceID, c.EnvironmentID, c.FromNodeID, c.ToNodeID, c.CreatedBy, c.CreatedAt, c.Dormant = x.OrgID, x.ServiceID, x.EnvironmentID, x.FromNodeID, x.ToNodeID, x.CreatedBy, x.CreatedAt, x.Dormant
			o.s.migrations[i] = c
			return nil
		}
	}
	return notFound("service migration", m.ID)
}

func (o *orgStore) ServiceMigrations(ctx context.Context, serviceID string, limit int) ([]core.ServiceMigration, error) {
	defer o.lock()()
	if limit <= 0 {
		limit = 20
	}
	out := []core.ServiceMigration{}
	for _, x := range o.s.migrations {
		if x.OrgID == o.org && x.ServiceID == serviceID {
			out = append(out, cpMigration(&x))
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].CreatedAt.After(out[b].CreatedAt) })
	return out[:min(len(out), limit)], nil
}

func (y *system) PendingServiceMigrations(ctx context.Context) ([]core.ServiceMigration, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []core.ServiceMigration{}
	for _, x := range s.migrations {
		if x.State == core.MigrationMoving || (x.State == core.MigrationDone && x.SourceRemovedAt.IsZero() && !x.SourceCleanupAt.IsZero()) {
			out = append(out, cpMigration(&x))
		}
	}
	slices.SortStableFunc(out, func(a, b core.ServiceMigration) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}
