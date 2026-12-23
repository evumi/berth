package autoscale

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Usage is one instance's average use over the signal window.
type Usage struct {
	CPUMilli, MemoryMB float64
}

// Signals are the seconds-old measurements (agentsrv.Registry, adapted in cmd/berth-panel).
type Signals interface {
	// RecentUsage averages each instance's samples of the last window; want maps instance id
	// to the node that must have reported it. Instances without a sample are absent.
	RecentUsage(want map[string]string, window time.Duration) map[string]Usage
	// DomainRates are requests per second per domain id; false when no ingress reported an
	// interval newer than maxAge (unknown, never zero).
	DomainRates(maxAge time.Duration) (map[string]float64, bool)
}

// EdgeLoad is the edge latency and in-flight reading for one (service, environment).
type EdgeLoad struct {
	P95LatencyMS float64
	HaveP95      bool
	Requests     uint64 // what the P95 was taken from
	AvgInFlight  float64
	HaveInFlight bool
}

// EdgeSignals is an optional extension of Signals providing edge P95 latency and in-flight
// concurrency per (service_id, environment_id).
type EdgeSignals interface {
	EdgeLoad(maxAge time.Duration) (map[[2]string]EdgeLoad, bool)
}

// AtMaxInfo reports that a service has been capped at autoscale.max since Since while load
// demanded Demand replicas (used by the alerts engine for KindAutoscaleAtMax).
type AtMaxInfo struct {
	ServiceID     string
	EnvironmentID string
	Since         time.Time
	Max           int
	Demand        int
}

// Scaler carries a saved replica count out in place (deploy.Orchestrator).
type Scaler interface {
	QueueScale(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, by string) (*core.Deployment, error)
}

type Config struct {
	Store   store.Store
	Signals Signals
	Scaler  Scaler
	// Busy reports whether a Scaler error means "a deployment is in progress"
	// (deploy.ErrScaleBusy; a func so this package does not import deploy): not an event.
	Busy func(error) bool
	Now  func() time.Time
	// Interval between looks (default 10 s, the agents' heartbeat period).
	Interval time.Duration
	Log      *slog.Logger
}

const (
	signalWindow = 30 * time.Second
	// atMaxAfter: how long demand must exceed Max before it is recorded.
	atMaxAfter = 15 * time.Minute
	// noteEvery limits repeated "could not scale" events of one service.
	noteEvery     = 30 * time.Minute
	maxBackoff    = 10 * time.Minute
	eventsKeepFor = 30 * 24 * time.Hour
)

type target struct {
	State
	// pending is the scale deployment whose outcome is not known yet.
	pending     string
	pendingFrom int
	failures    int
	retryAt     time.Time
	overSince  time.Time
	overEnv    string
	overMax    int
	overDemand int
	noted      time.Time
}

type Controller struct {
	cfg Config

	mu      sync.Mutex
	targets map[string]*target
	pruned  time.Time
}

func New(cfg Config) *Controller {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Busy == nil {
		cfg.Busy = func(error) bool { return false }
	}
	return &Controller{cfg: cfg, targets: map[string]*target{}}
}

// Run looks at every autoscaled service each Interval until ctx ends.
func (c *Controller) Run(ctx context.Context) {
	t := time.NewTicker(c.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.Tick(ctx)
		}
	}
}

// Tick is one look at every autoscaled service.
func (c *Controller) Tick(ctx context.Context) {
	svcs, err := c.cfg.Store.System().AutoscaledServices(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.cfg.Log.Warn("autoscale: list services", "err", err)
		}
		return
	}
	now := c.cfg.Now()
	rates, haveRates := c.cfg.Signals.DomainRates(signalWindow)
	var edgeLoad map[[2]string]EdgeLoad
	var haveEdge bool
	if es, ok := c.cfg.Signals.(EdgeSignals); ok {
		edgeLoad, haveEdge = es.EdgeLoad(signalWindow)
	}
	seen := map[string]bool{}
	for i := range svcs {
		svc := &svcs[i]
		if svc.Autoscale == nil || svc.Sleeping {
			continue
		}
		seen[svc.ID] = true
		if err := c.one(ctx, svc, rates, haveRates, edgeLoad, haveEdge, now); err != nil && ctx.Err() == nil {
			c.cfg.Log.Warn("autoscale", "service", svc.ID, "err", err)
		}
	}
	c.mu.Lock()
	for id := range c.targets {
		if !seen[id] {
			delete(c.targets, id) // autoscale turned off or the service is gone
		}
	}
	prune := now.Sub(c.pruned) > time.Hour
	if prune {
		c.pruned = now
	}
	c.mu.Unlock()
	if prune {
		if err := c.cfg.Store.System().PruneScaleEvents(ctx, now.Add(-eventsKeepFor)); err != nil && ctx.Err() == nil {
			c.cfg.Log.Warn("autoscale: prune events", "err", err)
		}
	}
}

func (c *Controller) target(id string) *target {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.targets[id]
	if t == nil {
		t = &target{}
		c.targets[id] = t
	}
	return t
}

