package alerts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

// OTelREDObservation holds RED metrics and sample error details for OTel alert rules.
type OTelREDObservation struct {
	Requests           int64
	Errors             int64
	ErrorRate          float64 // 0..100 percent
	P95MS              float64
	TopOperation       string
	SampleTraceID      string
	SampleErrorType    string
	SampleErrorMessage string
}

// OTelErrorIssueObservation is one newly seen or recently regressed error issue for KindErrorNew.
type OTelErrorIssueObservation struct {
	IssueID          string
	ErrorType        string
	Title            string
	Culprit          string
	Status           string // open | regressed
	TotalCount       int64
	LastDeploymentID string
	LastCommitSHA    string
	SampleTraceID    string
	FirstSeenAt      time.Time
	RegressedAt      time.Time
}

// OTelErrorSpikeObservation summarizes exception counts over a window for KindErrorSpike.
type OTelErrorSpikeObservation struct {
	Count         int64
	TopIssueID    string
	TopErrorType  string
	TopTitle      string
	TopCulprit    string
	TopCommitSHA  string
	SampleTraceID string
}

// OTelSource supplies RED metrics, per-node dropped counts, and error tracking observations
// for OTel alert rules (satisfied via internal/panel/otel).
type OTelSource interface {
	QueryRED(ctx context.Context, orgID, serviceID, envID string, window time.Duration) (OTelREDObservation, bool)
	QueryDropped(ctx context.Context, orgID, serviceID, envID string) (map[string]uint64, bool)
	QueryNewErrors(ctx context.Context, orgID, serviceID, envID string, window time.Duration) ([]OTelErrorIssueObservation, bool)
	QueryErrorIssues(ctx context.Context, orgID string, issueIDs []string) (map[string]OTelErrorIssueObservation, bool)
	QueryErrorSpike(ctx context.Context, orgID, serviceID, envID string, window time.Duration) (OTelErrorSpikeObservation, bool)
}

// MetricsSource reads the minute metrics the panel records. The panel writes them to the
// telemetry store, not the main store, so the evaluator must be told where to read: reading the
// main store's tables there returns no rows and no error, and the rules never fire.
type MetricsSource interface {
	// HTTPMetrics returns a service's per-minute status counts at or after since, oldest first.
	HTTPMetrics(ctx context.Context, orgID, serviceID, envID string, since time.Time) ([]store.HTTPMetric, error)
	// InstanceMetrics returns the instances' per-minute CPU and memory at or after since.
	InstanceMetrics(ctx context.Context, orgID string, instanceIDs []string, since time.Time) ([]store.MetricPoint, error)
}

// MoeExecutor invokes low-frequency moejs hooks (satisfied by (*moe.Manager).Execute).
type MoeExecutor func(ctx context.Context, kind, source string, input json.RawMessage) (json.RawMessage, error)

// Config wires the evaluator. Store and Notify are required; a nil source leaves its rule
// kinds without observations (their incidents are kept as they are).
type Config struct {
	Store  store.Store
	Notify func(notify.Event)
	// Health returns, by instance id, since when the runtime health checks of each failing
	// instance have failed (deploy.Orchestrator.UnhealthyInstances).
	Health func() map[string]time.Time
	// NodeDisk returns the used share (0-100) of a connected node's data disk; ok is false
	// when it is unknown (an older agent, no heartbeat yet).
	NodeDisk func(nodeID string) (usedPct float64, ok bool)
	// Metrics is where minute HTTP and resource metrics are read from. Nil reads the main store,
	// which is right only for a panel without a telemetry store.
	Metrics MetricsSource
	// OTel supplies RED latency/error metrics and drop counts for OTel alert rules (optional).
	OTel OTelSource
	// Moe runs optional service-level otel_alert moejs hooks on OTel alert transitions.
	Moe MoeExecutor
	// Storage returns the org's object storage clusters as the storage manager last saw them,
	// and whether it has completed a pass since the panel started (objectstorage.Manager.Health).
	// Nil: the storage kinds have no observations.
	Storage func(ctx context.Context, orgID string) (clusters []StorageHealth, ready bool)
	// AutoscaleAtMax returns services currently capped at autoscale.max while demand exceeds max,
	// keyed by "<service_id>|<env_id>". Nil: falls back to recent at-max scale events.
	AutoscaleAtMax func() map[string]AutoscaleAtMaxState
	// EdgeOutages returns the periods during which an ingress node had no usable backend for a
	// host, ongoing and recently ended, as the connected ingress nodes last reported them.
	// Nil: edge_no_backend has no observations.
	EdgeOutages func() []EdgeOutage
	// EdgeReporting returns the ingress nodes that report their outages now (connected, with
	// an agent that does), by id. An open edge_no_backend incident is kept as it is while a
	// node it was firing on is not among them. Nil: every node is taken to report.
	EdgeReporting func() map[string]bool
	// Mesh returns the mesh control plane's conditions as the panel last judged them
	// (meshadmin.Manager.Alerts); only the platform admins' org has rules for them. The list is
	// taken literally: a condition that cleared belongs in it with Active false (its recovery
	// notice goes out), one that is unknown with Unknown, and an open incident whose condition
	// is not listed is closed as gone, without a notice. Nil: the mesh kinds have no
	// observations, and their open incidents are kept as they are.
	Mesh func() []MeshCondition
	// Interval between evaluations (default 30 s).
	Interval time.Duration
	Now      func() time.Time
	Log      *slog.Logger
}

type otelDropDelta struct {
	at    time.Time
	delta uint64
}

type otelDropTracker struct {
	lastByNode map[string]uint64
	deltas     []otelDropDelta
}

// AutoscaleAtMaxState is one service capped at its autoscale maximum.
type AutoscaleAtMaxState struct {
	Since  time.Time
	Max    int
	Demand int
}

// Manager evaluates rules and serves the rule and incident API.
type Manager struct {
	cfg     Config
	started time.Time

	mu        sync.Mutex
	events    map[string][]containerEvent // instance id -> recent die/oom events, oldest first
	otelDrops map[string]*otelDropTracker // target key -> cumulative drop counter deltas

	since map[string]time.Time // org|kind|target -> when a storage condition was first seen (mu)
	// edgeSeen is, per service target, when it was last evaluated and last seen down (mu).
	edgeSeen map[string]edgeTarget

	lastPrune time.Time
	ensured   sync.Map // org id -> struct{}: defaults inserted by this process
}

type containerEvent struct {
	at        time.Time
	oom       bool
	container string
}

// maxEventsPerInstance bounds memory for an instance that dies in a tight loop.
const maxEventsPerInstance = 256

