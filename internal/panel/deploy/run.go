package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/deploymentvars"
	"github.com/evumi/berth/internal/panel/diskguard"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

var (
	errCancelled = errors.New("deployment cancelled")
	// errAwaitingApproval ends a run that held its deployment for approval: not a failure,
	// the deployment stays queued and is dispatched again once it is released.
	errAwaitingApproval = errors.New("deployment awaits approval")
	errServiceStopped   = errors.New("the service was deleted while this deployment was in progress")
	// errEnvironmentStopped: a preview environment was closed or put to sleep mid-deployment.
	errEnvironmentStopped = errors.New("the preview environment was stopped while this deployment was in progress")
	// errEnvPending: rule 7, nothing is built or started in a preview waiting for approval.
	errEnvPending = errors.New("the preview environment is waiting for a member to approve its newest commit, so nothing is built or started in it")
	errEnvDeleted = errors.New("the preview environment has been closed, so nothing is built or started in it")
	// errConfirmTimeout: ingress nodes did not confirm the routes within Config.ConfirmTimeout.
	errConfirmTimeout = errors.New("not every connected ingress node confirmed the new routes in time")
)

// run is one deployment being processed.
type run struct {
	o   *Orchestrator
	os  store.OrgStore
	dep *core.Deployment
	svc *core.Service
	env *core.Environment

	imageVolumesOnce sync.Once // one timeline event per deployment, not per instance

	status              core.DeployStatus
	red                 *Redactor
	pullAuth            *agentpb.RegistryAuth
	serviceHost         string
	image               string
	only                []string // nodes the image exists on (locally built images)
	imageArch           string   // architecture the image was built for ("" when unknown)
	vars                map[string]string
	configFiles         []*agentpb.ContainerFile // the service's own files in this environment
	duckEnv             map[string]string        // platform DuckDB variables, over vars
	ext                 *store.ExternalAccess    // enabled database external access (external.go)
	pubPorts            []core.ServicePublicPort // production TCP/UDP public ports (public_ports.go)
	ownImage            bool                     // image is in the panel registry and was built by this service
	userCancelled       atomic.Bool
	noCancel            atomic.Bool
	freshResourceConfig bool
	jobCfg              *berthjson.Config // what berth.json / vercel.json declared (jobs.go); nil: nothing
	progressed          bool              // hooks.Progress was told this run started working

	mu       sync.Mutex
	newInsts []*core.Instance
	old      []core.Instance
	// leftovers: other non-terminal instances of the service in this environment that are not
	// routed (draining, kept, or starting rows a crash left). A recreate stops them too.
	leftovers []core.Instance
	volPin    string          // node recorded as holding the volumes (store.VolumeNode)
	volGen    int             // active Blue-Green volume generation (store.VolumeGeneration)
	owner     *volumeOwner    // the service whose volumes this one mounts (shared_volumes.go)
	lockNoted bool            // noteVolumeLocks ran
	stopped   map[string]bool // old instance ids already stopped
	prepared  map[string]bool // nodes with network (and image) ready
	routed    bool
	// unconfirmed: the last route push was written but not confirmed by Traefik.
	unconfirmed bool
	// wrote is the state this run last stored for each instance whose routing it changed;
	// reverts are CAS from it, so they never undo a concurrent stop.
	wrote map[string]core.InstanceState
	// serving: new instances of finished rolling batches. A later failure keeps them routed
	// (partial rollout) instead of tearing down instances that already took over traffic.
	serving map[string]bool
	// draining: drainAsync owns the journal entry and removes it when the drain is done.
	draining bool
	// deferred: old instances of earlier rolling batches that were not stopped because an
	// ingress had not confirmed yet; the final drain takes them along.
	deferred       []*core.Instance
	reservations   []func(string, func() error) (bool, error)
	workerReleases []func(string)
	// placed: nodes of the instances placed so far (one entry per copy), the Existing of the
	// next placement when deployment regions are set (regions.go).
	placed []string
	// diskWarned: nodes this run already warned about for a low disk.
	diskWarned map[string]bool

	// Coalesced build/deploy log persistence (deploylog.go). Lock order: logFlushMu -> logMu.
	logFlushMu sync.Mutex
	logMu      sync.Mutex
	logBuf     []byte
	logTimer   *time.Timer
}

func (o *Orchestrator) process(wctx context.Context, d *core.Deployment) {
	os := o.store.Org(d.OrgID)
	r := &run{o: o, os: os, dep: d, status: d.Status, red: NewRedactor(), stopped: map[string]bool{}, prepared: map[string]bool{},
		wrote: map[string]core.InstanceState{}, serving: map[string]bool{}}
	// Deferred first, so it runs last: after the final status and every other write of the run.
	defer o.settleRoutes()
	defer r.flushLog(context.Background())
	defer r.releaseReservations()
	o.mu.Lock()
	o.runs[d.ID] = r
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		delete(o.runs, d.ID)
		o.mu.Unlock()
	}()
	wroteTerminal := true
	defer func() {
		r.mu.Lock()
		draining := r.draining
		r.mu.Unlock()
		if draining || !wroteTerminal {
			return // a crash mid-drain or failed shutdown write must still find the entry in the journal
		}
		if err := o.journal.remove(d.ID); err != nil {
			o.log.Warn("deploy journal", "err", err)
		}
	}()
	if err := o.journal.update(d.ID, func(e *journalEntry) {
		e.OrgID, e.ServiceID, e.EnvID = d.OrgID, d.ServiceID, d.EnvironmentID
	}); err != nil {
		o.log.Warn("deploy journal", "err", err)
	}

	ctx, cancel := context.WithCancelCause(wctx)
	defer cancel(nil)
	go r.watch(ctx, cancel)

	err := r.execute(ctx)
	if err == nil || errors.Is(err, errAwaitingApproval) {
		return // held for approval: still queued, picked up again once it is released
	}
	cancel(nil)
	// A step can fail as a side effect of a cancel the watcher has not seen yet.
	if !r.userCancelled.Load() && !r.noCancel.Load() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		if d, gerr := os.Deployment(sctx, d.ID); gerr == nil && d.Status == core.DeployCancelled {
			r.userCancelled.Store(true)
		}
		scancel()
	}
	switch {
	case r.userCancelled.Load() || errors.Is(err, errCancelled):
		r.cancelled()
	case wctx.Err() != nil || o.runCtx.Err() != nil: // a shutdown reaches wctx a moment after runCtx
		cause := context.Cause(wctx)
		if errors.Is(cause, errServiceStopped) || errors.Is(cause, errEnvironmentStopped) || errors.Is(cause, errServicePaused) {
			r.fail(cause)
		} else if !o.shuttingDown() && cause != nil && !errors.Is(cause, context.Canceled) {
			r.fail(cause)
		} else if r.dep.BuildExecutor == core.BuildExecutorActions && r.status.PreStart() {
			// Persisted remote intent survives a graceful shutdown as well as a crash.
			wroteTerminal = false
			return
		} else {
			wroteTerminal = r.failShutdown(wctx)
		}
	default:
		r.fail(err)
	}
}

// watch notices a cancellation done by the API (status CAS to cancelled) until switching starts.
func (r *run) watch(ctx context.Context, cancel context.CancelCauseFunc) {
	t := time.NewTicker(r.o.cfg.CancelPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.o.kicked():
		}
		if r.noCancel.Load() {
			return
		}
		d, err := r.os.Deployment(ctx, r.dep.ID)
		if err == nil && d.Status == core.DeployCancelled && !r.noCancel.Load() {
			r.userCancelled.Store(true)
			cancel(errCancelled)
			return
		}
	}
}

func (r *run) now() time.Time { return r.o.cfg.Now() }

func (r *run) event(ctx context.Context, st core.DeployStatus, msg string) {
	r.o.event(ctx, r.os, r.dep.ID, st, r.red.String(msg))
}

// to moves the deployment to next with a CAS from the status this run last set.
func (r *run) to(ctx context.Context, next core.DeployStatus, msg string) error {
	if next.Terminal() {
		// Flush buffered logs before recording a terminal status so status pollers never read truncated logs.
		r.flushLog(ctx)
	}
	if err := r.os.UpdateDeploymentStatus(ctx, r.dep.ID, r.status, next, "", r.now()); err != nil {
		if d, gerr := r.os.Deployment(context.WithoutCancel(ctx), r.dep.ID); gerr == nil && d.Status == core.DeployCancelled {
			r.userCancelled.Store(true)
			return errCancelled
		}
		return fmt.Errorf("could not record status %s: %w", next, err)
	}
	r.status = next
	r.logStatus(ctx, next, msg)
	r.o.hub.publish(r.dep.OrgID, r.dep.ID, core.DeployUpdate{Status: next})
	r.event(ctx, next, msg)
	if (next == core.DeployBuilding || next == core.DeployStarting || next == core.DeployStaging) && !r.progressed {
		r.progressed = true
		r.progress(next)
	}
	if next == core.DeployLive {
		if r.svc != nil && (r.env == nil || r.env.Kind == core.EnvProduction) {
			// Always clear sleeping_at on production DeployLive (r.svc.Sleeping may be stale if
			// SleepService ran concurrently before this deploy started).
			_ = r.os.SetServiceSleeping(ctx, r.svc.ID, time.Time{})
			r.svc.Sleeping = false
			if r.svc.ScaleToZeroActive() {
				_ = r.os.UpdateServiceLastActive(ctx, r.svc.ID, r.now())
			}
		}
		r.finished(next, msg)
		r.cancelHeldOlder(ctx)
	}
	return nil
}

func (r *run) execute(ctx context.Context) error {
	svc, err := r.os.Service(ctx, r.dep.ServiceID)
	if err != nil {
		return errors.New("the service no longer exists")
	}
	svc.Defaults()
	// Defaults applies the shared-volume safety rule. Database members instead use
	// independent volumes and the replication orchestrator below.
	if databases.Replicated(svc) {
		svc.Strategy = core.StrategyRolling
	}
	r.svc = svc
	// The one place deployment regions enter placement: everything this run builds or places
	// (instances, rolling batches, predeploy jobs, database members) inherits them.
	ctx = scheduler.WithRegions(ctx, svc.DeploymentRegions)
	// Stateful services (volumes, databases, embedded DuckDB) must never land on ephemeral
	// cloud-provisioned nodes whose local storage is destroyed on idle reclamation.
	if svc.KeepsData() {
		ctx = scheduler.WithNoEphemeral(ctx)
	}
	env, err := r.os.Environment(ctx, r.dep.EnvironmentID)
	if err != nil {
		return errors.New("the environment no longer exists")
	}
	r.env = env
	if len(svc.Volumes) > 0 {
		gen, err := r.os.VolumeGeneration(ctx, svc.ID, env.ID)
		if err != nil {
			return fmt.Errorf("could not load the service's volume generation: %w", err)
		}
		r.volGen = gen
	}
	// The one place the replica count of this run is decided: an autoscaled service's previews
	// run one copy (core.Service.ReplicasIn).
	svc.Replicas = svc.ReplicasIn(env.Kind)
	r.serviceHost, err = serviceaddress.Hostname(ctx, r.os, r.o.store.System(), svc.ID, env)
	if err != nil {
		return fmt.Errorf("resolve service DNS identity: %w", err)
	}
	if err := r.checkEnv(ctx); err != nil {
		return err
	}
	// The release policy first (built in), then the project's deployment policy script. A
	// scale or auto-wake re-runs the live version and is neither held nor judged.
	if g := r.o.hooks.Release; g != nil && r.dep.Trigger != core.TriggerScale && r.dep.Trigger != core.TriggerWake {
		hold, err := g(ctx, r.os, r.dep, svc, env)
		if err != nil {
			return err
		}
		if hold != "" {
			return r.awaitApproval(ctx, hold)
		}
	}
	if r.o.hooks.Admission != nil && r.dep.Trigger != core.TriggerScale && r.dep.Trigger != core.TriggerWake {
		if err := r.o.hooks.Admission(ctx, r.os, r.dep, svc, env); err != nil {
			return err
		}
	}
	if svc.Kind == core.ServiceKindStatic {
		return r.executeStatic(ctx)
	}
	if r.ext, err = r.loadExternal(ctx); err != nil {
		return err
	}
	if r.pubPorts, err = r.loadPublicPorts(ctx); err != nil {
		return err
	}
	if len(r.pubPorts) > 0 || r.ext != nil {
		ctx = scheduler.WithNoEphemeral(ctx)
	}

	waitedOwner := false
	if r.svc.SharesVolumes() && r.o.reg == nil {
		// Without a registry a Git build stays on its build node, so resolve and wait for the
		// shared volume owner first and build on the node holding the owner's volumes.
		if err := r.waitVolumeOwner(ctx); err != nil {
			return err
		}
		waitedOwner = true
	}

	if err := r.resolveImage(ctx); err != nil {
		return err
	}
	r.ownImage = r.builtHere(ctx, r.image)
	if err := r.loadRemoteRegistry(ctx); err != nil {
		return err
	}
	if err := r.checkEnv(ctx); err != nil {
		return err
	}
	if (r.freshResourceConfig || r.dep.Trigger == "promote" && r.dep.RollbackOf != "") && r.jobCfg.HasResources() {
		if r.o.cfg.ReconcileResources == nil {
			return errors.New("resource declarations: resource manager is unavailable")
		}
		unpark, release := r.o.parkSlot() // platform provisioning needs a deployment worker slot
		err := r.o.cfg.ReconcileResources(ctx, r.dep, svc, env, r.jobCfg, func(msg string) { r.event(ctx, "", msg); r.logf(ctx, "%s", msg) })
		if err == nil {
			err = unpark(ctx)
		}
		release()
		if err != nil {
			return err
		}
	}
	if p := r.o.hooks.Prepare; p != nil {
		if err := p(ctx, r.os, svc, env); err != nil {
			return fmt.Errorf("could not prepare the service's variables: %w", err)
		}
	}
	vars, red, err := r.o.secrets.Resolve(ctx, r.os, env.ID, svc.ID)
	if err != nil {
		return fmt.Errorf("could not load the service's variables: %w", err)
	}
	r.red = r.red.AddFromEnv(red, vars)
	r.vars = vars
	if r.configFiles, err = r.loadConfigFiles(ctx, svc, env); err != nil {
		return err
	}
	duckEnv, note, err := duckdb.Env(svc.DuckDB, env, vars)
	if err != nil {
		return err
	}
	if note != "" {
		r.logf(ctx, "%s", note)
	}
	if svc.DuckDB != nil && svc.DuckDB.Writer != "" {
		if err := duckdb.ValidateWriter(svc, duckEnv); err != nil {
			return err
		}
		// Only instances deployed under the same protocol take part in the handover. An image
		// that declares the protocol may still have run without it (the app enables it), so a
		// matching image is not enough: any other writer stops before the first new one starts.
		instances, err := r.os.ServiceInstances(ctx, svc.ID, env.ID)
		if err != nil {
			return err
		}
		other := false
		seen := map[string]bool{}
		for _, instance := range instances {
			if instance.ContainerID == "" || instance.State == core.InstanceStopped || instance.State == core.InstanceFailed || seen[instance.DeploymentID] {
				continue
			}
			seen[instance.DeploymentID] = true
			previous, err := r.os.Deployment(ctx, instance.DeploymentID)
			if err != nil {
				return err
			}
			other = other || previous.Writer != svc.DuckDB.Writer
		}
		if other && svc.Strategy != core.StrategyRecreate {
			svc.Strategy = core.StrategyRecreate
			r.logf(ctx, "DuckDB: the running writer was not verified for %s, so it stops before the new one starts.", svc.DuckDB.Writer)
		}
	}
	r.duckEnv = duckEnv
	if svc.Source.Type == core.SourceWorker {
		var doc *store.WorkerDocument
		if svc.Source.WorkerApp() {
			doc, err = r.os.WorkerDocument(ctx, svc.ProjectID)
		} else {
			doc, err = r.os.WorkerRevision(ctx, svc.ProjectID, r.dep.CommitSHA)
		}
		if err != nil {
			return fmt.Errorf("Worker revision missing: %w", err)
		}
		if doc.Database == "libsql" && (vars["LIBSQL_URL"] == "" || vars["LIBSQL_AUTH_TOKEN"] == "") {
			return errors.New("bind a libSQL database or configure LIBSQL_URL and LIBSQL_AUTH_TOKEN in this environment")
		}
	}

	if svc.Source.Type == core.SourceWorker {
		err := waitWorkerDatabases(ctx, r.os, svc, env, r.o.cfg.RunTimeout, r.o.cfg.CancelPoll, r.o.parkSlot)
		if err != nil {
			return err
		}
	}

	if svc.Source.Type != core.SourceWorker && svc.Source.Type != core.SourceDatabase {
		err := waitLinkedDatabases(ctx, r.os, svc, env, r.o.cfg.PullTimeout+r.o.cfg.RunTimeout, r.o.cfg.BuildTimeout, r.o.cfg.CancelPoll, r.o.cfg.Now, r.o.parkSlot, func(msg string) { r.event(ctx, "", msg) })
		if err != nil {
			return err
		}
	}
	if !waitedOwner {
		if err := r.waitVolumeOwner(ctx); err != nil {
			return err
		}
	}

	if r.dep.Trigger == core.TriggerMigrate {
		// Same image, same variables, no pre-deploy jobs: only the instances that need a mesh
		// address are recreated (migrate.go).
		return r.migrate(ctx)
	}
	if r.dep.Trigger == core.TriggerScale {
		// Same image, same variables, no pre-deploy jobs: instances are only added or removed
		// (scale.go).
		return r.scale(ctx)
	}
	n := svc.Replicas
	if err := r.to(ctx, core.DeployStarting, fmt.Sprintf("Starting %d instance(s) of %s (%s strategy).", n, r.image, svc.Strategy)); err != nil {
		return err
	}
	if err := r.awaitNodes(ctx); err != nil {
		return err
	}
	if err := r.predeploy(ctx); err != nil {
		return err
	}

	if err := r.loadOld(ctx); err != nil {
		return err
	}

	if databases.Replicated(svc) {
		return r.clusterDeploy(ctx)
	}
	switch svc.Strategy {
	case core.StrategyRecreate:
		return r.recreate(ctx)
	case core.StrategyRolling:
		return r.rolling(ctx)
	case core.StrategyCanary:
		if svc.Canary >= 100 {
			return r.blueGreen(ctx, 0)
		}
		c := svc.Canary
		if c <= 0 {
			c = 10
		}
		return r.blueGreen(ctx, c)
	default:
		return r.blueGreen(ctx, 0)
	}
}

