package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/placement"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// RegionScheduler is the scheduler's region view (*scheduler.Scheduler): tenant-safe region
// availability and the worker eligibility the placement plan counts with. Nil: newServer uses
// a scheduler over the store without live agent state.
type RegionScheduler interface {
	Regions(ctx context.Context) ([]scheduler.RegionStatus, error)
	Schedulable(n core.Node) bool
}

// normalizeRegions validates a deployment region list (format, repeats, size) and requires each
// region not already in saved to be the label of at least one node. Regions whose nodes were
// relabelled since they were saved stay valid.
func (s *server) normalizeRegions(ctx context.Context, saved, in []string) ([]string, error) {
	return normalizeRegions(ctx, s.d.Store.System(), saved, in)
}

func normalizeRegions(ctx context.Context, nodes placement.Nodes, saved, in []string) ([]string, error) {
	out, err := core.NormalizeDeploymentRegions(in)
	if err != nil {
		return nil, err // *core.RegionError, mapped to 422 deployment_regions[i]
	}
	var labels map[string]bool
	for _, r := range out {
		if slices.Contains(saved, r) {
			continue
		}
		if labels == nil {
			list, err := nodes.ListNodes(ctx)
			if err != nil {
				return nil, err
			}
			labels = map[string]bool{}
			for _, n := range list {
				labels[n.Region] = true
			}
		}
		if !labels[r] {
			return nil, &core.RegionError{Index: slices.Index(in, r), Msg: fmt.Sprintf("no node is in region %s", r)}
		}
	}
	return out, nil
}

func (s *server) placementDeps(st store.Store, os store.OrgStore) placement.Deps {
	return placement.Deps{Store: os, Nodes: st.System(), Scheduler: s.d.Regions, Domains: os.Domains}
}

// listRegions lists the node regions a service can select, with schedulable worker counts.
func (s *server) listRegions(w http.ResponseWriter, r *http.Request) {
	out, err := s.d.Regions.Regions(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(out))
}

// getPlacement is the plan of the saved deployment regions in ?environment= (production).
func (s *server) getPlacement(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	p, err := placement.Evaluate(ctx, s.placementDeps(s.d.Store, os), svc, svc.DeploymentRegions, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

type placementCheckReq struct {
	DeploymentRegions []string `json:"deployment_regions"`
	EnvironmentID     string   `json:"environment_id"`
}

// checkPlacement is the plan a proposed list would give, validated like PATCH; nothing is saved.
func (s *server) checkPlacement(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req placementCheckReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	regions, err := s.normalizeRegions(ctx, svc.DeploymentRegions, req.DeploymentRegions)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	p, err := placement.Evaluate(ctx, s.placementDeps(s.d.Store, os), svc, regions, req.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

type putValkeyRegionsReq struct {
	DeploymentRegions *[]string `json:"deployment_regions"`
}

// putValkeyRegions sets the deployment regions of the project's Valkey (not a service in CRUD):
// the same validation and 409 rule as a service PATCH, and a change that needs a deployment
// (redeploy or replication) queues one, like a member change.
func (s *server) putValkeyRegions(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	var req putValkeyRegionsReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.DeploymentRegions == nil {
		s.writeError(w, r, invalid("deployment_regions", "deployment_regions is required ([] for Auto)"))
		return
	}
	in := *req.DeploymentRegions
	if _, err := core.NormalizeDeploymentRegions(in); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	orgID, projectID := os.OrgID(), chi.URLParam(r, "project")
	check := func(ctx context.Context, st store.Store, svc *core.Service) ([]string, bool, error) {
		// st is the manager's transaction: every read goes through it
		regions, err := normalizeRegions(ctx, st.System(), svc.DeploymentRegions, in)
		if err != nil || slices.Equal(regions, svc.DeploymentRegions) {
			return regions, false, err
		}
		p, err := placement.Evaluate(ctx, placement.Deps{Store: st.Org(orgID), Nodes: st.System(), Scheduler: s.d.Regions}, svc, regions, "")
		if err != nil {
			return nil, false, err
		}
		if err := p.Refuse(); err != nil {
			return nil, false, err
		}
		return regions, p.Requirement == placement.Redeploy || p.Requirement == placement.Replication, nil
	}
	prev, next, err := s.d.Capabilities.SetRegions(r.Context(), orgID, projectID, check, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !slices.Equal(prev, next) {
		s.audit(r, os, "capability.valkey_regions", "project:"+projectID, map[string]any{"deployment_regions": next, "previous": prev})
	}
	v, err := s.d.Capabilities.Get(r.Context(), orgID, projectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
