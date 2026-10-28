package objectstorage

import (
	"context"
	"errors"
	"slices"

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

// ServiceDeleting preserves pre-existing storage and destroys resources created for this service.
// The owner marker stays durable until cleanup completes, so a tombstoned service can retry.
func (m *Manager) ServiceDeleting(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error) {
	if svc.Platform == Platform {
		return nil, nil
	}
	// Revoking is best-effort: Run revokes bindings of deleted services later, and a storage
	// source that is down or already gone must not leave the service tombstoned for good.
	out, _ := m.revokeServiceBindings(ctx, os, svc)
	p, err := os.Project(ctx, svc.ProjectID)
	if err != nil || p.Deleting {
		return out, err
	}
	unlock := m.lock(os.OrgID(), p.ID)
	d, err := load(ctx, os, p.ID)
	if err != nil {
		unlock()
		return out, err
	}
	// Stop copy jobs before deleting source data or managed replica data.
	m.mu.Lock()
	busy := false
	for _, r := range d.Replicas {
		owned := d.OwnerServiceID == svc.ID || slices.ContainsFunc(d.Buckets, func(b Bucket) bool { return b.ID == r.SourceBucket && b.OwnerServiceID == svc.ID })
		if !owned {
			continue
		}
		key := os.OrgID() + "/" + p.ID + "/" + r.ID
		if cancel := m.cancels[key]; cancel != nil {
			cancel()
		}
		busy = busy || m.syncing[key]
	}
	m.mu.Unlock()
	if busy {
		unlock()
		return out, core.ErrConflict
	}
	if d.OwnerServiceID == svc.ID && sharedStorage(d, svc.ID) {
		// Other applications created buckets or bindings on it since: only this service's
		// own buckets go, the store stays as unowned storage.
		d.OwnerServiceID = ""
		if err = m.save(ctx, os, p.ID, d); err != nil {
			unlock()
			return out, err
		}
	}
	if d.OwnerServiceID == svc.ID {
		// Persist disabling before releasing the lock; no concurrent operation may add a binding.
		d.Enabled = false
		err = m.saveCapability(ctx, os.OrgID(), p.ID, d)
		unlock()
		if err != nil {
			return out, err
		}
		if m.Teardown == nil {
			return out, unavailable()
		}
		ids := []string{d.ServiceID}
		for _, r := range d.Replicas {
			if r.Mode == "node" && r.ServiceID != "" && !slices.Contains(ids, r.ServiceID) {
				ids = append(ids, r.ServiceID)
			}
		}
		// No project mutex is held while the orchestrator recursively deletes platform services.
		for _, id := range ids {
			if id == "" {
				continue
			}
			if _, err = m.Teardown.DeleteService(ctx, os.OrgID(), id); err != nil && !errors.Is(err, core.ErrNotFound) {
				return out, err
			}
		}
		unlock = m.lock(os.OrgID(), p.ID)
		defer unlock()
		if err = os.DeleteObjectStorage(ctx, p.ID); errors.Is(err, core.ErrNotFound) {
			err = nil
		}
		return out, err
	}
	defer unlock()
	// An application may create buckets on a manually provisioned or attached source.
	// Only explicitly owned buckets are removed; adopting an existing bucket never claims it.
	for _, b := range slices.Clone(d.Buckets) {
		if b.OwnerServiceID != svc.ID {
			continue
		}
		// A source that no longer exists took its buckets and identities with it.
		c, err := m.primary(ctx, os, d)
		gone := errors.Is(err, core.ErrNotFound)
		if err != nil && !gone {
			return out, err
		}
		var names []string
		if !gone {
			if names, err = c.Buckets(ctx); err != nil {
				return out, upstreamError(err)
			}
		}
		if slices.Contains(names, b.Name) {
			if err = purge(ctx, c, b.Name); err != nil {
				return out, err
			}
			if err = c.DeleteBucket(ctx, b.Name); err != nil {
				return out, upstreamError(err)
			}
		}
		// Bindings to a deleted bucket must not inject credentials, including those of other apps.
		for i := range d.Bindings {
			r := &d.Bindings[i]
			if r.Bucket != b.ID || r.Status == "revoked" || gone {
				continue
			}
			key, err := m.open(ctx, os.OrgID(), r.Secret)
			if err != nil {
				return out, err
			}
			if err = c.Revoke(ctx, r.User, r.Policy, key.AccessKey); err != nil {
				return out, upstreamError(err)
			}
			r.Status = "revoked"
			if err = m.save(ctx, os, p.ID, d); err != nil {
				return out, err
			}
		}
		for _, r := range slices.Clone(d.Replicas) {
			if r.SourceBucket != b.ID {
				continue
			}
			if r.Mode == "node" {
				shared := slices.ContainsFunc(d.Replicas, func(x replicaRecord) bool {
					return x.ID != r.ID && x.ServiceID == r.ServiceID && x.Bucket == r.Bucket && x.SourceBucket != b.ID
				})
				// A destination shared with another source keeps its data; only this record goes.
				var names []string
				var target Client
				if !shared {
					if target, err = m.replicaClient(ctx, os, d, r); err != nil && !errors.Is(err, core.ErrNotFound) {
						return out, err
					}
					if target != nil {
						if names, err = target.Buckets(ctx); err != nil {
							return out, upstreamError(err)
						}
					}
				}
				if slices.Contains(names, r.Bucket) {
					if err = purge(ctx, target, r.Bucket); err != nil {
						return out, err
					}
					if err = target.DeleteBucket(ctx, r.Bucket); err != nil {
						return out, upstreamError(err)
					}
				}
			}
			d.Replicas = slices.DeleteFunc(d.Replicas, func(x replicaRecord) bool { return x.ID == r.ID })
			if err = m.save(ctx, os, p.ID, d); err != nil {
				return out, err
			}
		}
		domains, err := os.Domains(ctx, d.ServiceID, b.EnvironmentID)
		if err != nil {
			return out, err
		}
		for _, domain := range domains {
			if domain.StorageBucket == b.ID || domain.StorageBucket == b.Name {
				if err = os.DeleteDomain(ctx, domain.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
					return out, err
				}
			}
		}
		d.Buckets = slices.DeleteFunc(d.Buckets, func(x Bucket) bool { return x.ID == b.ID })
		d.Bindings = slices.DeleteFunc(d.Bindings, func(x bindingRecord) bool { return x.Bucket == b.ID })
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return out, err
		}
	}
	return out, nil
}

// sharedStorage reports whether anything on the store belongs to another application.
func sharedStorage(d *document, owner string) bool {
	return slices.ContainsFunc(d.Buckets, func(b Bucket) bool { return b.OwnerServiceID != owner }) ||
		slices.ContainsFunc(d.Bindings, func(b bindingRecord) bool { return b.ServiceID != owner && b.Status != "revoked" })
}