// AtMaxStatus returns a snapshot of services currently capped at autoscale.max while demand
// exceeds max, keyed by "<service_id>|<env_id>".
func (c *Controller) AtMaxStatus() map[string]AtMaxInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]AtMaxInfo)
	for svcID, t := range c.targets {
		if t.overSince.IsZero() || t.overEnv == "" {
			continue
		}
		out[svcID+"|"+t.overEnv] = AtMaxInfo{
			ServiceID:     svcID,
			EnvironmentID: t.overEnv,
			Since:         t.overSince,
			Max:           t.overMax,
			Demand:        t.overDemand,
		}
	}
	return out
}

func (c *Controller) one(ctx context.Context, svc *core.Service, rates map[string]float64, haveRates bool, edgeLoad map[[2]string]EdgeLoad, haveEdge bool, now time.Time) error {
	os := c.cfg.Store.Org(svc.OrgID)
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return err
	}
	var env *core.Environment
	for i := range envs {
		if envs[i].Kind == core.EnvProduction && envs[i].Status == core.EnvActive {
			env = &envs[i]
			break
		}
	}
	if env == nil {
		return nil
	}
	t := c.target(svc.ID)

	// While any deployment runs the instance set is in motion (two versions overlap during a
	// switch) and a scale could not start anyway.
	ds, err := os.Deployments(ctx, svc.ID, env.ID, 10)
	if err != nil {
		return err
	}
	for i := range ds {
		if ds[i].InProgress() {
			return nil
		}
	}
	insts, err := os.ServiceInstances(ctx, svc.ID, env.ID)
	if err != nil {
		return err
	}
	var serving []core.Instance
	for _, i := range insts {
		if i.State == core.InstanceHealthy && i.Weight > 0 {
			serving = append(serving, i)
		}
	}
	current := len(serving)
	if current == 0 {
		return nil // never deployed, or stopped: nothing to scale
	}
	if err := c.settle(ctx, os, svc, env, t, ds, current, now); err != nil {
		return err
	}

	load, noDomain := c.measure(ctx, os, svc, env, serving, rates, haveRates, edgeLoad, haveEdge)
	if noDomain {
		c.blocked(ctx, os, svc, env, t, current, current, "the request-rate target cannot be measured: the service has no domain in production", now)
	}
	d := Decide(*svc.Autoscale, current, load, &t.State, now)
	c.noteAtMax(ctx, os, svc, env, t, d, current, now)
	if d.Target == current {
		if svc.Replicas != current && t.pending == "" {
			// A deployment or a failed scale left the saved count behind what runs.
			return os.SetServiceReplicas(ctx, svc.ID, current)
		}
		return nil
	}
	if now.Before(t.retryAt) {
		return nil
	}
	saved := svc.Replicas
	if err := os.SetServiceReplicas(ctx, svc.ID, d.Target); err != nil {
		return err
	}
	svc.Replicas = d.Target
	dep, err := c.cfg.Scaler.QueueScale(ctx, os, svc, env, core.ScaleActorAutoscale)
	if err != nil {
		svc.Replicas = saved
		if rerr := os.SetServiceReplicas(ctx, svc.ID, saved); rerr != nil {
			return errors.Join(err, rerr)
		}
		if c.cfg.Busy(err) {
			return nil
		}
		c.blocked(ctx, os, svc, env, t, current, d.Target, "could not be queued: "+err.Error(), now)
		t.failures++
		t.retryAt = now.Add(backoff(t.failures))
		return nil
	}
	t.Scaled(now, d.Target > current)
	t.pending, t.pendingFrom = dep.ID, current
	return os.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: svc.ID, EnvironmentID: env.ID, DeploymentID: dep.ID, From: current, To: d.Target,
		Actor: core.ScaleActorAutoscale, Reason: d.Reason, At: now})
}

// settle looks at how the last scale this controller queued ended. A failed one (no node has
// room, the new instance never became healthy) puts the saved count back to what runs and
// backs off, so a service that cannot grow does not fail a deployment every few seconds.
func (c *Controller) settle(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, t *target, ds []core.Deployment, current int, now time.Time) error {
	if t.pending == "" {
		return nil
	}
	var dep *core.Deployment
	for i := range ds {
		if ds[i].ID == t.pending {
			dep = &ds[i]
		}
	}
	if dep == nil {
		d, err := os.Deployment(ctx, t.pending)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		dep = d
	}
	t.pending = ""
	if dep == nil || dep.Status == core.DeploySuperseded {
		t.failures = 0
		return nil
	}
	// Failed or cancelled: what runs is the truth again.
	t.failures++
	t.retryAt = now.Add(backoff(t.failures))
	if svc.Replicas != current {
		if err := os.SetServiceReplicas(ctx, svc.ID, current); err != nil {
			return err
		}
		svc.Replicas = current
	}
	if dep.Status == core.DeployFailed {
		c.blocked(ctx, os, svc, env, t, current, 0, "the last scale failed: "+dep.Error, now)
	}
	return nil
}

