package eastwest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/presence"
	"github.com/evumi/berth/internal/panel/store"
)

// Sender delivers a command to a node's agent (agentsrv.Registry).
type Sender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// Connected lists the nodes with a live agent stream (agentsrv.Registry).
type Connected interface {
	ConnectedNodes() []string
}

// ExtraPortsSupport reports whether a node's connected agent understands
// ProxiedService.extra_ports (agentsrv.Registry). When Connected does not implement it, every
// agent is taken to.
type ExtraPortsSupport interface {
	SupportsExtraPorts(nodeID string) bool
}

// InstanceProxySupport reports whether a node's connected agent keeps instance aliases
// (ProxiedService.instance) in proxy containers of their own (agentsrv.Registry). An older agent
// would pack them with the other aliases and restart those on every deployment, so it is sent
// none. When Connected does not implement it, every agent is taken to.
type InstanceProxySupport interface {
	SupportsInstanceProxies(nodeID string) bool
}

// ExternalTLSSupport reports whether a node's connected agent serves a replicated Redis's
// external TLS port in its dataplane (Hello.db_forwarder_external_tls; agentsrv.Registry).
type ExternalTLSSupport interface {
	SupportsDBForwarderExternalTLS(nodeID string) bool
}

// ReadRouteSupport reports whether a node's connected agent serves the read-only database routes
// (Hello.db_read_routes; agentsrv.Registry).
type ReadRouteSupport interface {
	SupportsDBReadRoutes(nodeID string) bool
}

// WriteRouteSupport reports whether a node's connected agent keeps a PgBouncer's write route
// (Hello.db_write_route; agentsrv.Registry).
type WriteRouteSupport interface {
	SupportsDBWriteRoute(nodeID string) bool
}

// DataplaneHealth reports whether a node's dataplane is down (agentsrv.Registry).
type DataplaneHealth interface {
	DataplaneDown(nodeID string) bool
}

// DBForwarderSupport reports whether a node's connected agent forwards east-west traffic and
// replicated Redis itself (Hello.db_forwarder) and which of its environments still have
// containers created before the agent resolver (agentsrv.Registry). When Connected does not
// implement it, no agent is taken to.
type DBForwarderSupport interface {
	SupportsDBForwarder(nodeID string) bool
	LegacyResolvers(nodeID string) ([]*agentpb.LegacyResolverEnv, bool)
}

// SecretResolver resolves a service's variables in an environment (secrets.Box). The Manager
// reads only a replicated Redis/Valkey's REDIS_PASSWORD with it, to derive the forwarders'
// probe password; values never reach logs or errors.
type SecretResolver interface {
	Resolve(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, []string, error)
}

// variableDecrypter is the optional single-variable decryption path implemented by secrets.Box.
// Decryption still happens inside internal/panel/secrets, without decrypting unrelated variables.
type variableDecrypter interface {
	DecryptVariable(ctx context.Context, v *core.Variable) ([]byte, error)
}

// Config tunes the Manager. Zero values get the defaults noted.
type Config struct {
	Debounce    time.Duration // quiet time before a triggered sync (default 250 ms)
	Resync      time.Duration // full sync without a trigger (default 30 s)
	PushTimeout time.Duration // one push to one node; the first one pulls the proxy image (default 2 min)
	// DisconnectGrace is how long a node that dropped its agent stream keeps its backends in
	// the proxies (presence.Clock; default 2 min, the orchestrator's OfflineGrace).
	DisconnectGrace time.Duration
	// SlowRound is the duration (a round's wait for its turn, its computation, or one node's
	// push) past which a round is logged at Info instead of Debug (default 3 s).
	SlowRound time.Duration
	// MaxParallelPushes bounds the pushes in flight across nodes (default 16). Each node has at
	// most one push at a time, and one that is slow or unreachable holds up only itself.
	MaxParallelPushes int
	Log               *slog.Logger
	// Secrets lets forwarder routes of replicated Redis/Valkey carry probe credentials; nil:
	// routes without them (agents then follow the recorded primary only), and Router reports
	// no node as forwarder-capable, so the orchestrator keeps HAProxy proxies.
	Secrets SecretResolver
}

// Manager keeps every connected node's env proxy set current. Sync is idempotent: a node is
// sent a set only when its content changed or the last push was not acknowledged.
type Manager struct {
	store  store.Store
	sender Sender
	nodes  Connected
	cfg    Config
	now    func() time.Time
	clock  presence.Clock // shared with the HTTP routes: who still serves while disconnected

	trigger chan struct{}
	hooks   []func() // OnTrigger

	// planning serializes "load the table, assign versions", so a later snapshot always gets
	// the higher version (agents drop older ones). Pushes run outside it, one at a time per
	// node (pushing), so a slow node holds up nobody else. Both are channels so a waiter can
	// give up when its context ends.
	planning chan struct{}
	pushMu   sync.Mutex
	pushing  map[string]*nodePushLock
	seq      int64

	// reqSeq numbers sync requests. A computation that started after a request arrived
	// answers it, so a burst of callers (one per RunContainer of a mass deployment) shares one
	// computation instead of queueing one each. Guarded by planning (cache) and atomic (reqSeq).
	reqSeq atomic.Int64
	cache  buildCache
	// firstTrig is when the oldest unserved Trigger arrived (unix nanos, 0: none): the time a
	// round spent queued behind its debounce and the previous round.
	firstTrig atomic.Int64
	fan       chan struct{} // bounds pushes in flight (cap MaxParallelPushes)
	workers   map[string]*pushWorker
	wg        sync.WaitGroup

	sentMu sync.Mutex
	sent   map[string]sentState
	warned map[string]bool // nodes warned about an agent without extra ports (under sentMu)
	// warnedInstance: nodes warned about an agent without instance proxies (under sentMu).
	warnedInstance map[string]bool
}

