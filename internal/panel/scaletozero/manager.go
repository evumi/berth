// Package scaletozero manages automatic idle sleep and on-demand HTTP auto-wake for
// stateless HTTP services with ScaleToZero enabled.
package scaletozero

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

// Heartbeats supplies the ingress agents' latest heartbeats (*agentsrv.Registry satisfies this).
type Heartbeats interface {
	ConnectedNodes() []string
	LastHeartbeat(nodeID string) (*agentpb.Heartbeat, bool)
}

// Controller puts idle services to sleep and wakes them (*deploy.Orchestrator satisfies this).
type Controller interface {
	SleepService(ctx context.Context, orgID, serviceID string) (*core.Service, *deploy.PauseReport, error)
	WakeService(ctx context.Context, orgID, serviceID, by string) (*core.Service, *core.Deployment, error)
}

// Config configures the Scale-to-Zero manager.
type Config struct {
	Store            store.Store
	Heartbeats       Heartbeats
	Controller       Controller
	PanelHosts       func() []string // optional panel/reserved hostnames excluded from WakeHandler
	SweepInterval    time.Duration
	WakePollInterval time.Duration
	WakeHoldTimeout  time.Duration // optional upper bound for synchronous API wake hold (0 = service wake_timeout_seconds)
	ProxyTransport   http.RoundTripper
	Now              func() time.Time
	Log              *slog.Logger
}

type wakeState struct {
	lastAt   time.Time
	failures int
	backoff  time.Duration
}

// Manager tracks production traffic for Scale-to-Zero services, puts idle services to sleep,
// and serves the auto-wake HTTP handler for sleeping/waking hostnames.
type Manager struct {
	cfg Config
	log *slog.Logger
	now func() time.Time

	mu            sync.Mutex
	seeded        bool
	counters      map[string]int64      // node|router -> cumulative request count
	wakeStates    map[string]*wakeState // serviceID -> auto-wake trigger backoff state
	waiters       map[string]int        // serviceID -> active synchronous wake waiters
	globalWaiters int
	watchers      map[string]*wakeWatcher // serviceID -> single shared readiness poller
	hosts         hostCache
}

// New constructs a Scale-to-Zero Manager.
func New(cfg Config) *Manager {
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = 30 * time.Second
	}
	if cfg.WakePollInterval <= 0 {
		cfg.WakePollInterval = 250 * time.Millisecond
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Manager{
		cfg:        cfg,
		log:        cfg.Log,
		now:        cfg.Now,
		counters:   map[string]int64{},
		wakeStates: map[string]*wakeState{},
		waiters:    map[string]int{},
		watchers:   map[string]*wakeWatcher{},
	}
}

// InvalidateHosts clears the cached wake hostname table (call after service scale_to_zero edits).
func (m *Manager) InvalidateHosts() {
	m.hosts.invalidate()
}

// Run sweeps periodically until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.cfg.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Sweep(ctx)
		}
	}
}

// Sweep records HTTP traffic from ingress heartbeats and sleeps services idle beyond idle_minutes.
func (m *Manager) Sweep(ctx context.Context) {
	m.recordTraffic(ctx)
	m.sleepIdle(ctx)
	m.pruneWakeStates()
}

func (m *Manager) pruneWakeStates() {
	cutoff := m.now().Add(-15 * time.Minute)
	m.mu.Lock()
	for id, st := range m.wakeStates {
		if st.lastAt.Before(cutoff) {
			delete(m.wakeStates, id)
		}
	}
	m.mu.Unlock()
}