// New builds a manager. Evaluation starts with Run.
func New(cfg Config) *Manager {
	if cfg.Interval <= 0 {
		cfg.Interval = 30 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Notify == nil {
		cfg.Notify = func(notify.Event) {}
	}
	return &Manager{cfg: cfg, started: cfg.Now(), events: map[string][]containerEvent{}, otelDrops: map[string]*otelDropTracker{}, since: map[string]time.Time{}, edgeSeen: map[string]edgeTarget{}}
}

func (m *Manager) now() time.Time { return m.cfg.Now().UTC() }

// ContainerEvent records exits and OOM kills (wire it next to the orchestrator's
// agentsrv.Hooks.OnEvent). A stop right after an exit was Berth or an operator stopping the
// container, not a crash, so it takes the exit back.
func (m *Manager) ContainerEvent(_ string, ev *agentpb.ContainerEvent) {
	id := ev.GetInstanceId()
	if id == "" || ev.GetMissed() {
		return // missed: the container went down with its engine, not by itself
	}
	now := m.cfg.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	switch ev.GetAction() {
	case "die":
		m.events[id] = append(m.events[id], containerEvent{at: now, container: ev.GetContainerId()})
	case "oom":
		m.events[id] = append(m.events[id], containerEvent{at: now, oom: true, container: ev.GetContainerId()})
	case "stop":
		l := m.events[id]
		for i, v := range slices.Backward(l) {
			if !v.oom && v.container == ev.GetContainerId() && now.Sub(v.at) < time.Minute {
				m.events[id] = append(l[:i], l[i+1:]...)
				break
			}
		}
		return
	default:
		return
	}
	if l := m.events[id]; len(l) > maxEventsPerInstance {
		m.events[id] = l[len(l)-maxEventsPerInstance:]
	}
}

// eventCounts counts exits and OOM kills of the instances since since, and forgets events
// older than the largest window.
func (m *Manager) eventCounts(instances []core.Instance, since time.Time) (exits, ooms int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, i := range instances {
		for _, e := range m.events[i.ID] {
			if e.at.Before(since) {
				continue
			}
			if e.oom {
				ooms++
			} else {
				exits++
			}
		}
	}
	return exits, ooms
}

func (m *Manager) forgetOld(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, l := range m.events {
		kept := l[:0]
		for _, e := range l {
			if now.Sub(e.at) < maxEventWindow {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(m.events, id)
		} else {
			m.events[id] = kept
		}
	}
}

// Run evaluates every Interval until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := m.Evaluate(ctx); err != nil && ctx.Err() == nil {
				m.cfg.Log.Warn("alert evaluation", "err", err)
			}
		}
	}
}

// target is one thing a rule watches.
type target struct {
	key                                        string
	name                                       string
	projectID, serviceID, envID, nodeID, monID string
	project, service, env                      string // names for messages
	preview                                    bool
	host, monitor                              string                     // uptime: URL host and monitor name; mesh_cert_expiring: the host
	note                                       string                     // mesh kinds: what happened, for the firing notices
	otelAlertScript                            string                     // optional service.OTel.AlertScript
	nodeName                                   string                     // storage member kinds: the member's node; edge_no_backend: the ingress nodes; mesh kinds: the nodes concerned
	replicas                                   int                        // storage amplification: the cluster's copies
	count                                      int                        // edge_no_backend: 503 pages answered
	detail                                     *store.AlertIncidentDetail // what the incident keeps of this observation (nil: nothing)
	instances                                  []core.Instance
}

// observation is what one evaluation saw for a (kind, target).
type observation struct {
	kind    string
	t       *target
	rule    *store.AlertRule // nil: no rule applies
	firing  bool
	unknown bool // keep the incident as it is: no data, or not enough history to resolve
	value   float64
	// evidence is the newest event value counts, for kinds that count stored events: anything
	// newer than what an acknowledgement covers reopens the incident. Zero: the kind has none,
	// and an acknowledgement holds until the incident ends.
	evidence time.Time
	otel     *OTelREDObservation
	errIssue *OTelErrorIssueObservation
	errSpike *OTelErrorSpikeObservation
}

// Evaluate runs one round over every org.
func (m *Manager) Evaluate(ctx context.Context) error {
	now := m.now()
	sys := m.cfg.Store.System()
	orgs, err := sys.ListOrgs(ctx)
	if err != nil {
		return err
	}
	live, err := sys.AllLiveInstances(ctx)
	if err != nil {
		return err
	}
	domains, err := sys.AllDomains(ctx)
	if err != nil {
		return err
	}
	first, err := sys.FirstOrgID(ctx)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	var unhealthy map[string]time.Time
	if m.cfg.Health != nil {
		unhealthy = m.cfg.Health()
	}
	in := roundInput{now: now, live: map[string][]core.Instance{}, http: map[string]bool{}, unhealthy: unhealthy}
	if m.cfg.EdgeOutages != nil {
		in.edge = map[string][]EdgeOutage{}
		for _, o := range m.cfg.EdgeOutages() {
			k := o.ServiceID + "|" + o.EnvironmentID
			in.edge[k] = append(in.edge[k], o)
		}
		if m.cfg.EdgeReporting != nil {
			in.edgeReporting = m.cfg.EdgeReporting()
		}
	}
	for _, i := range live {
		in.live[i.OrgID] = append(in.live[i.OrgID], i)
	}
	for _, d := range domains {
		if !d.StorageEndpoint && d.StorageBucket == "" {
			in.http[d.ServiceID+"|"+d.EnvironmentID] = true
		}
	}
	var errs []error
	for _, o := range orgs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.evaluateOrg(ctx, o.ID, o.ID == first, in); err != nil {
			errs = append(errs, fmt.Errorf("org %s: %w", o.ID, err))
		}
	}
	m.forgetOld(now)
	if now.Sub(m.lastPrune) >= time.Hour {
		if err := errors.Join(sys.PruneAlertData(ctx, now.Add(-store.UptimeCheckRetention), now.Add(-store.AlertIncidentRetention)),
			sys.PruneNodeDisconnects(ctx, now.Add(-store.NodeDisconnectRetention))); err != nil {
			errs = append(errs, err)
		} else {
			m.lastPrune = now
		}
	}
	return errors.Join(errs...)
}

type roundInput struct {
	now       time.Time
	live      map[string][]core.Instance // by org
	http      map[string]bool            // service|env with an HTTP domain
	unhealthy map[string]time.Time
	edge      map[string][]EdgeOutage // service|env -> ingress outages; nil: no source
	// edgeReporting: ingress nodes reporting outages now; nil: all of them.
	edgeReporting map[string]bool
}

