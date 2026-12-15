package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
)

// ServicePauser pauses and resumes services (deploy.Orchestrator). Nil: 503.
type ServicePauser interface {
	PauseService(ctx context.Context, orgID, serviceID string) (*core.Service, *deploy.PauseReport, error)
	ResumeService(ctx context.Context, orgID, serviceID, by string) (*core.Service, []core.Deployment, error)
}

type serviceSleeper interface {
	SleepService(ctx context.Context, orgID, serviceID string) (*core.Service, *deploy.PauseReport, error)
	WakeService(ctx context.Context, orgID, serviceID, by string) (*core.Service, *core.Deployment, error)
}

type pauseResp struct {
	Service serviceOut `json:"service"`
	*deploy.PauseReport
}

type resumeResp struct {
	Service serviceOut `json:"service"`
	// Deployments queued to start the service again (one per active environment it ran in).
	Deployments []core.Deployment `json:"deployments"`
	// NotStarted are the environments whose restart could not be queued: the service is
	// resumed, but it stays stopped there until someone deploys it.
	NotStarted []deploy.ResumeFailure `json:"not_started"`
}

// resumeFollowUp makes up for what a pause skipped (previews.Manager): the service is started
// in the previews opened meanwhile, and a push made meanwhile is deployed. A Previews
// dependency without it does neither.
type resumeFollowUp interface {
	ServiceResumed(ctx context.Context, orgID, serviceID string, pausedAt time.Time, createdBy string) (int, error)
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
	pausedAt := svc.PausedAt
	svc, deps, err := s.d.Pauser.ResumeService(ctx, os.OrgID(), svc.ID, s.user(r).ID)
	// Resumed, with some environments left stopped: still a success, and the response says which.
	notStarted := []deploy.ResumeFailure{}
	if inc, ok := errors.AsType[*deploy.ResumeIncomplete](err); ok && svc != nil {
		notStarted, err = inc.Environments, nil
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if p, ok := s.d.Previews.(resumeFollowUp); ok {
		// The service is resumed either way; what could not be queued here is in the log.
		if _, err := p.ServiceResumed(ctx, os.OrgID(), svc.ID, pausedAt, s.user(r).ID); err != nil {
			s.log.WarnContext(ctx, "follow up on a resumed service", "service", svc.ID, "err", err)
		}
	}
	ids := make([]string, 0, len(deps))
	for _, d := range deps {
		ids = append(ids, d.ID)
	}
	if deps == nil {
		deps = []core.Deployment{}
	}
	meta := map[string]any{"name": svc.Name, "deployments": ids}
	if len(notStarted) > 0 {
		stopped := make([]string, 0, len(notStarted))
		for _, e := range notStarted {
			stopped = append(stopped, e.EnvironmentID)
		}
		meta["not_started"] = stopped
	}
	if svc.Kind == core.ServiceKindStatic && svc.Public {
		s.scheduleStaticAnalytics(r, svc)
	}
	s.audit(r, os, "service.resume", "service:"+svc.ID, meta)
	writeJSON(w, http.StatusOK, resumeResp{Service: outService(svc), Deployments: deps, NotStarted: notStarted})
}

type wakeServiceResp struct {
	Service    serviceOut       `json:"service"`
	Deployment *core.Deployment `json:"deployment,omitempty"`
}

// sleepService is POST /orgs/{org}/services/{service}/sleep (arch): scales an eligible
// Scale-to-Zero service down to zero production containers immediately.
func (s *server) sleepService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	sleeper, ok := s.d.Pauser.(serviceSleeper)
	if !ok || sleeper == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	svc, rep, err := sleeper.SleepService(ctx, os.OrgID(), svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "service.sleep", "service:"+svc.ID, map[string]any{
		"name":               svc.Name,
		"containers_stopped": rep.ContainersStopped,
		"containers_queued":  rep.ContainersQueued,
	})
	writeJSON(w, http.StatusOK, pauseResp{Service: outService(svc), PauseReport: rep})
}

// wakeService is POST /orgs/{org}/services/{service}/wake (arch): wakes a sleeping
// Scale-to-Zero service using the image of its last live production deployment.
func (s *server) wakeService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	sleeper, ok := s.d.Pauser.(serviceSleeper)
	if !ok || sleeper == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	if err := s.checkDeployQuota(ctx, os, svc.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	svc, dep, err := sleeper.WakeService(ctx, os.OrgID(), svc.ID, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	meta := map[string]any{"name": svc.Name}
	if dep != nil {
		meta["deployment_id"] = dep.ID
	}
	s.audit(r, os, "service.wake", "service:"+svc.ID, meta)
	writeJSON(w, http.StatusOK, wakeServiceResp{Service: outService(svc), Deployment: dep})
}
