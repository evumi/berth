package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Pausing a service (ARCHITECTURE "Pausing a service") is a delete that keeps everything but
// the containers, and it uses the same order:
//
//  1. mark (services.paused_at): no deployment is created for it from then on, and a run that
//     re-reads the service refuses to build or start;
//  2. hold the service's pairs and cancel the running deployments, waiting for their failure
//     handling;
//  3. take the instances out of the routes and stop them in every environment (a node that
//     cannot be reached gets a durable queue entry; the row stays draining until then).
//
// Rows, volumes, variables and domains are not touched. A crash after the mark leaves a
// paused service with containers; the startup sweep stops them (sweepPaused).
//
// Resuming clears the mark and queues, in every active environment, a deployment of the last
// live deployment's image (Trigger core.TriggerResume, nothing is rebuilt).

// errServicePaused: the service was paused while a deployment ran.
var errServicePaused = errors.New("the service was paused, so nothing is built or started for it")

// PauseReport says what a pause stopped (audit, API response).
type PauseReport struct {
	// Containers stopped and removed now, and queued for a node that could not be reached.
	ContainersStopped int `json:"containers_stopped"`
	ContainersQueued  int `json:"containers_queued"`
	// Deployments cancelled (queued or in progress).
	DeploymentsCancelled int `json:"deployments_cancelled"`
}

// ResumeIncomplete is returned by ResumeService together with the service and the deployments
// it did queue: the service is resumed, but these environments could not be queued and stay
// stopped until someone deploys them.
type ResumeIncomplete struct {
	Environments []ResumeFailure
}

// ResumeFailure names an environment a resume could not start. The cause is in the panel log.
type ResumeFailure struct {
	EnvironmentID string `json:"environment_id"`
	Name          string `json:"name"`
}

func (e *ResumeIncomplete) Error() string {
	return fmt.Sprintf("the service was resumed, but %d environment(s) could not be started", len(e.Environments))
}

// errPauseBusy: a pause, a resume or the paused sweep is already working on the service.
var errPauseBusy = fmt.Errorf("the service is being paused or resumed: %w", core.ErrConflict)

// pauseExclusive makes pause, resume and the paused sweep of one service take turns. Without
// it a resume that lands while a pause or the sweep is still stopping has its new deployments
// cancelled by them. ok is false when another one is at work; call done when finished.
func (o *Orchestrator) pauseExclusive(serviceID string) (done func(), ok bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pausing[serviceID] {
		return nil, false
	}
	if o.pausing == nil {
		o.pausing = map[string]bool{}
	}
	o.pausing[serviceID] = true
	return func() {
		o.mu.Lock()
		delete(o.pausing, serviceID)
		o.mu.Unlock()
	}, true
}

// Pausable reports why a service cannot be paused ("" when it can).
func Pausable(svc *core.Service) string {
	if svc.Platform != "" {
		return "the platform runs this service for a project capability; turn the capability off instead"
	}
	return ""
}

// PauseService stops svc in every environment and keeps it stopped. Pausing a paused service
// stops whatever still runs of it (an earlier pause a crash interrupted), so it is idempotent.
func (o *Orchestrator) PauseService(ctx context.Context, orgID, serviceID string) (*core.Service, *PauseReport, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
	defer cancel()
	os := o.store.Org(orgID)
	// The service is loaded through the org before anything is said about it, so another
	// organization's id is "not found" and never "busy".
	if _, err := os.Service(ctx, serviceID); err != nil {
		return nil, nil, err
	}
	done, ok := o.pauseExclusive(serviceID)
	if !ok {
		return nil, nil, errPauseBusy
	}
	defer done()
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, err
	}
	if svc.Deleting {
		return nil, nil, fmt.Errorf("service %s is being deleted: %w", svc.ID, core.ErrNotFound)
	}
	if why := Pausable(svc); why != "" {
		return nil, nil, fmt.Errorf("%s: %w", why, core.ErrConflict)
	}
	if !svc.Paused {
		if err := os.SetServicePaused(ctx, svc.ID, o.cfg.Now()); err != nil {
			return nil, nil, fmt.Errorf("mark the service paused: %w", err)
		}
	}
	rep, err := o.stopPaused(ctx, os, svc)
	if err != nil {
		return nil, rep, err
	}
	o.log.Info("service paused", "org", orgID, "service", svc.ID, "stopped", rep.ContainersStopped, "queued", rep.ContainersQueued,
		"cancelled", rep.DeploymentsCancelled)
	svc, err = os.Service(ctx, svc.ID)
	return svc, rep, err
}

