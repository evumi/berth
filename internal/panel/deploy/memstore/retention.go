package memstore

import (
	"context"
	"slices"
	"sort"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// newestFirst orders by CreatedAt, then id (the fake has no insertion order).
func newestFirst(a, b *core.Deployment) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

func prunable(s *Store, d *core.Deployment) bool {
	if !d.Status.Terminal() || d.Status == core.DeployLive || d.LogsPruned {
		return false
	}
	for _, i := range s.instances { // a partially rolled out failed deployment still serves
		if i.OrgID == d.OrgID && i.DeploymentID == d.ID && i.State == core.InstanceHealthy && i.Weight > 0 {
			return false
		}
	}
	return true
}

func (o *orgStore) DeploymentPage(ctx context.Context, serviceID string, f store.DeploymentFilter) ([]core.Deployment, error) {
	defer o.lock()()
	var all []*core.Deployment
	for _, d := range o.s.deployments {
		if d.OrgID != o.org || d.ServiceID != serviceID || (f.EnvironmentID != "" && d.EnvironmentID != f.EnvironmentID) {
			continue
		}
		if len(f.Statuses) > 0 && !slices.Contains(f.Statuses, d.Status) {
			continue
		}
		if !f.Before.At.IsZero() {
			if f.Before.ID == "" {
				if !d.CreatedAt.Before(f.Before.At) {
					continue
				}
			} else if !newestFirst(&core.Deployment{CreatedAt: f.Before.At, ID: f.Before.ID}, d) {
				continue
			}
		}
		all = append(all, d)
	}
	sort.Slice(all, func(a, b int) bool { return newestFirst(all[a], all[b]) })
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	out := []core.Deployment{}
	for _, d := range all {
		if len(out) == limit {
			break
		}
		out = append(out, view(d))
	}
	return out, nil
}

func (o *orgStore) PruneDeployLogs(ctx context.Context, serviceID, envID string, r store.DeployLogRetention) (int, error) {
	defer o.lock()()
	var all []*core.Deployment
	for _, d := range o.s.deployments {
		if d.OrgID == o.org && d.ServiceID == serviceID && d.EnvironmentID == envID {
			all = append(all, d)
		}
	}
	sort.Slice(all, func(a, b int) bool { return newestFirst(all[a], all[b]) })
	n := 0
	for i, d := range all {
		if !prunable(o.s, d) || (i < r.Keep && !d.CreatedAt.Before(r.Since)) {
			continue
		}
		d.LogsPruned = true
		delete(o.s.events, d.ID)
		delete(o.s.buildLogs, d.ID)
		n++
	}
	return n, nil
}

func (y *system) DeployLogScopes(ctx context.Context, r store.DeployLogRetention) ([]store.DeployScope, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	groups := map[store.DeployScope][]*core.Deployment{}
	for _, d := range s.deployments {
		sc := store.DeployScope{OrgID: d.OrgID, ServiceID: d.ServiceID, EnvironmentID: d.EnvironmentID}
		groups[sc] = append(groups[sc], d)
	}
	var out []store.DeployScope
	for sc, all := range groups {
		sort.Slice(all, func(a, b int) bool { return newestFirst(all[a], all[b]) })
		for i, d := range all {
			if prunable(s, d) && (i >= r.Keep || d.CreatedAt.Before(r.Since)) {
				out = append(out, sc)
				break
			}
		}
	}
	sort.Slice(out, func(a, b int) bool {
		x, z := out[a], out[b]
		return x.OrgID+"|"+x.ServiceID+"|"+x.EnvironmentID < z.OrgID+"|"+z.ServiceID+"|"+z.EnvironmentID
	})
	return out, nil
}