// loadOld sorts the service's other instances in this environment into old (healthy: what
// serves now) and leftovers, and journals the old routing so a crash can restore it. Every
// kind of run does this once, before it places anything.
func (r *run) loadOld(ctx context.Context) error {
	all, err := r.os.ServiceInstances(ctx, r.svc.ID, r.env.ID)
	if err != nil {
		return fmt.Errorf("could not load running instances: %w", err)
	}
	for _, i := range all {
		switch {
		case i.DeploymentID == r.dep.ID:
		case i.State == core.InstanceHealthy:
			r.old = append(r.old, i)
		default:
			r.leftovers = append(r.leftovers, i)
		}
	}
	snap := make([]oldRouting, len(r.old))
	for i, x := range r.old {
		snap[i] = oldRouting{ID: x.ID, Weight: x.Weight, State: x.State}
	}
	_ = r.o.journal.update(r.dep.ID, func(e *journalEntry) { e.Old = snap })
	return nil
}

// ---------- image ----------

func imageTag(serviceID, deploymentID string) string {
	return "berth/" + strings.ToLower(serviceID) + ":" + strings.ToLower(deploymentID)
}

func (r *run) local(image string) bool { return strings.HasPrefix(image, r.o.cfg.LocalImagePrefix) }

func (r *run) resolveImage(ctx context.Context) error {
	d := r.dep
	switch {
	case d.RollbackOf != "":
		src, err := r.os.Deployment(ctx, d.RollbackOf)
		if err != nil {
			return errors.New("the deployment to roll back to no longer exists")
		}
		if src.ServiceID != r.svc.ID {
			return errors.New("source deployment belongs to another service")
		}
		if src.Image == "" {
			return fmt.Errorf("deployment %s has no image to roll back to", src.ID)
		}
		r.image, r.imageArch = src.Image, src.ImageArch
		d.CommitSHA = src.CommitSHA
		if err := r.os.SetDeploymentImage(ctx, d.ID, src.Image, src.CommitSHA, src.CommitMessage); err != nil {
			return fmt.Errorf("could not record the image: %w", err)
		}
		if err := r.os.SetDeploymentArch(ctx, d.ID, src.ImageArch); err != nil {
			return fmt.Errorf("could not record the image: %w", err)
		}
		if r.local(src.Image) {
			if err := r.pinLocalImage(ctx, src.ID); err != nil {
				return err
			}
		}
		verb := "Rolling back to"
		switch d.Trigger {
		case core.TriggerResume:
			verb = "Starting again from"
		case core.TriggerWake:
			verb = "Waking from"
		}
		r.event(ctx, "", fmt.Sprintf("%s the image of deployment %s%s.", verb, src.ID, commitSuffix(src.CommitSHA)))
		return r.inheritJobConfig(ctx, src.ID)
	case d.Image != "":
		if d.BuildExecutor == core.BuildExecutorActions {
			if r.o.remote == nil {
				return errors.New("GitHub Actions executor unavailable during recovery")
			}
			b, err := r.os.RemoteBuildForDeployment(ctx, d.ID)
			if err != nil {
				return err
			}
			if _, err = r.o.remote.Consume(ctx, r.os, b.ID); err != nil {
				return err
			}
		}
		r.image, r.imageArch = d.Image, d.ImageArch
		// a failover move reuses the live image: it keeps that version's jobs
		if live, err := r.os.LiveDeployment(ctx, r.svc.ID, r.env.ID); err == nil && live.Image == d.Image {
			if r.local(d.Image) {
				if err := r.pinLocalImage(ctx, live.ID); err != nil {
					return err
				}
			}
			if d.Trigger == core.TriggerScale {
				return nil // never live: the jobs stay with the live deployment
			}
			return r.inheritJobConfig(ctx, live.ID)
		}
		return nil
	}
	switch r.svc.Source.Type {
	case core.SourceGit, core.SourceWorker:
		if d.BuildExecutor == core.BuildExecutorActions {
			return r.remoteBuild(ctx)
		}
		return r.build(ctx)
	case core.SourceImage, core.SourceDatabase:
		if r.svc.Source.Image == "" {
			return errors.New("the service has no image configured")
		}
		if r.local(r.svc.Source.Image) {
			// Locally built images of any service live under this prefix on the build nodes.
			return fmt.Errorf("image names starting with %q are reserved for images Berth builds", r.o.cfg.LocalImagePrefix)
		}
		r.image = r.svc.Source.Image
		if err := r.os.SetDeploymentImage(ctx, d.ID, r.image, d.CommitSHA, d.CommitMessage); err != nil {
			return fmt.Errorf("could not record the image: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("services of type %q cannot be deployed yet", r.svc.Source.Type)
	}
}

// A local image cannot be pulled by another node. Redeploys need the same placement
// restriction as rollbacks, even when the scheduler has more room on another worker.
func (r *run) pinLocalImage(ctx context.Context, source string) error {
	instances, err := r.os.Instances(ctx, source)
	if err != nil {
		return fmt.Errorf("load nodes holding the local image: %w", err)
	}
	for _, instance := range instances {
		if instance.NodeID != "" && !slices.Contains(r.only, instance.NodeID) {
			r.only = append(r.only, instance.NodeID)
		}
	}
	if len(r.only) == 0 {
		return errors.New("the local image has no recorded node; rebuild the service from source")
	}
	sort.Strings(r.only)
	return nil
}

func commitSuffix(sha string) string {
	if sha == "" {
		return ""
	}
	if len(sha) > 7 {
		sha = sha[:7]
	}
	return " (commit " + sha + ")"
}

func (r *run) build(ctx context.Context) (retErr error) {
	// Without a registry address (none configured, or the control node's mesh IP not known yet)
	// the image stays on the build node, which must then be able to run it.
	local := r.o.reg == nil || r.o.reg.ImageRef(r.dep.OrgID, r.svc.ID, r.dep.ID) == ""
	var (
		node           core.Node
		done           = func() {}
		err            error
		releaseBuilder func(string)
		pinnedVolume   bool
	)
	defer func() { done() }()
	defer func() {
		if releaseBuilder == nil {
			return
		}
		if retErr != nil {
			releaseBuilder("failed")
		} else {
			releaseBuilder("completed")
		}
	}()
	// Without a registry the image stays on the build node, so a service with volumes must be
	// built on the node holding them (even when cordoned): placement is pinned there. Wait for
	// that node while it is reconnecting (panel restart) before giving up.
	if len(r.svc.Volumes) > 0 && local {
		pin, pinErr := r.volumeNode(ctx)
		if pinErr != nil {
			return pinErr
		}
		if pin != "" {
			if n, out := r.outsideNode(ctx, pin); out {
				return volumeRegionErr(ctx, n) // before building: the image could only run there
			}
			if err := r.awaitNodeList(ctx, [][]string{{pin}}); err != nil {
				return err
			}
			n, e := r.o.store.System().Node(ctx, pin)
			if e != nil {
				return e
			}
			if n.Status != core.NodeOnline || !n.Worker {
				return fmt.Errorf("the service's volumes are on node %s, which is offline or not a worker; restore it before deploying", nodeName(*n))
			}
			pinnedVolume = true
			node, done = *n, r.o.builds.add(n.ID)
		}
	}
	if !pinnedVolume {
		opts := scheduler.BuildOpts{NeedWorker: local, Preview: r.env.Kind == core.EnvPreview}
		node, done, err = r.o.builds.pick(ctx, r.o.placer, opts)
		if errors.Is(err, scheduler.ErrNoNode) && r.o.machineScaler != nil && !(len(r.svc.Volumes) > 0 && local) {
			builderRegion := ""
			if local && len(r.svc.DeploymentRegions) > 0 {
				builderRegion = r.svc.DeploymentRegions[0]
			}
			r.event(ctx, core.DeployQueued, "No online build node available; provisioning an elastic cloud builder.")
			// Booting a machine takes minutes: another deployment may use the slot meanwhile.
			unpark, parked := r.o.parkSlot()
			defer parked()
			rel, scaleErr := r.o.machineScaler.EnsureBuilder(ctx, r.dep.OrgID, r.dep.ID, local, builderRegion)
			if scaleErr == nil {
				releaseBuilder = rel
				deadline := time.Now().Add(elasticWorkerReadyWait)
				werr := r.waitForNewBuilder(ctx, opts, deadline)
				if uerr := unpark(ctx); uerr != nil {
					return uerr
				}
				if werr != nil {
					err = werr
				} else {
					node, done, err = r.pickNewBuilder(ctx, opts, deadline)
				}
			} else {
				r.o.log.Warn("elastic builder scale-up failed", "deployment", r.dep.ID, "err", scaleErr)
				if uerr := unpark(ctx); uerr != nil {
					return uerr
				}
			}
		}
	}
	if err != nil {
		return fmt.Errorf("no node is available to build on: %w", err)
	}
	if r.env.Kind == core.EnvPreview {
		capable, ok := r.o.placer.(interface{ PreviewBuildIsolation(string) bool })
		if !ok || !capable.PreviewBuildIsolation(node.ID) {
			return fmt.Errorf("preview build refused on node %s: upgrade its agent to support preview build cache isolation", nodeName(node))
		}
	}
	if err := r.to(ctx, core.DeployBuilding, fmt.Sprintf("Building on node %s.", nodeName(node))); err != nil {
		return err
	}
	repoURL, token, gitUser := r.svc.Source.RepoURL, "", ""
	var buildSecrets map[string]string
	var worker, app *store.WorkerDocument
	if r.svc.Source.WorkerApp() {
		if app, err = r.os.WorkerDocument(ctx, r.svc.ProjectID); err != nil {
			return fmt.Errorf("Worker settings are missing: %w", err)
		}
	}
	if r.svc.Source.Type == core.SourceWorker && app == nil {
		worker, err = r.os.WorkerRevision(ctx, r.svc.ProjectID, r.dep.CommitSHA)
		if err != nil {
			return fmt.Errorf("worker revision is missing: %w", err)
		}
	}
	// An editable app runs its own install and build scripts, so it gets the build variables
	// (as secret mounts) like a Git Worker; it has no repository to authenticate to.
	if editable := worker != nil && worker.Mode == store.WorkerModeApp; editable {
		var bred []string
		buildSecrets, bred, err = r.o.secrets.ResolveBuild(ctx, r.os, r.env.ID, r.svc.ID)
		if err != nil {
			return fmt.Errorf("could not load build variables: %w", err)
		}
		r.red = r.red.Add(bred...)
	} else if worker == nil {
		minted := false
		if bc, ok := r.o.git.(GitBuildCredentials); ok {
			var release func()
			repoURL, gitUser, token, release, minted, err = bc.GitBuildCredentials(ctx, r.svc, r.dep.ID)
			if release != nil {
				defer release() // the build call below returns once the agent is done
			}
		}
		if !minted && err == nil {
			if cs, ok := r.o.git.(GitCloneSource); ok {
				repoURL, token, err = cs.GitClone(ctx, r.svc)
			} else {
				token, err = r.o.git.GitToken(ctx, r.svc)
			}
		}
		if err != nil {
			return fmt.Errorf("could not get access to the repository: %w", err)
		}
		var bred []string
		buildSecrets, bred, err = r.o.secrets.ResolveBuild(ctx, r.os, r.env.ID, r.svc.ID)
		if err != nil {
			return fmt.Errorf("could not load build variables: %w", err)
		}
		r.red = r.red.Add(append(bred, token)...)
	}

	// Rule 7: the commit is fixed when the deployment is queued (previews.PinDeployment). The
	// environment's head is never read here: a fork push may have replaced it with a commit
	// nobody approved. A preview deployment of the pull request's repository without a commit
	// (a failover rebuild) builds the commit that is live in the environment, or nothing.
	ref := r.dep.CommitSHA
	if ref == "" && r.env.Kind == core.EnvPreview && r.previewOfThisRepo(ctx) {
		if live, err := r.os.LiveDeployment(ctx, r.svc.ID, r.env.ID); err == nil && live.CommitSHA != "" {
			ref = live.CommitSHA
		} else {
			return errors.New("this preview deployment names no commit to build; deploy the preview again from the pull request")
		}
	}
	if ref == "" {
		ref = r.svc.Source.Branch
	}
	tag := imageTag(r.svc.ID, r.dep.ID)
	var push *agentpb.RegistryAuth // P1: push to the panel registry when there is one
	if r.o.reg != nil {
		if ref := r.o.reg.ImageRef(r.dep.OrgID, r.svc.ID, r.dep.ID); ref != "" {
			tag, push = ref, r.o.reg.Auth()
		}
	}
	buildEnv, err := deploymentvars.Resolve(ctx, r.os, r.dep, r.svc, r.env)
	if err != nil {
		return fmt.Errorf("load build metadata: %w", err)
	}
	// User values for platform-owned names never become build arguments or override metadata.
	for key := range buildSecrets {
		if core.DeploymentVariable(key) {
			delete(buildSecrets, key)
		}
	}
	reqID := newID("req_")
	logs, unsub := r.o.agents.Subscribe(reqID)
	defer unsub()
	stop := make(chan struct{})
	fwdDone := make(chan struct{})
	go r.forwardBuildLogs(logs, stop, fwdDone)

	bctx, cancel := context.WithTimeout(ctx, r.o.cfg.BuildTimeout)
	defer cancel()
	buildReq := &agentpb.Build{
		OrgId: r.dep.OrgID, ProjectId: r.svc.ProjectID, ServiceId: r.svc.ID, DeploymentId: r.dep.ID,
		RepoUrl: repoURL, Ref: ref, GitToken: token, GitUser: gitUser, Subdir: r.svc.Source.Subdir,
		DockerfilePath: r.svc.Source.DockerfilePath, Image: tag, BuildSecrets: buildSecrets, BuildEnv: buildEnv,
		Redact: r.red.Values(), Push: push,
		// A preview builds on the org's preview buildkitd, never with production's caches.
		Preview: r.env.Kind == core.EnvPreview, EnvironmentId: r.env.ID,
	}
	if h, ok := r.o.git.(GitCloneHints); ok && worker == nil {
		buildReq.FetchRef, buildReq.AllowPrivateHost = h.GitCloneHints(ctx, r.svc, r.env)
	}
	// A pushed image runs on any worker: when they all share one architecture and the builder
	// has another (an arm64 Mac mini building for amd64 servers), cross-build for theirs.
	if push != nil {
		buildReq.Platform = r.targetPlatform(ctx, node)
		// Elastic cloud builders start with an empty local BuildKit store; reuse layers through
		// the panel registry, strictly scoped per org/service/environment/arch so previews and
		// multi-arch or multi-env builds never cross-contaminate cache layers.
		if node.Ephemeral && r.o.reg != nil {
			targetArch := node.Arch
			if _, archPart, ok := strings.Cut(buildReq.Platform, "/"); ok && archPart != "" {
				targetArch = strings.ReplaceAll(archPart, "/", "-")
			}
			if targetArch == "" {
				targetArch = "default"
			}
			cacheTag := "buildcache-" + r.env.ID + "-" + targetArch
			buildReq.CacheRef = r.o.reg.ImageRef(r.dep.OrgID, r.svc.ID, cacheTag)
		}
	}
	if worker != nil {
		buildReq.Ref = ""
		buildReq.WorkerFiles = map[string]string{}
		for _, f := range worker.Files {
			buildReq.WorkerFiles[f.Path] = f.Content
		}
		if worker.Mode == store.WorkerModeApp {
			buildReq.WorkerApp = true
		} else {
			buildReq.WorkerDependencies = worker.Dependencies
		}
		buildReq.WorkerRevision = worker.Revision
		buildReq.WorkerDatabase = worker.Database
		buildReq.WorkerLockfile = worker.Lockfile
	}
	if app != nil {
		buildReq.WorkerApp = true
		buildReq.WorkerDatabase = app.Database
		buildReq.DockerfilePath = ""
	}
	res, err := r.o.call(bctx, node.ID, &agentpb.PanelMessage{RequestId: reqID, Cmd: &agentpb.PanelMessage_Build{Build: buildReq}})

	// Give trailing log chunks a moment to arrive before closing the stream.
	select {
	case <-fwdDone:
	case <-time.After(2 * time.Second):
	}
	close(stop)
	<-fwdDone
	if err != nil {
		if bctx.Err() != nil {
			// Cancelled, deleted or timed out: the agent keeps building until told otherwise.
			r.o.stopBuild(node.ID, reqID)
		}
		if bctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return fmt.Errorf("the build did not finish within %s", r.o.cfg.BuildTimeout)
		}
		return fmt.Errorf("build failed: %w", err)
	}
	br := res.GetBuild()
	if app != nil {
		sha := br.GetCommitSha()
		if len(sha) != 40 || strings.Trim(sha, "0123456789abcdef") != "" || br.GetBuilder() != "worker" || !br.GetFilesChecked() || !br.GetFoundBerthJson() {
			return errors.New("node agent did not return a verified Git Worker build; update the agent")
		}
	}
	if worker != nil && worker.Mode == store.WorkerModeApp && (br.GetBuilder() != "worker" || !br.GetFilesChecked() || !br.GetFoundBerthJson()) {
		return errors.New("node agent did not return a verified app build; update the agent")
	}
	if worker != nil {
		if br.GetWorkerLockfile() == "" || br.GetCommitSha() != worker.Revision {
			return errors.New("node agent did not return a locked Worker build; update the agent")
		}
		if err := r.os.SetWorkerLockfile(ctx, r.svc.ProjectID, worker.Revision, br.GetWorkerLockfile()); err != nil {
			return fmt.Errorf("could not pin Worker dependencies: %w", err)
		}
	}
	if buildReq.Platform != "" && br.GetPlatform() != buildReq.Platform {
		return fmt.Errorf("node %s built for its own architecture instead of %s; update its agent", nodeName(node), buildReq.Platform)
	}
	arch := node.Arch
	if p := buildReq.Platform; p != "" {
		arch = strings.TrimPrefix(p, "linux/")
	}
	if err := r.os.SetDeploymentArch(ctx, r.dep.ID, arch); err != nil {
		return fmt.Errorf("could not record the image: %w", err)
	}
	r.imageArch = arch
	image := br.GetImage()
	if image == "" {
		image = tag
	}
	sha, msg := br.GetCommitSha(), br.GetCommitMessage()
	if sha == "" {
		sha, msg = r.dep.CommitSHA, r.dep.CommitMessage
	}
	if err := r.os.SetDeploymentImage(ctx, r.dep.ID, image, sha, msg); err != nil {
		return fmt.Errorf("could not record the image: %w", err)
	}
	r.dep.CommitSHA, r.dep.CommitMessage = sha, msg
	r.image = image
	if push == nil {
		r.only = []string{node.ID}
	}
	if err := r.recordJobConfig(ctx, br); err != nil {
		return err
	}
	r.freshResourceConfig = br.GetFilesChecked()
	builder := br.GetBuilder()
	if builder == "" {
		builder = "build"
	}
	r.event(ctx, "", fmt.Sprintf("Build finished with %s%s.", builder, commitSuffix(sha)))
	return nil
}

// targetPlatform is the platform to cross-build for on node, or "" to build natively.
func (r *run) targetPlatform(ctx context.Context, node core.Node) string {
	a, ok := r.o.placer.(ArchPlacer)
	if !ok || node.Arch == "" {
		return ""
	}
	archs, err := a.WorkerArchs(ctx)
	if err != nil || len(archs) != 1 || archs[0] == node.Arch {
		return "" // mixed workers: build natively and place on the matching ones
	}
	return "linux/" + archs[0]
}

func (r *run) forwardBuildLogs(logs <-chan *agentpb.LogChunk, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	defer r.flushLog(context.Background())
	for {
		select {
		case <-stop:
			return
		case c, ok := <-logs:
			if !ok {
				return
			}
			if len(c.GetData()) > 0 {
				r.appendLog(context.Background(), c.GetData())
			}
			if c.GetEof() {
				return
			}
		}
	}
}

func nodeName(n core.Node) string {
	if n.Name != "" && n.Name != n.ID {
		return n.Name + " (" + n.ID + ")"
	}
	return n.ID
}

// ---------- instances ----------

// elasticWorkerReadyWait bounds how long a deployment waits for the scheduler to accept the
// elastic worker it asked for: the agent connects before the node has joined the mesh.
var elasticWorkerReadyWait = 3 * time.Minute

func (r *run) place(ctx context.Context, n int) ([]core.Node, error) {
	pctx := scheduler.WithPrefer(r.withPlaced(ctx), r.imageNodes())
	nodes, err := r.placeWithReplacement(pctx, n, r.svc.Strategy == core.StrategyRecreate)
	if errors.Is(err, scheduler.ErrNoNode) && r.o.machineScaler != nil && r.canScaleElasticWorker() {
		region := ""
		if len(r.svc.DeploymentRegions) > 0 {
			region = r.svc.DeploymentRegions[0]
		}
		r.event(ctx, core.DeployStarting, "No worker node available; provisioning an elastic cloud worker...")
		// Booting a machine takes minutes: another deployment may use the slot meanwhile.
		unpark, parked := r.o.parkSlot()
		defer parked()
		release, serr := r.o.machineScaler.EnsureWorker(ctx, r.dep.OrgID, r.dep.ID, region, r.imageArch)
		if serr == nil {
			deadline := time.Now().Add(elasticWorkerReadyWait)
			werr := r.waitForNewWorker(pctx, n, deadline)
			if uerr := unpark(ctx); uerr != nil {
				nodes, err = nil, uerr
			} else if werr != nil {
				nodes, err = nil, werr
			} else {
				nodes, err = r.placeOnNewWorker(pctx, n, deadline)
			}
			if err == nil {
				// Keep the startup lease alive until this deployment finishes and records live
				// instances (released in releaseReservations), so ReconcileOnce sees the live
				// containers via AllLiveInstances before the lease drops.
				r.mu.Lock()
				r.workerReleases = append(r.workerReleases, release)
				r.mu.Unlock()
			} else {
				release("failed")
			}
		} else {
			r.o.log.Warn("elastic worker scale-up failed", "deployment", r.dep.ID, "err", serr)
			if uerr := unpark(ctx); uerr != nil {
				return nil, uerr
			}
		}
	}
	for _, node := range nodes {
		r.placed = append(r.placed, node.ID)
	}
	r.warnLowDisk(ctx, nodes)
	return nodes, err
}

// waitForNewBuilder waits while parked for a newly connected elastic builder to join the mesh
// and become selectable by the scheduler, without holding an in-flight build count.
func (r *run) waitForNewBuilder(ctx context.Context, opts scheduler.BuildOpts, deadline time.Time) error {
	for {
		_, err := r.o.placer.BuildNode(ctx, opts)
		if !errors.Is(err, scheduler.ErrNoNode) || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.o.cfg.CancelPoll):
		}
	}
}