type sentState struct {
	// hash covers the whole set, probe credentials included (compared only, never logged);
	// versions carry a hash without them.
	hash    string
	version string
	acked   bool
}

// forAgent trims envs to what the node's agent understands. Called with sentMu held.
func (m *Manager) forAgent(nodeID string, envs []*agentpb.EnvProxy) []*agentpb.EnvProxy {
	return m.withoutInstances(nodeID, m.withoutExtraPorts(nodeID, envs))
}

// withoutInstances drops instance aliases for a node whose agent does not keep them apart, and
// warns once that Evumi peers there cannot reach instances on other nodes. Called with sentMu held.
func (m *Manager) withoutInstances(nodeID string, envs []*agentpb.EnvProxy) []*agentpb.EnvProxy {
	caps, ok := m.nodes.(InstanceProxySupport)
	if !ok || caps.SupportsInstanceProxies(nodeID) {
		delete(m.warnedInstance, nodeID)
		return envs
	}
	var out []*agentpb.EnvProxy
	stripped := false
	for _, e := range envs {
		var keep []*agentpb.ProxiedService
		for _, s := range e.GetServices() {
			if s.GetInstance() {
				stripped = true
				continue
			}
			keep = append(keep, s)
		}
		if len(keep) == 0 {
			continue
		}
		c := proto.Clone(e).(*agentpb.EnvProxy)
		c.Services = keep
		out = append(out, c)
	}
	if stripped && !m.warnedInstance[nodeID] {
		if m.warnedInstance == nil {
			m.warnedInstance = map[string]bool{}
		}
		m.warnedInstance[nodeID] = true
		m.cfg.Log.Warn("the node's agent does not run instance proxies: Evumi instances there cannot reach a lease holder on another node until it is upgraded", "node", nodeID)
	}
	return out
}

// withoutExtraPorts drops the extra ports of envs for a node whose agent would ignore them (one
// rolled back to an older binary), so its proxies are what it can serve, and warns once that
// the services there that declare extra ports (D2 and storage cluster members, compose
// `expose`) cannot reach their peers on other nodes. Called with sentMu held.
func (m *Manager) withoutExtraPorts(nodeID string, envs []*agentpb.EnvProxy) []*agentpb.EnvProxy {
	caps, ok := m.nodes.(ExtraPortsSupport)
	if !ok || caps.SupportsExtraPorts(nodeID) {
		delete(m.warned, nodeID)
		return envs
	}
	var out []*agentpb.EnvProxy
	stripped := false
	for _, e := range envs {
		c := proto.Clone(e).(*agentpb.EnvProxy)
		for _, s := range c.GetServices() {
			if len(s.GetExtraPorts()) > 0 {
				s.ExtraPorts, stripped = nil, true
			}
		}
		out = append(out, c)
	}
	if stripped && !m.warned[nodeID] {
		if m.warned == nil {
			m.warned = map[string]bool{}
		}
		m.warned[nodeID] = true
		m.cfg.Log.Warn("the node's agent does not forward extra ports: services there that declare extra ports (D2 and storage cluster members, ordinary services with expose) cannot be reached on those ports from other nodes, and members cannot reach their peers, until it is upgraded", "node", nodeID)
	}
	return out
}

// New builds a Manager; call Run to start the loop.
func New(st store.Store, sender Sender, nodes Connected, cfg Config) *Manager {
	if cfg.Debounce == 0 {
		cfg.Debounce = 250 * time.Millisecond
	}
	if cfg.Resync == 0 {
		cfg.Resync = 30 * time.Second
	}
	if cfg.PushTimeout == 0 {
		cfg.PushTimeout = 2 * time.Minute
	}
	if cfg.SlowRound == 0 {
		cfg.SlowRound = 3 * time.Second
	}
	if cfg.MaxParallelPushes <= 0 {
		cfg.MaxParallelPushes = 16
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	m := &Manager{fan: make(chan struct{}, cfg.MaxParallelPushes), workers: map[string]*pushWorker{},
		store: st, sender: sender, nodes: nodes, cfg: cfg, now: time.Now,
		trigger: make(chan struct{}, 1), planning: make(chan struct{}, 1), pushing: map[string]*nodePushLock{},
		sent: map[string]sentState{}}
	m.clock = presence.Clock{Now: func() time.Time { return m.now() }, Grace: cfg.DisconnectGrace}
	return m
}

// Trigger asks for a sync soon (debounced). It never blocks. Hooks (OnTrigger) are told too:
// whatever moves a route (a switch, a drain, a primary change) also moves the database ingress
// backends, which are computed from the same instances.
func (m *Manager) Trigger() {
	m.firstTrig.CompareAndSwap(0, time.Now().UnixNano())
	select {
	case m.trigger <- struct{}{}:
	default:
	}
	for _, f := range m.hooks {
		f()
	}
}

// OnTrigger registers f to run (without blocking) on every Trigger. Call before Run.
func (m *Manager) OnTrigger(f func()) { m.hooks = append(m.hooks, f) }

// NodeConnected forgets what the node was sent (its agent may have restarted) and syncs.
func (m *Manager) NodeConnected(nodeID string) {
	m.sentMu.Lock()
	delete(m.sent, nodeID)
	m.sentMu.Unlock()
	m.Trigger()
}

// NodeGone drops the node's record and syncs the others (its instances stop being backends
// once the orchestrator moves them).
func (m *Manager) NodeGone(nodeID string) {
	m.sentMu.Lock()
	delete(m.sent, nodeID)
	delete(m.warned, nodeID)
	delete(m.warnedInstance, nodeID)
	m.sentMu.Unlock()
	m.pushMu.Lock()
	if w := m.workers[nodeID]; w != nil {
		w.pending = nil
		if !w.running {
			delete(m.workers, nodeID)
		}
	}
	m.pushMu.Unlock()
	m.Trigger()
}

// Run syncs on triggers and every Resync until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	defer m.wg.Wait()
	t := time.NewTicker(m.cfg.Resync)
	defer t.Stop()
	for {
		kind := "resync"
		var queued time.Duration
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-m.trigger:
			kind = "trigger"
			// Debounce: a deployment switch updates several instances and refreshes routes
			// more than once in a row.
			timer := time.NewTimer(m.cfg.Debounce)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
			select {
			case <-m.trigger:
			default:
			}
			if at := m.firstTrig.Swap(0); at != 0 {
				queued = time.Since(time.Unix(0, at))
			}
		}
		// The pushes run on their own per-node workers: a slow or unreachable node never delays
		// the next round, or the other nodes' pushes.
		if err := m.sync(ctx, nil, false, round{kind: kind, queued: queued}); err != nil && ctx.Err() == nil {
			m.cfg.Log.Warn("east-west proxies not applied everywhere", "err", err)
		}
	}
}

