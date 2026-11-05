package eastwest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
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

// Config tunes the Manager. Zero values get the defaults noted.
type Config struct {
	Debounce    time.Duration // quiet time before a triggered sync (default 250 ms)
	Resync      time.Duration // full sync without a trigger (default 30 s)
	PushTimeout time.Duration // one push to one node; the first one pulls the proxy image (default 2 min)
	// DisconnectGrace is how long a node that dropped its agent stream keeps its backends in
	// the proxies (presence.Clock; default 2 min, the orchestrator's OfflineGrace).
	DisconnectGrace time.Duration
	Log             *slog.Logger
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

	// planning serializes "load the table, assign versions", so a later snapshot always gets
	// the higher version (agents drop older ones). Pushes run outside it, one at a time per
	// node (pushing), so a slow node holds up nobody else. Both are channels so a waiter can
	// give up when its context ends.
	planning chan struct{}
	pushMu   sync.Mutex
	pushing  map[string]chan struct{}
	seq      int64

	sentMu sync.Mutex
	sent   map[string]sentState
	warned map[string]bool // nodes warned about an agent without extra ports (under sentMu)
	// warnedInstance: nodes warned about an agent without instance proxies (under sentMu).
	warnedInstance map[string]bool
}

type sentState struct {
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
// rolled back to an older binary), so its proxies are what it can serve, and warns once that D2
// members there cannot replicate across nodes. Called with sentMu held.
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
		m.cfg.Log.Warn("the node's agent does not forward extra ports: D2 members there cannot replicate across nodes until it is upgraded", "node", nodeID)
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
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	m := &Manager{store: st, sender: sender, nodes: nodes, cfg: cfg, now: time.Now,
		trigger: make(chan struct{}, 1), planning: make(chan struct{}, 1), pushing: map[string]chan struct{}{},
		sent: map[string]sentState{}}
	m.clock = presence.Clock{Now: func() time.Time { return m.now() }, Grace: cfg.DisconnectGrace}
	return m
}

// Trigger asks for a sync soon (debounced). It never blocks.
func (m *Manager) Trigger() {
	select {
	case m.trigger <- struct{}{}:
	default:
	}
}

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
	m.sentMu.Unlock()
	m.Trigger()
}

// Run syncs on triggers and every Resync until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	t := time.NewTicker(m.cfg.Resync)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-m.trigger:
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
		}
		if err := m.Sync(ctx); err != nil && ctx.Err() == nil {
			m.cfg.Log.Warn("east-west proxies not applied everywhere", "err", err)
		}
	}
}

// Build loads the live route table and computes every connected node's set.
func (m *Manager) Build(ctx context.Context) (map[string][]*agentpb.EnvProxy, error) {
	insts, err := m.store.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, fmt.Errorf("load instances: %w", err)
	}
	allNodes, err := m.store.System().ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("load nodes: %w", err)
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
				return nil, fmt.Errorf("load environment %s: %w", i.EnvironmentID, err)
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
			return nil, fmt.Errorf("load service %s: %w", i.ServiceID, err)
		}
		services[sv.ID] = *sv
	}
	nodes := m.nodes.ConnectedNodes()
	sort.Strings(nodes)
	return Compute(Input{Instances: insts, Services: services, Environments: environments, Nodes: nodes}), nil
}

// Sync pushes every connected node's set where it changed. It returns an error naming the
// nodes that did not apply theirs; they are retried at the next sync.
func (m *Manager) Sync(ctx context.Context) error { return m.sync(ctx, "") }

// SyncNode brings one node up to date (before an instance starts there).
func (m *Manager) SyncNode(ctx context.Context, nodeID string) error { return m.sync(ctx, nodeID) }

func lockCtx(ctx context.Context, ch chan struct{}) error {
	select {
	case ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) nodeLock(id string) chan struct{} {
	m.pushMu.Lock()
	defer m.pushMu.Unlock()
	ch := m.pushing[id]
	if ch == nil {
		ch = make(chan struct{}, 1)
		m.pushing[id] = ch
	}
	return ch
}

func (m *Manager) sync(ctx context.Context, only string) error {
	if err := lockCtx(ctx, m.planning); err != nil {
		return err
	}
	sets, err := m.Build(ctx)
	if err != nil {
		<-m.planning
		return err
	}
	if only != "" {
		if set, ok := sets[only]; ok {
			sets = map[string][]*agentpb.EnvProxy{only: set}
		} else {
			sets = nil
		}
	}
	type push struct {
		node string
		msg  *agentpb.ApplyEnvProxies
		hash string
	}
	var pushes []push
	ids := make([]string, 0, len(sets))
	for id := range sets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	m.sentMu.Lock()
	for _, id := range ids {
		envs := m.forAgent(id, sets[id])
		h, err := hashSet(envs)
		if err != nil {
			m.sentMu.Unlock()
			<-m.planning
			return err
		}
		st, ok := m.sent[id]
		if ok && st.hash == h && st.acked {
			continue
		}
		ver := st.version
		if !ok || st.hash != h {
			ver = m.nextVersion(h)
		}
		m.sent[id] = sentState{hash: h, version: ver}
		pushes = append(pushes, push{node: id, hash: h, msg: &agentpb.ApplyEnvProxies{Version: ver, Envs: envs}})
	}
	m.sentMu.Unlock()
	<-m.planning
	type res struct {
		node, version string
		err           error
	}
	out := make(chan res, len(pushes))
	for _, p := range pushes {
		go func(p push) {
			cctx, cancel := context.WithTimeout(ctx, m.cfg.PushTimeout)
			defer cancel()
			lock := m.nodeLock(p.node)
			if err := lockCtx(cctx, lock); err != nil {
				out <- res{p.node, p.msg.GetVersion(), fmt.Errorf("%s: %w", p.node, err)}
				return
			}
			err := m.pushOne(cctx, p.node, p.msg)
			<-lock
			out <- res{p.node, p.msg.GetVersion(), err}
		}(p)
	}
	var failed []string
	var errs []error
	for range pushes {
		r := <-out
		if r.err != nil {
			failed = append(failed, r.node)
			errs = append(errs, r.err)
			continue
		}
		m.sentMu.Lock()
		// A node that reconnected meanwhile was forgotten (NodeConnected): it gets the set again.
		if st, ok := m.sent[r.node]; ok && st.version == r.version {
			st.acked = true
			m.sent[r.node] = st
		}
		m.sentMu.Unlock()
	}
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

func hashSet(envs []*agentpb.EnvProxy) (string, error) {
	h := sha256.New()
	for _, e := range envs {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(e)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%d:", len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ---------- hooks into the orchestrator (wired in cmd/berth-panel) ----------

// AgentsInner is the orchestrator's agent connection (deploy.Agents).
type AgentsInner interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Subscribe(streamID string) (<-chan *agentpb.LogChunk, func())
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
// that is away during a delete); an inner layer that cannot tell counts as connected.
func (a Agents) Connected(nodeID string) bool {
	if c, ok := a.Inner.(interface{ Connected(string) bool }); ok {
		return c.Connected(nodeID)
	}
	return true
}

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

func (r Router) RefreshRoutes(ctx context.Context) error {
	err := r.Inner.RefreshRoutes(ctx)
	r.EW.Trigger()
	return err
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