// pickNewBuilder picks and counts a build on a newly ready elastic builder once this run holds
// its deployment slot again.
func (r *run) pickNewBuilder(ctx context.Context, opts scheduler.BuildOpts, deadline time.Time) (core.Node, func(), error) {
	for {
		node, done, err := r.o.builds.pick(ctx, r.o.placer, opts)
		if !errors.Is(err, scheduler.ErrNoNode) || !time.Now().Before(deadline) {
			return node, done, err
		}
		select {
		case <-ctx.Done():
			return core.Node{}, func() {}, ctx.Err()
		case <-time.After(r.o.cfg.CancelPoll):
		}
	}
}

// waitForNewWorker waits while parked for the scheduler to accept a worker that just connected
// (it skips the node until it has joined the mesh) without holding CPU reservations.
func (r *run) waitForNewWorker(ctx context.Context, n int, deadline time.Time) error {
	for {
		_, err := r.placeOnce(ctx, n, r.svc.Strategy == core.StrategyRecreate, false)
		if !errors.Is(err, scheduler.ErrNoNode) || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.o.cfg.CancelPoll):
		}
	}
}

// placeOnNewWorker reserves capacity on a worker that just connected once this run holds its
// deployment slot again.
func (r *run) placeOnNewWorker(ctx context.Context, n int, deadline time.Time) ([]core.Node, error) {
	for {
		nodes, err := r.placeOnce(ctx, n, r.svc.Strategy == core.StrategyRecreate, true)
		if !errors.Is(err, scheduler.ErrNoNode) || !time.Now().Before(deadline) {
			return nodes, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(r.o.cfg.CancelPoll):
		}
	}
}

// imageNodes are the nodes that run (or, draining or left behind, last ran) the service's
// current instances: the image is already there, so placement prefers them when nothing else
// tells the candidates apart (scheduler.Constraint.Prefer).
func (r *run) imageNodes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for _, group := range [][]core.Instance{r.old, r.leftovers} {
		for _, inst := range group {
			if inst.NodeID != "" && !slices.Contains(ids, inst.NodeID) {
				ids = append(ids, inst.NodeID)
			}
		}
	}
	return ids
}