// Build loads the live route table and computes every connected node's set.
func (m *Manager) Build(ctx context.Context) (map[string][]*agentpb.EnvProxy, error) {
	sets, _, err := m.build(ctx)
	return sets, err
}

// buildStats is what one computation loaded: its query count is 2 + environments + services
// (+ the replicated Redis lookups), which is what makes a round on a large fleet slow.
type buildStats struct {
	instances, environments, services int
	reused                            bool // answered by a computation another caller started
}

type buildCache struct {
	sets  map[string][]*agentpb.EnvProxy
	seq   int64 // reqSeq when the computation started
	stats buildStats
}

func (m *Manager) build(ctx context.Context) (map[string][]*agentpb.EnvProxy, buildStats, error) {
	var bs buildStats
	insts, err := m.store.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, bs, fmt.Errorf("load instances: %w", err)
	}
	allNodes, err := m.store.System().ListNodes(ctx)
	if err != nil {
		return nil, bs, fmt.Errorf("load nodes: %w", err)
	}
	unavailable := map[string]bool{}
	for _, n := range allNodes {
		// The same rule as the HTTP routes (presence): a node whose stream dropped may still be
		// serving every one of its containers. The periodic Sync removes it once its window ends.
		unavailable[n.ID] = !m.clock.Serving(n)
	}
	// Draining nodes keep serving until each instance's weight is removed by its move.
	filtered := insts[:0]
	for _, i := range insts {
		if !unavailable[i.NodeID] {
			filtered = append(filtered, i)
		}
	}
	insts = filtered
	services := map[string]core.Service{}
	environments := map[string]core.Environment{}
	missing := map[string]bool{}
	for _, i := range insts {
		if _, ok := environments[i.EnvironmentID]; !ok {
			env, err := m.store.Org(i.OrgID).Environment(ctx, i.EnvironmentID)
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, bs, fmt.Errorf("load environment %s: %w", i.EnvironmentID, err)
			}
			environments[env.ID] = *env
		}
		if _, ok := services[i.ServiceID]; ok || missing[i.ServiceID] {
			continue
		}
		// Rule 2: the service is loaded through the instance's org, so an instance row can
		// never pull in another org's service.
		sv, err := m.store.Org(i.OrgID).Service(ctx, i.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			missing[i.ServiceID] = true
			continue
		}
		if err != nil {
			return nil, bs, fmt.Errorf("load service %s: %w", i.ServiceID, err)
		}
		services[sv.ID] = *sv
	}
	nodes := m.nodes.ConnectedNodes()
	sort.Strings(nodes)
	in := Input{Instances: insts, Services: services, Environments: environments, Nodes: nodes, Regions: map[string]string{}}
	for _, n := range allNodes {
		if n.Region != "" {
			in.Regions[n.ID] = n.Region
		}
	}
	if fw, ok := m.nodes.(DBForwarderSupport); ok {
		xt, _ := m.nodes.(ExternalTLSSupport)
		for _, n := range nodes {
			if fw.SupportsDBForwarder(n) {
				if in.Forwarder == nil {
					in.Forwarder, in.ExternalTLS = map[string]bool{}, map[string]bool{}
				}
				in.Forwarder[n] = true
				in.ExternalTLS[n] = xt != nil && xt.SupportsDBForwarderExternalTLS(n)
				if rr, ok := m.nodes.(ReadRouteSupport); ok && rr.SupportsDBReadRoutes(n) {
					if in.ReadRoutes == nil {
						in.ReadRoutes = map[string]bool{}
					}
					in.ReadRoutes[n] = true
				}
			}
		}
	}
	if len(in.Forwarder) > 0 {
		in.Redis = m.redisInfo(ctx, insts, services, environments, in.ExternalTLS)
	}
	bs.instances, bs.environments, bs.services = len(insts), len(environments), len(services)
	return Compute(in), bs, nil
}