// stopPaused is steps 2-3 for a service already marked paused.
func (o *Orchestrator) stopPaused(ctx context.Context, os store.OrgStore, svc *core.Service) (*PauseReport, error) {
	release, n := o.stopRunsN(ctx, svc.ID+"|", errServicePaused)
	defer release()
	rep := &PauseReport{DeploymentsCancelled: n}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return rep, fmt.Errorf("list environments: %w", err)
	}
	var stop []core.Instance
	for _, e := range envs {
		rep.DeploymentsCancelled += o.cancelQueuedFor(ctx, os, svc.ID, e.ID)
		insts, err := os.ServiceInstances(ctx, svc.ID, e.ID)
		if err != nil {
			return rep, fmt.Errorf("load instances: %w", err)
		}
		for _, i := range insts {
			switch i.State {
			case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
				if err := os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceDraining, 0); err != nil {
					return rep, fmt.Errorf("update instance: %w", err)
				}
				i.State, i.Weight = core.InstanceDraining, 0
				stop = append(stop, i)
			}
		}
	}
	// Always pushed, also with nothing to stop: the service's hostnames answer with the
	// paused page from now on. A push that fails does not fail the pause: the instances are
	// out of the stored routes, and the refresher keeps retrying until every ingress confirms.
	if err := o.refresh(ctx); err != nil {
		o.log.Warn("pause service: routes", "service", svc.ID, "err", err)
	}
	o.notifyPublicPortsDNS()
	rep.ContainersStopped, rep.ContainersQueued = o.stopAll(ctx, os, stop, map[string]int{svc.ID: svc.StopGrace})
	return rep, nil
}