// warnLowDisk puts a timeline warning for each chosen node whose disk is below the placement
// threshold. Placement passes such a node over whenever another candidate has room, so a node
// that is chosen anyway is pinned (volumes, external access, the image's only copy) or every
// eligible node is low.
func (r *run) warnLowDisk(ctx context.Context, nodes []core.Node) {
	d, ok := r.o.placer.(DiskPlacer)
	if !ok {
		return
	}
	for _, n := range nodes {
		total, free, low := d.LowDisk(n.ID)
		r.mu.Lock()
		seen := r.diskWarned[n.ID]
		if low && r.diskWarned == nil {
			r.diskWarned = map[string]bool{}
		}
		if low {
			r.diskWarned[n.ID] = true
		}
		r.mu.Unlock()
		if !low || seen {
			continue
		}
		r.event(ctx, "", fmt.Sprintf("Warning: node %s is low on disk (%s; the platform keeps %s free for image pulls). No eligible node had more room: the service is pinned to this node or every eligible node is low, so the image pull may fail with \"no space left on device\". Unused images on the node are being cleaned up.",
			nodeName(n), diskguard.Describe(total, free), diskguard.GiB(diskguard.ThresholdMB(total))))
	}
}

func (r *run) canScaleElasticWorker() bool {
	if r.svc.KeepsData() || len(r.pubPorts) > 0 || r.ext != nil {
		return false
	}
	if r.pinnedNode() != "" || len(r.only) > 0 {
		return false
	}
	return true
}

func (r *run) placeWithReplacement(ctx context.Context, n int, replacement bool) ([]core.Node, error) {
	return r.placeOnce(ctx, n, replacement, true)
}

func (r *run) placeOnce(ctx context.Context, n int, replacement, reserve bool) ([]core.Node, error) {
	only, err := r.placeOnly() // external access pins a database to its port's node
	if err != nil {
		return nil, err
	}
	extPin, pin := r.pinnedNode(), ""
	if extPin == "" {
		if pin, err = r.volumeNode(ctx); err != nil {
			return nil, err
		}
	}
	if err := r.placeRegionChecks(ctx, extPin, pin); err != nil {
		return nil, err
	}
	if pin != "" {
		if len(only) > 0 && !slices.Contains(only, pin) {
			return nil, fmt.Errorf("the service's volumes are on node %s, but the image exists only on node(s) %s; volumes are node-local, so the service can only run on %s", pin, strings.Join(only, ", "), pin)
		}
		only = []string{pin}
	}
	if len(only) == 0 && r.imageArch != "" {
		if a, ok := r.o.placer.(ArchPlacer); ok {
			ids, err := a.ArchNodes(ctx, r.imageArch)
			if err != nil {
				return nil, err
			}
			if ids != nil && len(ids) == 0 {
				return nil, archRegionErr(ctx, r.imageArch)
			}
			only = ids
		}
	}
	// First copies sharing a volume must fit together; selecting by memory alone can pin
	// them to a CPU-full node while another node can accommodate the complete group.
	together := pin == "" && extPin == "" && len(r.svc.Volumes) > 0 && n > 1
	var nodes []core.Node
	if p, ok := r.o.placer.(ReservingPlacer); ok {
		var replace []string
		if replacement {
			for _, inst := range r.old {
				replace = append(replace, inst.ID)
			}
			for _, inst := range r.leftovers {
				replace = append(replace, inst.ID)
			}
		}
		var consume func(string, func() error) (bool, error)
		nodes, consume, err = p.ReservePlace(ctx, n, r.svc.Resources, only, replace, together)
		if err == nil {
			if reserve {
				r.mu.Lock()
				r.reservations = append(r.reservations, consume)
				r.mu.Unlock()
			} else {
				_, _ = consume("", nil)
			}
		}
	} else {
		if together {
			if first, err := r.o.placer.Place(ctx, 1, r.svc.Resources.MemoryRequest()*n, only); err == nil {
				only = []string{first[0].ID}
			}
		}
		nodes, err = r.o.placer.Place(ctx, n, r.svc.Resources.MemoryRequest(), only)
	}
	if err != nil {
		if extPin != "" {
			return nil, fmt.Errorf("external access keeps this database on node %s (its port and data are there), which cannot run it now: %w", extPin, err)
		}
		if pin != "" && r.svc.SharesVolumes() {
			return nil, fmt.Errorf("volume %s is shared from another service and is on node %s, which cannot run this service now (a service runs on the node of the volume it mounts): %w", firstShared(r.svc), pin, err)
		}
		if pin != "" {
			return nil, fmt.Errorf("the service's volumes are on node %s, which cannot run it now (volumes are node-local, so the service only runs there): %w", pin, err)
		}
		if len(r.only) > 0 {
			return nil, fmt.Errorf("the image exists only on node(s) %s, which cannot run it now: %w", strings.Join(r.only, ", "), err)
		}
		return nil, fmt.Errorf("no node can run this service: %w", err)
	}
	return nodes, nil
}

func (r *run) releaseReservations() {
	r.mu.Lock()
	for _, release := range r.reservations {
		_, _ = release("", nil)
	}
	r.reservations = nil
	workerRels := r.workerReleases
	r.workerReleases = nil
	r.mu.Unlock()

	outcome := "completed"
	if r.status != core.DeployLive {
		outcome = "failed"
	}
	for _, rel := range workerRels {
		rel(outcome)
	}
}

func (r *run) persistStarting(ctx context.Context, inst *core.Instance) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	inst.DNSCode = r.env.DNSCode
	inst.ServiceDNSLabel = r.svc.DNSLabel
	persist := func() error { return r.os.CreateInstance(ctx, inst) }
	for _, release := range r.reservations {
		if consumed, err := release(inst.NodeID, persist); consumed || err != nil {
			return err
		}
	}
	return persist() // non-reserving embedders preserve the original storage path
}

// volumeNode is the node holding this service's volumes in this environment, "" when it has no
// volumes or none was created yet. Volumes are node-local Docker volumes, so every copy of the
// service must run there; elsewhere it would start on new, empty volumes. The node is recorded
// (store.VolumeNode) when a copy first gets a container; older data without a record falls
// back to the serving instances, then to the newest instance of any deployment that got a
// container and did not fail. A node that was removed (its volumes are gone with it) releases
// the pin.
//
// A service that mounts another service's volume runs where that service's volumes are
// (sharedVolumeNode); its own volumes, if it has any, must be on the same node.
func (r *run) volumeNode(ctx context.Context) (string, error) {
	if len(r.svc.Volumes) == 0 {
		return "", nil
	}
	ownerID := r.svc.VolumeOwner()
	if ownerID == "" {
		return r.ownVolumeNode(ctx)
	}
	shared, err := r.sharedVolumeNode(ctx, ownerID)
	if err != nil || !r.svc.HasOwnVolumes() {
		return shared, err
	}
	own, err := r.ownVolumeNode(ctx)
	if err != nil {
		return "", err
	}
	if own != "" && shared != "" && own != shared {
		return "", fmt.Errorf("the service's own volumes are on node %s, but volume %s, which it mounts from another service, is on node %s; volumes are node-local, so it cannot run next to both: move its own data or remove one of the volumes", own, firstShared(r.svc), shared)
	}
	if own == "" {
		return shared, nil
	}
	return own, nil
}

// ownVolumeNode is volumeNode for the volumes named for this service itself.
func (r *run) ownVolumeNode(ctx context.Context) (string, error) {
	pin, err := r.os.VolumeNode(ctx, r.svc.ID, r.env.ID)
	if err != nil {
		return "", fmt.Errorf("could not load the node of the service's volumes: %w", err)
	}
	stored := pin != ""
	if !stored {
		if pin, err = r.legacyVolumeNode(ctx); err != nil {
			return "", err
		}
	}
	if pin == "" {
		return "", nil
	}
	n, err := r.o.store.System().Node(ctx, pin)
	switch {
	case errors.Is(err, core.ErrNotFound) || err == nil && !n.Worker && n.CertSerial == "":
		if r.svc.Platform == core.PlatformStorage || r.svc.Source.Type == core.SourceWorker {
			return "", fmt.Errorf("data volume node %s is unavailable; restore its data before moving the service", pin)
		}
		r.event(ctx, "", fmt.Sprintf("Warning: the service's volumes were on node %s, which has been removed. The service starts with new, empty volumes on another node.", pin))
		if err := r.os.SetVolumeNode(ctx, r.svc.ID, r.env.ID, ""); err != nil {
			return "", fmt.Errorf("could not release the volume pin: %w", err)
		}
		return "", nil
	case err != nil:
		return "", fmt.Errorf("could not load node %s: %w", pin, err)
	}
	if stored {
		r.volPin = pin
	} else {
		r.pinVolumes(ctx, pin) // backfill: data from before the pin was recorded
	}
	return pin, nil
}

// legacyVolumeNode finds the volume node of a service deployed before the pin was recorded:
// the serving instances' node, else the newest instance with a container that did not fail,
// across every deployment (not a recent window: many failed deployments in a row must not
// lose the pin).
func (r *run) legacyVolumeNode(ctx context.Context) (string, error) {
	if len(r.old) > 0 {
		return r.old[0].NodeID, nil
	}
	f := store.DeploymentFilter{EnvironmentID: r.env.ID, Limit: 100}
	for {
		ds, err := r.os.DeploymentPage(ctx, r.svc.ID, f)
		if err != nil {
			return "", fmt.Errorf("could not load previous deployments: %w", err)
		}
		for _, d := range ds {
			if d.ID == r.dep.ID {
				continue
			}
			insts, err := r.os.Instances(ctx, d.ID)
			if err != nil {
				return "", fmt.Errorf("could not load previous instances: %w", err)
			}
			for _, inst := range slices.Backward(insts) {
				if inst.ContainerID != "" && inst.NodeID != "" && inst.State != core.InstanceFailed {
					return inst.NodeID, nil
				}
			}
		}
		if len(ds) < f.Limit {
			return "", nil
		}
		last := ds[len(ds)-1]
		f.Before = store.DeploymentCursor{At: last.CreatedAt, ID: last.ID}
	}
}

// pinVolumes records the node a copy of a service with its own volumes got a container on.
func (r *run) pinVolumes(ctx context.Context, node string) {
	r.mu.Lock()
	same := r.volPin == node
	r.mu.Unlock()
	if !r.svc.HasOwnVolumes() || same {
		return
	}
	if err := r.os.SetVolumeNode(context.WithoutCancel(ctx), r.svc.ID, r.env.ID, node); err != nil {
		r.o.log.Warn("record the node of a service's volumes", "service", r.svc.ID, "node", node, "err", err)
		return
	}
	r.mu.Lock()
	r.volPin = node
	r.mu.Unlock()
}

// guardSingleCopy refuses to start a copy of a stateful service with volumes while any other
// copy of it in this environment may still be running: a non-terminal instance of another
// deployment, or a container of it queued for removal. Two copies never share its volumes.
func (r *run) guardSingleCopy(ctx context.Context) error {
	if !r.svc.Stateful || len(r.svc.Volumes) == 0 {
		return nil
	}
	all, err := r.os.ServiceInstances(ctx, r.svc.ID, r.env.ID)
	if err != nil {
		return fmt.Errorf("could not load running instances: %w", err)
	}
	for _, i := range all {
		if i.DeploymentID != r.dep.ID {
			return fmt.Errorf("instance %s of deployment %s (%s) may still be running on node %s, so no new copy starts: a stateful service never runs two copies; deploy again once it is stopped", i.ID, i.DeploymentID, i.State, i.NodeID)
		}
	}
	if p := r.o.pendingCleanup(r.svc.ID, r.env.ID); len(p) > 0 {
		return fmt.Errorf("container %s of this service could not be stopped yet, so no new copy starts: a stateful service never runs two copies; deploy again once the node is reachable", p[0])
	}
	return nil
}

func (r *run) prepare(ctx context.Context, node core.Node) error {
	r.mu.Lock()
	done := r.prepared[node.ID]
	r.mu.Unlock()
	if done {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, r.o.cfg.RunTimeout)
	defer cancel()
	_, err := r.o.call(cctx, node.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Network{Network: &agentpb.EnsureNetwork{
		Name: networkName(r.env.ID),
		Labels: map[string]string{
			"berth.org": r.dep.OrgID, "berth.project": r.svc.ProjectID, "berth.env": r.env.ID,
		},
	}}})
	if err != nil {
		return fmt.Errorf("could not create the environment network on node %s: %w", node.ID, err)
	}
	if !r.local(r.image) {
		r.event(ctx, "", fmt.Sprintf("Pulling %s on node %s.", r.image, nodeName(node)))
		r.logf(ctx, "Pulling %s on node %s…", r.image, nodeName(node))
		start := time.Now()
		pctx, pcancel := context.WithTimeout(ctx, r.o.cfg.PullTimeout)
		defer pcancel()
		expected := ""
		if strings.Contains(r.image, "@sha256:") && r.dep.CommitSHA != "" {
			expected = r.dep.CommitSHA
		}
		result, err := r.callLogged(pctx, node.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Pull{Pull: &agentpb.PullImage{Image: r.image, Auth: r.registryAuth(), Progress: true, ExpectedRevision: expected}}}, "")
		if err != nil {
			r.logf(ctx, "Pull failed after %s: %s", since(start), err)
			return registryPullError(ctx, r.image, node.ID, r.pullAuth != nil, err)
		}
		if expected != "" && result.GetPull().GetVerifiedRevision() != expected {
			return errors.New("agent did not verify the image revision; upgrade the agent before deploying remote artifacts")
		}
		r.logf(ctx, "Pulled %s on node %s in %s.", r.image, nodeName(node), since(start))
		r.event(ctx, "", fmt.Sprintf("Pulled %s on node %s in %s.", r.image, nodeName(node), since(start)))
	} else {
		r.logf(ctx, "Using image %s built by Berth; nothing to pull on node %s.", r.image, nodeName(node))
	}
	r.mu.Lock()
	r.prepared[node.ID] = true
	r.mu.Unlock()
	return nil
}

// volumeName is the Docker volume behind a service volume in this run's environment. It is
// built from server-side ids only (org, service, environment); the user's volume name is the
// last part. So two orgs or services that both call a volume "data" never share it, and a
// preview never mounts production's volume (rule 7).
func (r *run) volumeName(name string) string {
	return DockerVolumeNameGen(r.dep.OrgID, r.svc.ID, r.env.ID, name, r.volGen)
}