func backoff(failures int) time.Duration {
	d := UpCooldown << min(failures, 6)
	return min(d, maxBackoff)
}

// blocked records, at most once per noteEvery, that a wanted scale could not happen.
func (c *Controller) blocked(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, t *target, from, to int, why string, now time.Time) {
	if now.Sub(t.noted) < noteEvery {
		return
	}
	t.noted = now
	if to == 0 {
		to = from
	}
	if err := os.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: svc.ID, EnvironmentID: env.ID, From: from, To: to,
		Actor: core.ScaleActorAutoscale, Reason: why, Blocked: true, At: now}); err != nil {
		c.cfg.Log.Warn("autoscale: record event", "service", svc.ID, "err", err)
	}
}

// noteAtMax records that the service has run at its maximum for atMaxAfter while the load
// asked for more: the bound, or the nodes behind it, need a look.
func (c *Controller) noteAtMax(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, t *target, d Decision, current int, now time.Time) {
	c.mu.Lock()
	if d.Demand <= svc.Autoscale.Max || current < svc.Autoscale.Max {
		t.overSince = time.Time{}
		t.overEnv = ""
		t.overMax = 0
		t.overDemand = 0
		c.mu.Unlock()
		return
	}
	if t.overSince.IsZero() {
		t.overSince = now
	}
	t.overEnv = env.ID
	t.overMax = svc.Autoscale.Max
	t.overDemand = d.Demand
	since := t.overSince
	c.mu.Unlock()
	if now.Sub(since) >= atMaxAfter {
		c.blocked(ctx, os, svc, env, t, current, d.Demand,
			fmt.Sprintf("at the maximum of %d replicas for %s while the load asks for %d", svc.Autoscale.Max, atMaxAfter, d.Demand), now)
	}
}

// measure reads the signals of one service. noDomain: a request-rate/latency/in-flight target is
// set but the service has no domain, so ingress traffic can never be measured.
func (c *Controller) measure(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, serving []core.Instance, rates map[string]float64, haveRates bool, edgeLoad map[[2]string]EdgeLoad, haveEdge bool) (load Load, noDomain bool) {
	want := make(map[string]string, len(serving))
	for _, i := range serving {
		want[i.ID] = i.NodeID
	}
	usage := c.cfg.Signals.RecentUsage(want, signalWindow)
	var cpu, mem float64
	cpuN, memN, reported := 0, 0, 0
	for _, i := range serving {
		u, ok := usage[i.ID]
		if !ok {
			continue
		}
		reported++
		// The limits the container was created with; a later edit of the service has not
		// reached it.
		res := svc.Resources
		if i.Resources != nil {
			res = *i.Resources
		}
		if res.CPUMilli > 0 {
			cpu += u.CPUMilli * 100 / float64(res.CPUMilli)
			cpuN++
		}
		if res.MemoryMB > 0 {
			mem += u.MemoryMB * 100 / float64(res.MemoryMB)
			memN++
		}
	}
	enough := float64(reported) >= MinCoverage*float64(len(serving))
	load.Complete = reported == len(serving)
	if enough && cpuN > 0 {
		load.CPUPercent, load.HaveCPU = cpu/float64(cpuN), true
	}
	if enough && memN > 0 {
		load.MemoryPercent, load.HaveMemory = mem/float64(memN), true
	}
	needsHTTP := svc.Autoscale.QPSPerReplica > 0 || svc.Autoscale.P95LatencyMS > 0 || svc.Autoscale.InFlightPerReplica > 0
	if needsHTTP {
		doms, err := os.Domains(ctx, svc.ID, env.ID)
		noDomain = err == nil && len(doms) == 0
		if svc.Autoscale.QPSPerReplica > 0 && err == nil && haveRates {
			for _, d := range doms {
				if r, ok := rates[d.ID]; ok {
					load.QPS += r
					load.HaveQPS = true
				}
			}
		}
		if (svc.Autoscale.P95LatencyMS > 0 || svc.Autoscale.InFlightPerReplica > 0) && haveEdge && !noDomain {
			if el, ok := edgeLoad[[2]string{svc.ID, env.ID}]; ok {
				if el.HaveP95 {
					load.P95LatencyMS, load.HaveP95 = el.P95LatencyMS, true
					if el.Requests < MinP95Requests { // may keep the replicas, not add any
						load.P95LatencyMS = min(el.P95LatencyMS, float64(svc.Autoscale.P95LatencyMS))
					}
				} else {
					load.P95LatencyMS, load.HaveP95 = 0, true
				}
				if el.HaveInFlight {
					load.InFlight, load.HaveInFlight = el.AvgInFlight, true
				} else {
					load.InFlight, load.HaveInFlight = 0, true
				}
			} else {
				// Fresh ingress nodes reported edge latency metrics and this service had zero
				// traffic in the 30s window: treat as zero load so idle services can scale down.
				load.P95LatencyMS, load.HaveP95 = 0, true
				load.InFlight, load.HaveInFlight = 0, true
			}
		}
	}
	return load, noDomain
}
