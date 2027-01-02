package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// Config tunes the orchestrator. Zero values get the defaults noted.
type Config struct {

	// ReconcileResources runs for freshly built or promoted declarations, before variables or predeploy.
	ReconcileResources func(context.Context, *core.Deployment, *core.Service, *core.Environment, *berthjson.Config, func(string)) error

	// PromoteStorage moves project object storages whose primary is on a node offline past the
	// grace period to a standby; idempotent, an error retries the failover run. StorageReturned
	// restarts the former primaries on a reconnected node as standbys. Both optional.
	PromoteStorage  func(ctx context.Context, nodeID string) error
	StorageReturned func(ctx context.Context, nodeID string)

	// DataDir holds the deploy journal (restart recovery). Empty keeps it in memory only.
	DataDir string
	// PollInterval is how often the queue is polled without a Kick (default 2 s).
	PollInterval time.Duration
	// CancelPoll is how often an active deployment re-reads its status to notice a cancel
	// (default 1 s; every Kick also triggers a re-read).
	CancelPoll time.Duration
	// Concurrency is the number of deployments processed at once. Zero (the default) scales
	// with the cluster: 2 per online node, at least 4 and at most 16, evaluated at every
	// dispatch. A positive value is used as it is.
	Concurrency int
	// LocalImagePrefix marks images built by Berth that exist only in the build node's Docker
	// store (P0 has no registry): they are never pulled and their instances stay on the nodes
	// that have them. Default "berth/".
	LocalImagePrefix string
	// OfflineGrace is how long a node may stay disconnected before the services with live
	// instances on it are redeployed elsewhere (default 2 min; negative disables; P1).
	OfflineGrace time.Duration
	// FailoverHoldUntil keeps ResumeFailovers from failing a node over before that time (zero:
	// no hold): a restored panel waits for its nodes to find it (disaster.ClaimRestoreHold).
	FailoverHoldUntil time.Time
	// Timeouts per step (defaults: build 60 min, pull 15 min, run 5 min, routes 2 min).
	BuildTimeout, PullTimeout, RunTimeout, RouteTimeout time.Duration
	// CleanupWriteBudget bounds the instance row write after a failed deployment stopped one of
	// its containers; it starts after the stop, which can outlast it (default 10 s).
	CleanupWriteBudget time.Duration
	// RouteRetry is the pause between route re-pushes while an ingress node has not confirmed
	// them; old instances are not stopped until every connected ingress node has (default 5 s).
	RouteRetry time.Duration
	// ConfirmTimeout bounds how long a deployment waits for every connected ingress node to
	// confirm routes before it stops old instances (default 10 min). Past it the old
	// instances are kept running out of the routes, with a warning, and stopped by a
	// background reconciler once the confirmations arrive. Waits never hold a worker slot.
	ConfirmTimeout time.Duration
	// Sleep waits for d or until ctx ends (drain). Tests replace it.
	// ExternalPolicy is the reserved-port policy for database external access (the panel's own
	// ports on top of dbexternal's fixed list); the same one the API validates with.
	ExternalPolicy dbexternal.Policy
	// Log retention (retention.go), per service and environment: build logs and timelines are
	// kept for the LogKeep newest deployments created within LogMaxAge (defaults 10 and 5
	// days), and swept every LogSweep (default 1 h; negative disables the periodic sweep).
	LogKeep   int
	LogMaxAge time.Duration
	LogSweep  time.Duration
	// CleanupRetry is how often the cleanup queue (cleanup.go) is retried for connected nodes
	// (default 30 s; negative disables the periodic retry, Hello still runs it).
	CleanupRetry time.Duration
	// DBCertRetry is how often a platform-issuer database external access whose certificate hot
	// reload failed (external_tls.go) is retried, independently of its own backoff (5 min,
	// doubling, capped at 24 h) - this just bounds how often the backoff is checked (default
	// 1 min; negative disables the periodic retry; OnDBCertificate still reconciles on its own).
	DBCertRetry time.Duration
	// Container recovery (recovery.go): a live instance whose container exited and that Docker
	// does not restart is started again after RecoverGrace (default 30 s; negative disables),
	// at most RecoverMaxAttempts times (default 3) within RecoverWindow (default 30 min), each
	// further attempt waiting 4 times longer.
	RecoverGrace       time.Duration
	RecoverMaxAttempts int
	RecoverWindow      time.Duration
	// RuntimeHealthInterval is the ongoing probe cadence (default 15s; negative disables).
	RuntimeHealthInterval time.Duration
	// RuntimeHealthRecheck is the cadence for instances that are failing runtime health
	// checks, so a withdrawn replica gets traffic back soon after it answers again (default
	// 3 s, at most RuntimeHealthInterval).
	RuntimeHealthRecheck time.Duration
	// MigrationRetention is how long a migrated service's volumes stay on the node it left
	// (default 72 h); MigrationSweep is how often the due ones are removed (default 10 min;
	// negative disables).
	MigrationRetention time.Duration
	MigrationSweep     time.Duration
	// OfflineResumeWait is how long a take-offline interrupted by a panel restart waits for
	// the node and a destination worker to reconnect before it is marked failed (default 5 min).
	OfflineResumeWait time.Duration
	// ProgressInterval is how often a migration's row follows its volume copy (default 5 s).
	ProgressInterval time.Duration
	// ForwarderInterval is the cadence of the replicated Redis forwarder pass (retiring HAProxy
	// proxies the agents no longer need, restoring them after a rollback; default 30s,
	// negative disables).
	ForwarderInterval time.Duration
	// ReadRouteInterval is the cadence of the pass that points the PostgreSQL and MySQL proxies'
	// read entries at their nearest healthy replicas (readroute.go; default 15s, negative
	// disables) and ReadMaxLag the replication lag above which a replica leaves them (default
	// databases.DefaultReadMaxLag).
	ReadRouteInterval time.Duration
	ReadMaxLag        time.Duration
	Sleep             func(ctx context.Context, d time.Duration) error
	Now               func() time.Time
	Log               *slog.Logger
}