// previewOfThisRepo reports whether the preview's pull request is on this service's
// repository, so its head commit applies. Services of other repositories build their branch.
func (r *run) previewOfThisRepo(ctx context.Context) bool {
	repo := r.env.PRRepo()
	if repo.IsZero() {
		l, err := r.os.PreviewLink(ctx, r.env.ID)
		if err != nil {
			return true // no pull request link (previews created another way): keep the P0 behaviour
		}
		repo = core.RepoRef{Connection: l.ConnectionID, ID: l.RepoID}
	}
	return r.svc.Source.Repo() == repo
}

// checkEnv re-reads the environment's status: rule 7 refuses to build or start anything in a
// preview waiting for approval (a fork pushed after this deployment was queued) or closed.
//
// It also re-reads the service: one being deleted (tombstoned) or paused gets nothing built or
// started, even if the delete's or the pause's cancel has not reached this run yet.
func (r *run) checkEnv(ctx context.Context) error {
	if svc, err := r.os.Service(ctx, r.dep.ServiceID); errors.Is(err, core.ErrNotFound) || err == nil && svc.Deleting {
		return errServiceDeleting
	} else if err == nil && svc.Paused {
		return errServicePaused
	}
	if r.env.Kind != core.EnvPreview {
		return nil
	}
	env, err := r.os.Environment(ctx, r.env.ID)
	if err != nil {
		return errors.New("the environment no longer exists")
	}
	switch env.Status {
	case core.EnvPending:
		return errEnvPending
	case core.EnvDeleted, core.EnvArchiving, core.EnvArchived:
		return errEnvDeleted
	}
	return nil
}

// registryAuth is the panel registry credential, only for an image this service built.
func (r *run) registryAuth() *agentpb.RegistryAuth {
	if r.pullAuth != nil {
		return r.pullAuth
	}
	if r.ownImage {
		return r.o.reg.Auth()
	}
	return nil
}

// builtHere reports whether image is <registry>/<this org>/<this service>:<deployment> for a
// deployment of this service that recorded exactly this image (its build, or the source of a
// rollback). The registry has one credential for every org, so it must never be handed out
// for an image name a tenant typed: that would let one org pull another org's images.
func (r *run) builtHere(ctx context.Context, image string) bool {
	if r.o.reg == nil || !r.o.reg.Owns(image) {
		return false
	}
	slash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon < slash || colon < 0 {
		return false
	}
	depID := image[colon+1:]
	if image != r.o.reg.ImageRef(r.dep.OrgID, r.svc.ID, depID) {
		return false
	}
	if depID == strings.ToLower(r.dep.ID) {
		return true // built by this run
	}
	src, err := r.os.Deployment(ctx, depID)
	return err == nil && src.ServiceID == r.svc.ID && src.Image == image
}

func networkName(envID string) string { return "berth-" + strings.ToLower(envID) }

func (r *run) env_() map[string]string {
	env := make(map[string]string, len(r.vars)+5)
	for k, v := range r.vars {
		if !core.DeploymentVariable(k) {
			env[k] = v
		}
	}
	if r.svc.Source.Type == core.SourceWorker {
		env["BERTH_WORKER_REVISION"] = r.dep.CommitSHA
	}
	maps.Copy(env, r.duckEnv)
	env["BERTH_SERVICE_HOST"] = r.serviceHost
	// Berth's PORT is only a default: images that run their own proxy in the container need
	// the user's value (a variable on the service or inherited) to win.
	if _, set := r.vars["PORT"]; r.svc.Port > 0 && !set {
		env["PORT"] = strconv.Itoa(r.svc.Port)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A failed domain lookup must not erase the container's identity metadata.
	metadata, _ := deploymentvars.Resolve(ctx, r.os, r.dep, r.svc, r.env)
	maps.Copy(env, metadata)
	return env
}

// instanceSpec is what an instance's container runs: the service itself (appSpec), or a member
// or proxy of a clustered database (cluster.go).
// The stable client name follows the service endpoint, never an individual database replica.
func serviceNetworkAliases(aliases []string, svc *core.Service, env *core.Environment) []string {
	out := append([]string(nil), aliases...)
	if slices.Contains(aliases, svc.Slug) {
		return append(out, svc.ServiceHostnames(*env)...)
	}
	return out
}

type instanceSpec struct {
	image     string
	command   []string
	aliases   []string
	member    int
	volumes   []*agentpb.VolumeMount
	auth      *agentpb.RegistryAuth
	resources core.Resources
	external  bool // publishes the database's external ports
	pin       bool // records the node as the holder of the service's volumes
	// execCommand skips the image entrypoint (platform proxies: command is the whole startup).
	execCommand bool
	// files are written into the container before it starts (a D2 member's replication TLS).
	files []*agentpb.ContainerFile
	// configFiles are the service's own files (Service config files) and entrypoint its argv.
	configFiles []*agentpb.ContainerFile
	entrypoint  []string
	// extraPorts are further container ports published like the service port (a D2 member's
	// replication port), recorded in Instance.ExtraBackends for east-west forwarding.
	extraPorts []int32
	// writer is the DuckDB writer protocol the agent must find in the image's label.
	writer string
}

func (r *run) appSpec() instanceSpec {
	var vols []*agentpb.VolumeMount
	r.mu.Lock()
	owner := r.owner
	r.mu.Unlock()
	for _, v := range r.svc.Volumes {
		if v.FromService != "" && owner != nil {
			// The owner's volume in this environment, named for the owner from server-side ids;
			// from_service tells the agent this container may mount it.
			name := DockerVolumeNameGen(r.dep.OrgID, owner.id, r.env.ID, v.Name, owner.gen)
			vols = append(vols, &agentpb.VolumeMount{Name: name, MountPath: v.MountPath, FromService: owner.id})
			continue
		}
		vols = append(vols, &agentpb.VolumeMount{Name: r.volumeName(v.Name), MountPath: v.MountPath})
	}
	spec := instanceSpec{image: r.image, command: r.svc.Command, entrypoint: r.svc.Entrypoint, configFiles: r.configFiles, aliases: []string{r.svc.Slug}, volumes: vols,
		auth: r.registryAuth(), resources: r.svc.Resources, external: true, pin: true}
	if r.svc.DuckDB != nil {
		spec.writer = r.svc.DuckDB.Writer
	}
	if core.StorageClusterMember(r.svc) {
		// Raft between members: published like the S3 port and forwarded east-west under the
		// member's alias (eastwest.Compute), so no member needs host networking.
		spec.extraPorts = append(spec.extraPorts, core.StorageRaftPort)
	}
	if r.svc.Port > 0 && len(r.svc.ExtraPorts) > 0 {
		const maxExtraPorts = 4
		seen := map[int]bool{r.svc.Port: true}
		for _, p := range spec.extraPorts {
			seen[int(p)] = true
		}
		added := 0
		for _, p := range r.svc.ExtraPorts {
			if p < 1 || p > 65535 || seen[p] {
				continue
			}
			seen[p] = true
			spec.extraPorts = append(spec.extraPorts, int32(p))
			added++
			if added == maxExtraPorts {
				break
			}
		}
	}
	for _, ep := range r.publicPortExtraPorts(r.publicPortContainerPort()) {
		if !slices.Contains(spec.extraPorts, ep) {
			spec.extraPorts = append(spec.extraPorts, ep)
		}
	}
	return spec
}

func (r *run) startOne(ctx context.Context, node core.Node, env map[string]string) (*core.Instance, error) {
	r.mu.Lock()
	resolved := r.owner != nil
	r.mu.Unlock()
	if r.svc.SharesVolumes() && !resolved {
		// appSpec would name a volume of this service instead of the owner's.
		return nil, errors.New("the owner of the service's shared volume was not resolved; deploy again")
	}
	r.noteVolumeLocks(ctx, node)
	return r.startInstance(ctx, node, env, r.appSpec())
}

func (r *run) startInstance(ctx context.Context, node core.Node, env map[string]string, spec instanceSpec) (*core.Instance, error) {
	inst := &core.Instance{
		ID: newID("ins_"), OrgID: r.dep.OrgID, DeploymentID: r.dep.ID, ServiceID: r.svc.ID,
		EnvironmentID: r.env.ID, NodeID: node.ID, State: core.InstanceStarting, Member: spec.member, CreatedAt: r.now(),
	}
	snapshotKind(r.svc, inst)
	resources := spec.resources
	inst.Resources = &resources
	r.o.markInflight(inst.ID)
	if err := r.persistStarting(ctx, inst); err != nil {
		r.o.clearInflight(inst.ID)
		return nil, fmt.Errorf("could not record the instance: %w", err)
	}
	r.mu.Lock()
	r.newInsts = append(r.newInsts, inst)
	ids := make([]string, len(r.newInsts))
	for i, x := range r.newInsts {
		ids[i] = x.ID
	}
	r.mu.Unlock()
	_ = r.o.journal.update(r.dep.ID, func(e *journalEntry) { e.New = ids })

	// Refuse the node before anything is reserved for the instance: a start the admin fence
	// turns down must not leave an external-port hold or a reissued certificate behind.
	if err := r.checkStartNode(ctx, node.ID); err != nil {
		inst.State = core.InstanceFailed
		_ = r.os.UpdateInstance(context.WithoutCancel(ctx), inst)
		return inst, err
	}
	var extPorts []*agentpb.ExternalPort
	var err error
	if spec.external {
		if r.ext != nil {
			extPorts, err = r.externalPorts(ctx, node)
		} else if dbexternal.HasDirectPorts(r.pubPorts) {
			extPorts, err = r.directPublicPorts(ctx, node)
		}
	}
	var files []*agentpb.ContainerFile
	if err == nil {
		files, err = r.externalTLS(ctx, node, extPorts)
		files = append(files, spec.files...)
	}
	if err == nil {
		if r.ext != nil {
			err = r.holdExternal(ctx, inst, node, extPorts)
		} else if len(extPorts) > 0 {
			err = r.holdPublicPorts(ctx, inst, node, extPorts)
		}
	}
	if err != nil {
		inst.State = core.InstanceFailed
		_ = r.os.UpdateInstance(context.WithoutCancel(ctx), inst)
		return inst, err
	}
	if spec.external {
		env = maps.Clone(env)
		env["BERTH_EXTERNAL_TLS_FINGERPRINT"] = tlsFingerprint(len(files) > 0, func() string {
			if r.ext != nil {
				return r.ext.TLSCertPEM
			}
			return ""
		}())
	}
	if duckdb.PeerAddressed(r.svc) && slices.Contains(spec.aliases, r.svc.Slug) {
		// The app advertises this address to its other instances; its container address would be
		// unreachable from other nodes. Platform-owned: it replaces any configured value.
		alias := duckdb.InstanceAlias(r.svc.Slug, inst.ID)
		spec.aliases = append(slices.Clone(spec.aliases), alias)
		env = maps.Clone(env)
		for _, k := range duckdb.InstanceHostKeys(spec.image) {
			env[k] = alias
		}
	}
	required := spec.writer
	if duckdb.LegacyWriter(spec.image, spec.command, spec.writer) {
		required = ""
	}
	r.logf(ctx, "Creating instance %s on node %s…", shortInstance(inst.ID), nodeName(node))
	r.event(ctx, "", fmt.Sprintf("Creating the container of instance %s on node %s.", shortInstance(inst.ID), nodeName(node)))
	cctx, cancel := context.WithTimeout(ctx, r.o.cfg.RunTimeout)
	defer cancel()
	labels := map[string]string{
		"berth.org": r.dep.OrgID, "berth.project": r.svc.ProjectID, "berth.env": r.env.ID,
		"berth.service": r.svc.ID, "berth.deployment": r.dep.ID, "berth.instance": inst.ID,
	}
	if spec.member == databases.ProxyMember {
		labels["berth.no_exec"] = "1"
	}
	otelSpec, env := r.applyOTel(ctx, inst, spec, env)
	containerPort := r.publicPortContainerPort()
	runReq := &agentpb.RunContainer{
		InstanceId: inst.ID, Image: spec.image, Name: "berth-" + strings.ToLower(r.svc.Slug) + "-" + inst.ID,
		Network: networkName(r.env.ID), NetworkAliases: serviceNetworkAliases(spec.aliases, r.svc, r.env), Env: env,
		Labels:        labels,
		ContainerPort: int32(containerPort), CpuMilli: int32(spec.resources.CPUMilli), MemoryMb: int32(spec.resources.MemoryMB),
		CpuRequestMilli: int32(spec.resources.CPURequest()), OomScoreAdj: int32(r.svc.OOMScoreAdj(r.env.Kind)),
		UseRunsc: node.Runsc, Command: spec.command, Volumes: spec.volumes, Redact: r.red.Values(),
		RegistryAuth: spec.auth, ExternalPorts: extPorts, Files: files, ExecCommand: spec.execCommand, LogMaxBytes: r.o.logMaxBytes(cctx),
		ExtraPorts: spec.extraPorts, RequiredWriter: required, Otel: otelSpec,
		ConfigFiles: spec.configFiles, Entrypoint: spec.entrypoint, StopGraceSeconds: int32(r.svc.StopGrace),
	}
	withHealthcheck(r.svc, runReq)
	runReq.User = r.svc.User
	res, err := r.o.call(cctx, node.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: runReq}})
	if err != nil {
		// The agent may still be creating the container (the panel stopped waiting: a cancel,
		// a delete, a timeout) or may have left one behind (exited during start): remove every
		// container of the instance; the agent refuses a start of it from now on.
		_ = r.o.removeByInstance(node.ID, cleanupItem{kind: core.RemoveInstanceKind, owner: r.svc.ID + "|" + r.env.ID,
			org: r.dep.OrgID, instance: inst.ID})
		inst.State = core.InstanceFailed
		_ = r.os.UpdateInstance(context.WithoutCancel(ctx), inst)
		r.logf(ctx, "Instance %s could not start: %s", shortInstance(inst.ID), err)
		return inst, fmt.Errorf("instance %s could not start on node %s: %w", inst.ID, node.ID, err)
	}
	run := res.GetRun()
	r.noteRunResult(ctx, node, inst, run)
	if required != "" && run.GetVerifiedWriter() != required {
		// The registry refuses such a start for an agent without the check; this one answered
		// without verifying anyway.
		if err := r.o.removeByInstance(node.ID, cleanupItem{kind: core.RemoveInstanceKind, owner: r.svc.ID + "|" + r.env.ID,
			org: r.dep.OrgID, instance: inst.ID}); err != nil {
			r.o.log.Warn("remove unverified DuckDB writer", "instance", inst.ID, "node", node.ID, "err", err)
		}
		inst.State = core.InstanceFailed
		_ = r.os.UpdateInstance(context.WithoutCancel(ctx), inst)
		return inst, fmt.Errorf("node %s did not verify the image's DuckDB writer label; upgrade its agent", nodeName(node))
	}
	r.logf(ctx, "Started container %s for instance %s.", shortContainer(run.GetContainerId()), shortInstance(inst.ID))
	r.mu.Lock()
	inst.ContainerID, inst.BackendAddr = run.GetContainerId(), run.GetBackendAddr()
	r.mu.Unlock()
	if err := r.os.UpdateInstanceAddr(ctx, inst.ID, run.GetContainerId(), run.GetBackendAddr()); err != nil {
		return inst, fmt.Errorf("could not record the instance: %w", err)
	}
	// After the container is recorded, so a failure here leaves it to the deployment's cleanup.
	r.mu.Lock()
	record := spec.writer != "" && r.dep.Writer != spec.writer
	r.mu.Unlock()
	if record {
		if err := r.os.SetDeploymentWriter(ctx, r.dep.ID, spec.writer); err != nil {
			return inst, fmt.Errorf("could not record the deployment's writer: %w", err)
		}
		r.mu.Lock()
		r.dep.Writer = spec.writer
		r.mu.Unlock()
	}
	if len(spec.extraPorts) > 0 {
		if err := r.recordExtra(ctx, inst, node, spec.extraPorts, run.GetExtraBackendAddrs()); err != nil {
			return inst, err
		}
	}
	if spec.pin {
		r.pinVolumes(ctx, node.ID)
	}
	if containerPort > 0 && run.GetBackendAddr() == "" {
		return inst, fmt.Errorf("instance %s started but the agent reported no address for port %d", inst.ID, containerPort)
	}
	if err := checkExternal(extPorts, run.GetExternalHostPorts(), node); err != nil {
		return inst, err
	}
	r.event(ctx, "", fmt.Sprintf("Instance %s started on node %s.", inst.ID, nodeName(node)))
	return inst, nil
}

