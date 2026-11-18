package deploy

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// In-place scaling: a deployment with Trigger core.TriggerScale adds or removes instances of
// the version that is live until Service.Replicas of them serve. The other instances are
// never touched. It runs as a deployment so that it takes the service's slot, is journaled
// and recovered like any other, and can be cancelled; but it is not a release:
//   - it never becomes the live deployment. The instances it starts are handed to the live
//     deployment once they are routed (ReassignInstances), and it ends superseded. So "the
//     live deployment holds every serving instance of its version" stays true, which service
//     status, failover and local-image pinning rely on.
//   - it tells no one: no notification, no commit status (hooks.go, github feedback).
//   - release policies and deployment policy scripts do not apply to it (IsRelease).
//
// New instances start from the configuration saved now, like a failover replacement.

// ErrScaleBusy: the service has a deployment queued or running in the environment. A scale
// waits its turn rather than queueing behind (or cancelling) a release.
var ErrScaleBusy = errors.New("a deployment of this service is in progress")

// ErrNothingLive: there is no live version to add copies of.
var ErrNothingLive = errors.New("the service has no live deployment in this environment")

// ErrScaleCanary: two versions serve. Adding copies of one would change the traffic split
// without anyone asking, and removing some could remove a whole side.
var ErrScaleCanary = errors.New("two versions of this service are serving (a canary in progress); promote or roll back the canary, then scale")

// Scalable reports why a service cannot be scaled in place ("" when it can): only services
// that may run several interchangeable copies qualify.
func Scalable(svc *core.Service) string {
	s := *svc
	s.Defaults()
	switch {
	case s.Source.Type == core.SourceDatabase || databases.Replicated(&s):
		return "a database changes its members through a deployment"
	case s.Stateful || len(s.Volumes) > 0:
		return "a service with volumes runs where its volumes are and is changed through a deployment"
	case s.DuckDB != nil:
		return "a DuckDB service is changed through a deployment"
	}
	return ""
}

