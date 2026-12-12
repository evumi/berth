package memstore

import (
	"context"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (o *orgStore) SetDeploymentStaticBundle(ctx context.Context, id, bundleID, sha256 string, sizeBytes int64, fileCount int, backend core.StaticStorageBackend, storageKey, rulesJSON string) error {
	defer o.lock()()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", id)
	}
	d.StaticBundleID = bundleID
	d.StaticBundleSHA256 = sha256
	d.StaticBundleSize = sizeBytes
	d.StaticFileCount = fileCount
	d.StaticStorageBackend = backend
	d.StaticStorageKey = storageKey
	d.StaticRulesJSON = rulesJSON
	return nil
}

func cloneStaticBundle(b *core.StaticBundle) *core.StaticBundle {
	if b == nil {
		return nil
	}
	c := *b
	if len(b.StorageMetaCipher) > 0 {
		c.StorageMetaCipher = append([]byte(nil), b.StorageMetaCipher...)
	}
	if len(b.StorageMetaNonce) > 0 {
		c.StorageMetaNonce = append([]byte(nil), b.StorageMetaNonce...)
	}
	return &c
}

func (o *orgStore) PutStaticBundle(ctx context.Context, b *core.StaticBundle) error {
	defer o.lock()()
	d, ok := o.s.deployments[b.DeploymentID]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", b.DeploymentID)
	}
	if o.s.staticBundles == nil {
		o.s.staticBundles = map[string]*core.StaticBundle{}
	}
	c := cloneStaticBundle(b)
	c.OrgID = o.org
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	o.s.staticBundles[c.DeploymentID] = c
	return nil
}

func (o *orgStore) StaticBundle(ctx context.Context, deploymentID string) (*core.StaticBundle, error) {
	defer o.lock()()
	b, ok := o.s.staticBundles[deploymentID]
	if !ok || b.OrgID != o.org {
		return nil, notFound("static bundle", deploymentID)
	}
	return cloneStaticBundle(b), nil
}

func (o *orgStore) StaticBundles(ctx context.Context, serviceID, environmentID string) ([]core.StaticBundle, error) {
	defer o.lock()()
	var out []core.StaticBundle
	for _, b := range o.s.staticBundles {
		if b.OrgID != o.org {
			continue
		}
		if serviceID != "" && b.ServiceID != serviceID {
			continue
		}
		if environmentID != "" && b.EnvironmentID != environmentID {
			continue
		}
		out = append(out, *cloneStaticBundle(b))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].DeploymentID > out[j].DeploymentID
	})
	return out, nil
}

func (o *orgStore) DeleteStaticBundle(ctx context.Context, deploymentID string) error {
	defer o.lock()()
	if b, ok := o.s.staticBundles[deploymentID]; ok && b.OrgID == o.org {
		delete(o.s.staticBundles, deploymentID)
	}
	return nil
}

func (o *orgStore) OrgStaticBytes(ctx context.Context) (int64, error) {
	defer o.lock()()
	var total int64
	for _, b := range o.s.staticBundles {
		if b.OrgID == o.org {
			total += b.SizeBytes
		}
	}
	return total, nil
}

func (o *orgStore) OrgStaticStorage(ctx context.Context) (*core.StaticStorageConfig, error) {
	defer o.lock()()
	c, ok := o.s.staticStorage[o.org]
	if !ok {
		return nil, notFound("static storage config", o.org)
	}
	return cp(c), nil
}

func (o *orgStore) PutOrgStaticStorage(ctx context.Context, c *core.StaticStorageConfig) error {
	defer o.lock()()
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	if o.s.staticStorage == nil {
		o.s.staticStorage = map[string]*core.StaticStorageConfig{}
	}
	x := *c
	if x.UpdatedAt.IsZero() {
		x.UpdatedAt = time.Now().UTC()
	}
	o.s.staticStorage[o.org] = &x
	return nil
}

func (o *orgStore) DeleteOrgStaticStorage(ctx context.Context) error {
	defer o.lock()()
	delete(o.s.staticStorage, o.org)
	return nil
}