func (r *run) health(ctx context.Context, inst *core.Instance) error {
	return r.healthWithin(ctx, inst, 0)
}

// healthWithin is health with startTimeout instead of the service's start timeout (0: the
// service's), for a database member that copies its data before it listens.
func (r *run) healthWithin(ctx context.Context, inst *core.Instance, startTimeout time.Duration) error {
	h := r.svc.Health
	if startTimeout > 0 {
		h.StartTimeoutSecs = int(startTimeout / time.Second)
	}
	r.mu.Lock()
	addr, cid := inst.BackendAddr, inst.ContainerID // noteAddr may update the copy
	snap := core.Instance{Kind: inst.Kind, Healthcheck: inst.Healthcheck, BackendAddr: addr, Member: inst.Member}
	r.mu.Unlock()
	checked := probed(&snap)
	if checked {
		timeout := time.Duration(h.StartTimeoutSecs)*time.Second + 30*time.Second
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		req := WithProbeHost(ctx, r.os, r.svc, r.env.ID, HealthProbe(r.svc, &snap, &agentpb.CheckHealth{
			BackendAddr: addr, Path: h.Path, IntervalSeconds: int32(h.IntervalSeconds),
			TimeoutSeconds: int32(h.TimeoutSeconds), HealthyThreshold: int32(h.HealthyThreshold),
			StartTimeoutSeconds: int32(h.StartTimeoutSecs), ContainerId: cid,
			StreamOutput: true, Redact: r.red.Values(), ContainerHealthRequired: true, RestartExited: true,
		}))
		short := shortInstance(inst.ID)
		r.event(ctx, "", fmt.Sprintf("Waiting for instance %s to pass its health check (up to %ds).", short, h.StartTimeoutSecs))
		if req.GetProbe() == probeContainer {
			r.logf(ctx, "Waiting for instance %s to pass its health command; its output follows.", short)
		} else {
			r.logf(ctx, "Waiting for instance %s to pass its health check (%s on port %d); its output follows.", short, probeName(req.GetProbe(), req.GetPath()), r.svc.Port)
		}
		start := time.Now()
		res, err := r.callLogged(cctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Health{Health: req}}, "["+short+"] ")
		switch hr := res.GetHealth(); {
		case err != nil:
			r.logf(ctx, "Instance %s: health check did not complete after %s: %s", short, since(start), err)
		case hr == nil:
			r.logf(ctx, "Instance %s failed its health check after %s: missing health result.", short, since(start))
		case !hr.GetHealthy():
			r.logf(ctx, "Instance %s failed its health check after %s: %s", short, since(start), hr.GetDetail())
		default:
			r.logf(ctx, "Instance %s is healthy (%s).", short, since(start))
		}
		if err != nil {
			if cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
				return fmt.Errorf("instance %s did not become healthy within %ds", inst.ID, h.StartTimeoutSecs)
			}
			return fmt.Errorf("instance %s failed its health check: %w", inst.ID, err)
		}
		if res.GetHealth() == nil {
			return fmt.Errorf("instance %s failed its health check: missing health result", inst.ID)
		}
		if hr := res.GetHealth(); !hr.GetHealthy() {
			detail := hr.GetDetail()
			if detail == "" {
				detail = "no details"
			}
			return fmt.Errorf("instance %s failed its health check: %s", inst.ID, detail)
		}
	}
	if !checked {
		r.logf(ctx, "Instance %s has no port or health command, so it is not health checked.", shortInstance(inst.ID))
	}
	if err := r.os.UpdateInstanceRouting(ctx, inst.ID, core.InstanceStarting, core.InstanceHealthy, 0); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return fmt.Errorf("instance %s was stopped while it was starting", inst.ID)
		}
		return fmt.Errorf("could not record the instance: %w", err)
	}
	r.mu.Lock()
	inst.State = core.InstanceHealthy
	r.mu.Unlock()
	return nil
}

// prepareNodes ensures the environment network and image on each distinct node in parallel.
func (r *run) prepareNodes(ctx context.Context, nodes []core.Node) error {
	uniq := make([]core.Node, 0, len(nodes))
	seen := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if seen[n.ID] {
			continue
		}
		seen[n.ID] = true
		uniq = append(uniq, n)
	}
	if len(uniq) == 0 {
		return nil
	}
	if len(uniq) == 1 {
		return r.prepare(ctx, uniq[0])
	}
	errs := make([]error, len(uniq))
	var wg sync.WaitGroup
	for i, n := range uniq {
		wg.Add(1)
		go func(i int, n core.Node) {
			defer wg.Done()
			errs[i] = r.prepare(ctx, n)
		}(i, n)
	}
	wg.Wait()
	return firstErr(ctx, errs)
}

// startBatch starts one instance per node and waits until all are healthy.
func (r *run) startBatch(ctx context.Context, nodes []core.Node) ([]*core.Instance, error) {
	if err := r.checkEnv(ctx); err != nil {
		return nil, err
	}
	if err := r.prepareNodes(ctx, nodes); err != nil {
		return nil, err
	}
	if err := r.guardSingleCopy(ctx); err != nil {
		return nil, err
	}
	env := r.env_()
	out := make([]*core.Instance, len(nodes))
	errs := make([]error, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		go func(i int, n core.Node) {
			defer wg.Done()
			inst, err := r.startOne(ctx, n, env)
			if err == nil {
				err = r.health(ctx, inst)
			}
			out[i], errs[i] = inst, err
		}(i, n)
	}
	wg.Wait()
	if err := firstErr(ctx, errs); err != nil {
		return nil, err
	}
	return out, nil
}

// firstErr prefers a real failure over the context errors it caused in sibling goroutines.
func firstErr(ctx context.Context, errs []error) error {
	var ctxErr error
	for _, e := range errs {
		if e == nil {
			continue
		}
		if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
			if ctxErr == nil {
				ctxErr = e
			}
			continue
		}
		return e
	}
	return ctxErr
}

// ---------- routes ----------

type weightChange struct {
	inst   *core.Instance
	weight int
	state  core.InstanceState
}

// applyRoutes persists weight changes and pushes routes to every ingress node.
func (r *run) applyRoutes(ctx context.Context, changes []weightChange) error {
	_ = r.o.journal.update(r.dep.ID, func(e *journalEntry) { e.RoutesTouched = true })
	r.mu.Lock()
	r.routed = true
	r.mu.Unlock()
	for _, c := range changes {
		r.mu.Lock()
		from := c.inst.State
		r.mu.Unlock()
		// State and weight only: the copy may predate an address change of a reconnect.
		if err := r.os.UpdateInstanceRouting(ctx, c.inst.ID, from, c.state, c.weight); err != nil {
			if errors.Is(err, core.ErrConflict) {
				return fmt.Errorf("instance %s was stopped while this deployment was switching", c.inst.ID)
			}
			return fmt.Errorf("could not update routing weights: %w", err)
		}
		r.mu.Lock()
		c.inst.Weight, c.inst.State = c.weight, c.state
		r.wrote[c.inst.ID] = c.state
		r.mu.Unlock()
	}
	err := r.o.refresh(ctx)
	if errors.Is(err, routing.ErrUnconfirmed) {
		// The config is written on every ingress node but Traefik has not shown it yet (after
		// one retry). Carry on; old instances are drained only after one more confirmation
		// attempt (see confirmBeforeDrain).
		r.mu.Lock()
		r.unconfirmed = true
		r.mu.Unlock()
		r.event(ctx, "", "Warning: "+humanize(err)+" Continuing; the previous version keeps running until every connected ingress node confirms the routes.")
		return nil
	}
	if err != nil {
		return fmt.Errorf("routes could not be updated: %w", err)
	}
	return nil
}

// confirmBeforeDrain re-pushes unconfirmed routes until every connected ingress node confirms
// them (a node that disconnects drops out of the push, and a degraded one after its grace
// period) before old instances are stopped: an ingress still on the old routes would otherwise
// send traffic to stopped containers. It gives up after Config.ConfirmTimeout with
// errConfirmTimeout, and returns ctx's error when the wait is cut short; in both cases the old
// instances must be left running.
func (r *run) confirmBeforeDrain(ctx context.Context) error {
	r.mu.Lock()
	pending := r.unconfirmed
	r.mu.Unlock()
	if !pending {
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, r.o.cfg.ConfirmTimeout)
	defer cancel()
	warned := false
	for {
		err := r.o.refresh(tctx)
		if err == nil {
			r.mu.Lock()
			r.unconfirmed = false
			r.mu.Unlock()
			r.event(ctx, "", "Ingress nodes confirmed the new routes.")
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if tctx.Err() != nil {
			return errConfirmTimeout
		}
		if !warned {
			warned = true
			r.event(ctx, "", "Warning: "+humanize(err)+" The previous version keeps running until every connected ingress node confirms.")
		}
		t := time.NewTimer(r.o.cfg.RouteRetry)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-tctx.Done():
			t.Stop()
			return errConfirmTimeout
		case <-t.C:
		}
	}
}

// confirmBeforeLive holds the live status while no earlier version serves and an ingress node
// has not shown the new routes yet (applyRoutes carried on after one unconfirmed retry): live
// before that means a window in which the entry still answers the not-ready page for a
// deployment the console shows as live. It waits at most Config.ConfirmTimeout and then
// declares live anyway, with a warning, as the routes are written on every node.
//
// A service with no hostname has nothing for an ingress to show, so it does not wait. The wait
// happens after the routes are written (and for recreate after the old version stopped): a panel
// shutdown in it declares live like the timeout does, with the returned context, which no
// longer ends with the shutdown, so the status can still be written. A stop, pause or delete of
// the service still ends the run.
func (r *run) confirmBeforeLive(ctx context.Context) (context.Context, error) {
	r.mu.Lock()
	pending := r.unconfirmed
	r.mu.Unlock()
	if !pending {
		return ctx, nil
	}
	if doms, err := r.os.Domains(ctx, r.svc.ID, r.env.ID); err == nil && len(doms) == 0 && r.svc.Source.Type != core.SourceDatabase {
		return ctx, nil
	}
	unpark, release := r.o.parkSlot() // waiting for an ingress must not hold a worker slot
	defer release()
	err := r.confirmBeforeDrain(ctx)
	if errors.Is(err, errConfirmTimeout) {
		if uerr := unpark(ctx); uerr != nil {
			if r.o.shuttingDown() && errors.Is(context.Cause(ctx), context.Canceled) {
				ctx = context.WithoutCancel(ctx)
				r.event(ctx, "", "Warning: the panel is shutting down before every ingress node confirmed the new routes. The deployment is marked live anyway; the routes are written on every node.")
				return ctx, nil
			}
			return ctx, uerr
		}
		r.event(ctx, "", fmt.Sprintf("Warning: not every connected ingress node confirmed the new routes within %s. The deployment is marked live anyway; an ingress that has not caught up answers the not-ready page for this service until it does.", r.o.cfg.ConfirmTimeout))
		return ctx, nil
	}
	if err != nil {
		if ctx.Err() != nil && r.o.shuttingDown() && errors.Is(context.Cause(ctx), context.Canceled) {
			ctx = context.WithoutCancel(ctx)
			r.event(ctx, "", "Warning: the panel is shutting down before every ingress node confirmed the new routes. The deployment is marked live anyway; the routes are written on every node.")
			return ctx, nil
		}
		return ctx, err
	}
	if uerr := unpark(ctx); uerr != nil {
		if r.o.shuttingDown() && errors.Is(context.Cause(ctx), context.Canceled) {
			ctx = context.WithoutCancel(ctx)
			r.event(ctx, "", "Warning: the panel is shutting down before every ingress node confirmed the new routes. The deployment is marked live anyway; the routes are written on every node.")
			return ctx, nil
		}
		return ctx, uerr
	}
	return ctx, nil
}

// confirmedNow is the non-blocking check between rolling batches: after one more push, are
// the routes confirmed? A rolling update never waits for an ingress inside its worker.
func (r *run) confirmedNow(ctx context.Context) bool {
	r.mu.Lock()
	pending := r.unconfirmed
	r.mu.Unlock()
	if !pending {
		return true
	}
	if err := r.o.refresh(ctx); err != nil {
		return false
	}
	r.mu.Lock()
	r.unconfirmed = false
	r.mu.Unlock()
	r.event(ctx, "", "Ingress nodes confirmed the new routes.")
	return true
}