// redisInfo loads the recorded primary and the probe password of every replicated Redis/Valkey
// with a live instance, through the instance's org (rule 2). A database whose members or
// password cannot be read gets a route without that piece (logged without values).
func (m *Manager) redisInfo(ctx context.Context, insts []core.Instance, services map[string]core.Service, envs map[string]core.Environment, extTLS map[string]bool) map[string]RedisInfo {
	out := map[string]RedisInfo{}
	for _, i := range insts {
		sv, ok := services[i.ServiceID]
		key := redisKey(i.ServiceID, i.EnvironmentID)
		if _, done := out[key]; done || !ok || sv.OrgID != i.OrgID || !redisReplicated(&sv) {
			continue
		}
		os := m.store.Org(i.OrgID)
		var info RedisInfo
		ms, err := os.DBMembers(ctx, sv.ID, i.EnvironmentID)
		if err != nil {
			m.cfg.Log.Warn("east-west: could not load the database members for the forwarder route", "service", sv.ID, "env", i.EnvironmentID, "err", err)
		}
		for _, mem := range ms {
			if mem.Role == core.DBPrimary {
				info.Primary = mem.Ordinal
			}
		}
		if m.cfg.Secrets != nil {
			if vars, ok := m.passwordDeployed(ctx, os, &sv, i.EnvironmentID, insts); ok {
				pw, err := m.resolveRedisPassword(ctx, os, &sv, i.EnvironmentID, vars)
				switch {
				case err != nil:
					m.cfg.Log.Warn("east-west: could not read the database password for the forwarder probe", "service", sv.ID, "env", i.EnvironmentID)
				case pw != "":
					info.ProbePassword = core.RedisProbePassword(pw)
				}
			}
		}
		if envs[i.EnvironmentID].Kind == core.EnvProduction {
			info.External = m.externalInfo(ctx, os, &sv, extTLS)
		}
		out[key] = info
	}
	return out
}

// externalInfo is the external TLS port of a replicated Redis the dataplane of its node serves
// (§14, §11 "Dataplane process"): access enabled and placed on a node whose dataplane serves
// external ports, a certificate with its key, and no live container of the database holding
// the port (a legacy HAProxy proxy publishes it then; the dataplane takes over once it stops).
// The key is decrypted here and travels only in the node's set over the mTLS stream.
func (m *Manager) externalInfo(ctx context.Context, os store.OrgStore, sv *core.Service, extTLS map[string]bool) *ExternalInfo {
	if !dbexternal.TLSSupported(sv) {
		return nil
	}
	a, err := os.ExternalAccess(ctx, sv.ID)
	if err != nil || !a.Enabled || a.NodeID == "" || a.Port <= 0 || !extTLS[a.NodeID] || a.TLSCertPEM == "" {
		return nil
	}
	holds, err := os.ExternalHolds(ctx, sv.ID)
	if err != nil {
		m.cfg.Log.Warn("east-west: could not load the database's external port holds", "service", sv.ID, "err", err)
		return nil
	}
	if len(holds) > 0 {
		return nil
	}
	box, ok := m.cfg.Secrets.(dbexternal.KeyBox)
	if !ok {
		return nil
	}
	key, err := dbexternal.OpenKey(box, a.OrgID, a)
	if err != nil {
		m.cfg.Log.Warn("east-west: could not decrypt the database's external TLS key", "service", sv.ID)
		return nil
	}
	return &ExternalInfo{Node: a.NodeID, Port: a.Port, AllowCIDRs: append([]string(nil), a.AllowCIDRs...), CertPEM: []byte(a.TLSCertPEM), KeyPEM: key}
}

// passwordDeployed: the running members use the current REDIS_PASSWORD (databases.
// ProbePasswordDeployed). A project Valkey's members follow a changed password live (the
// capability's reconcile), so it always counts as deployed.
func (m *Manager) passwordDeployed(ctx context.Context, os store.OrgStore, sv *core.Service, envID string, insts []core.Instance) ([]core.Variable, bool) {
	if sv.Platform == core.PlatformValkey {
		return nil, true
	}
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return nil, false
	}
	// The members of this environment only: another environment's copy of the database (a
	// preview) has its own password and its own start times.
	var own []core.Instance
	for _, i := range insts {
		if i.EnvironmentID == envID {
			own = append(own, i)
		}
	}
	if !databases.ProbePasswordDeployed(vars, own, sv.ID) {
		m.cfg.Log.Warn("east-west: the database password changed since its members started; the forwarders keep their probe credentials until it is redeployed", "service", sv.ID, "env", envID)
		return nil, false
	}
	return vars, true
}

// resolveRedisPassword decrypts only REDIS_PASSWORD when possible (service > env precedence),
// falling back to full Resolve when the value references an org variable or is inherited from
// org scope (or when the Secrets implementation does not expose DecryptVariable).
func (m *Manager) resolveRedisPassword(ctx context.Context, os store.OrgStore, sv *core.Service, envID string, vars []core.Variable) (string, error) {
	if dec, ok := m.cfg.Secrets.(variableDecrypter); ok {
		if vars == nil {
			var err error
			if vars, err = os.Variables(ctx, envID); err != nil {
				return "", err
			}
		}
		var target *core.Variable
		for i := range vars {
			v := &vars[i]
			if v.Key != redisPasswordVar {
				continue
			}
			if v.ServiceID == sv.ID {
				target = v
				break
			}
			if v.ServiceID == "" && target == nil {
				target = v
			}
		}
		if target != nil {
			pt, err := dec.DecryptVariable(ctx, target)
			if err != nil {
				return "", err
			}
			if !bytes.Contains(pt, []byte("${{")) {
				pw := string(pt)
				clear(pt)
				return pw, nil
			}
			clear(pt)
		}
	}
	env, _, err := m.cfg.Secrets.Resolve(ctx, os, envID, sv.ID)
	if err != nil {
		return "", err
	}
	return env[redisPasswordVar], nil
}