func (m *Manager) recordTraffic(ctx context.Context) {
	if m.cfg.Heartbeats == nil || m.cfg.Store == nil {
		return
	}
	type svcKey struct{ org, svc string }
	active := map[svcKey]bool{}
	var domains map[string]core.Domain
	seen := map[string]int64{}

	m.mu.Lock()
	prev := m.counters
	seeded := m.seeded
	m.mu.Unlock()

	for _, node := range m.cfg.Heartbeats.ConnectedNodes() {
		hb, ok := m.cfg.Heartbeats.LastHeartbeat(node)
		if !ok {
			continue
		}
		for router, count := range hb.GetRouterRequests() {
			k := node + "|" + router
			seen[k] = count
			last, had := prev[k]
			// On the very first sweep after panel startup, treat existing counters as baseline.
			// After baseline, a newly appearing router with count > 0 represents real traffic
			// (e.g. first request hitting dom-<id>@file right after wake).
			if !seeded {
				continue
			}
			if had && (count == last || (count < last && count == 0)) {
				continue
			}
			if !had && count <= 0 {
				continue
			}
			id := domainOfRouter(router)
			if id == "" {
				continue
			}
			if domains == nil {
				all, err := m.cfg.Store.System().AllDomains(ctx)
				if err != nil {
					m.log.Warn("scale-to-zero traffic: load domains", "err", err)
					return
				}
				domains = make(map[string]core.Domain, len(all))
				for _, d := range all {
					domains[d.ID] = d
				}
			}
			if d, ok := domains[id]; ok {
				active[svcKey{d.OrgID, d.ServiceID}] = true
			}
		}
	}

	m.mu.Lock()
	m.counters = seen
	m.seeded = true
	m.mu.Unlock()

	now := m.now()
	for k := range active {
		os := m.cfg.Store.Org(k.org)
		svc, err := os.Service(ctx, k.svc)
		if err != nil || !svc.ScaleToZeroActive() || svc.Sleeping || svc.Paused {
			continue
		}
		if now.Sub(svc.LastActiveAt) < 30*time.Second {
			continue
		}
		if err := os.UpdateServiceLastActive(ctx, svc.ID, now); err != nil {
			m.log.Warn("scale-to-zero traffic: update last_active_at", "service", svc.ID, "err", err)
		}
	}
}

func (m *Manager) sleepIdle(ctx context.Context) {
	if m.cfg.Store == nil || m.cfg.Controller == nil {
		return
	}
	svcs, err := m.cfg.Store.System().ScaleToZeroServices(ctx)
	if err != nil {
		m.log.Warn("scale-to-zero sweep: list services", "err", err)
		return
	}
	now := m.now()
	for i := range svcs {
		svc := &svcs[i]
		if !svc.ScaleToZeroActive() || svc.Sleeping || svc.Paused || svc.Deleting {
			continue
		}
		os := m.cfg.Store.Org(svc.OrgID)
		envs, err := os.Environments(ctx, svc.ProjectID)
		if err != nil {
			continue
		}
		var prodEnv *core.Environment
		for j := range envs {
			if envs[j].Kind == core.EnvProduction && !envs[j].CapabilityScope && envs[j].Status == core.EnvActive {
				prodEnv = &envs[j]
				break
			}
		}
		if prodEnv == nil {
			continue
		}
		// Never sleep while any production deployment is queued/running (ignoring approval-held releases).
		deps, err := os.Deployments(ctx, svc.ID, prodEnv.ID, 20)
		if err != nil || len(deps) == 0 {
			continue
		}
		inProgress := false
		for j := range deps {
			if deps[j].InProgress() {
				inProgress = true
				break
			}
		}
		if inProgress {
			continue
		}
		idleLimit := time.Duration(svc.ScaleToZero.IdleMinutes) * time.Minute
		// If scale_to_zero was enabled on an already-running service whose LastActiveAt was
		// never recorded and whose last deploy predates idleLimit, seed LastActiveAt = now so
		// it gets a full idle window before its first sleep instead of sleeping immediately.
		if svc.LastActiveAt.IsZero() && now.Sub(deps[0].CreatedAt) >= idleLimit && now.Sub(svc.CreatedAt) >= idleLimit {
			_ = os.UpdateServiceLastActive(ctx, svc.ID, now)
			continue
		}
		last := svc.LastActiveAt
		if deps[0].CreatedAt.After(last) {
			last = deps[0].CreatedAt
		}
		if svc.CreatedAt.After(last) {
			last = svc.CreatedAt
		}
		if now.Sub(last) < idleLimit {
			continue
		}
		// Ensure it actually has a live deployment before sleeping.
		live, err := os.LiveDeployment(ctx, svc.ID, prodEnv.ID)
		if err != nil || live == nil || live.Image == "" {
			continue
		}
		if _, _, err := m.cfg.Controller.SleepService(ctx, svc.OrgID, svc.ID); err != nil {
			m.log.Debug("scale-to-zero sleep skipped", "service", svc.ID, "err", err)
			continue
		}
		m.hosts.invalidate()
	}
}

func domainOfRouter(router string) string {
	name, provider, ok := strings.Cut(router, "@")
	if ok && provider != "file" {
		return ""
	}
	if id, ok := strings.CutPrefix(name, routing.DomainRouterPrefix); ok {
		return strings.TrimSuffix(id, "-read")
	}
	return ""
}