func (c *Config) defaults() {
	if c.PollInterval == 0 {
		c.PollInterval = 2 * time.Second
	}
	if c.CancelPoll == 0 {
		c.CancelPoll = time.Second
	}
	if c.LocalImagePrefix == "" {
		c.LocalImagePrefix = "berth/"
	}
	if c.OfflineGrace == 0 {
		c.OfflineGrace = 2 * time.Minute
	}
	if c.BuildTimeout == 0 {
		c.BuildTimeout = 60 * time.Minute
	}
	if c.PullTimeout == 0 {
		c.PullTimeout = 15 * time.Minute
	}
	if c.RunTimeout == 0 {
		c.RunTimeout = 5 * time.Minute
	}
	if c.RouteTimeout == 0 {
		c.RouteTimeout = 2 * time.Minute
	}
	if c.CleanupWriteBudget == 0 {
		c.CleanupWriteBudget = 10 * time.Second
	}
	if c.RouteRetry == 0 {
		c.RouteRetry = 5 * time.Second
	}
	if c.ConfirmTimeout == 0 {
		c.ConfirmTimeout = 10 * time.Minute
	}
	if c.LogKeep <= 0 {
		c.LogKeep = DefaultLogKeep
	}
	if c.LogMaxAge <= 0 {
		c.LogMaxAge = DefaultLogMaxAge
	}
	if c.LogSweep == 0 {
		c.LogSweep = time.Hour
	}
	if c.CleanupRetry == 0 {
		c.CleanupRetry = 30 * time.Second
	}
	if c.DBCertRetry == 0 {
		c.DBCertRetry = time.Minute
	}
	if c.RuntimeHealthInterval == 0 {
		c.RuntimeHealthInterval = 15 * time.Second
	}
	if c.RuntimeHealthRecheck <= 0 {
		c.RuntimeHealthRecheck = 3 * time.Second
	}
	if c.RuntimeHealthInterval > 0 {
		c.RuntimeHealthRecheck = min(c.RuntimeHealthRecheck, c.RuntimeHealthInterval)
	}
	if c.MigrationRetention <= 0 {
		c.MigrationRetention = 72 * time.Hour
	}
	if c.OfflineResumeWait <= 0 {
		c.OfflineResumeWait = 5 * time.Minute
	}
	if c.ProgressInterval <= 0 {
		c.ProgressInterval = 5 * time.Second
	}
	if c.MigrationSweep == 0 {
		c.MigrationSweep = 10 * time.Minute
	}
	if c.ForwarderInterval == 0 {
		c.ForwarderInterval = 30 * time.Second
	}
	if c.ReadRouteInterval == 0 {
		c.ReadRouteInterval = 15 * time.Second
	}
	if c.ReadMaxLag <= 0 {
		c.ReadMaxLag = databases.DefaultReadMaxLag
	}
	if c.RecoverGrace == 0 {
		c.RecoverGrace = 30 * time.Second
	}
	if c.RecoverMaxAttempts <= 0 {
		c.RecoverMaxAttempts = 3
	}
	if c.RecoverWindow <= 0 {
		c.RecoverWindow = 30 * time.Minute
	}
	if c.Sleep == nil {
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// Deps are the orchestrator's collaborators.
type Deps struct {
	Remote    RemoteBuilder
	Store     store.Store
	Agents    Agents
	Placer    Placer
	Router    Router
	Secrets   SecretResolver
	GitTokens GitTokenSource // nil: anonymous clones
	Hooks     Hooks          // P2 hooks (hooks.go)
	Registry  ImageRegistry  // nil: no registry (P0, single node)
	// LogLimit is the json-file log cap of new containers (nodecleanup.LogMaxBytes). nil or 0:
	// the agent's default.
	LogLimit func(context.Context) int64

	// Static site collaborators (zero-container static deployments). Optional for non-static tests.
	StaticStore    StaticStore
	StaticTransfer StaticTransfer
	StaticIngress  StaticIngress
	StaticQuota    StaticQuota
	StaticCaps     StaticCaps
}

// logMaxBytes is the log cap new containers start with; 0 leaves it to the agent.
func (o *Orchestrator) logMaxBytes(ctx context.Context) int64 {
	if o.logCap == nil {
		return 0
	}
	return o.logCap(ctx)
}

// Orchestrator implements core.DeployNotifier, core.LogSource, core.RouteRefresher,
// core.ServiceStopper and core.Teardown.
type Orchestrator struct {
	cfg             Config
	store           store.Store
	agents          Agents
	placer          Placer
	router          Router
	secrets         SecretResolver
	git             GitTokenSource
	hooks           Hooks
	reg             ImageRegistry
	remote          RemoteBuilder
	machineScaler   MachineScaler
	logCap          func(context.Context) int64
	staticStore     StaticStore
	staticTransfer  StaticTransfer
	staticIngress   StaticIngress
	staticQuota     StaticQuota
	staticCaps      StaticCaps
	externalTLSDeps externalTLSDeps
	pubPortHooks    PublicPortHooks
	log             *slog.Logger
	hub             *hub
	journal         *journal

	kick chan struct{}

	// runCtx ends with Run. Agents say hello before and while Run starts, so it exists from New on
	// and is never replaced: what a hello starts then stops with the panel too.
	runCtx  context.Context
	stopRun context.CancelFunc

	mu         sync.Mutex
	active     map[string]*activeRun    // service|env -> the running deployment
	held       map[string]int           // "svc|env", "svc|" or "|env": a stop is in progress, no run starts
	pausing    map[string]bool          // service ids with a pause, a resume or a paused sweep in progress
	bcast      chan struct{}            // closed and replaced on every Kick
	inflight   map[string]bool          // instance ids being created or drained
	cleanup    map[string][]cleanupItem // node -> queued removals (cleanup.go), mirrored in the store
	flushLocks map[string]*sync.Mutex   // one queue run per node at a time; later callers wait
	loaded     chan struct{}            // closed once Run has loaded the persisted cleanup queue
	queuedWhy  map[string]string        // deployment id -> the queued-state reason last put on its timeline
	offline    map[string]*time.Timer   // node -> pending failover (P1)
	failovers  map[string]*failoverAttempt
	withdrawn  map[string]bool // nodes whose backends a disconnect took out of the routes
	volumes    VolumeMover
	offlines   map[string]*offlineMove
	nodeOps    sync.Mutex // serializes administrative online/offline transitions
	failoverMu sync.Mutex // serializes failover queue deduplication
	failoverWG sync.WaitGroup
	parked     int                 // active runs waiting for confirmations, builds, or dependencies (no worker slot)
	kept       map[string]keptInst // old instance id -> kept running until routes are confirmed
	runs       map[string]*run     // deployment id -> run in progress (address updates)
	predeploys sync.Map            // run id -> true while a predeploy job runs (jobs.go)
	builds     builds              // builds under way per node (builders.go)
	wg         sync.WaitGroup      // deployment workers
	bg         bgGroup             // drains, route syncs
	// settle: a route sync after finished runs is in flight (settleRoutes); settleAgain: one
	// more finished while it was.
	settling, settleAgain bool
	// predeployed is the last predeploy fingerprint of each {service, environment}. In memory
	// only: what a restart forgot runs once more.
	predeployed sync.Map
	helloAt     map[string]time.Time // node id -> its last Hello (await_nodes.go)

	dbCertMu      sync.Mutex
	dbCertBackoff map[string]dbCertBackoffState // "org|service" -> retry state (external_tls.go)
	ingress       IngressReadiness              // multi-ingress readiness for DNS (dbcert.go); nil: not wired

	recoverMu  sync.Mutex           // taken before mu, never while holding it
	recoveries map[string]*recovery // instance id -> container recovery state (recovery.go)
	exitLogs   map[string]*exitLog  // instance id -> recorded exits (exits.go), guarded by recoverMu
	// exitedMembers: node id -> database members reported since the last batch (enginestop.go),
	// guarded by recoverMu.
	exitedMembers map[string][]exitedInstance
	// membersLater holds, by service, environment and node, the members that stopped while a
	// deployment of their database ran (restartMembersLater). Guarded by recoverMu.
	membersLater map[string][]core.Instance
	// reopening holds the MySQL databases, by service and environment, whose primary is being
	// opened for writes (reopenMySQL). Guarded by recoverMu.
	reopening map[string]*mysqlReopen

	fw forwarderState    // cluster_forwarder.go
	rr readRouteState    // readroute.go
	pm proxyMembersState // proxymembers.go
}

var (
	_ core.DeployNotifier = (*Orchestrator)(nil)
	_ core.LogSource      = (*Orchestrator)(nil)
	_ core.RouteRefresher = (*Orchestrator)(nil)
	_ core.ServiceStopper = (*Orchestrator)(nil)
	_ core.Teardown       = (*Orchestrator)(nil)
)

// New builds an orchestrator. Call Run to start processing.
func New(cfg Config, d Deps) (*Orchestrator, error) {
	cfg.defaults()
	if d.Store == nil || d.Agents == nil || d.Placer == nil || d.Router == nil || d.Secrets == nil {
		return nil, errors.New("deploy: Store, Agents, Placer, Router and Secrets are required")
	}
	if d.GitTokens == nil {
		d.GitTokens = StaticGitToken("")
	}
	j, err := openJournal(cfg.DataDir, cfg.Log)
	if err != nil {
		return nil, fmt.Errorf("deploy journal: %w", err)
	}
	runCtx, stopRun := context.WithCancel(context.Background())
	return &Orchestrator{
		runCtx: runCtx, stopRun: stopRun,
		cfg: cfg, store: d.Store, agents: d.Agents, placer: d.Placer, router: d.Router,
		secrets: d.Secrets, git: d.GitTokens, reg: d.Registry, remote: d.Remote, logCap: d.LogLimit,
		staticStore: d.StaticStore, staticTransfer: d.StaticTransfer, staticIngress: d.StaticIngress, staticQuota: d.StaticQuota, staticCaps: d.StaticCaps,
		hooks: d.Hooks, log: cfg.Log, hub: newHub(), journal: j,
		offline: map[string]*time.Timer{},
		kick:    make(chan struct{}, 1), active: map[string]*activeRun{}, held: map[string]int{},
		bcast: make(chan struct{}), inflight: map[string]bool{}, cleanup: map[string][]cleanupItem{}, flushLocks: map[string]*sync.Mutex{}, loaded: make(chan struct{}), queuedWhy: map[string]string{},
		kept: map[string]keptInst{}, runs: map[string]*run{}, helloAt: map[string]time.Time{},
		dbCertBackoff: map[string]dbCertBackoffState{},
		recoveries:    map[string]*recovery{},
	}, nil
}

// Kick wakes the queue loop and makes active deployments re-check for cancellation.
func (o *Orchestrator) Kick() {
	select {
	case o.kick <- struct{}{}:
	default:
	}
	o.mu.Lock()
	close(o.bcast)
	o.bcast = make(chan struct{})
	o.mu.Unlock()
}

func (o *Orchestrator) kicked() <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.bcast
}

// RefreshRoutes implements core.RouteRefresher.
func (o *Orchestrator) RefreshRoutes(ctx context.Context) error {
	err := o.router.RefreshRoutes(ctx)
	o.syncPublicTCP(ctx)
	return err
}

// Run recovers from a previous run, then processes the queue until ctx ends. On return all
// workers have stopped.
// Loaded is closed once Run has read the persisted cleanup queue. Anything queued before that
// could be overwritten by the stale rows Run is reading (only tests start Run concurrently).
func (o *Orchestrator) Loaded() <-chan struct{} { return o.loaded }

func (o *Orchestrator) Run(ctx context.Context) error {
	defer context.AfterFunc(ctx, o.stopRun)()
	ctx = o.runCtx // not the caller's: a run that sees its context end must see shuttingDown too
	defer o.stopFailovers()
	for ctx.Err() == nil {
		if err := o.RecoverNodeOffline(ctx); err != nil {
			o.log.Warn("recover interrupted node moves", "err", err)
		} else if err := o.RecoverServiceMigrations(ctx); err != nil {
			o.log.Warn("recover interrupted service migrations", "err", err)
		} else if err := o.ResumeFailovers(ctx); err != nil {
			o.log.Warn("resume offline node failovers", "err", err)
		} else {
			break
		}
		if err := o.cfg.Sleep(ctx, o.cfg.PollInterval); err != nil {
			break
		}
	}
	o.loadCleanup(ctx)
	close(o.loaded)
	o.recover(ctx)
	o.recoverTeardowns(ctx)
	o.upgradeExternalTLS(ctx) // after recover: its redeploys see which deployments are active
	kept := o.keptIDs()
	rctx, cancel := context.WithTimeout(ctx, o.cfg.RouteTimeout)
	if err := o.router.RefreshRoutes(rctx); err != nil {
		o.log.Warn("re-push routes at startup", "err", err)
	} else {
		o.stopKept(ctx, kept)
	}
	o.syncPublicTCP(rctx)
	cancel()
	o.sweepLeftovers(ctx, "") // after the routes above no longer include them
	var rec sync.WaitGroup
	rec.Add(10)
	go func() { defer rec.Done(); o.staticExpiryLoop(ctx) }()
	go func() { defer rec.Done(); o.migrationLoop(ctx) }()
	go func() { defer rec.Done(); o.reconcileKept(ctx) }()
	go func() { defer rec.Done(); o.logRetentionLoop(ctx) }()
	go func() { defer rec.Done(); o.cleanupLoop(ctx) }()
	go func() { defer rec.Done(); o.dbCertRetryLoop(ctx) }()
	go func() { defer rec.Done(); o.runtimeHealthLoop(ctx) }()
	go func() { defer rec.Done(); o.forwarderLoop(ctx) }()
	go func() { defer rec.Done(); o.readRouteLoop(ctx) }()
	go func() { defer rec.Done(); o.proxyMembersLoop(ctx) }()

	t := time.NewTicker(o.cfg.PollInterval)
	defer t.Stop()
	for {
		o.dispatch(ctx)
		select {
		case <-ctx.Done():
			o.wg.Wait()
			rec.Wait()
			o.bg.Wait()
			return nil
		case <-t.C:
		case <-o.kick:
		}
	}
}

func (o *Orchestrator) dispatch(ctx context.Context) {
	pairs, err := o.store.System().QueuedDeployments(ctx, 500)
	if err != nil {
		if ctx.Err() == nil {
			o.log.Error("load deployment queue", "err", err)
		}
		return
	}
	if len(pairs) < 500 {
		// A deployment that left the queue without a run (the user cancelled it) keeps no entry.
		queued := make(map[string]bool, len(pairs))
		for _, p := range pairs {
			queued[p[1]] = true
		}
		o.mu.Lock()
		for id := range o.queuedWhy {
			if !queued[id] {
				delete(o.queuedWhy, id)
			}
		}
		o.mu.Unlock()
	}
	groups := map[string][]*core.Deployment{}
	for _, p := range pairs {
		d, err := o.store.Org(p[0]).Deployment(ctx, p[1])
		if err != nil || d.Status != core.DeployQueued {
			continue
		}
		k := d.ServiceID + "|" + d.EnvironmentID
		groups[k] = append(groups[k], d)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// With no worker online (e.g. agents still reconnecting after a panel restart), or only ones
	// without network isolation, deployments stay queued instead of failing; OnHello kicks the
	// queue when a node connects. A cordoned worker counts: deployments pinned to it run in place,
	// the rest fail with a clear error.
	noWorker, noWorkerMsg := false, ""
	if len(keys) > 0 {
		_, err := o.placer.BuildNode(ctx, scheduler.BuildOpts{NeedWorker: true, AllowCordoned: true})
		if noWorker = errors.Is(err, scheduler.ErrNoNode); noWorker {
			noWorkerMsg = noWorkerText(err)
		}
	}
	limit := o.concurrencyLimit(ctx)
	for _, k := range keys {
		g := groups[k]
		sort.SliceStable(g, func(i, j int) bool { return g[i].CreatedAt.Before(g[j].CreatedAt) })
		newest := g[len(g)-1]
		for _, old := range g[:len(g)-1] {
			o.cancelQueued(ctx, old, newest.ID)
		}
		if noWorker && newest.BuildExecutor != core.BuildExecutorActions {
			// Static sites run with zero containers: allow ingress-only clusters (no worker)
			// as long as an online static_edge ingress node is available (and a builder node
			// with NeedWorker: false when a Git build is needed).
			if !o.canRunStaticWithoutWorker(ctx, newest) {
				o.noteQueued(ctx, newest, noWorkerMsg, noWorkerMsg) // a changed reason is a new entry
				continue
			}
		}
		o.mu.Lock()
		held := o.heldLocked(newest.ServiceID, newest.EnvironmentID)
		cur := o.active[k]
		busy := cur != nil || held
		own := cur != nil && cur.dep == newest.ID // its own run, which has not left "queued" yet
		running := len(o.active) - o.parked
		full := running >= limit
		checks := 0 // runtime health checks and container recoveries hold slots too
		for _, ar := range o.active {
			if ar.recovery {
				checks++
			}
		}
		if busy || full || ctx.Err() != nil {
			o.mu.Unlock()
			if ctx.Err() == nil {
				switch {
				case held:
					o.noteQueued(ctx, newest, "held", "Waiting: this service or environment is being stopped, moved or deleted; the deployment starts when that is done.")
				case own:
				case cur != nil && cur.recovery:
					o.noteQueued(ctx, newest, "recovery", "Waiting: a health check or restart of this service is in progress; the deployment starts when it is done.")
				case busy:
					o.noteQueued(ctx, newest, "busy", "Waiting for the deployment of this service that is already running to finish; deployments of one service run one at a time.")
				default:
					o.noteQueued(ctx, newest, "slots", slotsWaitText(running, checks, limit))
				}
			}
			continue
		}
		delete(o.queuedWhy, newest.ID)
		wctx, cancel := context.WithCancelCause(ctx)
		ar := &activeRun{cancel: cancel, done: make(chan struct{}), dep: newest.ID}
		o.active[k] = ar
		o.wg.Add(1)
		o.mu.Unlock()
		go func(d *core.Deployment) {
			defer o.wg.Done()
			defer func() {
				o.mu.Lock()
				delete(o.active, k)
				delete(o.queuedWhy, d.ID)
				o.mu.Unlock()
				cancel(nil)
				close(ar.done)
				o.Kick()
			}()
			defer o.pruneLogs(d.OrgID, d.ServiceID, d.EnvironmentID)
			o.process(wctx, d)
		}(newest)
	}
}

// noWorkerText says why no worker can take a deployment: none is online, or the online ones are
// refused because their containers could reach other nodes and environments.
func noWorkerText(err error) string {
	var ni *scheduler.NotIsolatedError
	if !errors.As(err, &ni) {
		return "Waiting for a worker node to come online."
	}
	return fmt.Sprintf("Waiting: worker nodes are online but refused, because container network isolation is not enforced on them (%s). The deployment starts once an isolated worker is online.", strings.Join(ni.Nodes, "; "))
}

// slotsWaitText says why a deployment waits for a slot. running counts every holder of a slot:
// deployments and also runtime health checks and container recoveries (checks of them).
func slotsWaitText(running, checks, limit int) string {
	deps := max(running-checks, 0)
	if checks == 0 {
		return fmt.Sprintf("Waiting for a free deployment slot: %d deployments are running and the panel runs at most %d at once. This one starts as soon as one finishes.", deps, limit)
	}
	return fmt.Sprintf("Waiting for a free deployment slot: %d deployments and %d health checks or restarts are running, and the panel runs at most %d at once. This one starts as soon as one finishes.", deps, checks, limit)
}

// noteQueued puts the reason a deployment is still queued on its timeline, once per reason, so
// a long wait is explained without one entry per poll.
func (o *Orchestrator) noteQueued(ctx context.Context, d *core.Deployment, why, msg string) {
	o.mu.Lock()
	seen := o.queuedWhy[d.ID] == why
	o.queuedWhy[d.ID] = why
	o.mu.Unlock()
	if !seen {
		o.event(ctx, o.store.Org(d.OrgID), d.ID, "", msg)
	}
}

func (o *Orchestrator) cancelQueued(ctx context.Context, d *core.Deployment, newer string) {
	os := o.store.Org(d.OrgID)
	if err := os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", o.cfg.Now()); err != nil {
		return
	}
	o.mu.Lock()
	delete(o.queuedWhy, d.ID)
	o.mu.Unlock()
	o.event(ctx, os, d.ID, core.DeployCancelled, fmt.Sprintf("Cancelled because a newer deployment (%s) of this service was queued.", newer))
	o.hub.publish(d.OrgID, d.ID, core.DeployUpdate{Status: core.DeployCancelled})
}

// event records a timeline entry and streams it. The message must already be scrubbed.
func (o *Orchestrator) event(ctx context.Context, os store.OrgStore, depID string, st core.DeployStatus, msg string) {
	e := &core.DeployEvent{DeploymentID: depID, At: o.cfg.Now(), Status: st, Message: msg}
	if err := os.AddDeployEvent(ctx, e); err != nil {
		o.log.Warn("add deploy event", "deployment", depID, "err", err)
	}
	o.hub.publish(os.OrgID(), depID, core.DeployUpdate{Event: e})
}

// ---------- agent helpers ----------

// call sends a command and turns a failed result into an error.
func (o *Orchestrator) call(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	res, err := o.agents.Send(ctx, nodeID, cmd)
	if err != nil {
		return nil, err
	}
	if !res.GetOk() {
		msg := res.GetError()
		if msg == "" {
			msg = "the agent reported an error without details"
		}
		return res, errors.New(msg)
	}
	return res, nil
}

func (o *Orchestrator) markInflight(ids ...string) {
	o.mu.Lock()
	for _, id := range ids {
		o.inflight[id] = true
	}
	o.mu.Unlock()
}

func (o *Orchestrator) clearInflight(ids ...string) {
	o.mu.Lock()
	for _, id := range ids {
		delete(o.inflight, id)
	}
	o.mu.Unlock()
}

// settleRoutes re-renders the routes once a run has ended. Ingress nodes carry deployment
// metadata (the preview toolbar's status and commit) taken when routes were last pushed, and a
// run's last push precedes its final status; without this the edge kept "switching" and the
// previous commit until an unrelated change. Converge sends nothing when the table did not
// change, and a failed push arms the refresher's own retry. Runs that end during a sync
// coalesce into one more sync, which renders the store afresh.
func (o *Orchestrator) settleRoutes() {
	o.mu.Lock()
	if o.settling {
		o.settleAgain = true
		o.mu.Unlock()
		return
	}
	o.settling = true
	base := o.runCtx
	o.mu.Unlock()
	o.bg.Go(func() {
		for {
			ctx, cancel := context.WithTimeout(base, o.cfg.RouteTimeout)
			err := o.router.Converge(ctx)
			o.syncPublicTCP(ctx)
			cancel()
			if err != nil && !errors.Is(err, routing.ErrUnconfirmed) && base.Err() == nil {
				o.log.Warn("push routes after a deployment ended", "err", err)
			}
			o.mu.Lock()
			if !o.settleAgain || base.Err() != nil {
				o.settling, o.settleAgain = false, false
				o.mu.Unlock()
				return
			}
			o.settleAgain = false
			o.mu.Unlock()
		}
	})
}

func (o *Orchestrator) refresh(ctx context.Context) error {
	rctx, cancel := context.WithTimeout(ctx, o.cfg.RouteTimeout)
	defer cancel()
	err := o.router.RefreshRoutes(rctx)
	o.syncPublicTCP(rctx)
	return err
}

// activeRun is a deployment being processed; done closes when its worker has returned (after
// its failure handling, so nothing it reverts can land after a stop).
type activeRun struct {
	cancel   context.CancelCauseFunc
	done     chan struct{}
	recovery bool   // a container recovery (claimRecovery), not a deployment
	dep      string // the deployment this run processes ("" for a recovery)
}

// bgGroup tracks background goroutines like sync.WaitGroup while allowing Add from zero
// concurrently with Wait (for example when tests settle while a dispatched run's deferred
// settleRoutes spawns a route sync).
type bgGroup struct {
	mu   sync.Mutex
	n    int
	done chan struct{}
}

func (g *bgGroup) Add(delta int) {
	g.mu.Lock()
	g.n += delta
	if g.n < 0 {
		g.mu.Unlock()
		panic("deploy: negative bgGroup counter")
	}
	if g.n == 0 && g.done != nil {
		close(g.done)
		g.done = nil
	}
	g.mu.Unlock()
}

func (g *bgGroup) Done() { g.Add(-1) }

func (g *bgGroup) Go(fn func()) {
	g.Add(1)
	go func() {
		defer g.Done()
		fn()
	}()
}

func (g *bgGroup) Wait() {
	g.mu.Lock()
	if g.n == 0 {
		g.mu.Unlock()
		return
	}
	if g.done == nil {
		g.done = make(chan struct{})
	}
	ch := g.done
	g.mu.Unlock()
	<-ch
}

func (g *bgGroup) count() int {
	g.mu.Lock()
	n := g.n
	g.mu.Unlock()
	return n
}

func (o *Orchestrator) heldLocked(svc, env string) bool {
	return o.held[svc+"|"+env] > 0 || o.held[svc+"|"] > 0 || o.held["|"+env] > 0
}

// stopRuns keeps new deployments matching hold ("svc|", "|env") from starting, cancels the
// running ones with cause and waits until they have finished, so their failure handling
// (route reverts) cannot run after the caller stops the instances. Call release when done.
func (o *Orchestrator) stopRuns(ctx context.Context, hold string, cause error) (release func()) {
	release, _ = o.stopRunsN(ctx, hold, cause)
	return release
}

// stopRunsN is stopRuns that also says how many running deployments it cancelled.
func (o *Orchestrator) stopRunsN(ctx context.Context, hold string, cause error) (release func(), cancelled int) {
	o.mu.Lock()
	o.held[hold]++
	var wait []chan struct{}
	for k, ar := range o.active {
		if strings.HasPrefix(hold, "|") && strings.HasSuffix(k, hold) || !strings.HasPrefix(hold, "|") && strings.HasPrefix(k, hold) {
			ar.cancel(cause)
			wait = append(wait, ar.done)
		}
	}
	o.mu.Unlock()
	for _, d := range wait {
		select {
		case <-d:
		case <-ctx.Done():
			o.log.Warn("stop: a running deployment did not finish in time", "key", hold)
		}
	}
	return func() {
		o.mu.Lock()
		if o.held[hold]--; o.held[hold] <= 0 {
			delete(o.held, hold)
		}
		o.mu.Unlock()
		o.Kick()
	}, len(wait)
}

func (o *Orchestrator) shuttingDown() bool {
	return o.runCtx != nil && o.runCtx.Err() != nil
}

// ---------- waiting for route confirmations ----------

// parkSlot releases a waiting run's worker slot, then admits it back under the same
// concurrency limit when unpark is called. Defer release so early error or cancellation paths
// always restore the parked count.
func (o *Orchestrator) parkSlot() (unpark func(context.Context) error, release func()) {
	o.mu.Lock()
	o.parked++
	parked := true
	o.mu.Unlock()
	o.Kick()
	release = func() {
		o.mu.Lock()
		if parked {
			o.parked--
			parked = false
		}
		o.mu.Unlock()
	}
	unpark = func(ctx context.Context) error {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			limit := o.concurrencyLimit(ctx)
			o.mu.Lock()
			if !parked {
				o.mu.Unlock()
				return nil
			}
			if len(o.active)-o.parked < limit {
				o.parked--
				parked = false
				o.mu.Unlock()
				return nil
			}
			wake := o.bcast
			o.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wake:
			case <-ticker.C:
			}
		}
	}
	return unpark, release
}