// redisPasswordVar is the Redis/Valkey password variable of the database service.
const redisPasswordVar = "REDIS_PASSWORD"

// Sync pushes every connected node's set where it changed and waits for the nodes to apply it.
// It returns an error naming the nodes that did not apply theirs; they are retried at the next
// sync.
func (m *Manager) Sync(ctx context.Context) error {
	return m.sync(ctx, nil, true, round{kind: "sync"})
}

// SyncNode brings one node up to date (before an instance starts there).
func (m *Manager) SyncNode(ctx context.Context, nodeID string) error {
	return m.sync(ctx, []string{nodeID}, true, round{kind: "node"})
}

// SyncNodes brings the listed nodes up to date in one shared plan and parallel push pass.
func (m *Manager) SyncNodes(ctx context.Context, nodeIDs []string) error {
	if len(nodeIDs) == 0 {
		return nil
	}
	return m.sync(ctx, nodeIDs, true, round{kind: "nodes"})
}

func lockCtx(ctx context.Context, ch chan struct{}) error {
	select {
	case ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type nodePushLock struct {
	ch   chan struct{}
	refs int
}

func (m *Manager) acquireNodeLock(ctx context.Context, id string) (func(), error) {
	m.pushMu.Lock()
	l := m.pushing[id]
	if l == nil {
		l = &nodePushLock{ch: make(chan struct{}, 1)}
		m.pushing[id] = l
	}
	l.refs++
	m.pushMu.Unlock()

	releaseRef := func() {
		m.pushMu.Lock()
		l.refs--
		if l.refs == 0 && m.pushing[id] == l {
			delete(m.pushing, id)
		}
		m.pushMu.Unlock()
	}
	if err := lockCtx(ctx, l.ch); err != nil {
		releaseRef()
		return nil, err
	}
	return func() {
		<-l.ch
		releaseRef()
	}, nil
}

// round says why a sync runs and how long its trigger waited for it.
type round struct {
	kind   string
	queued time.Duration // oldest unserved Trigger to the start of the round (debounce included)
}

// push is one node's set to send, with the version assigned when it was planned.
type push struct {
	node string
	msg  *agentpb.ApplyEnvProxies
	hash string
}

// pushWorker is a node's asynchronous pusher (rounds that do not wait): at most one push in
// flight and one pending, which a later round replaces, so versions only ever go up per node
// and a node that does not answer collects no goroutines.
type pushWorker struct {
	running  bool
	inflight string // version being pushed (not the hash: see enqueue)
	pending  *push
}

// cachedBuild computes the tables, or returns those of a computation that started after this
// request arrived (it saw everything the request could have changed). Called with planning held.
func (m *Manager) cachedBuild(ctx context.Context, req int64) (map[string][]*agentpb.EnvProxy, buildStats, error) {
	if m.cache.sets != nil && m.cache.seq >= req {
		bs := m.cache.stats
		bs.reused = true
		return m.cache.sets, bs, nil
	}
	seq := m.reqSeq.Load()
	sets, bs, err := m.build(ctx)
	if err != nil {
		m.cache = buildCache{}
		return nil, bs, err
	}
	m.cache = buildCache{sets: sets, seq: seq, stats: bs}
	return sets, bs, nil
}

// plan loads the table and assigns versions to the sets that must be pushed. It holds planning
// for that only, so a later snapshot always gets the higher version.
func (m *Manager) plan(ctx context.Context, only []string, req int64) (pushes []push, bs buildStats, wait, compute time.Duration, err error) {
	entered := time.Now()
	if err = lockCtx(ctx, m.planning); err != nil {
		return
	}
	defer func() { <-m.planning }()
	wait = time.Since(entered)
	started := time.Now()
	sets, bs, err := m.cachedBuild(ctx, req)
	compute = time.Since(started)
	if err != nil {
		return
	}
	if len(only) > 0 {
		filtered := make(map[string][]*agentpb.EnvProxy, len(only))
		for _, id := range only {
			if set, ok := sets[id]; ok {
				filtered[id] = set
			}
		}
		sets = filtered
	}
	ids := make([]string, 0, len(sets))
	for id := range sets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	m.sentMu.Lock()
	defer m.sentMu.Unlock()
	for _, id := range ids {
		envs := m.forAgent(id, sets[id])
		h, herr := hashSet(envs, true)
		if herr != nil {
			return nil, bs, wait, compute, herr
		}
		st, ok := m.sent[id]
		if ok && st.hash == h && st.acked {
			continue
		}
		ver := st.version
		if !ok || st.hash != h {
			public, herr := hashSet(envs, false)
			if herr != nil {
				return nil, bs, wait, compute, herr
			}
			ver = m.nextVersion(public)
		}
		m.sent[id] = sentState{hash: h, version: ver}
		pushes = append(pushes, push{node: id, hash: h, msg: &agentpb.ApplyEnvProxies{Version: ver, Envs: envs}})
	}
	return pushes, bs, wait, compute, nil
}

// pushResult is one push's outcome and timing.
type pushResult struct {
	node, version string
	err           error
	waited, took  time.Duration // for the node's turn and fan-out slot; the agent's answer
}

// runPush sends one node's set under its own timeout: it waits for the node's previous push and
// for a fan-out slot, then for the agent. A push that was superseded stays harmless: the agent
// refuses an older version than it applied.
func (m *Manager) runPush(ctx context.Context, p push) pushResult {
	res := pushResult{node: p.node, version: p.msg.GetVersion()}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.PushTimeout)
	defer cancel()
	start := time.Now()
	unlock, err := m.acquireNodeLock(cctx, p.node)
	if err != nil {
		res.err, res.waited = fmt.Errorf("%s: %w", p.node, err), time.Since(start)
		return res
	}
	defer unlock()
	m.sentMu.Lock()
	st, ok := m.sent[p.node]
	m.sentMu.Unlock()
	if ok && st.acked && st.version >= p.msg.GetVersion() {
		res.waited = time.Since(start)
		return res
	}
	select {
	case m.fan <- struct{}{}:
		defer func() { <-m.fan }()
	case <-cctx.Done():
		res.err, res.waited = fmt.Errorf("%s: %w", p.node, cctx.Err()), time.Since(start)
		return res
	}
	res.waited = time.Since(start)
	sent := time.Now()
	res.err = m.pushOne(cctx, p.node, p.msg)
	res.took = time.Since(sent)
	if res.err == nil {
		// Mark acked before releasing the per-node lock so a concurrent push of the same or
		// older version waiting on the lock sees it and skips the duplicate RPC.
		m.sentMu.Lock()
		if cur, ok := m.sent[p.node]; ok && cur.version == res.version {
			cur.acked = true
			m.sent[p.node] = cur
		}
		m.sentMu.Unlock()
	}
	return res
}

// record notes a push's result: an acknowledged set is not sent again, and a slow one is logged.
func (m *Manager) record(r pushResult) {
	if r.err == nil {
		m.sentMu.Lock()
		// A node that reconnected meanwhile was forgotten (NodeConnected): it gets the set again.
		if st, ok := m.sent[r.node]; ok && st.version == r.version {
			st.acked = true
			m.sent[r.node] = st
		}
		m.sentMu.Unlock()
	}
	level := slog.LevelDebug
	if r.waited > m.cfg.SlowRound || r.took > m.cfg.SlowRound {
		level = slog.LevelInfo
	}
	m.cfg.Log.Log(context.Background(), level, "east-west push", "node", r.node, "version", r.version,
		"waited_ms", r.waited.Milliseconds(), "push_ms", r.took.Milliseconds(), "ok", r.err == nil)
}

// enqueue hands a push to the node's worker without waiting for it (see pushWorker).
func (m *Manager) enqueue(ctx context.Context, p push) {
	m.pushMu.Lock()
	w := m.workers[p.node]
	if w == nil {
		w = &pushWorker{}
		m.workers[p.node] = w
	}
	if w.running {
		// The very push already on its way (same version: the plan reuses a version while the
		// set is unchanged and unacknowledged) is not queued again; its failure is retried by a
		// later round. Equal hashes are not enough: a waited push of another set may have
		// been applied since, and this one returns the node to the set in flight, so it is newer.
		// The pending push is always the newest one handed over.
		if w.inflight != p.msg.GetVersion() && (w.pending == nil || w.pending.msg.GetVersion() < p.msg.GetVersion()) {
			w.pending = &p
		}
		m.pushMu.Unlock()
		return
	}
	w.running, w.inflight = true, p.msg.GetVersion()
	m.wg.Add(1)
	m.pushMu.Unlock()
	go func() {
		defer m.wg.Done()
		for {
			r := m.runPush(ctx, p)
			m.record(r)
			if r.err != nil && ctx.Err() == nil {
				m.cfg.Log.Warn("east-west proxies not applied", "node", r.node, "err", r.err)
			}
			m.pushMu.Lock()
			if w.pending == nil || ctx.Err() != nil {
				w.running, w.pending = false, nil
				if m.workers[p.node] == w {
					delete(m.workers, p.node)
				}
				m.pushMu.Unlock()
				return
			}
			p, w.pending = *w.pending, nil
			w.inflight = p.msg.GetVersion()
			m.pushMu.Unlock()
		}
	}()
}

func (m *Manager) sync(ctx context.Context, only []string, wait bool, r round) error {
	req := m.reqSeq.Add(1)
	began := time.Now()
	pushes, bs, planWait, compute, err := m.plan(ctx, only, req)
	if err != nil {
		return err
	}
	var failed []string
	var errs []error
	var slowest time.Duration
	if wait {
		out := make(chan pushResult, len(pushes))
		for _, p := range pushes {
			go func() { out <- m.runPush(ctx, p) }()
		}
		for range pushes {
			res := <-out
			m.record(res)
			slowest = max(slowest, res.waited+res.took)
			if res.err != nil {
				failed = append(failed, res.node)
				errs = append(errs, res.err)
			}
		}
	} else {
		for _, p := range pushes {
			m.enqueue(ctx, p)
		}
	}
	// One line per round: how long the trigger waited, how long the round waited for the
	// previous planner, how long the computation took (and what it loaded), and how many
	// nodes got a new set. Info only when one of the waits is slow, Debug otherwise.
	level := slog.LevelDebug
	if r.queued > m.cfg.SlowRound || planWait > m.cfg.SlowRound || compute > m.cfg.SlowRound || slowest > m.cfg.SlowRound {
		level = slog.LevelInfo
	}
	m.cfg.Log.Log(context.Background(), level, "east-west sync", "kind", r.kind, "queued_ms", r.queued.Milliseconds(),
		"plan_wait_ms", planWait.Milliseconds(), "compute_ms", compute.Milliseconds(), "reused_compute", bs.reused,
		"instances", bs.instances, "environments", bs.environments, "services", bs.services,
		"nodes_pushed", len(pushes), "blocking", wait, "total_ms", time.Since(began).Milliseconds())
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("env proxies not applied by node(s) %v: %w", failed, errors.Join(errs...))
	}
	return nil
}

