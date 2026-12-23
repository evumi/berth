package objectstorage

import (
	"context"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// ResetPreviewData empties only the shared preview's source buckets. Buckets, bindings,
// policies and replica destinations remain; external copies are never implicitly destroyed.
func (m *Manager) ResetPreviewData(ctx context.Context, org, project string) error {
	defer m.lock(org, project)()
	os, _, env, err := m.scope(ctx, org, project, "preview")
	if err != nil {
		return err
	}
	d, err := load(ctx, os, project)
	if err != nil {
		return err
	}
	m.mu.Lock()
	busy := false
	for key, running := range m.syncing {
		// A standby copy runs for the whole instance and may take long; push replication
		// carries the purge's deletes to the standby anyway.
		if running && strings.HasPrefix(key, org+"/"+project+"/") && !strings.Contains(key, "/standby/") {
			busy = true
		}
	}
	if !busy {
		for _, u := range m.uploads {
			if u.org == org && u.project == project && u.envID == env.ID {
				busy = true
				break
			}
		}
	}
	m.mu.Unlock()
	if busy {
		return core.ErrConflict
	}
	c, err := m.primary(ctx, os, d)
	if err != nil {
		return err
	}
	for _, b := range d.Buckets {
		if b.EnvironmentID == env.ID {
			if err := purge(ctx, c, b.Name); err != nil {
				return err
			}
		}
	}
	return nil
}