func (m *Manager) evaluateOrg(ctx context.Context, orgID string, platform bool, in roundInput) error {
	os := m.cfg.Store.Org(orgID)
	if _, done := m.ensured.Load(orgID); !done {
		if err := os.EnsureAlertRules(ctx, Defaults(platform)); err != nil {
			return err
		}
		m.ensured.Store(orgID, struct{}{})
	}
	rules, err := os.AlertRules(ctx)
	if err != nil {
		return err
	}
	open, err := os.OpenAlertIncidents(ctx)
	if err != nil {
		return err
	}
	targets, err := m.serviceTargets(ctx, os, rules, in.live[orgID])
	if err != nil {
		return err
	}
	var obs []observation
	var cpuMem []*target
	banned, bannedErr := m.wafBanned(ctx, os, in)
	for _, t := range targets {
		for _, kind := range []string{KindCrashLoop, KindOOM, KindHealthCheck} {
			obs = append(obs, m.observeService(kind, resolve(rules, kind, t), t, in))
		}
		obs = append(obs, m.observeEdge(resolve(rules, KindEdgeNoBackend, t), t, in))
		obs = append(obs, observeWAFBan(resolve(rules, KindWAFBan, t), t, banned, bannedErr))
		if in.http[t.serviceID+"|"+t.envID] {
			obs = append(obs, m.observeHTTP(ctx, os, resolve(rules, KindHTTP5xx, t), t, in.now))
		}
		for _, kind := range []string{KindOTelErrorRate, KindOTelP95Latency, KindOTelDropped, KindErrorSpike} {
			obs = append(obs, m.observeOTel(ctx, orgID, kind, resolve(rules, kind, t), t, in.now))
		}
		obs = append(obs, m.observeOTelErrorNew(ctx, orgID, resolve(rules, KindErrorNew, t), t, open)...)
		cpuMem = append(cpuMem, t)
	}
	obs = append(obs, m.observeResources(ctx, os, rules, cpuMem, in.now)...)
	obs = append(obs, m.observeAutoscale(ctx, os, rules, targets, in.now)...)
	if platform {
		nodes, err := m.cfg.Store.System().ListNodes(ctx)
		if err != nil {
			return err
		}
		obs = append(obs, m.observeNodes(rules, nodes)...)
		obs = append(obs, m.observeNodeLinks(ctx, rules, nodes, in.now)...)
		obs = append(obs, m.observeMesh(rules, open, in.now)...)
	}
	obs = append(obs, m.observeStorage(ctx, os, orgID, rules, open, in.now)...)
	monitors, err := os.UptimeMonitors(ctx)
	if err != nil {
		return err
	}
	for _, mon := range monitors {
		if !mon.Enabled {
			continue
		}
		t := &target{key: "mon:" + mon.ID, name: mon.Name, monID: mon.ID, monitor: mon.Name, host: hostOf(mon.URL),
			serviceID: mon.ServiceID, envID: mon.EnvironmentID}
		if mon.ServiceID != "" {
			if svc, err := os.Service(ctx, mon.ServiceID); err == nil {
				t.projectID, t.service = svc.ProjectID, svc.Name
			}
		}
		o := observation{kind: KindUptime, t: t, rule: resolve(rules, KindUptime, t), value: float64(mon.ConsecutiveFailures)}
		switch {
		case mon.LastCheckedAt.IsZero():
			o.unknown = true
		case mon.ConsecutiveFailures >= max(mon.FailuresBeforeAlert, 1):
			o.firing = true
		case mon.ConsecutiveFailures > 0:
			o.unknown = true // failing, not yet confirmed: neither fire nor resolve
		}
		obs = append(obs, o)
	}
	return m.reconcile(ctx, os, orgID, obs, open, in.now)
}