// journalServing records new instances that take over traffic, before the routes change (a
// restart keeps the routed ones, see recoverOne).
func (r *run) journalServing(insts []*core.Instance) {
	_ = r.o.journal.update(r.dep.ID, func(e *journalEntry) {
		for _, i := range insts {
			e.Serving = append(e.Serving, i.ID)
		}
	})
}

// oldPtrs returns working copies of old instances; r.old stays the pre-deploy snapshot that
// revertRoutes restores.
func (r *run) oldPtrs(insts []core.Instance) []*core.Instance {
	out := make([]*core.Instance, len(insts))
	for i := range insts {
		c := insts[i]
		out[i] = &c
	}
	return out
}

// beginSwitch moves to switching; from here on a deployment can no longer be cancelled.
func (r *run) beginSwitch(ctx context.Context) error {
	if r.userCancelled.Load() {
		return errCancelled
	}
	if err := r.to(ctx, core.DeploySwitching, "Switching traffic to the new version."); err != nil {
		return err
	}
	r.noCancel.Store(true)
	return nil
}

// ---------- strategies ----------

// blueGreen starts every new instance, then moves traffic at once. With canary > 0 the old
// instances keep (100-canary) of the traffic and stay running: promotion is a later deployment.
func (r *run) blueGreen(ctx context.Context, canary int) error {
	nodes, err := r.place(ctx, r.svc.Replicas)
	if err != nil {
		return err
	}
	insts, err := r.startBatch(ctx, nodes)
	if err != nil {
		return err
	}
	if err := r.to(ctx, core.DeployHealthy, fmt.Sprintf("All %d instance(s) passed their health checks.", len(insts))); err != nil {
		return err
	}
	if err := r.beginSwitch(ctx); err != nil {
		return err
	}
	var changes []weightChange
	old := r.oldPtrs(r.old)
	isCanary := canary > 0 && len(old) > 0
	// A new canary replaces an earlier canary; only the stable version keeps 100-canary.
	stable := r.stableDeployment()
	var keep, drain []*core.Instance
	for _, i := range old {
		if isCanary && i.DeploymentID == stable {
			keep = append(keep, i)
		} else {
			drain = append(drain, i)
		}
	}
	newW := 100
	if isCanary {
		newW = canary
	}
	for _, i := range insts {
		changes = append(changes, weightChange{i, newW, core.InstanceHealthy})
	}
	for _, i := range keep {
		changes = append(changes, weightChange{i, 100 - canary, core.InstanceHealthy})
	}
	for _, i := range drain {
		changes = append(changes, weightChange{i, 0, core.InstanceDraining})
	}
	if err := r.applyRoutes(ctx, changes); err != nil {
		return err
	}
	if len(old) == 0 {
		var err error
		if ctx, err = r.confirmBeforeLive(ctx); err != nil {
			return err
		}
	}
	msg := "Deployment is live."
	if isCanary {
		msg = fmt.Sprintf("Canary is live: %d%% of traffic goes to the new version and %d%% stays on the previous one, which keeps running.", canary, 100-canary)
	}
	if err := r.to(ctx, core.DeployLive, msg); err != nil {
		return err
	}
	r.drainAsync(drain) // before supersede: a Hello sweep must see the drain as in flight
	if isCanary {
		r.supersede(ctx, stable)
		return nil
	}
	r.supersede(ctx, "")
	return nil
}

// stableDeployment is the deployment carrying most of the old traffic (the stable side of a
// canary; earlier canaries of it carry less).
func (r *run) stableDeployment() string {
	w := map[string]int{}
	first := map[string]time.Time{}
	for _, i := range r.old {
		w[i.DeploymentID] += i.Weight
		if t, ok := first[i.DeploymentID]; !ok || i.CreatedAt.Before(t) {
			first[i.DeploymentID] = i.CreatedAt
		}
	}
	best := ""
	for id := range w {
		if best == "" || w[id] > w[best] || w[id] == w[best] && first[id].Before(first[best]) {
			best = id
		}
	}
	return best
}

// rolling replaces instances in batches of max(1, replicas/4): start batch → healthy → add to
// routes → drain a matching share of the old instances.
func (r *run) rolling(ctx context.Context) error {
	total := r.svc.Replicas
	batch := max(1, total/4)
	nb := (total + batch - 1) / batch
	remaining := r.oldPtrs(r.old)
	nOld := len(remaining)
	for b := range nb {
		chunk, err := r.place(ctx, min(batch, total-b*batch))
		if err != nil {
			return err
		}
		insts, err := r.startBatch(ctx, chunk)
		if err != nil {
			if b > 0 {
				// Earlier batches keep serving (fail keeps r.serving routed); only this batch goes.
				return fmt.Errorf("rolling update stopped at batch %d of %d: %w", b+1, nb, err)
			}
			return err
		}
		if b == 0 {
			if err := r.to(ctx, core.DeployHealthy, fmt.Sprintf("The first batch of %d instance(s) passed its health checks.", len(insts))); err != nil {
				return err
			}
			if err := r.beginSwitch(ctx); err != nil {
				return err
			}
		}
		keep := nOld * (nb - b - 1) / nb
		drain := remaining[:len(remaining)-keep]
		remaining = remaining[len(remaining)-keep:]
		var changes []weightChange
		for _, i := range insts {
			changes = append(changes, weightChange{i, 100, core.InstanceHealthy})
		}
		for _, i := range drain {
			changes = append(changes, weightChange{i, 0, core.InstanceDraining})
		}
		r.journalServing(insts)
		if err := r.applyRoutes(ctx, changes); err != nil {
			return fmt.Errorf("rolling update stopped at batch %d of %d: %w", b+1, nb, err)
		}
		r.mu.Lock()
		for _, i := range insts {
			r.serving[i.ID] = true
		}
		r.mu.Unlock()
		r.event(ctx, "", fmt.Sprintf("Batch %d of %d is serving traffic.", b+1, nb))
		if b == nb-1 {
			if nOld == 0 {
				var err error
				if ctx, err = r.confirmBeforeLive(ctx); err != nil {
					return err
				}
			}
			if err := r.to(ctx, core.DeployLive, "Deployment is live."); err != nil {
				return err
			}
			r.mu.Lock()
			all := append(append([]*core.Instance(nil), r.deferred...), drain...)
			r.mu.Unlock()
			r.drainAsync(all)
			r.supersede(ctx, "")
			return nil
		}
		if len(drain) > 0 {
			r.event(ctx, "", fmt.Sprintf("Draining %d previous instance(s) for %ds.", len(drain), r.svc.DrainSecs))
			if err := r.o.cfg.Sleep(ctx, time.Duration(r.svc.DrainSecs)*time.Second); err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if r.confirmedNow(ctx) {
				_ = r.stopOld(drain) // one that cannot be stopped stays draining for the sweep
			} else {
				// Out of the routes but still running: the final drain stops them once every
				// ingress confirms. The worker moves on instead of waiting for an ingress.
				r.mu.Lock()
				r.deferred = append(r.deferred, drain...)
				r.mu.Unlock()
				r.event(ctx, "", fmt.Sprintf("Warning: not every connected ingress node has confirmed the routes yet, so the %d previous instance(s) of this batch keep running until they do. Continuing with the next batch.", len(drain)))
			}
		}
	}
	return nil
}

// recreate stops the old version first (stateful services, one copy of a volume at a time).
// Everything that does not need the old version gone (placement, the environment network, the
// image pull) happens before the stop, while the deployment can still be cancelled, so the
// a failed pull leaves the old version serving. The outage still includes withdrawing and
// confirming routes, stopping, creating/starting, health checks, and publishing the new routes.
func (r *run) recreate(ctx context.Context) error {
	nodes, err := r.place(ctx, r.svc.Replicas)
	if err != nil {
		return err
	}
	if err := r.checkEnv(ctx); err != nil {
		return err
	}
	if err := r.prepareNodes(ctx, nodes); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err // cancelled during the pull: the old version keeps serving
	}
	stoppedOld := false
	r.mu.Lock()
	leftovers := r.oldPtrs(r.leftovers)
	r.mu.Unlock()
	// Copies that are out of the routes but may run (draining, kept after an unconfirmed switch,
	// or left by a crash) mount the same volumes, so they are stopped too; taken from the
	// reconciler first so it does not race the stop.
	takeLeftovers := func() {
		if len(leftovers) == 0 {
			return
		}
		for _, i := range leftovers {
			r.o.unkeep(i.ID)
		}
		r.event(ctx, "", fmt.Sprintf("Stopping %d earlier instance(s) of the service that are out of the routes but may still be running.", len(leftovers)))
	}
	if len(r.old) > 0 {
		// Past this point the old version is gone, so the deployment can no longer be
		// cancelled (a cancel could not give the previous version back): switch first.
		if r.userCancelled.Load() {
			return errCancelled
		}
		if err := r.to(ctx, core.DeploySwitching, "Stopping the previous version first. With the recreate strategy the service is unavailable until the new version is healthy; this deployment can no longer be cancelled."); err != nil {
			return err
		}
		r.noCancel.Store(true)
		stoppedOld = true
		old := r.oldPtrs(r.old)
		var changes []weightChange
		for _, i := range old {
			changes = append(changes, weightChange{i, 0, core.InstanceDraining})
		}
		if err := r.applyRoutes(ctx, changes); err != nil {
			return err
		}
		unpark, release := r.o.parkSlot() // waiting for an ingress must not hold a worker slot
		err := r.confirmBeforeDrain(ctx)
		if errors.Is(err, errConfirmTimeout) {
			if uerr := unpark(ctx); uerr != nil {
				release()
				return uerr
			}
			release()
			// The new version cannot start next to the old one (one copy of a volume), and
			// the service is down during a recreate anyway: go on, loudly.
			r.event(ctx, "", fmt.Sprintf("Warning: not every connected ingress node confirmed the routes within %s. Stopping the previous version anyway (recreate strategy); an ingress that has not caught up returns errors for this service until it does.", r.o.cfg.ConfirmTimeout))
		} else if err != nil {
			release()
			return err
		} else {
			if uerr := unpark(ctx); uerr != nil {
				release()
				return uerr
			}
			release()
		}
		takeLeftovers()
		if err := r.stopOld(append(old, leftovers...)); err != nil {
			if err := r.stopFailed(ctx, err); err != nil {
				return fmt.Errorf("the previous version could not be stopped, so the new version was not started (two copies never share the service's volumes): %w", err)
			}
		}
	} else if len(leftovers) > 0 {
		takeLeftovers()
		if err := r.stopOld(leftovers); err != nil {
			if err := r.stopFailed(ctx, err); err != nil {
				return fmt.Errorf("an earlier instance could not be stopped, so the new version was not started (two copies never share the service's volumes): %w", err)
			}
		}
	}
	insts, err := r.startBatch(ctx, nodes)
	if err != nil {
		return err
	}
	if stoppedOld {
		r.event(ctx, "", fmt.Sprintf("All %d instance(s) passed their health checks.", len(insts)))
	} else {
		if err := r.to(ctx, core.DeployHealthy, fmt.Sprintf("All %d instance(s) passed their health checks.", len(insts))); err != nil {
			return err
		}
		if err := r.beginSwitch(ctx); err != nil {
			return err
		}
	}
	var changes []weightChange
	for _, i := range insts {
		changes = append(changes, weightChange{i, 100, core.InstanceHealthy})
	}
	if stoppedOld {
		r.journalServing(insts) // nothing else is left to serve
	}
	if err := r.applyRoutes(ctx, changes); err != nil {
		return err
	}
	// The old version is stopped: nothing else serves.
	var cerr error
	if ctx, cerr = r.confirmBeforeLive(ctx); cerr != nil {
		return cerr
	}
	if err := r.to(ctx, core.DeployLive, "Deployment is live."); err != nil {
		return err
	}
	r.supersede(ctx, "")
	return nil
}

// stopFailed decides what a recreate does when an old copy could not be stopped: with volumes
// it must not start (returns err); without (a service marked stateful only so it runs one
// copy, e.g. failing over from a node that is gone) it goes on with a warning, the old copy
// staying queued for removal when its node comes back.
func (r *run) stopFailed(ctx context.Context, err error) error {
	if len(r.svc.Volumes) > 0 {
		return err
	}
	r.event(ctx, "", "Warning: "+r.red.String(humanize(err))+" The service has no volumes, so the new version starts anyway; the old copy is stopped when its node can be reached.")
	return nil
}