func (m *Manager) pushOne(ctx context.Context, nodeID string, msg *agentpb.ApplyEnvProxies) error {
	res, err := m.sender.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_EnvProxies{EnvProxies: msg}})
	if err != nil {
		return fmt.Errorf("%s: %w", nodeID, err)
	}
	if !res.GetOk() {
		return fmt.Errorf("%s: %s", nodeID, res.GetError())
	}
	if r := res.GetEnvProxies(); r != nil && !r.GetIsolation() {
		m.cfg.Log.Debug("node runs env proxies without isolation", "node", nodeID, "reason", r.GetIsolationError())
	}
	return nil
}

// nextVersion is monotonic across nodes and restarts (milliseconds, then +1), fixed width so
// agents can compare versions as strings.
func (m *Manager) nextVersion(hash string) string {
	seq := m.now().UnixMilli()
	if seq <= m.seq {
		seq = m.seq + 1
	}
	m.seq = seq
	return fmt.Sprintf("%016d-%s", seq, hash[:12])
}

// hashSet hashes a node's set. withSecrets false leaves the Redis probe passwords out, for the
// version string the agent logs and reports back.
func hashSet(envs []*agentpb.EnvProxy, withSecrets bool) (string, error) {
	h := sha256.New()
	for _, e := range envs {
		if !withSecrets {
			e = withoutProbePasswords(e)
		}
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(e)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%d:", len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func withoutProbePasswords(e *agentpb.EnvProxy) *agentpb.EnvProxy {
	has := slices.ContainsFunc(e.GetServices(), func(s *agentpb.ProxiedService) bool {
		return s.GetRedis().GetProbe() != nil || s.GetRedis().GetExternal() != nil
	})
	if !has {
		return e
	}
	c := proto.Clone(e).(*agentpb.EnvProxy)
	for _, s := range c.GetServices() {
		if p := s.GetRedis().GetProbe(); p != nil {
			p.Password = ""
		}
		if x := s.GetRedis().GetExternal(); x != nil {
			x.KeyPem = nil
		}
	}
	return c
}

// ---------- hooks into the orchestrator (wired in cmd/berth-panel) ----------

// AgentsInner is the orchestrator's agent connection (deploy.Agents).
type AgentsInner interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Subscribe(streamID string) (<-chan *agentpb.LogChunk, func())
	Connected(nodeID string) bool
}

