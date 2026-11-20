package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
)

// ServicePauser pauses and resumes services (deploy.Orchestrator). Nil: 503.
type ServicePauser interface {
	PauseService(ctx context.Context, orgID, serviceID string) (*core.Service, *deploy.PauseReport, error)
	ResumeService(ctx context.Context, orgID, serviceID, by string) (*core.Service, []core.Deployment, error)
}

type pauseResp struct {
	Service serviceOut `json:"service"`
	*deploy.PauseReport
}

type resumeResp struct {
	Service serviceOut `json:"service"`
	// Deployments queued to start the service again (one per active environment it ran in).
	Deployments []core.Deployment `json:"deployments"`
}

// pauseService is POST /orgs/{org}/services/{service}/pause (member): stop the service in
// every environment and keep it stopped. Nothing of it is deleted.
func (s *server) pauseService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if why := deploy.Pausable(svc); why != "" {
		s.writeError(w, r, conflict(why))
		return
	}
	if s.d.Pauser == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	was := svc.Paused
	svc, rep, err := s.d.Pauser.PauseService(ctx, os.OrgID(), svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !was {
		s.audit(r, os, "service.pause", "service:"+svc.ID, map[string]any{"name": svc.Name, "containers_stopped": rep.ContainersStopped,
			"containers_queued": rep.ContainersQueued, "deployments_cancelled": rep.DeploymentsCancelled})
	}
	writeJSON(w, http.StatusOK, pauseResp{Service: outService(svc), PauseReport: rep})
}

// resumeService is POST /orgs/{org}/services/{service}/resume (member): clear the pause and
// start the service again from the image of its last live deployment, wherever it ran.
func (s *server) resumeService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !svc.Paused {
		s.writeError(w, r, conflict("the service is not paused"))
		return
	}
	if s.d.Pauser == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	// A paused service holds no capacity, so starting it again is checked like a deployment.
	if err := s.checkDeployQuota(ctx, os, svc.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	svc, deps, err := s.d.Pauser.ResumeService(ctx, os.OrgID(), svc.ID, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ids := make([]string, 0, len(deps))
	for _, d := range deps {
		ids = append(ids, d.ID)
	}
	if deps == nil {
		deps = []core.Deployment{}
	}
	s.audit(r, os, "service.resume", "service:"+svc.ID, map[string]any{"name": svc.Name, "deployments": ids})
	writeJSON(w, http.StatusOK, resumeResp{Service: outService(svc), Deployments: deps})
}
