package objectstorage

import (
	"context"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Ownership is set only by internal resource creation, never by an HTTP input.
func validateOwner(ctx context.Context, os store.OrgStore, project, owner string) error {
	if owner == "" {
		return nil
	}
	s, err := os.Service(ctx, owner)
	if err != nil {
		return err
	}
	if s.ProjectID != project || s.Platform != "" || s.Deleting {
		return core.ErrNotFound
	}
	return nil
}

// ServiceDeleting revokes the departing application's access and releases creator markers.
// Buckets, replicas, and storage compute remain project resources.
func (m *Manager) ServiceDeleting(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error) {
	if svc.Platform == Platform {
		return nil, nil
	}
	p, err := os.Project(ctx, svc.ProjectID)
	if err != nil || p.Deleting {
		return nil, err
	}
	out, _ := m.revokeServiceBindings(ctx, os, svc)
	unlock := m.lock(os.OrgID(), svc.ProjectID)
	defer unlock()
	d, err := load(ctx, os, svc.ProjectID)
	if err != nil {
		return out, err
	}
	if d.ServiceID == "" {
		return out, nil
	}
	if d.OwnerServiceID == svc.ID {
		d.OwnerServiceID = ""
	}
	for i := range d.Buckets {
		if d.Buckets[i].OwnerServiceID == svc.ID {
			d.Buckets[i].OwnerServiceID = ""
		}
	}
	for i := range d.Bindings {
		d.Bindings[i].Locked = false
	}
	return out, m.save(ctx, os, svc.ProjectID, d)
}
