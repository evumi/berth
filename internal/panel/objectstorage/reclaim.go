package objectstorage

import (
	"context"
	"errors"
	"slices"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Reclaim destroys a removed preview's object storage, as it does for volumes and config.
// Access is revoked first, then each bucket is emptied and deleted before its record goes.
// Any backend failure returns an error so archival stays pending and the reconciler retries.
// A resumed preview with the same env ID therefore starts with no buckets.
func (m *Manager) Reclaim(ctx context.Context, org, envID string) error {
	os := m.Store.Org(org)
	e, err := removing(ctx, os, envID)
	if err != nil {
		return err
	}
	p, err := os.Project(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	if p.Deleting {
		return nil
	}
	if err = m.detach(ctx, org, os, p, envID); err != nil {
		return err
	}
	return m.destroy(ctx, org, os, p, envID)
}

// Only a removing preview is reclaimed, so production and live previews are never touched.
func removing(ctx context.Context, os store.OrgStore, envID string) (*core.Environment, error) {
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if e.Kind != core.EnvPreview || !e.Status.RemovesData() {
		return nil, core.ErrConflict
	}
	return e, nil
}

// detach revokes identities and anonymous access, then drops the environment's bindings,
// domains and object-storage replica records so no runtime variable is injected again.
// Buckets stay recorded until their objects are gone.
func (m *Manager) detach(ctx context.Context, org string, os store.OrgStore, p *core.Project, envID string) error {
	unlock := m.lock(org, p.ID)
	defer unlock()
	if _, err := removing(ctx, os, envID); err != nil {
		return err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil || d.ServiceID == "" {
		return err
	}
	var c Client
	backend := func() (Client, error) {
		if c == nil {
			var err error
			if c, err = m.primary(ctx, os, d); err != nil {
				return nil, err
			}
		}
		return c, nil
	}
	for i := range d.Bindings {
		b := &d.Bindings[i]
		if b.EnvironmentID != envID || b.Status == "revoked" {
			continue
		}
		cl, err := backend()
		if err != nil {
			return err
		}
		key, err := m.open(ctx, org, b.Secret)
		if err != nil {
			return err
		}
		if err = cl.Revoke(ctx, b.User, b.Policy, key.AccessKey); err != nil {
			return upstreamError(err)
		}
		b.Status = "revoked"
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return err
		}
	}
	for i := range d.Buckets {
		b := &d.Buckets[i]
		if b.EnvironmentID != envID || !b.Public {
			continue
		}
		cl, err := backend()
		if err != nil {
			return err
		}
		settings := b.BucketSettings
		settings.Public = false
		if err = cl.Settings(ctx, b.Name, settings); err != nil {
			return upstreamError(err)
		}
		b.Public = false
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return err
		}
	}
	m.mu.Lock()
	for _, r := range d.Replicas {
		if cancel := m.cancels[org+"/"+p.ID+"/"+r.ID]; r.EnvironmentID == envID && cancel != nil {
			cancel()
		}
	}
	m.mu.Unlock()
	domains, err := os.Domains(ctx, d.ServiceID, envID)
	if err != nil {
		return err
	}
	for _, dom := range domains {
		if dom.StorageEndpoint || dom.StorageBucket != "" {
			if err = os.DeleteDomain(ctx, dom.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
		}
	}
	before := len(d.Bindings) + len(d.Replicas)
	d.Bindings = slices.DeleteFunc(d.Bindings, func(b bindingRecord) bool { return b.EnvironmentID == envID })
	d.Replicas = slices.DeleteFunc(d.Replicas, func(r replicaRecord) bool { return r.EnvironmentID == envID && r.Mode != "node" })
	if len(d.Bindings)+len(d.Replicas) == before {
		return nil
	}
	return m.save(ctx, os, p.ID, d)
}

// destroy empties and deletes the environment's buckets and node replica copies. Backend work
// runs outside the project lock so a large purge does not stall production storage; each
// finished bucket is then forgotten under the lock, so a retry resumes where it stopped.
func (m *Manager) destroy(ctx context.Context, org string, os store.OrgStore, p *core.Project, envID string) error {
	unlock := m.lock(org, p.ID)
	d, err := load(ctx, os, p.ID)
	unlock()
	if err != nil || d.ServiceID == "" {
		return err
	}
	var buckets []Bucket
	for _, b := range d.Buckets {
		if b.EnvironmentID == envID {
			buckets = append(buckets, b)
		}
	}
	if len(buckets) > 0 {
		c, err := m.primary(ctx, os, d)
		if err != nil {
			return err
		}
		names, err := c.Buckets(ctx)
		if err != nil {
			return upstreamError(err)
		}
		for _, b := range buckets {
			if slices.Contains(names, b.Name) {
				if err = purge(ctx, c, b.Name); err != nil {
					return err
				}
				if err = c.DeleteBucket(ctx, b.Name); err != nil {
					return upstreamError(err)
				}
			}
			if err = m.edit(ctx, org, os, p, envID, func(d *document) {
				d.Buckets = slices.DeleteFunc(d.Buckets, func(x Bucket) bool { return x.ID == b.ID })
			}); err != nil {
				return err
			}
		}
	}
	return m.destroyReplicas(ctx, org, os, p, envID, d)
}

// A node replica's destination bucket can be shared by other environments on the same replica
// process. Such data belongs to them, so it is kept and the record marked retained instead.
func (m *Manager) destroyReplicas(ctx context.Context, org string, os store.OrgStore, p *core.Project, envID string, d *document) error {
	for _, r := range d.Replicas {
		if r.EnvironmentID != envID || r.Mode != "node" {
			continue
		}
		shared := slices.ContainsFunc(d.Replicas, func(o replicaRecord) bool {
			return o.EnvironmentID != envID && o.ServiceID == r.ServiceID && o.Bucket == r.Bucket
		})
		if shared {
			if r.Retired {
				continue
			}
			if err := m.edit(ctx, org, os, p, envID, func(d *document) {
				for i := range d.Replicas {
					if d.Replicas[i].ID == r.ID {
						d.Replicas[i].Retired = true
						d.Replicas[i].Pending = false
						d.Replicas[i].Status = "retained"
					}
				}
			}); err != nil {
				return err
			}
			continue
		}
		c, err := m.replicaClient(ctx, os, d, r)
		if err != nil {
			return err
		}
		names, err := c.Buckets(ctx)
		if err != nil {
			return upstreamError(err)
		}
		if slices.Contains(names, r.Bucket) {
			if err = purge(ctx, c, r.Bucket); err != nil {
				return err
			}
			if err = c.DeleteBucket(ctx, r.Bucket); err != nil {
				return upstreamError(err)
			}
		}
		if err = m.edit(ctx, org, os, p, envID, func(d *document) {
			d.Replicas = slices.DeleteFunc(d.Replicas, func(x replicaRecord) bool { return x.ID == r.ID })
		}); err != nil {
			return err
		}
	}
	return nil
}

// purge deletes every object in a bucket, following listing pages until none remain.
func purge(ctx context.Context, c Client, bucket string) error {
	cursor := ""
	for {
		page, err := c.List(ctx, bucket, "", cursor, 1000, true)
		if err != nil {
			return upstreamError(err)
		}
		for _, o := range page.Items {
			if err = c.Delete(ctx, bucket, o.Key); err != nil {
				return upstreamError(err)
			}
		}
		if page.Next == "" {
			return nil
		}
		cursor = page.Next
	}
}

// edit applies a change to the current record under the project lock, so unlocked backend
// work never writes a stale document back over newer records.
func (m *Manager) edit(ctx context.Context, org string, os store.OrgStore, p *core.Project, envID string, change func(*document)) error {
	unlock := m.lock(org, p.ID)
	defer unlock()
	if _, err := removing(ctx, os, envID); err != nil {
		return err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return err
	}
	change(d)
	return m.save(ctx, os, p.ID, d)
}
