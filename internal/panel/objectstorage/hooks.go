package objectstorage

import (
	"context"
	"errors"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// PublicBucket is the anonymous read gateway's authorization check. A domain alone never
// grants access after storage is disabled or its bucket's environment has been removed.
func (m *Manager) PublicBucket(ctx context.Context, org, project, name string) (bool, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os := m.Store.Org(org)
	p, err := os.Project(ctx, project)
	if err != nil {
		return false, err
	}
	if p.Deleting {
		return false, nil
	}
	d, err := load(ctx, os, project)
	if err != nil || !d.Enabled {
		return false, err
	}
	for _, b := range d.Buckets {
		if b.Name != name || !b.Public || b.Retired {
			continue
		}
		e, err := os.Environment(ctx, b.EnvironmentID)
		if errors.Is(err, core.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return e.ProjectID == project && !e.Status.RemovesData(), nil
	}
	return false, nil
}

// ServiceDeleting revokes managed application identities before an application disappears.
// Run retries missed cleanup, for example when the source was offline during deletion.
func (m *Manager) revokeServiceBindings(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error) {
	if svc.Platform == Platform {
		return nil, nil
	}
	p, err := os.Project(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	if p.Deleting {
		return nil, nil
	}
	unlock := m.lock(os.OrgID(), svc.ProjectID)
	defer unlock()
	d, err := load(ctx, os, svc.ProjectID)
	if err != nil || d.ServiceID == "" {
		return nil, err
	}
	if d.ServiceID == svc.ID {
		d.Status = "failed"
		d.Error = "The attached storage service is being deleted."
		return nil, m.save(ctx, os, svc.ProjectID, d)
	}
	var out []string
	var c Client
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.ServiceID != svc.ID || r.Status != "active" {
			continue
		}
		if c == nil {
			c, err = m.primary(ctx, os, d)
			if err != nil {
				return out, err
			}
		}
		key, err := m.open(ctx, os.OrgID(), r.Secret)
		if err != nil {
			return out, err
		}
		if err = c.Revoke(ctx, r.User, r.Policy, key.AccessKey); err != nil {
			return out, upstreamError(err)
		}
		r.Status = "revoked"
		m.revokeMembers(ctx, os, d)
		out = append(out, svc.ID+"/"+r.EnvironmentID+"/BERTH_S3_*")
		if err = m.save(ctx, os, svc.ProjectID, d); err != nil {
			return out, err
		}
	}
	return out, nil
}