// keptInst is an old instance left running (draining, weight 0) because not every connected
// ingress confirmed routes without it in time.
type keptInst struct {
	org, dep, node, container string
	grace                     int
}

// keep hands instances to the reconciler. They stay in flight (no sweep stops them) and the
// deployment's journal entry stays until they are stopped.
func (o *Orchestrator) keep(orgID, depID string, insts []core.Instance, grace int) {
	o.mu.Lock()
	for _, i := range insts {
		o.kept[i.ID] = keptInst{org: orgID, dep: depID, node: i.NodeID, container: i.ContainerID, grace: grace}
		o.inflight[i.ID] = true
	}
	o.mu.Unlock()
}

// unkeep forgets an instance stopped by someone else (StopService, StopEnvironment).
func (o *Orchestrator) unkeep(id string) {
	o.mu.Lock()
	if _, ok := o.kept[id]; ok {
		delete(o.kept, id)
		delete(o.inflight, id)
	}
	o.mu.Unlock()
}

func (o *Orchestrator) keeps(depID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, k := range o.kept {
		if k.dep == depID {
			return true
		}
	}
	return false
}

func (o *Orchestrator) keptIDs() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]string, 0, len(o.kept))
	for id := range o.kept {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// reconcileKept re-pushes routes every RouteRetry while instances are kept, and stops them
// once a push is confirmed by every ingress that must confirm (a degraded ingress stops
// counting after its grace period, see routing.Options).
func (o *Orchestrator) reconcileKept(ctx context.Context) {
	t := time.NewTicker(o.cfg.RouteRetry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		ids := o.keptIDs()
		if len(ids) == 0 {
			continue
		}
		// Only instances kept before the push started: their routes were written before it.
		if err := o.refresh(ctx); err == nil {
			o.stopKept(ctx, ids)
		}
	}
}

// stopKept stops the given kept instances (routes without them were just confirmed) and
// clears the journal entries of deployments with nothing kept any more.
func (o *Orchestrator) stopKept(ctx context.Context, ids []string) {
	o.mu.Lock()
	var list []keptInst
	var instIDs []string
	for _, id := range ids {
		if k, ok := o.kept[id]; ok {
			list = append(list, k)
			instIDs = append(instIDs, id)
			delete(o.kept, id)
		}
	}
	o.mu.Unlock()
	perDep := map[string]int{}
	org := map[string]string{}
	for n, k := range list {
		id := instIDs[n]
		os := o.store.Org(k.org)
		// Stopped only once the container is: a failed stop leaves the row draining, and the
		// next sweep (or a stateful recreate) stops it.
		i, err := os.Instance(ctx, id)
		switch {
		case err != nil || i.State != core.InstanceDraining:
			o.clearInflight(id) // stopped by someone else meanwhile
		case o.removeInstance(*i, k.grace, core.InstanceStopped) != nil:
			o.mu.Lock()
			o.kept[id] = k // still running: the reconciler tries again
			o.mu.Unlock()
		default:
			if os.UpdateInstanceRouting(ctx, id, core.InstanceDraining, core.InstanceStopped, 0) == nil {
				perDep[k.dep]++
			}
			o.clearInflight(id)
		}
		org[k.dep] = k.org
	}
	for dep, orgID := range org {
		if n := perDep[dep]; n > 0 {
			o.event(ctx, o.store.Org(orgID), dep, "", fmt.Sprintf("Every connected ingress node confirmed the routes; stopped %d previous instance(s) that were kept running until then.", n))
		}
		if !o.keeps(dep) {
			if err := o.journal.remove(dep); err != nil {
				o.log.Warn("deploy journal", "err", err)
			}
		}
	}
}

// noteAddr updates the in-memory copy of a new instance a running deployment holds, after a
// reconnected agent reported a new address for it (health checks use the copy).
func (o *Orchestrator) noteAddr(instanceID, addr string) {
	o.mu.Lock()
	runs := make([]*run, 0, len(o.runs))
	for _, r := range o.runs {
		runs = append(runs, r)
	}
	o.mu.Unlock()
	for _, r := range runs {
		r.mu.Lock()
		for _, i := range r.newInsts {
			if i.ID == instanceID {
				i.BackendAddr = addr
			}
		}
		r.mu.Unlock()
	}
}

// parkRemote releases a build wait's worker slot, then admits the artifact back under the
// same concurrency limit. release balances the accounting when waiting is cancelled.
func (o *Orchestrator) parkRemote() (resume func(context.Context) error, release func()) {
	return o.parkSlot()
}

// Bounds of the automatic deployment limit: per online node, floor and ceiling.
const (
	autoConcurrencyPerNode = 2
	autoConcurrencyMin     = 4
	autoConcurrencyMax     = 16
)

// concurrencyLimit is the number of deployments that may run at once. An explicit
// Config.Concurrency is returned as set; otherwise it follows the nodes that are online and
// connected now, so nodes joining or leaving change it without a restart.
func (o *Orchestrator) concurrencyLimit(ctx context.Context) int {
	if o.cfg.Concurrency > 0 {
		return o.cfg.Concurrency
	}
	online := 0
	if nodes, err := o.store.System().ListNodes(ctx); err == nil {
		for _, n := range nodes {
			if n.Status == core.NodeOnline && o.agents.Connected(n.ID) {
				online++
			}
		}
	}
	return min(max(online*autoConcurrencyPerNode, autoConcurrencyMin), autoConcurrencyMax)
}