// stopOld stops and removes old instances now. An instance is marked stopped only once its
// container is; one whose stop failed stays draining (out of the routes, queued for its node's
// reconnect), and the error names it.
func (r *run) stopOld(insts []*core.Instance) error {
	_ = r.o.journal.update(r.dep.ID, func(e *journalEntry) {
		for _, i := range insts {
			e.Stopped = append(e.Stopped, i.ID)
		}
	})
	var wg sync.WaitGroup
	errs := make([]error, len(insts))
	for n, i := range insts {
		wg.Add(1)
		go func(n int, i *core.Instance) {
			defer wg.Done()
			r.mu.Lock()
			cp := *i
			r.mu.Unlock()
			if err := r.o.removeInstance(cp, r.svc.StopGrace, core.InstanceStopped); err != nil {
				errs[n] = fmt.Errorf("instance %s: %w", i.ID, err)
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := r.os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceStopped, 0); err != nil {
				r.o.log.Warn("mark instance stopped", "instance", i.ID, "err", err)
			}
			r.mu.Lock()
			i.State, i.Weight = core.InstanceStopped, 0
			r.stopped[i.ID] = true
			r.mu.Unlock()
		}(n, i)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// drainAsync waits drain_seconds (cut short on shutdown) and then stops the old instances. It
// runs after the deployment is live so the next deployment of the service is not held up.
func (r *run) drainAsync(insts []*core.Instance) {
	if len(insts) == 0 {
		return
	}
	o := r.o
	ids := make([]string, len(insts))
	for i, x := range insts {
		ids[i] = x.ID
	}
	o.markInflight(ids...)
	r.mu.Lock()
	r.draining = true // the journal entry stays until the drain is done (crash recovery)
	r.mu.Unlock()
	base := o.runCtx
	o.bg.Go(func() {
		ctx := context.WithoutCancel(base)
		r.event(ctx, "", fmt.Sprintf("Draining %d previous instance(s) for %ds.", len(insts), r.svc.DrainSecs))
		_ = o.cfg.Sleep(base, time.Duration(r.svc.DrainSecs)*time.Second)
		err := r.confirmBeforeDrain(base)
		if errors.Is(err, errConfirmTimeout) {
			// Keep them (out of the routes) for the reconciler, which stops them once every
			// ingress that must confirm has; the journal entry stays until then.
			keep := make([]core.Instance, len(insts))
			r.mu.Lock()
			for n, i := range insts {
				keep[n] = *i
			}
			r.mu.Unlock()
			o.keep(r.dep.OrgID, r.dep.ID, keep, r.svc.StopGrace)
			r.event(ctx, "", fmt.Sprintf("Warning: not every connected ingress node confirmed the new routes within %s. The deployment is live, but %d previous instance(s) keep running until they do; they are stopped automatically then. Check the ingress nodes' warnings.", o.cfg.ConfirmTimeout, len(insts)))
			o.log.Warn("old instances kept running: ingress nodes did not confirm the routes", "deployment", r.dep.ID, "instances", ids)
			return
		}
		defer o.clearInflight(ids...)
		if err != nil {
			// Shutdown before every ingress confirmed: the journal entry makes the next start
			// finish the drain.
			return
		}
		if err := r.stopOld(insts); err != nil {
			r.event(ctx, "", "Warning: "+r.red.String(humanize(err))+" It stays out of the routes and is stopped when its node can be reached.")
		} else {
			r.event(ctx, "", fmt.Sprintf("Stopped %d previous instance(s).", len(insts)))
		}
		if err := o.journal.remove(r.dep.ID); err != nil {
			o.log.Warn("deploy journal", "err", err)
		}
	})
}

// supersede marks every other live deployment of the service in this environment superseded,
// except keep (the stable side of a canary; "" for none).
func (r *run) supersede(ctx context.Context, keep string) {
	r.supersedeExcept(ctx, map[string]bool{keep: true})
}

// supersedeExcept marks every other live deployment of the service superseded, except the ones
// in keep (the stable side of a canary; deployments whose untouched instances a migration left
// routed).
func (r *run) supersedeExcept(ctx context.Context, keep map[string]bool) {
	ds, err := r.os.Deployments(ctx, r.svc.ID, r.env.ID, 100)
	if err != nil {
		r.o.log.Warn("list deployments", "err", err)
		return
	}
	for _, d := range ds {
		if d.ID == r.dep.ID || keep[d.ID] || d.Status != core.DeployLive {
			continue
		}
		if err := r.os.UpdateDeploymentStatus(ctx, d.ID, core.DeployLive, core.DeploySuperseded, "", r.now()); err != nil {
			continue
		}
		r.o.event(ctx, r.os, d.ID, core.DeploySuperseded, fmt.Sprintf("Superseded by deployment %s.", r.dep.ID))
		r.o.hub.publish(d.OrgID, d.ID, core.DeployUpdate{Status: core.DeploySuperseded})
	}
}

// ---------- failure and cancellation ----------

// revertRoutes takes new instances out of the routes and gives old ones their weights back.
// Every write is a CAS from the state this run last stored, so an instance a concurrent stop
// (StopEnvironment, StopService) has taken down is never put back into the routes. New
// instances of finished rolling batches (r.serving) stay routed.
func (r *run) revertRoutes(ctx context.Context) {
	r.mu.Lock()
	routed := r.routed
	news := append([]*core.Instance(nil), r.newInsts...)
	stopped := maps.Clone(r.stopped)
	wrote := maps.Clone(r.wrote)
	serving := maps.Clone(r.serving)
	r.mu.Unlock()
	if !routed {
		return
	}
	for _, i := range news {
		r.mu.Lock()
		id, st, w := i.ID, i.State, i.Weight
		r.mu.Unlock()
		if serving[id] || w == 0 {
			continue
		}
		if err := r.os.UpdateInstanceRouting(ctx, id, st, st, 0); err == nil {
			r.mu.Lock()
			i.Weight = 0
			r.mu.Unlock()
		}
	}
	for _, x := range r.old {
		from, touched := wrote[x.ID]
		if stopped[x.ID] || !touched {
			continue
		}
		if r.os.UpdateInstanceRouting(ctx, x.ID, from, x.State, x.Weight) == nil {
			// Serving again (a recreate whose stop of it failed): not a container to remove.
			r.o.dequeueCleanup(x.NodeID, x.ContainerID)
		}
	}
	if err := r.o.refresh(ctx); err != nil {
		r.o.log.Error("restore routes after a failed deployment", "deployment", r.dep.ID, "err", err)
	}
}

// cleanupNew stops and removes this deployment's instances, except those still serving
// (partial rolling update).
func (r *run) cleanupNew(state core.InstanceState) {
	r.mu.Lock()
	news := append([]*core.Instance(nil), r.newInsts...)
	serving := maps.Clone(r.serving)
	r.mu.Unlock()
	grace := 10
	if r.svc != nil {
		grace = r.svc.StopGrace
	}
	var wg sync.WaitGroup
	for _, i := range news {
		if serving[i.ID] {
			r.o.clearInflight(i.ID)
			continue
		}
		wg.Add(1)
		go func(i *core.Instance) {
			defer wg.Done()
			defer r.o.clearInflight(i.ID)
			r.mu.Lock()
			cp := *i
			r.mu.Unlock()
			err := r.o.removeInstance(cp, grace, state)
			// Graceful ownership transfer can outlast the metadata write budget.
			ctx, cancel := context.WithTimeout(context.Background(), r.o.cfg.CleanupWriteBudget)
			defer cancel()
			if err != nil {
				// May still run: out of the routes, draining, for the sweep (never "failed"
				// while a container may hold the service's volumes).
				_ = r.os.UpdateInstanceRouting(ctx, i.ID, "", core.InstanceDraining, 0)
				r.mu.Lock()
				i.State, i.Weight = core.InstanceDraining, 0
				r.mu.Unlock()
				return
			}
			_ = r.os.UpdateInstanceRouting(ctx, i.ID, "", state, 0)
			r.mu.Lock()
			i.State, i.Weight = state, 0
			r.mu.Unlock()
		}(i)
	}
	wg.Wait()
}

// failureNote tells what is serving after a failure that the old-version-untouched rule could
// not hold for: a partial rolling update, or a recreate that had already stopped the old one.
func (r *run) failureNote() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := len(r.serving); n > 0 {
		m := 0
		for _, x := range r.old {
			if !r.stopped[x.ID] {
				m++
			}
		}
		return fmt.Sprintf(" Partially rolled out: %d new, %d old serving.", n, m)
	}
	oldStopped := false
	for _, x := range r.old {
		oldStopped = oldStopped || r.stopped[x.ID]
	}
	if r.svc != nil && r.svc.Strategy == core.StrategyRecreate && oldStopped {
		return " The previous version was already stopped (recreate strategy), so the service is unavailable until a deployment succeeds."
	}
	return ""
}

// failShutdown marks a deployment failed on graceful panel shutdown and queues one
// restart-retry (matching startup recovery) when nothing new was kept serving. It reports
// whether a terminal status was persisted (false leaves the journal entry for startup recovery).
func (r *run) failShutdown(wctx context.Context) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(wctx), r.o.cfg.RouteTimeout+30*time.Second)
	defer cancel()
	r.revertRoutes(ctx)
	r.cleanupNew(core.InstanceFailed)
	if r.status.Terminal() {
		return true
	}
	sctx, scancel := context.WithTimeout(context.WithoutCancel(wctx), 5*time.Second)
	defer scancel()
	r.mu.Lock()
	keptServing := len(r.serving)
	news := make([]core.Instance, len(r.newInsts))
	for i, inst := range r.newInsts {
		news[i] = *inst
	}
	r.mu.Unlock()

	var fresh *core.Deployment
	var retry *core.Deployment
	if keptServing == 0 {
		if d, err := r.os.Deployment(sctx, r.dep.ID); err == nil {
			fresh = d
			svc := r.svc
			if svc == nil {
				svc, _ = r.os.Service(sctx, d.ServiceID)
			}
			retry = r.o.planRetry(sctx, r.os, d, svc, news)
		}
	}
	baseMsg := r.red.String(humanize(errors.New("the panel shut down while this deployment was in progress"))) + r.failureNote()
	// Flush buffered logs before recording terminal DeployFailed so pollers never read truncated logs.
	r.flushLog(sctx)
	var msg string
	var retried bool
	err := r.o.store.Tx(sctx, func(tx store.Store) error {
		txo := tx.Org(r.dep.OrgID)
		cur, err := txo.Deployment(sctx, r.dep.ID)
		if err != nil {
			return err
		}
		if cur.Status != r.status {
			return core.ErrConflict
		}
		if retry != nil {
			if cerr := txo.CreateDeployment(sctx, retry); cerr != nil {
				r.o.log.Warn("queue retry of interrupted deployment", "deployment", r.dep.ID, "err", cerr)
			} else {
				retried = true
			}
		}
		msg = baseMsg
		if retried {
			msg += " The deployment will be retried once."
		}
		return txo.UpdateDeploymentStatus(sctx, r.dep.ID, r.status, core.DeployFailed, msg, r.now())
	})
	if err != nil {
		if d, gerr := r.os.Deployment(sctx, r.dep.ID); gerr == nil && d.Status == core.DeployCancelled {
			r.event(sctx, core.DeployCancelled, "Deployment cancelled. The previous version was not changed.")
			r.o.hub.publish(r.dep.OrgID, r.dep.ID, core.DeployUpdate{Status: core.DeployCancelled})
			r.progress(core.DeployCancelled)
			return true
		}
		r.o.log.Error("mark deployment failed", "deployment", r.dep.ID, "err", err)
		return false
	}
	r.status = core.DeployFailed
	r.logStatus(sctx, core.DeployFailed, msg)
	r.event(sctx, core.DeployFailed, msg)
	r.finished(core.DeployFailed, msg)
	r.o.hub.publish(r.dep.OrgID, r.dep.ID, core.DeployUpdate{Status: core.DeployFailed})
	r.o.log.Info("deployment failed", "deployment", r.dep.ID, "reason", msg)
	if retried {
		if fresh == nil {
			fresh = r.dep
		}
		r.o.announceRetry(sctx, r.os, fresh, retry)
	}
	return true
}

func (r *run) fail(cause error) {
	ctx, cancel := context.WithTimeout(context.Background(), r.o.cfg.RouteTimeout+30*time.Second)
	defer cancel()
	msg := r.red.String(humanize(cause)) + r.failureNote()
	r.revertRoutes(ctx)
	r.cleanupNew(core.InstanceFailed)
	if r.status.Terminal() {
		return
	}
	// Flush buffered logs before recording terminal DeployFailed so pollers never read truncated logs.
	r.flushLog(ctx)
	if err := r.os.UpdateDeploymentStatus(ctx, r.dep.ID, r.status, core.DeployFailed, msg, r.now()); err != nil {
		d, gerr := r.os.Deployment(ctx, r.dep.ID)
		if gerr == nil && d.Status == core.DeployCancelled {
			r.event(ctx, core.DeployCancelled, "Deployment cancelled. The previous version was not changed.")
			r.o.hub.publish(r.dep.OrgID, r.dep.ID, core.DeployUpdate{Status: core.DeployCancelled})
			r.progress(core.DeployCancelled)
			return
		}
		r.o.log.Error("mark deployment failed", "deployment", r.dep.ID, "err", err)
		return
	}
	r.status = core.DeployFailed
	r.logStatus(ctx, core.DeployFailed, msg)
	r.event(ctx, core.DeployFailed, msg)
	r.finished(core.DeployFailed, msg)
	r.o.hub.publish(r.dep.OrgID, r.dep.ID, core.DeployUpdate{Status: core.DeployFailed})
	r.o.log.Info("deployment failed", "deployment", r.dep.ID, "reason", msg)
}

func (r *run) cancelled() {
	ctx, cancel := context.WithTimeout(context.Background(), r.o.cfg.RouteTimeout+30*time.Second)
	defer cancel()
	r.revertRoutes(ctx)
	r.cleanupNew(core.InstanceStopped)
	r.logStatus(ctx, core.DeployCancelled, "Deployment cancelled. The previous version was not changed.")
	r.event(ctx, core.DeployCancelled, "Deployment cancelled. The previous version was not changed.")
	r.o.hub.publish(r.dep.OrgID, r.dep.ID, core.DeployUpdate{Status: core.DeployCancelled})
	r.progress(core.DeployCancelled)
}

// humanize turns an error into a sentence for the timeline.
func humanize(err error) string {
	s := err.Error()
	if s == "" {
		return "The deployment failed."
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// recordExtra stores the published addresses of spec.extraPorts. The registry never sends extra
// ports to an agent without the feature, so a missing address is a failed start: other nodes
// could not reach the port.
func (r *run) recordExtra(ctx context.Context, inst *core.Instance, node core.Node, ports []int32, addrs []string) error {
	if len(addrs) != len(ports) {
		r.logf(ctx, "The agent on node %s did not publish port %v of instance %s.", nodeName(node), ports, shortInstance(inst.ID))
		return fmt.Errorf("instance %s on node %s: the agent published %d of %d extra ports", inst.ID, node.ID, len(addrs), len(ports))
	}
	m := make(map[int]string, len(ports))
	for i, p := range ports {
		m[int(p)] = addrs[i]
	}
	if err := r.os.UpdateInstanceExtraBackends(ctx, inst.ID, m); err != nil {
		return fmt.Errorf("could not record the instance: %w", err)
	}
	r.mu.Lock()
	inst.ExtraBackends = m
	r.mu.Unlock()
	return nil
}

// noteRunResult puts what the agent reported about the new container on the timeline:
// image VOLUME paths with no named volume behind them. Not an error; something the owner
// would otherwise not see.
func (r *run) noteRunResult(ctx context.Context, node core.Node, inst *core.Instance, run *agentpb.RunContainerResult) {
	// Managed databases lay out their own storage; the note is for services the owner defines.
	if paths := run.GetImageVolumes(); len(paths) > 0 && r.svc.Source.DatabaseKind == "" && r.svc.Platform == "" {
		r.imageVolumesOnce.Do(func() { r.event(ctx, "", imageVolumesEvent(paths)) })
	}
}

// imageVolumesEvent is the timeline text for image-declared VOLUME paths (paths only).
func imageVolumesEvent(paths []string) string {
	paths = slices.Clone(paths)
	slices.Sort(paths)
	return fmt.Sprintf("The image declares VOLUME %s, which the service does not cover with a named volume. The engine gives each an anonymous volume: data written there is lost when the instance is replaced. Add a volume at the path to keep it.", strings.Join(paths, ", "))
}