func (y *system) AllLiveStaticDeployments(ctx context.Context) ([]core.LiveStaticDeployment, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.LiveStaticDeployment
	for _, d := range s.deployments {
		if d.Status != core.DeployLive || d.StaticBundleSHA256 == "" {
			continue
		}
		sv, ok := s.services[d.ServiceID]
		if !ok || sv.OrgID != d.OrgID || sv.Kind != core.ServiceKindStatic || sv.Deleting || sv.Paused {
			continue
		}
		sc := core.DefaultStaticConfig()
		if sv.Static != nil {
			c := *sv.Static
			c.Defaults()
			sc = &c
		}
		bid := d.StaticBundleID
		if bid == "" {
			bid = d.ID
		}
		out = append(out, core.LiveStaticDeployment{
			OrgID:         d.OrgID,
			ServiceID:     d.ServiceID,
			EnvironmentID: d.EnvironmentID,
			DeploymentID:  d.ID,
			BundleID:      bid,
			SHA256:        d.StaticBundleSHA256,
			SizeBytes:     d.StaticBundleSize,
			FileCount:     d.StaticFileCount,
			RulesJSON:     d.StaticRulesJSON,
			Static:        sc,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServiceID != out[j].ServiceID {
			return out[i].ServiceID < out[j].ServiceID
		}
		return out[i].EnvironmentID < out[j].EnvironmentID
	})
	return out, nil
}

func (y *system) StaticBundleByID(ctx context.Context, bundleID string) (*core.StaticBundle, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.staticBundles[bundleID]
	if !ok {
		return nil, notFound("static bundle", bundleID)
	}
	return cloneStaticBundle(b), nil
}

func (y *system) AllStaticBundleIDs(ctx context.Context) ([]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.staticBundles))
	for id := range s.staticBundles {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func (o *orgStore) ExpiredStaticServices(ctx context.Context, now time.Time) ([]string, error) {
	defer o.lock()()
	var out []string
	for _, svc := range o.s.services {
		if _, handled := o.s.staticExpiredAt[svc.ID]; svc.OrgID == o.org && !handled && !svc.Deleting && svc.StaticExpired(now) {
			out = append(out, svc.ID)
		}
	}
	return out, nil
}

func (o *orgStore) MarkStaticExpired(ctx context.Context, id string, deadline time.Time) (bool, error) {
	defer o.lock()()
	svc, ok := o.s.services[id]
	if !ok || svc.OrgID != o.org {
		return false, notFound("service", id)
	}
	if _, handled := o.s.staticExpiredAt[id]; handled || svc.Kind != core.ServiceKindStatic || !svc.Paused || svc.Deleting {
		return false, nil
	}
	o.s.staticExpiredAt[id] = deadline
	return true, nil
}

func (o *orgStore) StaticSites(ctx context.Context, projects []string) (store.StaticInventory, error) {
	var inv store.StaticInventory
	for _, p := range projects {
		services, err := o.Services(ctx, p)
		if err != nil {
			return inv, err
		}
		envs, err := o.Environments(ctx, p)
		if err != nil {
			return inv, err
		}
		targets := map[string]string{}
		for _, env := range envs {
			if env.Kind != core.EnvProduction || env.Status == core.EnvDeleted {
				continue
			}
			inv.Production = append(inv.Production, env)
			for _, svc := range services {
				if svc.Kind == core.ServiceKindStatic && svc.Platform == "" {
					inv.Services = append(inv.Services, svc)
					targets[svc.ID] = env.ID
				}
			}
		}
		for _, d := range o.newestDeployments(p, false) {
			if targets[d.ServiceID] == d.EnvironmentID {
				inv.Latest = append(inv.Latest, d)
			}
		}
		for _, d := range o.newestDeployments(p, true) {
			if targets[d.ServiceID] == d.EnvironmentID {
				inv.Live = append(inv.Live, d)
			}
		}
		domains, err := o.ProjectDomains(ctx, p)
		if err != nil {
			return inv, err
		}
		for _, d := range domains {
			if targets[d.ServiceID] == d.EnvironmentID {
				inv.Domains = append(inv.Domains, d)
			}
		}
	}
	return inv, nil
}