// QueueScale queues an in-place scale of svc in env to the replica count saved on the
// service. by is a user id or core.ScaleActorAutoscale. ErrScaleBusy when another deployment
// is queued or running (one held for approval does not count: it may wait for hours),
// ErrNothingLive when the service was never deployed there.
func (o *Orchestrator) QueueScale(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, by string) (*core.Deployment, error) {
	if why := Scalable(svc); why != "" {
		return nil, fmt.Errorf("%s: %w", why, core.ErrConflict)
	}
	live, err := os.LiveDeployment(ctx, svc.ID, env.ID)
	if errors.Is(err, core.ErrNotFound) || err == nil && live.Image == "" {
		return nil, ErrNothingLive
	}
	if err != nil {
		return nil, err
	}
	ds, err := os.Deployments(ctx, svc.ID, env.ID, 20)
	if err != nil {
		return nil, err
	}
	for i := range ds {
		if ds[i].InProgress() {
			return nil, ErrScaleBusy
		}
	}
	// Refused here, not only in the run: the autoscaler asks again every few seconds, and
	// each ask would otherwise leave a failed deployment behind for as long as the canary lasts.
	insts, err := os.ServiceInstances(ctx, svc.ID, env.ID)
	if err != nil {
		return nil, err
	}
	images := map[string]string{live.ID: live.Image}
	for _, i := range insts {
		if i.State != core.InstanceHealthy || i.Weight <= 0 {
			continue
		}
		img, ok := images[i.DeploymentID]
		if !ok {
			d, err := os.Deployment(ctx, i.DeploymentID)
			if err != nil {
				return nil, err
			}
			img = d.Image
			images[i.DeploymentID] = img
		}
		if img != live.Image {
			return nil, ErrScaleCanary
		}
	}
	d := &core.Deployment{
		ID: newID("dep_"), OrgID: svc.OrgID, ProjectID: svc.ProjectID, ServiceID: svc.ID, EnvironmentID: env.ID,
		Status: core.DeployQueued, Trigger: core.TriggerScale, CreatedBy: by, CreatedAt: o.cfg.Now(),
		Image: live.Image, ImageArch: live.ImageArch, CommitSHA: live.CommitSHA, CommitMessage: live.CommitMessage,
	}
	if err := os.CreateDeployment(ctx, d); err != nil {
		return nil, err
	}
	o.event(ctx, os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to scale to %d instance(s).", svc.ReplicasIn(env.Kind)))
	o.Kick()
	return d, nil
}

// scale is the run of a core.TriggerScale deployment (execute hands over once the image and
// variables are resolved, before anything is placed).
func (r *run) scale(ctx context.Context) error {
	if why := Scalable(r.svc); why != "" {
		return errors.New(why)
	}
	live, err := r.os.LiveDeployment(ctx, r.svc.ID, r.env.ID)
	if err != nil || live.Image != r.image {
		return errors.New("the live version changed while this scale was queued; nothing was changed")
	}
	if err := r.loadOld(ctx); err != nil {
		return err
	}

	var routed []*core.Instance
	images := map[string]string{live.ID: live.Image}
	for _, i := range r.oldPtrs(r.old) {
		if i.Weight <= 0 {
			continue // healthy but out of the routes (kept after an unconfirmed switch)
		}
		img, ok := images[i.DeploymentID]
		if !ok {
			d, err := r.os.Deployment(ctx, i.DeploymentID)
			if err != nil {
				return fmt.Errorf("could not load deployment %s: %w", i.DeploymentID, err)
			}
			img = d.Image
			images[i.DeploymentID] = img
		}
		// Two versions serve during a canary: adding copies of one would silently change the
		// traffic split, removing some could remove a whole side.
		if img != r.image {
			return ErrScaleCanary // began after the scale was queued
		}
		routed = append(routed, i)
	}
	cur, want := len(routed), r.svc.Replicas
	switch {
	case cur == 0:
		return errors.New("no instance of this service is serving; deploy it instead of scaling")
	case want > cur:
		return r.scaleUp(ctx, live, routed, want)
	case want < cur:
		return r.scaleDown(ctx, routed, want)
	}
	return r.to(ctx, core.DeploySuperseded, fmt.Sprintf("Nothing to change: %d instance(s) already serve.", cur))
}

func (r *run) scaleUp(ctx context.Context, live *core.Deployment, routed []*core.Instance, want int) error {
	cur := len(routed)
	if err := r.to(ctx, core.DeployStarting, fmt.Sprintf("Scaling from %d to %d instance(s) of %s: starting %d more.", cur, want, r.image, want-cur)); err != nil {
		return err
	}
	for _, i := range routed {
		r.placed = append(r.placed, i.NodeID)
	}
	nodes, err := r.place(ctx, want-cur)
	if err != nil {
		return err
	}
	insts, err := r.startBatch(ctx, nodes)
	if err != nil {
		return err
	}
	if err := r.to(ctx, core.DeployHealthy, fmt.Sprintf("%d new instance(s) passed their health checks.", len(insts))); err != nil {
		return err
	}
	if r.userCancelled.Load() {
		return errCancelled
	}
	if err := r.to(ctx, core.DeploySwitching, "Adding the new instance(s) to the routes."); err != nil {
		return err
	}
	r.noCancel.Store(true)
	// Every routed instance of one version carries the same weight.
	weight := routed[0].Weight
	changes := make([]weightChange, len(insts))
	ids := make([]string, len(insts))
	for n, i := range insts {
		changes[n], ids[n] = weightChange{i, weight, core.InstanceHealthy}, i.ID
	}
	r.journalServing(insts)
	if err := r.applyRoutes(ctx, changes); err != nil {
		return err
	}
	// From here the new instances serve: a later error must not tear them down.
	r.mu.Lock()
	for _, i := range insts {
		r.serving[i.ID] = true
	}
	r.mu.Unlock()
	if err := r.os.ReassignInstances(ctx, ids, live.ID); err != nil {
		return fmt.Errorf("the new instances serve, but could not be recorded under deployment %s: %w", live.ID, err)
	}
	r.mu.Lock()
	for _, i := range insts {
		i.DeploymentID = live.ID
	}
	r.mu.Unlock()
	return r.to(ctx, core.DeploySuperseded, fmt.Sprintf("Scaled from %d to %d instance(s). The new instance(s) run under deployment %s.", cur, want, live.ID))
}

func (r *run) scaleDown(ctx context.Context, routed []*core.Instance, want int) error {
	cur := len(routed)
	victims := scaleDownVictims(routed, cur-want)
	if err := r.to(ctx, core.DeployStarting, fmt.Sprintf("Scaling from %d to %d instance(s): %d leave the routes and stop after draining.", cur, want, len(victims))); err != nil {
		return err
	}
	if r.userCancelled.Load() {
		return errCancelled
	}
	if err := r.to(ctx, core.DeploySwitching, "Taking the instance(s) out of the routes."); err != nil {
		return err
	}
	r.noCancel.Store(true)
	changes := make([]weightChange, len(victims))
	for n, i := range victims {
		changes[n] = weightChange{i, 0, core.InstanceDraining}
	}
	if err := r.applyRoutes(ctx, changes); err != nil {
		return err
	}
	// The status first, as a release does (live, then drain): a status write that fails
	// reverts the routes, and a drain already under way would then stop routed instances.
	if err := r.to(ctx, core.DeploySuperseded, fmt.Sprintf("Scaled from %d to %d instance(s).", cur, want)); err != nil {
		return err
	}
	r.drainAsync(victims)
	return nil
}

// scaleDownVictims picks n of the routed instances to remove so that the rest stay spread:
// each pick comes from the node that currently runs the most of them, and on that node the
// newest instance goes first (the longest-running ones have the warmest caches).
func scaleDownVictims(routed []*core.Instance, n int) []*core.Instance {
	left := append([]*core.Instance(nil), routed...)
	sort.SliceStable(left, func(a, b int) bool {
		if !left[a].CreatedAt.Equal(left[b].CreatedAt) {
			return left[a].CreatedAt.After(left[b].CreatedAt)
		}
		return left[a].ID > left[b].ID
	})
	var out []*core.Instance
	for len(out) < n && len(left) > 1 {
		perNode := map[string]int{}
		for _, i := range left {
			perNode[i.NodeID]++
		}
		pick := 0
		for idx, i := range left {
			if perNode[i.NodeID] > perNode[left[pick].NodeID] {
				pick = idx
			}
		}
		out = append(out, left[pick])
		left = append(left[:pick], left[pick+1:]...)
	}
	return out
}

// awaitApproval holds the run's deployment for approval: it stays queued with AwaitingSince
// set, so every writer that cancels queued deployments (a user's cancel, a newer deployment
// queued by the API or a push, teardown) cancels it too. Only the queue skips it, which is why
// cancelHeldOlder exists. The run ends without a result.
func (r *run) awaitApproval(ctx context.Context, msg string) error {
	if err := r.os.SetDeploymentAwaiting(ctx, r.dep.ID, r.now()); err != nil {
		if errors.Is(err, core.ErrConflict) {
			r.userCancelled.Store(true) // no longer queued: cancelled or superseded meanwhile
			return errCancelled
		}
		return fmt.Errorf("could not hold the deployment for approval: %w", err)
	}
	r.event(ctx, "", msg)
	if f := r.o.hooks.Held; f != nil && r.svc != nil && r.env != nil {
		d := *r.dep
		d.AwaitingApproval, d.AwaitingSince = true, r.now()
		go f(r.dep.OrgID, d, *r.svc, *r.env, msg)
	}
	return errAwaitingApproval
}

// cancelHeldOlder cancels releases of this service that were held for approval before this
// release was created, once this one is live. The API and pushes cancel older queued
// deployments when they queue a new one; this covers every other way a release can be
// queued, so approving a stale release can never put an older version over a newer one.
func (r *run) cancelHeldOlder(ctx context.Context) {
	if !r.dep.IsRelease() {
		return // a failover or scale re-ran the live version: the held release is still newer
	}
	held, err := r.os.AwaitingDeployments(ctx)
	if err != nil {
		r.o.log.Warn("list held deployments", "err", err)
		return
	}
	for _, d := range held {
		if d.ServiceID != r.dep.ServiceID || d.EnvironmentID != r.dep.EnvironmentID || d.ID == r.dep.ID || !d.CreatedAt.Before(r.dep.CreatedAt) {
			continue
		}
		if err := r.os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", r.now()); err != nil {
			continue
		}
		r.o.event(ctx, r.os, d.ID, core.DeployCancelled, fmt.Sprintf("Cancelled: the newer deployment %s went live while this release waited for approval.", r.dep.ID))
		r.o.hub.publish(d.OrgID, d.ID, core.DeployUpdate{Status: core.DeployCancelled})
	}
}
