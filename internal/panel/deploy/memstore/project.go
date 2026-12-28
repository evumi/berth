package memstore

import (
	"context"
	"sort"

	"github.com/evumi/berth/internal/core"
)

// inProject reports whether serviceID is a service of the org's project. The caller holds the lock.
func (o *orgStore) inProject(serviceID, projectID string) bool {
	sv, ok := o.s.services[serviceID]
	return ok && sv.OrgID == o.org && sv.ProjectID == projectID
}

func (o *orgStore) ProjectLatestDeployments(ctx context.Context, projectID string) ([]core.Deployment, error) {
	return o.newestDeployments(projectID, false), nil
}

func (o *orgStore) ProjectLiveDeployments(ctx context.Context, projectID string) ([]core.Deployment, error) {
	return o.newestDeployments(projectID, true), nil
}

func (o *orgStore) OrgLatestDeployments(ctx context.Context) ([]core.Deployment, error) {
	return o.newestDeployments("", false), nil
}

func (o *orgStore) OrgLiveDeployments(ctx context.Context) ([]core.Deployment, error) {
	return o.newestDeployments("", true), nil
}

func (o *orgStore) newestDeployments(projectID string, live bool) []core.Deployment {
	defer o.lock()()
	best := map[[2]string]*core.Deployment{}
	for _, d := range o.s.deployments {
		if d.OrgID != o.org || (projectID != "" && !o.inProject(d.ServiceID, projectID)) || (live && d.Status != core.DeployLive) {
			continue
		}
		k := [2]string{d.ServiceID, d.EnvironmentID}
		if b := best[k]; b == nil || d.CreatedAt.After(b.CreatedAt) || (d.CreatedAt.Equal(b.CreatedAt) && d.ID > b.ID) {
			best[k] = d
		}
	}
	out := make([]core.Deployment, 0, len(best))
	for _, d := range best {
		out = append(out, view(d))
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].ServiceID != out[b].ServiceID {
			return out[a].ServiceID < out[b].ServiceID
		}
		return out[a].EnvironmentID < out[b].EnvironmentID
	})
	return out
}

func (o *orgStore) ProjectServiceInstances(ctx context.Context, projectID string) ([]core.Instance, error) {
	defer o.lock()()
	var out []core.Instance
	for _, i := range o.s.instances {
		if i.OrgID == o.org && o.inProject(i.ServiceID, projectID) && active(i) {
			out = append(out, *i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

// ProjectDomains sorts as Domains does (by hostname).
func (o *orgStore) ProjectDomains(ctx context.Context, projectID string) ([]core.Domain, error) {
	defer o.lock()()
	var out []core.Domain
	for _, d := range o.s.domains {
		if d.OrgID == o.org && o.inProject(d.ServiceID, projectID) {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Hostname < out[b].Hostname })
	return out, nil
}

func (y *system) LiveInstance(ctx context.Context, id string) (*core.Instance, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i, ok := s.instances[id]; ok && active(i) {
		c := *i
		return &c, nil
	}
	return nil, notFound("instance", id)
}
