package objectstorage

import (
	"context"
	"errors"

	"github.com/evumi/berth/internal/core"
)

// Reclaim is called before a preview archive completes. Object data is retained privately,
// but its bucket names/records and identities cannot be reused when the same env ID resumes.
// Returning an error leaves archival pending so an offline source cannot retain live keys.
func (m *Manager) Reclaim(ctx context.Context, org, envID string) error {
	os := m.Store.Org(org)
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	unlock := m.lock(org, e.ProjectID)
	defer unlock()
	e, err = os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	if e.Kind != core.EnvPreview || !e.Status.RemovesData() {
		return core.ErrConflict
	}
	p, err := os.Project(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	if p.Deleting {
		return nil
	}
	d, err := load(ctx, os, p.ID)
	if err != nil || d.ServiceID == "" {
		return err
	}
	var c Client
	client := func() (Client, error) {
		if c == nil {
			var err error
			c, err = m.primary(ctx, os, d)
			if err != nil {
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
		c, err := client()
		if err != nil {
			return err
		}
		key, err := m.open(ctx, org, b.Secret)
		if err != nil {
			return err
		}
		if err = c.Revoke(ctx, b.User, b.Policy, key.AccessKey); err != nil {
			return upstreamError(err)
		}
		b.Status = "revoked"
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return err
		}
	}
	for i := range d.Buckets {
		b := &d.Buckets[i]
		if b.EnvironmentID != envID || b.Retired {
			continue
		}
		if b.Public {
			c, err := client()
			if err != nil {
				return err
			}
			settings := b.BucketSettings
			settings.Public = false
			if err = c.Settings(ctx, b.Name, settings); err != nil {
				return upstreamError(err)
			}
			b.Public = false
		}
		b.Retired = true
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return err
		}
	}
	for i := range d.Replicas {
		r := &d.Replicas[i]
		if r.EnvironmentID != envID || r.Retired {
			continue
		}
		m.mu.Lock()
		if cancel := m.cancels[org+"/"+p.ID+"/"+r.ID]; cancel != nil {
			cancel()
		}
		m.mu.Unlock()
		r.Retired = true
		r.Pending = false
		r.Status = "retained"
	}
	if err = m.save(ctx, os, p.ID, d); errors.Is(err, core.ErrNotFound) {
		return nil
	} else {
		return err
	}
}
