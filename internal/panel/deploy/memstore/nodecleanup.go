package memstore

import (
	"context"
	"sort"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (y *system) RetainedImages(ctx context.Context, keep int) ([]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	serving := map[string]bool{}
	for _, i := range s.instances {
		if i.State == core.InstanceStarting || i.State == core.InstanceHealthy || i.State == core.InstanceDraining {
			serving[i.OrgID+"|"+i.DeploymentID] = true
		}
	}
	superseded := map[store.DeployScope][]*core.Deployment{}
	set := map[string]bool{}
	for _, d := range s.deployments {
		if d.Image == "" {
			continue
		}
		switch {
		case !d.Status.Terminal(), d.Status == core.DeployLive, serving[d.OrgID+"|"+d.ID]:
			set[d.Image] = true
		case d.Status == core.DeploySuperseded:
			sc := store.DeployScope{OrgID: d.OrgID, ServiceID: d.ServiceID, EnvironmentID: d.EnvironmentID}
			superseded[sc] = append(superseded[sc], d)
		}
	}
	for _, all := range superseded {
		sort.Slice(all, func(a, b int) bool { return newestFirst(all[a], all[b]) })
		for i := 0; i < len(all) && i < keep; i++ {
			set[all[i].Image] = true
		}
	}
	out := make([]string, 0, len(set))
	for img := range set {
		out = append(out, img)
	}
	sort.Strings(out)
	return out, nil
}

func (y *system) VolumeScopes(ctx context.Context) ([]store.DeployScope, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.DeployScope
	for _, sv := range s.services {
		if sv.Deleting {
			continue
		}
		for _, e := range s.envs {
			if e.OrgID == sv.OrgID && e.ProjectID == sv.ProjectID && !e.Status.RemovesData() {
				out = append(out, store.DeployScope{OrgID: sv.OrgID, ServiceID: sv.ID, EnvironmentID: e.ID})
			}
		}
	}
	sort.Slice(out, func(a, b int) bool {
		x, z := out[a], out[b]
		return x.OrgID+"|"+x.ServiceID+"|"+x.EnvironmentID < z.OrgID+"|"+z.ServiceID+"|"+z.EnvironmentID
	})
	return out, nil
}
