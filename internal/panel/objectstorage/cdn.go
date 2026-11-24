package objectstorage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

var _ routing.StorageSource = (*Manager)(nil)

// effectiveCache is the bucket's CDN cache setting, the default when it has none.
func effectiveCache(b *Bucket) core.StorageBucketCache {
	if b.Cache != nil {
		return *b.Cache
	}
	return core.DefaultStorageBucketCache()
}

// BucketCache is the bucket's CDN cache setting as the edge applies it.
func (m *Manager) BucketCache(ctx context.Context, org, project, env, id string) (core.StorageBucketCache, error) {
	b, err := m.ResolveBucket(ctx, org, project, env, id)
	if err != nil {
		return core.StorageBucketCache{}, err
	}
	return effectiveCache(b), nil
}

// SetBucketCache saves the bucket's CDN cache setting. The caller pushes routes: the setting
// is part of the host's generation, so every ingress node drops what it cached for the bucket.
func (m *Manager) SetBucketCache(ctx context.Context, org, project, env, id string, c core.StorageBucketCache) (*Bucket, error) {
	if err := c.Validate(); err != nil {
		return nil, invalid("cache", err.Error())
	}
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		return nil, err
	}
	b.Cache = &c
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return b, nil
}

// publicBucket is the bucket named name of the project when it is public right now (storage
// enabled, its environment still there); nil otherwise. It does not take the project's lock:
// route rendering calls it while a failover, which holds that lock, waits for the render, and
// a single read of the stored document is consistent on its own.
func (m *Manager) publicBucket(ctx context.Context, os store.OrgStore, project, name string) (*Bucket, error) {
	p, err := os.Project(ctx, project)
	if err != nil {
		return nil, err
	}
	if p.Deleting {
		return nil, nil
	}
	d, err := load(ctx, os, project)
	if err != nil || !d.Enabled {
		return nil, err
	}
	for i := range d.Buckets {
		b := &d.Buckets[i]
		if b.Name != name || !b.Public || b.Retired {
			continue
		}
		e, err := os.Environment(ctx, b.EnvironmentID)
		if errors.Is(err, core.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if e.ProjectID != project || e.Status.RemovesData() {
			return nil, nil
		}
		return b, nil
	}
	return nil, nil
}

// StorageHosts lists the bucket domains (by domain id) that are public now, with their CDN
// settings, for the ingress edge. Every domain is resolved through its own org's store, so a
// domain never reaches another org's bucket; one that cannot be resolved is simply absent and
// keeps the panel's proxy (which answers 404 for it).
func (m *Manager) StorageHosts(ctx context.Context, domains []core.Domain) (map[string]core.StorageEdgeHost, error) {
	out := map[string]core.StorageEdgeHost{}
	type key struct{ org, project, bucket string }
	resolved := map[key]*Bucket{}
	for _, d := range domains {
		if d.StorageBucket == "" || d.OrgID == "" || d.ServiceID == "" || d.EnvironmentID == "" {
			continue
		}
		os := m.Store.Org(d.OrgID)
		svc, err := os.Service(ctx, d.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if svc.OrgID != d.OrgID || svc.ID != d.ServiceID || svc.Deleting || svc.Platform != Platform {
			continue
		}
		env, err := os.Environment(ctx, d.EnvironmentID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if env.OrgID != d.OrgID || env.ProjectID != svc.ProjectID || env.Status.RemovesData() {
			continue
		}
		k := key{d.OrgID, svc.ProjectID, d.StorageBucket}
		b, seen := resolved[k]
		if !seen {
			if b, err = m.publicBucket(ctx, os, svc.ProjectID, d.StorageBucket); err != nil {
				if errors.Is(err, core.ErrNotFound) {
					continue
				}
				return nil, err
			}
			resolved[k] = b
		}
		if b == nil {
			continue
		}
		c := effectiveCache(b)
		out[d.ID] = core.StorageEdgeHost{Bucket: b.Name, Cache: c, Generation: generation(d.OrgID, svc.ProjectID, b, c)}
	}
	return out, nil
}

// generation names the bucket's public configuration: what the edge may cache about it
// changes with its visibility, CORS rules (the service answers them per Origin) and cache
// setting. It depends on nothing about the storage service's deployment or members, so
// upgrading or moving them keeps every ingress node's cache.
func generation(org, project string, b *Bucket, c core.StorageBucketCache) string {
	rules := b.CORS
	if rules == nil {
		rules = []CORSRule{} // an unset list and an empty one are the same configuration
	}
	cors, _ := json.Marshal(rules)
	h := sha256.New()
	fmt.Fprintf(h, "berth-storage-host-v1\x00%s\x00%s\x00%s\x00%t\x00%s\x00%s\x00%d/%d/%d", org, project, b.Name, b.Public, cors, c.Mode, c.TTLSeconds, c.SWRSeconds, c.MaxObjectMB)
	return hex.EncodeToString(h.Sum(nil)[:12])
}
