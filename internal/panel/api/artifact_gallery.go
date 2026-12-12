package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

type artifactEvumi struct {
	Tracked    bool `json:"tracked"`
	Bound      bool `json:"bound"`
	Collecting bool `json:"collecting"`
}

type artifactView struct {
	serviceView
	Traffic telemetry.EdgeSummary `json:"traffic"`
	Evumi   artifactEvumi         `json:"evumi"`
}

type artifactGallery struct {
	Items          []artifactView `json:"items"`
	EvumiAvailable bool           `json:"evumi_available"`
}

func (s *server) listArtifacts(w http.ResponseWriter, r *http.Request) {
	rng := strings.TrimSpace(r.URL.Query().Get("range"))
	if rng == "" {
		rng = "7d"
	}
	if rng != "24h" && rng != "7d" && rng != "30d" {
		s.writeError(w, r, invalid("range", "range must be 24h, 7d or 30d"))
		return
	}
	result, err := s.artifactGallery(r.Context(), s.org(r), r.URL.Query().Get("project_id"), rng)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}

func (s *server) artifactGallery(ctx context.Context, os store.OrgStore, project, rng string) (*artifactGallery, error) {
	// Both selected_projects and project tokens scope Projects and Project.
	// Only authorized IDs enter the inventory and traffic queries.
	var projects []string
	if project != "" {
		p, err := os.Project(ctx, project)
		if err != nil {
			return nil, err
		}
		projects = []string{p.ID}
	} else {
		ps, err := os.Projects(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			projects = append(projects, p.ID)
		}
	}
	inv, err := os.StaticSites(ctx, projects)
	if err != nil {
		return nil, err
	}
	prod := make(map[string]*core.Environment, len(inv.Production))
	for i := range inv.Production {
		e := &inv.Production[i]
		prod[e.ProjectID] = e
	}
	summaries := indexSummaries(s.d.Store.System(), inv.Latest, inv.Live, nil, inv.Domains)
	targets := make(map[string]string, len(inv.Services))
	out := artifactGallery{Items: make([]artifactView, 0, len(inv.Services)), EvumiAvailable: s.evumiAvailable(ctx, os)}
	for _, svc := range inv.Services {
		v := serviceView{Service: svc, Environments: []envStatus{}}
		v.DeploymentRegions = nonNil(v.DeploymentRegions)
		if env := prod[svc.ProjectID]; env != nil {
			st, err := summaries.summary(ctx, &svc, env)
			if err != nil {
				return nil, err
			}
			v.Environments = append(v.Environments, st)
			targets[svc.ID] = env.ID
		}
		out.Items = append(out.Items, artifactView{serviceView: v})
	}
	traffic, err := s.artifactTraffic(ctx, os, targets, rng)
	if err != nil {
		return nil, err
	}
	// Bindings are local state. Never probe a provider from this read path.
	states := map[string]artifactEvumi{}
	if len(targets) > 0 {
		bindings, err := os.AnalyticsBindings(ctx)
		if err != nil {
			s.log.DebugContext(ctx, "artifact analytics state unavailable", "org", os.OrgID())
		}
		for _, b := range bindings {
			if targets[b.ServiceID] == b.EnvironmentID {
				bound := b.SiteID != "" && b.ConnectionID != ""
				states[b.ServiceID] = artifactEvumi{Tracked: true, Bound: bound, Collecting: bound && b.CollectionMode == core.AnalyticsCollectionHost && b.CollectionState == "active"}
			}
		}
	}
	for i := range out.Items {
		v := &out.Items[i]
		v.Traffic = traffic[v.ID]
		v.Evumi = states[v.ID]
	}
	return &out, nil
}

func (s *server) evumiAvailable(ctx context.Context, os store.OrgStore) bool {
	if s.d.Analytics == nil {
		return false
	}
	providers, err := os.AnalyticsProviders(ctx)
	if err != nil {
		return false
	}
	for _, p := range providers {
		if p.Status == core.AnalyticsProviderActive {
			return true
		}
	}
	return false
}