// serviceTargets groups the org's live instances by service and environment. Preview
// environments are watched only by rules that name them.
func (m *Manager) serviceTargets(ctx context.Context, os store.OrgStore, rules []store.AlertRule, live []core.Instance) ([]*target, error) {
	scopedEnv := map[string]bool{}
	for _, r := range rules {
		if r.EnvironmentID != "" {
			scopedEnv[r.EnvironmentID] = true
		}
	}
	byKey := map[string]*target{}
	var out []*target
	projects := map[string]string{}
	for _, i := range live {
		if i.State == core.InstanceDraining {
			continue
		}
		key := "svc:" + i.ServiceID + ":" + i.EnvironmentID
		if t := byKey[key]; t != nil {
			t.instances = append(t.instances, i)
			continue
		}
		env, err := os.Environment(ctx, i.EnvironmentID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if env.Kind == core.EnvPreview && !scopedEnv[env.ID] {
			continue
		}
		svc, err := os.Service(ctx, i.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		pname, ok := projects[svc.ProjectID]
		if !ok {
			if p, err := os.Project(ctx, svc.ProjectID); err == nil {
				pname = p.Name
			}
			projects[svc.ProjectID] = pname
		}
		alertScript := ""
		if svc.OTel != nil {
			alertScript = svc.OTel.AlertScript
		}
		t := &target{key: key, projectID: svc.ProjectID, serviceID: svc.ID, envID: env.ID, project: pname, service: svc.Name,
			env: env.Name, preview: env.Kind == core.EnvPreview, otelAlertScript: alertScript, instances: []core.Instance{i}}
		t.name = svc.Name + " (" + env.Name + ")"
		if pname != "" {
			t.name = pname + " / " + t.name
		}
		byKey[key] = t
		out = append(out, t)
	}
	return out, nil
}

// resolve picks the most specific rule of the kind that matches the target: service and
// environment, then service, then project, then the org. Org and project rules do not apply
// to preview environments.
func resolve(rules []store.AlertRule, kind string, t *target) *store.AlertRule {
	var best *store.AlertRule
	bestScore := -1
	for i := range rules {
		r := &rules[i]
		if r.Kind != kind {
			continue
		}
		if (r.ProjectID != "" && r.ProjectID != t.projectID) || (r.ServiceID != "" && r.ServiceID != t.serviceID) ||
			(r.EnvironmentID != "" && r.EnvironmentID != t.envID) {
			continue
		}
		if t.preview && r.EnvironmentID == "" {
			continue
		}
		score := 0
		if r.ServiceID != "" {
			score += 4
		}
		if r.EnvironmentID != "" {
			score += 2
		}
		if r.ProjectID != "" {
			score++
		}
		if score > bestScore {
			best, bestScore = r, score
		}
	}
	return best
}

func window(r *store.AlertRule) time.Duration { return time.Duration(r.WindowSeconds) * time.Second }

// observeService covers the kinds whose evidence lives in this process (container events and
// the orchestrator's health state): after a restart they cannot resolve an incident until a
// whole window has been watched.
func (m *Manager) observeService(kind string, r *store.AlertRule, t *target, in roundInput) observation {
	o := observation{kind: kind, t: t, rule: r}
	if r == nil || !r.Enabled {
		return o
	}
	w := window(r)
	switch kind {
	case KindCrashLoop:
		exits, _ := m.eventCounts(t.instances, in.now.Add(-w))
		o.value = float64(exits)
		o.firing = float64(exits) >= r.Threshold
	case KindOOM:
		_, ooms := m.eventCounts(t.instances, in.now.Add(-w))
		o.value = float64(ooms)
		o.firing = ooms > 0
	case KindHealthCheck:
		if m.cfg.Health == nil {
			o.unknown = true
			return o
		}
		var worst time.Duration
		failing := false
		for _, i := range t.instances {
			if since, ok := in.unhealthy[i.ID]; ok {
				failing = true
				worst = max(worst, in.now.Sub(since))
			}
		}
		o.value = worst.Truncate(time.Second).Seconds()
		o.firing = worst >= w
		// A restart (Berth's recovery, Docker, the panel) resets the failing clock but not the
		// failure: only a target with no failing instance may resolve an open incident.
		if !o.firing && failing {
			o.unknown = true
		}
	}
	if !o.firing && in.now.Sub(m.started.UTC()) < w {
		o.unknown = true
	}
	return o
}

func (m *Manager) observeHTTP(ctx context.Context, os store.OrgStore, r *store.AlertRule, t *target, now time.Time) observation {
	o := observation{kind: KindHTTP5xx, t: t, rule: r}
	if r == nil || !r.Enabled {
		return o
	}
	// Buckets start on the minute: a since in the middle of one would drop that whole minute and
	// leave a five-minute rule with four minutes of requests to reach min_requests with.
	since := now.Add(-window(r)).Truncate(time.Minute)
	var points []store.HTTPMetric
	var err error
	if m.cfg.Metrics != nil {
		points, err = m.cfg.Metrics.HTTPMetrics(ctx, os.OrgID(), t.serviceID, t.envID, since)
	} else {
		points, err = os.HTTPMetrics(ctx, t.serviceID, t.envID, since, time.Minute)
	}
	if err != nil {
		m.cfg.Log.Warn("alert http metrics", "org", os.OrgID(), "service", t.serviceID, "err", err)
		o.unknown = true
		return o
	}
	var total, errs int64
	for _, p := range points {
		for code, n := range p.Statuses {
			total += n
			if code >= 500 {
				errs += n
			}
		}
	}
	if total > 0 {
		o.value = float64(errs) * 100 / float64(total)
	}
	// Too few requests is not evidence either way for a rising rate; it does end an
	// incident, so an idle service never stays firing.
	o.firing = total >= int64(max(r.MinRequests, 1)) && o.value > r.Threshold
	return o
}

func (m *Manager) recordOTelDrops(targetKey string, now time.Time, byNode map[string]uint64, w time.Duration) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr := m.otelDrops[targetKey]
	if tr == nil {
		tr = &otelDropTracker{lastByNode: map[string]uint64{}}
		m.otelDrops[targetKey] = tr
	}
	var totalDelta uint64
	for nodeID, cur := range byNode {
		prev, seen := tr.lastByNode[nodeID]
		tr.lastByNode[nodeID] = cur
		if !seen {
			// First sight of (nodeID, targetKey): establish baseline with delta = 0
			// so a panel restart never fires a startup storm from pre-existing counts.
			continue
		}
		if cur >= prev {
			totalDelta += cur - prev
		} else {
			// Node or plugin restarted and reset its cumulative counter without
			// disturbing any other node's baseline.
			totalDelta += cur
		}
	}
	if totalDelta > 0 {
		tr.deltas = append(tr.deltas, otelDropDelta{at: now, delta: totalDelta})
	}
	cutoff := now.Add(-time.Hour)
	kept := tr.deltas[:0]
	var inWindow uint64
	winStart := now.Add(-w)
	for _, d := range tr.deltas {
		if d.at.Before(cutoff) {
			continue
		}
		kept = append(kept, d)
		if !d.at.Before(winStart) {
			inWindow += d.delta
		}
	}
	tr.deltas = kept
	return inWindow
}

func (m *Manager) observeOTel(ctx context.Context, orgID, kind string, r *store.AlertRule, t *target, now time.Time) observation {
	o := observation{kind: kind, t: t, rule: r}
	if r == nil || !r.Enabled {
		return o
	}
	if m.cfg.OTel == nil {
		o.unknown = true
		return o
	}
	w := window(r)
	switch kind {
	case KindOTelErrorRate, KindOTelP95Latency:
		snap, ok := m.cfg.OTel.QueryRED(ctx, orgID, t.serviceID, t.envID, w)
		if !ok {
			o.unknown = true
			return o
		}
		o.otel = &snap
		if kind == KindOTelErrorRate {
			o.value = snap.ErrorRate
		} else {
			o.value = snap.P95MS
		}
		o.firing = snap.Requests >= int64(max(r.MinRequests, 1)) && o.value > r.Threshold
	case KindOTelDropped:
		byNode, ok := m.cfg.OTel.QueryDropped(ctx, orgID, t.serviceID, t.envID)
		if !ok {
			o.unknown = true
			return o
		}
		inWin := m.recordOTelDrops(orgID+"|"+t.key, now, byNode, w)
		o.value = float64(inWin)
		o.firing = float64(inWin) >= r.Threshold
		// Drop deltas are tracked in memory: after a restart, wait a full window before
		// resolving an existing open incident.
		if !o.firing && now.Sub(m.started.UTC()) < w {
			o.unknown = true
		}
	case KindErrorSpike:
		spike, ok := m.cfg.OTel.QueryErrorSpike(ctx, orgID, t.serviceID, t.envID, w)
		if !ok {
			o.unknown = true
			return o
		}
		o.errSpike = &spike
		o.value = float64(spike.Count)
		o.firing = float64(spike.Count) >= r.Threshold
	}
	return o
}

// errorNewTag returns the stable lifecycle tag for an error_new incident: "new" for an initial
// open issue, or "reg:<regressed_at_ms>" for a regression (never keyed on LastDeploymentID so
// subsequent deployments while still regressed do not re-fire duplicate regression alerts).
func errorNewTag(iss OTelErrorIssueObservation) string {
	if iss.Status == core.ErrorStatusRegressed {
		return fmt.Sprintf("reg:%d", iss.RegressedAt.UTC().UnixMilli())
	}
	return "new"
}

func parseErrorNewTargetKey(prefix, key string) (issueID, tag string, ok bool) {
	rest, cut := strings.CutPrefix(key, prefix)
	if !cut {
		return "", "", false
	}
	issueID, tag, ok = strings.Cut(rest, ":")
	if !ok || issueID == "" || tag == "" {
		return "", "", false
	}
	return issueID, tag, true
}

// observeOTelErrorNew emits firing observations for newly opened or recently regressed error
// issues and tracks already-open KindErrorNew incidents through active, resolved, or deleted
// transitions so resolving/ignoring emits StateResolved and open issues survive window expiry.
func (m *Manager) observeOTelErrorNew(ctx context.Context, orgID string, r *store.AlertRule, t *target, open []store.AlertIncident) []observation {
	prefix := "err:" + t.serviceID + ":" + t.envID + ":"
	if r == nil || !r.Enabled {
		// Let any open incidents for this service/env close cleanly when the rule is disabled.
		var out []observation
		for _, inc := range open {
			if inc.Kind == KindErrorNew && strings.HasPrefix(inc.TargetKey, prefix) {
				cp := *t
				cp.key = inc.TargetKey
				cp.name = inc.TargetName
				out = append(out, observation{kind: KindErrorNew, t: &cp, rule: r})
			}
		}
		return out
	}
	if m.cfg.OTel == nil {
		var out []observation
		for _, inc := range open {
			if inc.Kind == KindErrorNew && strings.HasPrefix(inc.TargetKey, prefix) {
				cp := *t
				cp.key = inc.TargetKey
				cp.name = inc.TargetName
				out = append(out, observation{kind: KindErrorNew, t: &cp, rule: r, unknown: true})
			}
		}
		return out
	}
	issues, ok := m.cfg.OTel.QueryNewErrors(ctx, orgID, t.serviceID, t.envID, window(r))
	if !ok {
		var out []observation
		for _, inc := range open {
			if inc.Kind == KindErrorNew && strings.HasPrefix(inc.TargetKey, prefix) {
				cp := *t
				cp.key = inc.TargetKey
				cp.name = inc.TargetName
				out = append(out, observation{kind: KindErrorNew, t: &cp, rule: r, unknown: true})
			}
		}
		return out
	}
	out := make([]observation, 0, len(issues))
	emitted := make(map[string]bool, len(issues))
	for i := range issues {
		iss := issues[i]
		tag := errorNewTag(iss)
		cp := *t
		cp.key = prefix + iss.IssueID + ":" + tag
		if iss.ErrorType != "" {
			cp.name = t.name + " · " + iss.ErrorType
		}
		issCopy := iss
		emitted[cp.key] = true
		out = append(out, observation{
			kind:     KindErrorNew,
			t:        &cp,
			rule:     r,
			firing:   true,
			value:    float64(max(iss.TotalCount, 1)),
			errIssue: &issCopy,
		})
	}

	// Inspect any already-open KindErrorNew incidents for this target not emitted above
	// (either aged past window(r), resolved/ignored, superseded by a newer regression, or deleted).
	type trackedInc struct {
		inc     store.AlertIncident
		issueID string
		tag     string
	}
	var tracked []trackedInc
	seenIDs := map[string]bool{}
	var lookupIDs []string
	for _, inc := range open {
		if inc.Kind != KindErrorNew || emitted[inc.TargetKey] {
			continue
		}
		issueID, tag, parsed := parseErrorNewTargetKey(prefix, inc.TargetKey)
		if !parsed {
			continue
		}
		tracked = append(tracked, trackedInc{inc: inc, issueID: issueID, tag: tag})
		if !seenIDs[issueID] {
			seenIDs[issueID] = true
			lookupIDs = append(lookupIDs, issueID)
		}
	}
	if len(tracked) == 0 {
		return out
	}

	byID, ok := m.cfg.OTel.QueryErrorIssues(ctx, orgID, lookupIDs)
	if !ok {
		for _, tr := range tracked {
			cp := *t
			cp.key = tr.inc.TargetKey
			cp.name = tr.inc.TargetName
			out = append(out, observation{kind: KindErrorNew, t: &cp, rule: r, unknown: true})
		}
		return out
	}

	for _, tr := range tracked {
		cur, exists := byID[tr.issueID]
		if !exists {
			// Deleted issue: omit observation so reconcile closes quietly via notifyGone.
			continue
		}
		cp := *t
		cp.key = tr.inc.TargetKey
		cp.name = tr.inc.TargetName
		if cur.ErrorType != "" {
			cp.name = t.name + " · " + cur.ErrorType
		}
		curCopy := cur
		stillActive := (tr.tag == "new" && cur.Status == core.ErrorStatusOpen) ||
			(strings.HasPrefix(tr.tag, "reg:") && cur.Status == core.ErrorStatusRegressed && errorNewTag(cur) == tr.tag)
		out = append(out, observation{
			kind:     KindErrorNew,
			t:        &cp,
			rule:     r,
			firing:   stillActive,
			value:    float64(max(cur.TotalCount, 1)),
			errIssue: &curCopy,
		})
	}
	return out
}

// observeResources reads the minute metrics of every watched instance in one query. An
// instance is over the threshold when every point of the window is, and the window has
// enough points (metrics arrive a minute late and gaps happen).
func (m *Manager) observeResources(ctx context.Context, os store.OrgStore, rules []store.AlertRule, targets []*target, now time.Time) []observation {
	type pair struct {
		t    *target
		kind string
		r    *store.AlertRule
	}
	var pairs []pair
	var ids []string
	longest := time.Duration(0)
	for _, t := range targets {
		watched := false
		for _, kind := range []string{KindCPU, KindMemory} {
			r := resolve(rules, kind, t)
			pairs = append(pairs, pair{t, kind, r})
			if r != nil && r.Enabled {
				watched = true
				longest = max(longest, window(r))
			}
		}
		if watched {
			for _, i := range t.instances {
				ids = append(ids, i.ID)
			}
		}
	}
	byInstance := map[string][]store.MetricPoint{}
	var loadErr error
	if len(ids) > 0 {
		var points []store.MetricPoint
		var err error
		if m.cfg.Metrics != nil {
			points, err = m.cfg.Metrics.InstanceMetrics(ctx, os.OrgID(), ids, now.Add(-longest))
		} else {
			points, err = os.Metrics(ctx, ids, now.Add(-longest))
		}
		if err != nil {
			m.cfg.Log.Warn("alert resource metrics", "org", os.OrgID(), "err", err)
			loadErr = err
		}
		for _, p := range points {
			byInstance[p.InstanceID] = append(byInstance[p.InstanceID], p)
		}
	}
	out := make([]observation, 0, len(pairs))
	for _, p := range pairs {
		o := observation{kind: p.kind, t: p.t, rule: p.r}
		if p.r == nil || !p.r.Enabled {
			out = append(out, o)
			continue
		}
		if loadErr != nil {
			o.unknown = true
			out = append(out, o)
			continue
		}
		w := window(p.r)
		need := max(1, int(w/time.Minute)*6/10)
		measured := false
		for _, i := range p.t.instances {
			limit := 0
			if i.Resources != nil {
				limit = i.Resources.CPUMilli
				if p.kind == KindMemory {
					limit = i.Resources.MemoryMB
				}
			}
			if limit <= 0 {
				continue // no limit: no share of it to watch
			}
			n, low := 0, -1.0
			for _, pt := range byInstance[i.ID] {
				if !pt.At.After(now.Add(-w)) {
					continue
				}
				v := float64(pt.CPUMilli)
				if p.kind == KindMemory {
					v = float64(pt.MemoryMB)
				}
				pct := v * 100 / float64(limit)
				if low < 0 || pct < low {
					low = pct
				}
				n++
			}
			if n >= need {
				measured = true
			}
			if n >= need && low > p.r.Threshold && low > o.value {
				o.firing, o.value = true, low
			} else if !o.firing && low > o.value {
				o.value = low
			}
		}
		// Missing metrics (a stalled agent, a gap) say nothing: never resolve on them.
		if !o.firing && !measured {
			o.unknown = true
		}
		out = append(out, o)
	}
	return out
}

// observeAutoscale evaluates KindAutoscaleBlocked and KindAutoscaleAtMax for autoscaled
// production services.
func (m *Manager) observeAutoscale(ctx context.Context, os store.OrgStore, rules []store.AlertRule, targets []*target, now time.Time) []observation {
	var out []observation
	var atMax map[string]AutoscaleAtMaxState
	if m.cfg.AutoscaleAtMax != nil {
		atMax = m.cfg.AutoscaleAtMax()
	}
	for _, t := range targets {
		if t.preview {
			continue
		}
		svc, err := os.Service(ctx, t.serviceID)
		if err != nil || svc.Autoscale == nil {
			continue
		}
		rBlocked := resolve(rules, KindAutoscaleBlocked, t)
		rAtMax := resolve(rules, KindAutoscaleAtMax, t)
		if (rBlocked == nil || !rBlocked.Enabled) && (rAtMax == nil || !rAtMax.Enabled) {
			continue
		}
		events, err := os.ScaleEvents(ctx, t.serviceID, 10)
		var latest *core.ScaleEvent
		var latestNonAtMax *core.ScaleEvent
		if err == nil {
			for i := range events {
				if events[i].EnvironmentID != t.envID {
					continue
				}
				if latest == nil {
					latest = &events[i]
				}
				// Exclude at-max markers so autoscale_at_max does not double-fire autoscale_blocked.
				if latestNonAtMax == nil && !(events[i].Blocked && strings.HasPrefix(events[i].Reason, "at the maximum")) {
					latestNonAtMax = &events[i]
				}
			}
		}

		// KindAutoscaleBlocked: fires when the latest non-at-max scale event for this service
		// is blocked within the rule's window; resolves once scaling succeeds or ages out.
		if rBlocked != nil {
			o := observation{kind: KindAutoscaleBlocked, t: t, rule: rBlocked}
			if rBlocked.Enabled {
				if err != nil {
					o.unknown = true
				} else if latestNonAtMax != nil && latestNonAtMax.Blocked {
					if now.Sub(latestNonAtMax.At) <= window(rBlocked) {
						o.firing = true
						o.value = float64(latestNonAtMax.To)
					}
				}
			}
			out = append(out, o)
		}

		// KindAutoscaleAtMax: fires when desired replicas stays capped at autoscale.max for the
		// rule window (default 15m).
		if rAtMax != nil {
			o := observation{kind: KindAutoscaleAtMax, t: t, rule: rAtMax}
			if rAtMax.Enabled {
				if st, ok := atMax[t.serviceID+"|"+t.envID]; ok && !st.Since.IsZero() {
					if now.Sub(st.Since) >= window(rAtMax) {
						o.firing = true
						o.value = float64(st.Demand)
					}
				} else if m.cfg.AutoscaleAtMax == nil && latest != nil && latest.Blocked && strings.Contains(latest.Reason, "at the maximum") {
					horizon := max(window(rAtMax), 35*time.Minute)
					if now.Sub(latest.At) <= horizon {
						o.firing = true
						o.value = float64(latest.To)
					}
				}
			}
			out = append(out, o)
		}
	}
	return out
}

func (m *Manager) observeNodes(rules []store.AlertRule, nodes []core.Node) []observation {
	var out []observation
	for _, n := range nodes {
		name := n.Name
		if name == "" {
			name = n.ID
		}
		t := &target{key: "node:" + n.ID, name: name, nodeID: n.ID}
		o := observation{kind: KindNodeDisk, t: t, rule: resolve(rules, KindNodeDisk, t)}
		if o.rule != nil && o.rule.Enabled {
			pct, ok := 0.0, false
			if m.cfg.NodeDisk != nil && n.Status == core.NodeOnline {
				pct, ok = m.cfg.NodeDisk(n.ID)
			}
			if !ok {
				o.unknown = true
			} else {
				o.value, o.firing = pct, pct > o.rule.Threshold
			}
		}
		out = append(out, o)
	}
	return out
}

// reconcile moves each (kind, target) through ok -> firing (notify) -> resolved (notify),
// with an optional reminder while it keeps firing. Incidents whose rule was disabled or whose
// target is gone are closed with a "closed" notice that only settles Telegram widget cards
// (notify.StateClosed is card-only): no text channel, webhook or template sees it.
//
// An acknowledged incident stays open and keeps its value up to date, but sends no firing notice
// or reminder. It ends like any other, with its resolved notice. Evidence newer than what was
// acknowledged reopens it: it counts as firing again and a new firing notice goes out.
func (m *Manager) reconcile(ctx context.Context, os store.OrgStore, orgID string, obs []observation, open []store.AlertIncident, now time.Time) error {
	silences, err := os.AlertSilences(ctx)
	if err != nil {
		silences = nil
	}
	byKey := map[string]*store.AlertIncident{}
	for i := range open {
		byKey[open[i].Kind+"|"+open[i].TargetKey] = &open[i]
	}
	seen := map[string]bool{}
	var errs []error
	for _, o := range obs {
		k := o.kind + "|" + o.t.key
		seen[k] = true
		inc := byKey[k]
		switch {
		case o.rule == nil || !o.rule.Enabled:
			if inc != nil {
				if err := m.close(ctx, os, inc, now, o.value); err != nil {
					errs = append(errs, err)
					continue
				}
				m.notify(ctx, os, orgID, o, inc, notify.StateClosed)
			}
		case o.unknown:
		case o.firing && inc == nil:
			inc = &store.AlertIncident{RuleID: o.rule.ID, Kind: o.kind, TargetKey: o.t.key, TargetName: o.t.name, ProjectID: o.t.projectID,
				ServiceID: o.t.serviceID, EnvironmentID: o.t.envID, NodeID: o.t.nodeID, MonitorID: o.t.monID, State: store.IncidentFiring,
				StartedAt: now, Value: o.value, Threshold: o.rule.Threshold, EvidenceAt: o.evidence}
			keepDetail(inc, o.t.detail)
			inc.Silenced = anySilenceMatches(silences, inc, now)
			if !inc.Silenced {
				inc.NotifiedAt = now
			}
			if err := os.PutAlertIncident(ctx, inc); err != nil {
				errs = append(errs, err)
				continue // not stored: notifying now could repeat after a restart
			}
			if !inc.Silenced {
				m.notify(ctx, os, orgID, o, inc, notify.StateFiring)
			}
		case o.firing:
			silenced := anySilenceMatches(silences, inc, now)
			if inc.Acknowledged() && newEvidence(inc, o) {
				inc.Ack.ReopenedAt = now
				inc.Ack.Reopens++
				m.cfg.Log.Info("alert reopened after its acknowledgement", "org", orgID, "kind", o.kind, "target", o.t.key, "incident", inc.ID)
			}
			state, notified := "", inc.NotifiedAt
			if !silenced && !inc.Acknowledged() {
				if inc.NotifiedAt.IsZero() || inc.NotifiedAt.Before(inc.Ack.ReopenedAt) {
					// Silence ended while the incident is still firing, or the incident was
					// reopened (possibly during a silence) and nobody was told: send a firing notice now.
					state, inc.NotifiedAt = notify.StateFiring, now
				} else if o.rule.RepeatSeconds > 0 && now.Sub(inc.NotifiedAt) >= time.Duration(o.rule.RepeatSeconds)*time.Second {
					state, inc.NotifiedAt = notify.StateReminder, now
				}
			}
			inc.Value, inc.RuleID, inc.Threshold, inc.TargetName = o.value, o.rule.ID, o.rule.Threshold, o.t.name
			if !o.evidence.IsZero() {
				inc.EvidenceAt = o.evidence
			}
			keepDetail(inc, o.t.detail)
			inc.Silenced = silenced
			if err := os.PutAlertIncident(ctx, inc); err != nil {
				errs = append(errs, err)
				continue
			}
			// The write returned the stored acknowledgement: one given since this round read the
			// incident still stops the notice, and nobody was notified after all.
			if state != "" && inc.Acknowledged() {
				state, inc.NotifiedAt = "", notified
				if err := os.PutAlertIncident(ctx, inc); err != nil {
					errs = append(errs, err)
					continue
				}
			}
			if state != "" {
				m.notify(ctx, os, orgID, o, inc, state)
			}
		case inc != nil:
			// Always deliver resolved if a firing notification was previously sent (so PagerDuty/cards
			// never remain stuck open during a silence), and suppress resolved if firing was never sent.
			wasNotified := !inc.NotifiedAt.IsZero()
			inc.Silenced = anySilenceMatches(silences, inc, now)
			// These measure how long something was gone: once it is back the observation has
			// no length of its own, and the resolved notice says how long it lasted. An expiry
			// that is no longer known has no days left either.
			if o.value == 0 && (o.kind == KindNodeOffline || o.kind == KindEdgeNoBackend || o.kind == KindMeshControlDown || meshExpiry(o.kind)) {
				o.value = inc.Value
			}
			keepDetail(inc, o.t.detail)
			if err := m.close(ctx, os, inc, now, o.value); err != nil {
				errs = append(errs, err)
				continue
			}
			if wasNotified {
				m.notify(ctx, os, orgID, o, inc, notify.StateResolved)
			}
		}
	}
	for k, inc := range byKey {
		if !seen[k] {
			if err := m.close(ctx, os, inc, now, inc.Value); err != nil {
				errs = append(errs, err)
				continue
			}
			m.notifyGone(orgID, inc)
		}
	}
	return errors.Join(errs...)
}

// newEvidence reports whether o rests on something the incident's acknowledgement does not
// cover. It compares times, not counts: while old events leave the window a new one can leave
// the count as it was.
func newEvidence(inc *store.AlertIncident, o observation) bool {
	return o.evidence.After(inc.Ack.EvidenceAt)
}

// keepDetail folds what an observation saw into the incident's detail. Ingress nodes add up
// over the incident's life: one that recovered first is still part of what happened, with the
// most 503 pages it reported (its count only grows while its outage is reported at all).
func keepDetail(inc *store.AlertIncident, d *store.AlertIncidentDetail) {
	if d == nil {
		return
	}
	for _, n := range d.IngressNodes {
		i := slices.IndexFunc(inc.Detail.IngressNodes, func(x store.AlertIncidentNode) bool { return x.ID == n.ID })
		if i < 0 {
			inc.Detail.IngressNodes = append(inc.Detail.IngressNodes, n)
			continue
		}
		inc.Detail.IngressNodes[i].Responses = max(inc.Detail.IngressNodes[i].Responses, n.Responses)
	}
	slices.SortFunc(inc.Detail.IngressNodes, func(a, b store.AlertIncidentNode) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	if d.Host != "" {
		inc.Detail.Host = d.Host
	}
	if d.Reason != "" {
		inc.Detail.Reason = d.Reason
	}
	inc.Detail.Responses = 0
	for _, n := range inc.Detail.IngressNodes {
		inc.Detail.Responses += n.Responses
	}
}

func (m *Manager) close(ctx context.Context, os store.OrgStore, inc *store.AlertIncident, now time.Time, value float64) error {
	inc.State, inc.ResolvedAt, inc.Value = store.IncidentResolved, now, value
	return os.PutAlertIncident(ctx, inc)
}

func (m *Manager) notify(ctx context.Context, os store.OrgStore, orgID string, o observation, inc *store.AlertIncident, state string) {
	e := notify.Event{Kind: Event(o.kind), OrgID: orgID, ProjectID: o.t.projectID, Project: o.t.project, Service: o.t.service, ServiceID: o.t.serviceID,
		Environment: o.t.env, State: state, Value: o.value, Threshold: inc.Threshold, IncidentID: inc.ID, RuleID: inc.RuleID}
	if o.rule != nil { // a closed notice may come after the rule went away
		e.Threshold, e.Window, e.RuleID = o.rule.Threshold, window(o.rule), o.rule.ID
	}
	e.Reopens = inc.Ack.Reopens
	switch o.kind {
	case KindCrashLoop, KindWAFBan:
		e.Count = int(o.value)
	case KindNodeDisk, KindNodeOffline:
		e.Node = o.t.name
	case KindNodeFlapping:
		e.Node, e.Count = o.t.name, int(o.value)
	case KindEdgeNoBackend:
		e.Node, e.Hostname, e.Count = o.t.nodeName, o.t.host, o.t.count
	case KindUptime:
		e.Monitor, e.Hostname = o.t.monitor, o.t.host
	case KindOTelErrorRate, KindOTelP95Latency, KindOTelDropped, KindErrorNew, KindErrorSpike:
		if o.errIssue != nil {
			e.ErrorIssueID = o.errIssue.IssueID
			e.ErrorType = o.errIssue.ErrorType
			e.ErrorTitle = o.errIssue.Title
			e.ErrorCulprit = o.errIssue.Culprit
			e.ErrorCommitSHA = o.errIssue.LastCommitSHA
			e.ErrorRegressed = o.errIssue.Status == core.ErrorStatusRegressed
			e.ErrorTraceID = o.errIssue.SampleTraceID
		} else if o.errSpike != nil {
			e.ErrorIssueID = o.errSpike.TopIssueID
			e.ErrorType = o.errSpike.TopErrorType
			e.ErrorTitle = o.errSpike.TopTitle
			e.ErrorCulprit = o.errSpike.TopCulprit
			e.ErrorCommitSHA = o.errSpike.TopCommitSHA
			e.ErrorTraceID = o.errSpike.SampleTraceID
		}
		if state != notify.StateClosed && m.cfg.Moe != nil && strings.TrimSpace(o.t.otelAlertScript) != "" {
			if m.enrichOTelAlert(ctx, os, o, &e) {
				m.cfg.Log.Info("otel alert suppressed by hook", "org", orgID, "kind", o.kind, "target", o.t.key, "state", state, "incident", inc.ID)
				return
			}
		}
	case KindStorageMemberOffline, KindStorageDisk:
		e.Node = o.t.nodeName
	case KindStorageAmplification:
		e.Count = o.t.replicas
	case KindMeshControlDown, KindMeshVersionConflict, KindMeshCertExpiring, KindMeshAPIKeyExpiring, KindMeshUpgradeFailed:
		e.Hostname = o.t.host
		if state == notify.StateFiring || state == notify.StateReminder {
			e.Node, e.Detail = o.t.nodeName, o.t.note
		}
		if meshExpiry(o.kind) {
			if e.Days = max(int(e.Value), 0); e.Value < 0 {
				e.Phase = notify.PhaseExpired
			}
		}
	}
	m.cfg.Log.Info("alert", "org", orgID, "kind", o.kind, "target", o.t.key, "state", state, "incident", inc.ID)
	m.cfg.Notify(e)
}

// enrichOTelAlert runs the optional otel_alert moejs hook and returns true if the alert
// should be suppressed. Any hook error or timeout falls back silently to the built-in event.
func (m *Manager) enrichOTelAlert(ctx context.Context, os store.OrgStore, o observation, e *notify.Event) (suppress bool) {
	scriptID := strings.TrimSpace(o.t.otelAlertScript)
	if scriptID == "" {
		return false
	}
	ver, err := os.ScriptVersion(ctx, scriptID)
	if err != nil || ver == nil || ver.ProjectID != o.t.projectID || ver.Kind != "otel_alert" {
		m.cfg.Log.Debug("otel_alert script version invalid or missing", "service", o.t.serviceID, "script_id", scriptID, "err", err)
		return false
	}
	lang, err := os.NotifyLanguage(ctx)
	if err != nil || lang == "" {
		lang = "zh"
	}
	defTitle, defMsg := notify.Render(lang, *e)
	in := moehooks.OTelAlertInput{
		Event:          e.Kind,
		Service:        e.Service,
		Environment:    e.Environment,
		DefaultTitle:   defTitle,
		DefaultMessage: defMsg,
	}
	if o.otel != nil {
		winMins := e.Window.Minutes()
		if winMins <= 0 {
			winMins = 1
		}
		in.Operation = o.otel.TopOperation
		in.ErrorRate = o.otel.ErrorRate
		in.P95MS = o.otel.P95MS
		in.RPM = float64(o.otel.Requests) / winMins
		in.SampleTraceID = o.otel.SampleTraceID
		in.SampleErrorType = o.otel.SampleErrorType
		in.SampleErrorMessage = o.otel.SampleErrorMessage
	}
	res, err := (moehooks.Runner{Execute: moehooks.Executor(m.cfg.Moe)}).OTelAlert(ctx, ver.Source, in)
	if err != nil {
		m.cfg.Log.Debug("otel_alert hook fallback", "service", o.t.serviceID, "err", err)
		return false
	}
	if res.Suppress {
		return true
	}
	if res.Title != "" {
		e.CustomTitle = res.Title
	}
	if res.Message != "" {
		e.CustomMessage = res.Message
	}
	if len(res.Tags) > 0 {
		keys := make([]string, 0, len(res.Tags))
		for k := range res.Tags {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+res.Tags[k])
		}
		if e.Detail == "" {
			e.Detail = strings.Join(parts, ", ")
		} else {
			e.Detail += " (" + strings.Join(parts, ", ") + ")"
		}
	}
	return false
}

// notifyGone settles the card of an incident whose target no longer exists. Only the stored
// incident is left: its target name stands in for the names.
func (m *Manager) notifyGone(orgID string, inc *store.AlertIncident) {
	e := notify.Event{Kind: Event(inc.Kind), OrgID: orgID, ProjectID: inc.ProjectID, ServiceID: inc.ServiceID, State: notify.StateClosed, Value: inc.Value,
		Threshold: inc.Threshold, IncidentID: inc.ID, RuleID: inc.RuleID}
	switch inc.Kind {
	case KindNodeDisk, KindNodeOffline, KindNodeFlapping:
		e.Node = inc.TargetName
	case KindUptime:
		e.Monitor = inc.TargetName
	case KindStorageMemberOffline, KindStorageNoQuorum, KindStorageNoLeader, KindStorageRepair, KindStorageDisk, KindStorageAmplification:
		e.Project = inc.TargetName // "project / node" for a member
	case KindMeshCertExpiring:
		e.Hostname = inc.TargetName
	case KindMeshControlDown, KindMeshVersionConflict, KindMeshAPIKeyExpiring, KindMeshUpgradeFailed:
		// The notice names Headscale by itself.
	default:
		e.Service = inc.TargetName
	}
	m.cfg.Log.Info("alert", "org", orgID, "kind", inc.Kind, "target", inc.TargetKey, "state", notify.StateClosed, "incident", inc.ID)
	m.cfg.Notify(e)
}

// hostOf is a URL's host for messages: never its path or query, which may carry a token.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