// ResumeService clears the pause and starts the service again where it ran: in every active
// environment with a live deployment, that deployment's image is deployed as it is. by is the
// user id. It returns the deployments it queued; none when the service was never deployed
// (it is then simply deployable again). core.ErrConflict when the service is not paused, or
// while a pause of it is still stopping containers. When no environment could be queued the
// service stays paused and the error is returned; when only some could not, the service and
// the queued deployments come back with a *ResumeIncomplete naming the rest.
func (o *Orchestrator) ResumeService(ctx context.Context, orgID, serviceID, by string) (*core.Service, []core.Deployment, error) {
	os := o.store.Org(orgID)
	if _, err := os.Service(ctx, serviceID); err != nil {
		return nil, nil, err
	}
	done, ok := o.pauseExclusive(serviceID)
	if !ok {
		return nil, nil, errPauseBusy
	}
	defer done()
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, err
	}
	if svc.Deleting {
		return nil, nil, fmt.Errorf("service %s is being deleted: %w", svc.ID, core.ErrNotFound)
	}
	if svc.StaticExpired(o.cfg.Now()) {
		return nil, nil, fmt.Errorf("extend or clear the static site expiry before resuming: %w", core.ErrConflict)
	}
	if !svc.Paused {
		return nil, nil, fmt.Errorf("the service is not paused: %w", core.ErrConflict)
	}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return nil, nil, fmt.Errorf("list environments: %w", err)
	}
	if err := os.SetServicePaused(ctx, svc.ID, time.Time{}); err != nil {
		return nil, nil, fmt.Errorf("resume the service: %w", err)
	}
	var queued []core.Deployment
	var failed error
	var stopped []ResumeFailure
	for _, e := range envs {
		if e.Status != core.EnvActive {
			continue // a sleeping or closed preview starts its services itself when it wakes
		}
		live, err := os.LiveDeployment(ctx, svc.ID, e.ID)
		if errors.Is(err, core.ErrNotFound) || err == nil && live.Image == "" && live.StaticBundleID == "" {
			continue
		}
		if err == nil {
			d := &core.Deployment{
				ID: newID("dep_"), OrgID: svc.OrgID, ProjectID: svc.ProjectID, ServiceID: svc.ID, EnvironmentID: e.ID,
				Status: core.DeployQueued, Trigger: core.TriggerResume, CreatedBy: by, CreatedAt: o.cfg.Now(),
				RollbackOf: live.ID, CommitSHA: live.CommitSHA, CommitMessage: live.CommitMessage,
			}
			if err = os.CreateDeployment(ctx, d); err == nil {
				o.event(ctx, os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to resume the service from deployment %s.", live.ID))
				queued = append(queued, *d)
				continue
			}
		}
		// One environment that cannot start does not keep the others stopped.
		o.log.Warn("resume service: queue the deployment", "service", svc.ID, "environment", e.ID, "err", err)
		failed = errors.Join(failed, fmt.Errorf("queue the deployment in %s: %w", e.Name, err))
		stopped = append(stopped, ResumeFailure{EnvironmentID: e.ID, Name: e.Name})
	}
	if failed != nil && len(queued) == 0 {
		// Nothing was started: the service stays paused rather than resumed and stopped.
		if err := os.SetServicePaused(ctx, svc.ID, svc.PausedAt); err != nil {
			o.log.Error("resume service: restore the pause", "service", svc.ID, "err", err)
		}
		return nil, nil, failed
	}
	// The paused page gives way to the not-ready page until the instances serve.
	if err := o.refresh(ctx); err != nil {
		o.log.Warn("resume service: routes", "service", svc.ID, "err", err)
	}
	o.notifyPublicPortsDNS()
	o.Kick()
	o.log.Info("service resumed", "org", orgID, "service", svc.ID, "deployments", len(queued), "not_started", len(stopped))
	svc, err = os.Service(ctx, svc.ID)
	if err == nil && len(stopped) > 0 {
		err = &ResumeIncomplete{Environments: stopped}
	}
	return svc, queued, err
}

// sweepPaused stops live instances (on nodeID, or everywhere for "") of paused services that
// nothing is stopping: what a crash between the mark and the stop leaves. It starts from the
// paused services, of which there are few, not from every live instance.
func (o *Orchestrator) sweepPaused(ctx context.Context, live []core.Instance, nodeID string) {
	paused, err := o.store.System().PausedServices(ctx)
	if err != nil || len(paused) == 0 {
		return
	}
	type key struct{ org, svc string }
	running := map[key]bool{}
	for _, i := range live {
		if nodeID == "" || i.NodeID == nodeID {
			running[key{i.OrgID, i.ServiceID}] = true
		}
	}
	for _, p := range paused {
		if !running[key{p[0], p[1]}] {
			continue
		}
		o.sweepPausedService(ctx, p[0], p[1])
	}
}

// sweepPausedService stops what runs of one paused service, unless a pause or a resume of it
// is at work. The service is read after taking the turn: a resume that just finished has
// cleared the mark, and its deployments must not be cancelled.
func (o *Orchestrator) sweepPausedService(ctx context.Context, orgID, serviceID string) {
	done, ok := o.pauseExclusive(serviceID)
	if !ok {
		return
	}
	defer done()
	os := o.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil || !svc.Paused || svc.Deleting {
		return
	}
	o.log.Info("stopping what still runs of a paused service", "service", svc.ID)
	if _, err := o.stopPaused(ctx, os, svc); err != nil {
		o.log.Warn("stop a paused service", "service", svc.ID, "err", err)
	}
}