// Agents wraps the orchestrator's agent connection. Before a RunContainer it brings the
// node's proxies up to date (the instance row exists by then), so a new instance can reach a
// database on another node from its first second; after a container stops or is removed it
// triggers a sync, so a drained environment loses its proxy.
type Agents struct {
	Inner AgentsInner
	EW    *Manager
	// Wait bounds the pre-start sync (default 20 s); a slow sync never fails the deployment.
	Wait time.Duration
}

func (a Agents) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	switch cmd.GetCmd().(type) {
	case *agentpb.PanelMessage_Run, *agentpb.PanelMessage_RunJob:
		wait := a.Wait
		if wait == 0 {
			wait = 20 * time.Second
		}
		sctx, cancel := context.WithTimeout(ctx, wait)
		if err := a.EW.SyncNode(sctx, nodeID); err != nil && ctx.Err() == nil {
			a.EW.cfg.Log.Warn("east-west proxies before starting an instance", "node", nodeID, "err", err)
		}
		cancel()
	}
	res, err := a.Inner.Send(ctx, nodeID, cmd)
	switch cmd.GetCmd().(type) {
	case *agentpb.PanelMessage_Stop, *agentpb.PanelMessage_Remove:
		a.EW.Trigger()
	case *agentpb.PanelMessage_Run:
		// The instance has an address now: instance aliases on other nodes can follow it
		// before it is healthy (a starting Evumi instance may already hold the lease).
		if err == nil {
			a.EW.Trigger()
		}
	}
	return res, err
}

// Connected passes the inner layer's answer through (the orchestrator does not wait for a node
// that is away during a delete).
func (a Agents) Connected(nodeID string) bool { return a.Inner.Connected(nodeID) }

func (a Agents) Subscribe(streamID string) (<-chan *agentpb.LogChunk, func()) {
	return a.Inner.Subscribe(streamID)
}

// RouterInner is the route refresher (deploy.Router).
type RouterInner interface {
	RefreshRoutes(ctx context.Context) error
	RefreshNode(ctx context.Context, nodeID string) error
	Converge(ctx context.Context) error
}

// Router triggers a sync after every route refresh: routing weights are what decide which
// instances are backends, and every switch, drain and rollback ends in a refresh.
type Router struct {
	Inner RouterInner
	EW    *Manager
}

