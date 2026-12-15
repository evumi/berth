package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/demo"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/store"
)

// Scaler queues in-place scales (deploy.Orchestrator). Nil: 503.
type Scaler interface {
	QueueScale(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, by string) (*core.Deployment, error)
}

// validateAutoscale checks a service's autoscale setting against the rest of the service and
// keeps the saved replica count inside its bounds.
func validateAutoscale(s *core.Service) error {
	a := s.Autoscale
	if a == nil {
		return nil
	}
	if s.Source.Type == core.SourceWorker {
		return invalid("autoscale", "Workers cannot be autoscaled")
	}
	if why := deploy.Scalable(s); why != "" {
		return invalid("autoscale", "autoscaling needs a service that runs several interchangeable copies: "+why)
	}
	if a.Min < core.MinReplicas || a.Min > core.MaxReplicas {
		return invalid("autoscale.min", "min must be between 1 and 20")
	}
	if a.Max < a.Min || a.Max > core.MaxReplicas {
		return invalid("autoscale.max", "max must be between min and 20")
	}
	if a.CPUPercent == 0 && a.MemoryPercent == 0 && a.QPSPerReplica == 0 && a.P95LatencyMS == 0 && a.InFlightPerReplica == 0 {
		return invalid("autoscale", "set at least one target: cpu_percent, memory_percent, qps_per_replica, p95_latency_ms or in_flight_per_replica")
	}
	if a.CPUPercent != 0 {
		if a.CPUPercent < 10 || a.CPUPercent > 95 {
			return invalid("autoscale.cpu_percent", "cpu_percent must be between 10 and 95")
		}
		if s.Resources.CPUMilli <= 0 {
			return invalid("autoscale.cpu_percent", "set the service's CPU limit first: the target is a share of it")
		}
	}
	if a.MemoryPercent != 0 {
		if a.MemoryPercent < 10 || a.MemoryPercent > 95 {
			return invalid("autoscale.memory_percent", "memory_percent must be between 10 and 95")
		}
		if s.Resources.MemoryMB <= 0 {
			return invalid("autoscale.memory_percent", "set the service's memory limit first: the target is a share of it")
		}
	}
	if a.QPSPerReplica != 0 {
		if a.QPSPerReplica < 1 || a.QPSPerReplica > 100000 {
			return invalid("autoscale.qps_per_replica", "qps_per_replica must be between 1 and 100000")
		}
		if s.Kind == core.ServiceBackground || s.Port == 0 {
			return invalid("autoscale.qps_per_replica", "a request rate target needs a service that serves HTTP through the ingress")
		}
	}
	if a.P95LatencyMS != 0 {
		if a.P95LatencyMS < 10 || a.P95LatencyMS > 60000 {
			return invalid("autoscale.p95_latency_ms", "p95_latency_ms must be between 10 and 60000")
		}
		if s.Kind == core.ServiceBackground || s.Port == 0 {
			return invalid("autoscale.p95_latency_ms", "a latency target needs a service that serves HTTP through the ingress")
		}
	}
	if a.InFlightPerReplica != 0 {
		if a.InFlightPerReplica < 1 || a.InFlightPerReplica > 10000 {
			return invalid("autoscale.in_flight_per_replica", "in_flight_per_replica must be between 1 and 10000")
		}
		if s.Kind == core.ServiceBackground || s.Port == 0 {
			return invalid("autoscale.in_flight_per_replica", "an in-flight concurrency target needs a service that serves HTTP through the ingress")
		}
	}
	s.Replicas = a.Clamp(s.Replicas)
	return nil
}

type scaleReq struct {
	Replicas      int    `json:"replicas"`
	EnvironmentID string `json:"environment_id"`
}

// scaleService is POST /orgs/{org}/services/{service}/scale (member): save a new fixed replica
// count and bring production to it now, without replacing the instances that already run.
func (s *server) scaleService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req scaleReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Replicas < core.MinReplicas || req.Replicas > core.MaxReplicas {
		s.writeError(w, r, invalid("replicas", "replicas must be between 1 and 20"))
		return
	}
	if s.demoRestricted(r) && req.Replicas > demo.MaxServiceReplicas {
		s.writeError(w, r, invalid("replicas", "demo mode limits each service to 1 replica"))
		return
	}
	if svc.Paused {
		s.writeError(w, r, errServicePaused)
		return
	}
	if svc.Sleeping {
		s.writeError(w, r, conflict("service is sleeping; wake it before scaling replicas"))
		return
	}
	if svc.Autoscale != nil {
		s.writeError(w, r, conflict("autoscaling manages this service's replicas; change its bounds instead"))
		return
	}
	if why := deploy.Scalable(svc); why != "" {
		s.writeError(w, r, conflict(why))
		return
	}
	if req.Replicas > 1 {
		if pubPorts, err := os.ServicePublicPorts(ctx, svc.ID); err != nil {
			s.writeError(w, r, err)
			return
		} else if dbexternal.HasDirectPorts(pubPorts) {
			s.writeError(w, r, conflict("services with direct public ports cannot scale above 1 replica; switch ports to forwarded mode first"))
			return
		}
	}
	var env *core.Environment
	if req.EnvironmentID != "" {
		env, err = s.envForService(ctx, os, svc, req.EnvironmentID)
	} else {
		env, err = productionEnv(ctx, os, svc.ProjectID)
	}
	if err == nil && env.Kind != core.EnvProduction {
		// The replica count is the service's, not an environment's: scaling a preview would
		// change production's saved count too.
		err = invalid("environment_id", "in-place scaling applies to production; a preview follows the saved replica count on its next deployment")
	}
	if err == nil {
		err = deployableEnv(env)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Scaler == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	prev := svc.Replicas
	next := *svc
	next.Replicas = req.Replicas
	if err := s.checkQuota(ctx, os, &next, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := os.SetServiceReplicas(ctx, svc.ID, req.Replicas); err != nil {
		s.writeError(w, r, err)
		return
	}
	svc.Replicas = req.Replicas
	d, err := s.d.Scaler.QueueScale(ctx, os, svc, env, s.user(r).ID)
	if err != nil {
		if rerr := os.SetServiceReplicas(ctx, svc.ID, prev); rerr != nil {
			s.log.ErrorContext(ctx, "restore replicas after a refused scale", "service", svc.ID, "err", rerr)
		}
		switch {
		case errors.Is(err, deploy.ErrScaleBusy):
			err = conflict("a deployment of this service is in progress; scale when it has finished")
		case errors.Is(err, deploy.ErrScaleCanary):
			err = conflict(deploy.ErrScaleCanary.Error())
		case errors.Is(err, deploy.ErrNothingLive):
			err = conflict("the service is not running in this environment yet; deploy it first")
		}
		s.writeError(w, r, err)
		return
	}
	if err := os.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: svc.ID, EnvironmentID: env.ID, DeploymentID: d.ID, From: prev, To: req.Replicas,
		Actor: s.user(r).ID, Reason: "set by a member", At: s.now()}); err != nil {
		s.log.WarnContext(ctx, "scale event", "err", err)
	}
	s.audit(r, os, "service.scale", "service:"+svc.ID, map[string]any{"from": prev, "to": req.Replicas, "environment_id": env.ID, "deployment_id": d.ID})
	writeJSON(w, http.StatusAccepted, d)
}

// listScaleEvents is GET /orgs/{org}/services/{service}/scale-events.
func (s *server) listScaleEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	limit, err := queryInt(r, "limit", 50, 1, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	es, err := os.ScaleEvents(ctx, svc.ID, limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(es))
}