// The sync is asked for before the refresh: the table is computed from the stored weights,
// which a refresh does not change, so a service that just went live gets its name pushed to
// the other nodes while its routes are still being rendered.
func (r Router) RefreshRoutes(ctx context.Context) error {
	r.EW.Trigger()
	return r.Inner.RefreshRoutes(ctx)
}

func (r Router) RefreshNode(ctx context.Context, nodeID string) error {
	err := r.Inner.RefreshNode(ctx, nodeID)
	r.EW.Trigger()
	return err
}

func (r Router) Converge(ctx context.Context) error {
	err := r.Inner.Converge(ctx)
	r.EW.Trigger()
	return err
}

// SupportsDBForwarder reports whether the node's agent forwards replicated Redis itself and the
// pushed routes carry probe credentials (Config.Secrets): the orchestrator's condition for
// running a replicated Redis without HAProxy proxies (deploy's forwarder mode).
func (r Router) SupportsDBForwarder(nodeID string) bool {
	fw, ok := r.EW.nodes.(DBForwarderSupport)
	return ok && r.EW.cfg.Secrets != nil && fw.SupportsDBForwarder(nodeID)
}

// SupportsExternalTLS reports whether the node's dataplane serves external TLS ports (and the
// routes carry probe credentials, as for SupportsDBForwarder).
func (r Router) SupportsExternalTLS(nodeID string) bool {
	xt, ok := r.EW.nodes.(ExternalTLSSupport)
	return ok && r.SupportsDBForwarder(nodeID) && xt.SupportsDBForwarderExternalTLS(nodeID)
}

// SupportsDBReadRoutes reports whether the node's agent serves the read-only database routes
// (proxy_read, RedisRoute.read_members): the deploy pass that points the proxies' read entries
// only talks to such nodes.
func (r Router) SupportsDBReadRoutes(nodeID string) bool {
	rr, ok := r.EW.nodes.(ReadRouteSupport)
	return ok && rr.SupportsDBReadRoutes(nodeID)
}

// SupportsDBWriteRoute reports whether the node's agent serves DatabaseControl proxy_route.
func (r Router) SupportsDBWriteRoute(nodeID string) bool {
	wr, ok := r.EW.nodes.(WriteRouteSupport)
	return ok && wr.SupportsDBWriteRoute(nodeID)
}

// DBForwarderStateSource reads a node's connection and forwarder capabilities in one step
// (agentsrv.Registry).
type DBForwarderStateSource interface {
	DBForwarderState(nodeID string) (connected, forwarder, externalTLS bool, offReason string)
}

// noSecretsReason: without a secrets box the routes carry no Redis probe credentials.
const noSecretsReason = "the panel has no secrets box to give the forwarders their Redis probe credentials"

// DBForwarderState is SupportsDBForwarder, SupportsExternalTLS and DBForwarderOffReason read
// together with the node's connection, so the orchestrator can tell a node that is away (its
// capabilities unknown) from a connected agent that says it does not forward. A node source
// without DBForwarderStateSource answers through the separate methods with connected true;
// callers check the connection themselves too.
func (r Router) DBForwarderState(nodeID string) (connected, forwarder, externalTLS bool, offReason string) {
	s, ok := r.EW.nodes.(DBForwarderStateSource)
	if !ok {
		fw := r.SupportsDBForwarder(nodeID)
		why := ""
		if !fw {
			why = r.DBForwarderOffReason(nodeID)
		}
		return true, fw, r.SupportsExternalTLS(nodeID), why
	}
	connected, forwarder, externalTLS, offReason = s.DBForwarderState(nodeID)
	if !connected {
		return false, false, false, ""
	}
	if r.EW.cfg.Secrets == nil {
		if offReason == "" {
			offReason = noSecretsReason
		}
		return true, false, false, offReason
	}
	return true, forwarder, forwarder && externalTLS, offReason
}

// DBForwarderOffReason is why the node's agent does not forward databases itself ("" unknown).
func (r Router) DBForwarderOffReason(nodeID string) string {
	if x, ok := r.EW.nodes.(interface{ DBForwarderOffReason(string) string }); ok {
		if why := x.DBForwarderOffReason(nodeID); why != "" {
			return why
		}
	}
	if r.EW.cfg.Secrets == nil {
		return noSecretsReason
	}
	return ""
}

// DataplaneDown reports whether the node's dataplane does not answer right now.
func (r Router) DataplaneDown(nodeID string) bool {
	d, ok := r.EW.nodes.(DataplaneHealth)
	return ok && d.DataplaneDown(nodeID)
}

// TriggerEastWest asks for a sync soon (debounced), e.g. after a certificate changed.
func (r Router) TriggerEastWest() { r.EW.Trigger() }

// LegacyResolvers passes the node's latest Heartbeat.legacy_resolvers through (known false:
// not reported yet, assume legacy containers).
func (r Router) LegacyResolvers(nodeID string) ([]*agentpb.LegacyResolverEnv, bool) {
	fw, ok := r.EW.nodes.(DBForwarderSupport)
	if !ok {
		return nil, false
	}
	return fw.LegacyResolvers(nodeID)
}

// SyncEastWest brings the sets of nodes up to date now (each must apply its own), so the
// orchestrator can rely on the forwarder routes before it retires a database's proxies.
func (r Router) SyncEastWest(ctx context.Context, nodes []string) error {
	return r.EW.SyncNodes(ctx, nodes)
}
