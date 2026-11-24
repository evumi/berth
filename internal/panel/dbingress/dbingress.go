// Package dbingress is the panel side of database external ingress in multi-ingress mode
// (docs/ARCHITECTURE.md §14 "Multi-ingress"): it computes, for every authorized ingress node, the
// TLS listeners it must serve for the databases that selected it, pushes them (ApplyDBIngress),
// follows what the nodes report and answers which nodes are confirmed serving, so DNS publishes
// only those.
//
// Nothing here changes a database's members, volumes or container: an ingress listener forwards
// over the private network to the database's PgBouncer proxy instances (PostgreSQL) or to the
// Redis members the agent probes for the master (Redis), exactly the backends internal clients
// already use.
package dbingress

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

// Observation is what the panel knows of a node's agent (agentsrv.Registry).
type Observation struct {
	Connected bool
	Capable   bool   // Hello.db_ingress
	ConnID    uint64 // the connection the status came from
	Status    *agentpb.DBIngressStatus
	At        time.Time // when Status arrived (zero: none yet)
}

// Nodes is the panel's view of the agents.
type Nodes interface {
	Observe(nodeID string) Observation
	// Record stores the status an ApplyDBIngress result carried, if the node is still on connID.
	Record(nodeID string, connID uint64, st *agentpb.DBIngressStatus)
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// RedisRoutes computes the forwarder route of a replicated Redis for a node (eastwest.Manager).
type RedisRoutes interface {
	IngressRedisRoute(ctx context.Context, sv *core.Service, envID string, insts []core.Instance, node string) *agentpb.RedisRoute
}

// Config tunes the Manager; zero values take the defaults noted.
type Config struct {
	Resync      time.Duration // 30 s
	Debounce    time.Duration // 250 ms
	PushTimeout time.Duration // 30 s
	// FreshFor is how old a node's report may be to count (the heartbeat is 10 s): 90 s.
	FreshFor time.Duration
	// MinServing is how long a listener must have passed its end-to-end checks before DNS
	// publishes the node, so a flapping listener is not advertised: 20 s.
	MinServing time.Duration
	// DrainFor is how long a listener that was deselected (not revoked) keeps serving after DNS
	// stopped publishing the node, so clients that resolved it earlier are not cut: 3 min.
	DrainFor time.Duration
	// ReadyChanged is called after a sync that found any service's ready nodes changed, so DNS
	// (certs.Manager.DomainsChanged) follows a failed or recovered ingress node at once instead
	// of at its own interval (10 min). Nil: nothing is called.
	ReadyChanged func()
	Log          *slog.Logger
	Now          func() time.Time
}

func (c *Config) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&c.Resync, 30*time.Second)
	set(&c.Debounce, 250*time.Millisecond)
	set(&c.PushTimeout, 30*time.Second)
	set(&c.FreshFor, 90*time.Second)
	set(&c.MinServing, 20*time.Second)
	set(&c.DrainFor, 3*time.Minute)
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// Node states reported by States besides the agent's own (serving, listening, withheld, closed).
const (
	StatePending     = "pending"     // nothing reported yet or the report is stale
	StateUnavailable = "unavailable" // the node cannot serve it: see Reason
)

// Reasons of StateUnavailable (fixed codes, no values).
const (
	ReasonNodeMissing    = "node_missing"
	ReasonNotAuthorized  = "node_not_authorized"
	ReasonAgentOffline   = "agent_offline"
	ReasonAgentTooOld    = "agent_too_old"
	ReasonNodeOffline    = "node_offline"
	ReasonNoBackend      = "no_backend"
	ReasonNotConfigured  = "not_configured"
	ReasonCertificate    = "certificate_unavailable"
	ReasonUnsupportedDB  = "unsupported_database"
	ReasonNoProduction   = "no_production_environment"
	ReasonPortNotAssured = "no_port"
	ReasonDatabaseNode   = "database_node" // the database runs here: its own port is published here
)

// NodeState is one ingress node of a database.
type NodeState struct {
	NodeID       string
	State        string
	Reason       string
	CheckedAt    time.Time
	ServingSince time.Time
	// Ready: confirmed serving by a fresh, current report that has passed MinServing. Only
	// ready nodes are published in DNS.
	Ready bool
}

// Manager keeps every ingress node's listener set current.
type Manager struct {
	st    store.Store
	nodes Nodes
	redis RedisRoutes
	box   dbexternal.KeyBox
	cfg   Config

	trigger chan struct{}

	mu    sync.Mutex
	seq   int64
	sent  map[string]*sentSet // node -> last set sent
	last  map[string]map[string]lastListener
	drain map[string]time.Time // node|service -> drain end
	snap  map[string]*svcSnap  // service -> what was computed last
	// pushing serializes a node's pushes.
	pushMu sync.Mutex
	// ready is each service's ready nodes at the last sync (noticeReady).
	ready map[string]string
}

type sentSet struct {
	hash    string
	version string
	connID  uint64
	acked   bool
	n       int // listeners in it
}

type lastListener struct {
	org string
	l   *agentpb.DBIngressListener
}

// svcSnap is one service's last computed state, for DNS and the API.
type svcSnap struct {
	org   string
	port  int
	nodes []string // eligible ingress nodes in preference order
	why   map[string]string
}

// New builds a Manager. box opens the database's TLS key; redis computes Redis routes.
func New(st store.Store, nodes Nodes, redis RedisRoutes, box dbexternal.KeyBox, cfg Config) *Manager {
	cfg.defaults()
	return &Manager{st: st, nodes: nodes, redis: redis, box: box, cfg: cfg, trigger: make(chan struct{}, 1),
		sent: map[string]*sentSet{}, last: map[string]map[string]lastListener{}, drain: map[string]time.Time{}, snap: map[string]*svcSnap{}}
}

// Trigger asks for a sync soon (debounced): an API change, a node change, a certificate renewal.
func (m *Manager) Trigger() {
	select {
	case m.trigger <- struct{}{}:
	default:
	}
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
			m.cfg.Log.Warn("database ingress not applied everywhere", "err", err)
		}
	}
}

func (m *Manager) nextVersion() string {
	n := m.cfg.Now().UnixNano()
	if n <= m.seq {
		n = m.seq + 1
	}
	m.seq = n
	return fmt.Sprintf("%d", n)
}

type plan struct {
	set  map[string][]*agentpb.DBIngressListener // node -> listeners (draining ones included)
	snap map[string]*svcSnap
}

// Sync computes every node's set and pushes the ones that changed, were not acknowledged, or are
// not what the node reports (a restarted agent). It returns an error naming nodes that did not
// apply theirs; they are retried at the next sync.
func (m *Manager) Sync(ctx context.Context) error {
	defer m.noticeReady()
	p, err := m.build(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.snap = p.snap
	consider := map[string]bool{}
	for n := range p.set {
		consider[n] = true
	}
	for n, s := range m.sent {
		if s.n > 0 {
			consider[n] = true
		}
	}
	m.mu.Unlock()
	nodeIDs := make([]string, 0, len(consider))
	for n := range consider {
		nodeIDs = append(nodeIDs, n)
	}
	// Also nodes that report listeners nobody wants any more (the panel restarted).
	if all, err := m.st.System().ListNodes(ctx); err == nil {
		for _, n := range all {
			if consider[n.ID] {
				continue
			}
			if o := m.nodes.Observe(n.ID); o.Connected && o.Capable && o.Status != nil && len(o.Status.GetListeners()) > 0 {
				nodeIDs = append(nodeIDs, n.ID)
			}
		}
	}
	sort.Strings(nodeIDs)
	var errs []error
	for _, n := range nodeIDs {
		if err := m.push(ctx, n, p.set[n]); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

func setHash(ls []*agentpb.DBIngressListener) string {
	h := sha256.New()
	cp := slices.Clone(ls)
	sort.Slice(cp, func(i, j int) bool { return cp[i].GetId() < cp[j].GetId() })
	for _, l := range cp {
		b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(l)
		_, _ = fmt.Fprintf(h, "%d:", len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (m *Manager) push(ctx context.Context, node string, ls []*agentpb.DBIngressListener) error {
	obs := m.nodes.Observe(node)
	if !obs.Connected || !obs.Capable {
		return nil // nothing can be told; a node that comes back is brought up to date then
	}
	hash := setHash(ls)
	m.mu.Lock()
	st := m.sent[node]
	// The agent reports the version it applied: a restarted agent lost the keys of its set, and
	// one on a new connection has to be told again whatever it says.
	current := st != nil && st.hash == hash && st.acked && st.connID == obs.ConnID &&
		(obs.Status == nil || obs.Status.GetVersion() == st.version)
	if current {
		m.mu.Unlock()
		return nil
	}
	if st == nil && len(ls) == 0 && (obs.Status == nil || len(obs.Status.GetListeners()) == 0) {
		m.mu.Unlock()
		return nil
	}
	ver := ""
	if st != nil && st.hash == hash && st.connID == obs.ConnID {
		ver = st.version // the same set again: same version
	} else {
		ver = m.nextVersion()
	}
	m.sent[node] = &sentSet{hash: hash, version: ver, connID: obs.ConnID, n: len(ls)}
	m.mu.Unlock()

	m.pushMu.Lock()
	defer m.pushMu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, m.cfg.PushTimeout)
	defer cancel()
	res, err := m.nodes.Send(cctx, node, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DbIngress{DbIngress: &agentpb.ApplyDBIngress{Version: ver, Listeners: ls}}})
	if res != nil && res.GetDbIngress() != nil {
		m.nodes.Record(node, obs.ConnID, res.GetDbIngress())
	}
	if err != nil {
		return err
	}
	if !res.GetOk() {
		return errors.New(res.GetError())
	}
	m.mu.Lock()
	if cur := m.sent[node]; cur != nil && cur.version == ver {
		cur.acked = true
	}
	m.mu.Unlock()
	return nil
}

// eligible says whether node can serve ingress now, and why not (a fixed code).
func (m *Manager) eligible(ctx context.Context, nodeID string, cache map[string]*core.Node) (bool, string) {
	n, ok := cache[nodeID]
	if !ok {
		var err error
		n, err = m.st.System().Node(ctx, nodeID)
		if err != nil {
			n = nil
		}
		cache[nodeID] = n
	}
	switch {
	case n == nil:
		return false, ReasonNodeMissing
	case !n.DatabaseIngress:
		return false, ReasonNotAuthorized
	case n.OfflineState != core.NodeInService:
		return false, ReasonNodeOffline
	}
	obs := m.nodes.Observe(nodeID)
	switch {
	case !obs.Connected:
		return false, ReasonAgentOffline
	case !obs.Capable:
		return false, ReasonAgentTooOld
	}
	return true, ""
}

// build computes every node's listeners from the store.
func (m *Manager) build(ctx context.Context) (*plan, error) {
	targets, err := m.st.System().ExternalIngressTargets(ctx)
	if err != nil {
		return nil, err
	}
	p := &plan{set: map[string][]*agentpb.DBIngressListener{}, snap: map[string]*svcSnap{}}
	var insts []core.Instance
	if len(targets) > 0 {
		if insts, err = m.st.System().AllLiveInstances(ctx); err != nil {
			return nil, err
		}
	}
	cache := map[string]*core.Node{}
	byService := map[string][]store.ExternalIngress{}
	var order []string
	for _, t := range targets {
		if _, ok := byService[t.ServiceID]; !ok {
			order = append(order, t.ServiceID)
		}
		byService[t.ServiceID] = append(byService[t.ServiceID], t)
	}
	desired := map[string]map[string]bool{} // node -> service -> wanted now
	for _, svcID := range order {
		ts := byService[svcID]
		sn := &svcSnap{org: ts[0].OrgID, why: map[string]string{}}
		p.snap[svcID] = sn
		common, why := m.common(ctx, ts[0].OrgID, svcID, insts)
		for _, t := range ts {
			if common == nil {
				sn.why[t.NodeID] = why
				continue
			}
			sn.port = common.port
			// The list may still hold the node the database has since moved to (evacuation,
			// redeploy): a listener there would fight the database's own published port.
			if t.NodeID == common.nodeID {
				sn.why[t.NodeID] = ReasonDatabaseNode
				continue
			}
			if ok, why := m.eligible(ctx, t.NodeID, cache); !ok {
				sn.why[t.NodeID] = why
				continue
			}
			l := common.listener(ctx, m, t.NodeID, cache)
			sn.nodes = append(sn.nodes, t.NodeID)
			p.set[t.NodeID] = append(p.set[t.NodeID], l)
			if desired[t.NodeID] == nil {
				desired[t.NodeID] = map[string]bool{}
			}
			desired[t.NodeID][svcID] = true
			if l.GetClosed() {
				sn.why[t.NodeID] = ReasonNoBackend
			}
		}
	}
	m.drainLocked(ctx, p, desired, cache)
	return p, nil
}

// drainLocked keeps the listeners of (node, service) pairs that were served and are no longer
// wanted: deselected ones drain for DrainFor (DNS already stopped publishing them: they are not in
// the service's snapshot), revoked ones (access disabled, node no longer authorized) are dropped
// at once, which closes them on the node (fail closed).
func (m *Manager) drainLocked(ctx context.Context, p *plan, desired map[string]map[string]bool, cache map[string]*core.Node) {
	now := m.cfg.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	next := map[string]map[string]lastListener{}
	for node, ls := range p.set {
		for _, l := range ls {
			if next[node] == nil {
				next[node] = map[string]lastListener{}
			}
			next[node][l.GetId()] = lastListener{org: m.orgOf(p, l.GetId()), l: l}
		}
	}
	for node, prev := range m.last {
		for svcID, e := range prev {
			if desired[node][svcID] {
				delete(m.drain, node+"|"+svcID)
				continue
			}
			key := node + "|" + svcID
			// Revocation is re-checked on every pass: a drain that began as a deselection ends at
			// once when the access is then disabled.
			if !m.canDrain(ctx, e.org, svcID, node, e.l, cache) {
				delete(m.drain, key)
				continue
			}
			until, draining := m.drain[key]
			if !draining {
				until = now.Add(m.cfg.DrainFor)
				m.drain[key] = until
			}
			if !now.Before(until) {
				delete(m.drain, key)
				continue
			}
			p.set[node] = append(p.set[node], e.l)
			if next[node] == nil {
				next[node] = map[string]lastListener{}
			}
			next[node][svcID] = e
		}
	}
	for k := range m.drain {
		node, svcID, _ := cutKey(k)
		if _, ok := next[node][svcID]; !ok {
			delete(m.drain, k)
		}
	}
	m.last = next
}

// DrainingPorts are the ports of listeners on node that were deselected and are still being
// served until their drain ends, other than exceptServiceID's. The port assignment treats them
// as taken: the listener still holds the port though its row is gone.
func (m *Manager) DrainingPorts(node, exceptServiceID string) []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []int
	for k := range m.drain {
		n, svcID, _ := cutKey(k)
		if n != node || svcID == exceptServiceID {
			continue
		}
		if e, ok := m.last[n][svcID]; ok {
			out = append(out, int(e.l.GetPort()))
		}
	}
	return out
}

func cutKey(k string) (string, string, bool) {
	for i := range len(k) {
		if k[i] == '|' {
			return k[:i], k[i+1:], true
		}
	}
	return k, "", false
}

func (m *Manager) orgOf(p *plan, svcID string) string {
	if s := p.snap[svcID]; s != nil {
		return s.org
	}
	return ""
}

// canDrain: the access is still enabled, the node still authorized and the listener's port and
// allowlist still the saved ones (a pure deselection or mode switch); anything else is a
// revocation. A draining listener is never rebuilt, so a tightened allowlist closes it rather
// than leave it admitting sources the owner has since excluded.
func (m *Manager) canDrain(ctx context.Context, org, svcID, node string, l *agentpb.DBIngressListener, cache map[string]*core.Node) bool {
	if org == "" {
		return false
	}
	a, err := m.st.Org(org).ExternalAccess(ctx, svcID)
	if err != nil || !a.Enabled || a.NodeID == node {
		// A database that moved onto this node publishes the port itself: close at once.
		return false
	}
	if int(l.GetPort()) != a.Port || !sameSet(l.GetAllowCidrs(), a.AllowCIDRs) {
		return false
	}
	n, ok := cache[node]
	if !ok {
		n, _ = m.st.System().Node(ctx, node)
		cache[node] = n
	}
	return n != nil && n.DatabaseIngress
}

// svcCommon is what every node of one service shares.
type svcCommon struct {
	org      string
	svc      *core.Service
	envID    string
	port     int
	kind     string
	host     string
	certPEM  []byte
	keyPEM   []byte
	cidrs    []string
	nodeID   string   // where the database runs: never its ingress
	backends []string // postgres
	// backendNode is the node of each backend address, for the region preference.
	backendNode map[string]string
	insts       []core.Instance
}

// common loads one service's settings through its org's store (rule 2) and validates them. nil
// and a reason when the service cannot be served as an ingress right now.
func (m *Manager) common(ctx context.Context, org, svcID string, all []core.Instance) (*svcCommon, string) {
	osx := m.st.Org(org)
	a, err := osx.ExternalAccess(ctx, svcID)
	if err != nil || !a.Enabled || !a.MultiIngress {
		return nil, ReasonNotConfigured
	}
	svc, err := osx.Service(ctx, svcID)
	if err != nil {
		return nil, ReasonNotConfigured
	}
	kind := svc.Source.DatabaseKind
	if !dbexternal.TLSSupported(svc) || (kind != "postgres" && kind != "redis") {
		return nil, ReasonUnsupportedDB
	}
	if a.Port <= 0 {
		return nil, ReasonPortNotAssured
	}
	if a.TLSIssuer != "platform" || a.TLSCertPEM == "" || len(a.TLSHosts) == 0 {
		return nil, ReasonCertificate
	}
	key, err := dbexternal.OpenKey(m.box, org, a)
	if err != nil {
		m.cfg.Log.Warn("database ingress: could not open the TLS key", "service", svcID)
		return nil, ReasonCertificate
	}
	envs, err := osx.Environments(ctx, svc.ProjectID)
	if err != nil {
		return nil, ReasonNoProduction
	}
	var envID string
	for _, e := range envs {
		if e.Kind == core.EnvProduction {
			envID = e.ID
		}
	}
	if envID == "" {
		return nil, ReasonNoProduction
	}
	c := &svcCommon{org: org, svc: svc, envID: envID, port: a.Port, kind: kind, host: a.TLSHosts[0], certPEM: []byte(a.TLSCertPEM), keyPEM: key,
		cidrs: slices.Clone(a.AllowCIDRs), nodeID: a.NodeID}
	for _, i := range all {
		if i.ServiceID == svcID && i.OrgID == org && i.EnvironmentID == envID {
			c.insts = append(c.insts, i)
		}
	}
	if kind == "postgres" {
		c.backends = proxyBackends(c.insts)
		c.backendNode = map[string]string{}
		for _, i := range c.insts {
			// Keyed as proxyBackends writes the addresses, so a spelling of one (upper-case
			// IPv6, zeros) still finds its node.
			key := i.BackendAddr
			if ap, err := netip.ParseAddrPort(key); err == nil {
				key = ap.String()
			}
			c.backendNode[key] = i.NodeID
		}
	}
	return c, ""
}

// proxyBackends are the PgBouncer proxy instances clients are balanced over: healthy, routed,
// with an address another node can dial.
func proxyBackends(insts []core.Instance) []string {
	var out []string
	for _, i := range insts {
		if i.Member != databases.ProxyMember || i.State != core.InstanceHealthy || i.Weight <= 0 {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Addr().IsLoopback() || ap.Addr().IsUnspecified() {
			continue
		}
		if s := ap.String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// listener is the listener node serves: closed (the port stays reserved and drops every source)
// while there is nothing to forward to.
func (c *svcCommon) listener(ctx context.Context, m *Manager, node string, cache map[string]*core.Node) *agentpb.DBIngressListener {
	l := &agentpb.DBIngressListener{Id: c.svc.ID, Kind: c.kind, Port: int32(c.port), AllowCidrs: slices.Clone(c.cidrs),
		CertPem: slices.Clone(c.certPEM), KeyPem: slices.Clone(c.keyPEM), Host: c.host}
	switch c.kind {
	case "postgres":
		l.Backends = slices.Clone(c.backends)
		l.NearBackends = c.nearBackends(ctx, m, node, cache)
		// No proxy to reach: the listener is closed, not open to a dead end (and not removed, so
		// its port stays reserved and its rules drop every source).
		l.Closed = len(l.Backends) == 0
	case "redis":
		l.Redis = m.redis.IngressRedisRoute(ctx, c.svc, c.envID, c.insts, node)
		l.Closed = l.Redis == nil
	}
	return l
}

// nearBackends are the proxies in the region of the ingress node: the agent dials them first
// (a client that lands on a Tokyo ingress is served by a Tokyo proxy while one is up) and the
// others only when every one of them failed. Nothing is listed when no proxy or all of them are
// in the region (no preference to express), or the ingress node has no region.
func (c *svcCommon) nearBackends(ctx context.Context, m *Manager, node string, cache map[string]*core.Node) []string {
	region := m.nodeRegion(ctx, node, cache)
	if region == "" {
		return nil
	}
	var near []string
	for _, b := range c.backends {
		if m.nodeRegion(ctx, c.backendNode[b], cache) == region {
			near = append(near, b)
		}
	}
	if len(near) == len(c.backends) {
		return nil
	}
	return near
}

// nodeRegion is a node's region ("": none, or the node is unknown).
func (m *Manager) nodeRegion(ctx context.Context, id string, cache map[string]*core.Node) string {
	n, ok := cache[id]
	if !ok {
		var err error
		if n, err = m.st.System().Node(ctx, id); err != nil {
			n = nil
		}
		cache[id] = n
	}
	if n == nil {
		return ""
	}
	return n.Region
}

// ---------- what DNS and the API read ----------

// States reports the state of each of the service's ingress nodes now, in preference order.
func (m *Manager) States(serviceID string) []NodeState {
	m.mu.Lock()
	sn := m.snap[serviceID]
	m.mu.Unlock()
	if sn == nil {
		return nil
	}
	var out []NodeState
	seen := map[string]bool{}
	for _, n := range sn.nodes {
		seen[n] = true
		out = append(out, m.state(serviceID, n, sn))
	}
	for n, why := range sn.why {
		if !seen[n] {
			out = append(out, NodeState{NodeID: n, State: StateUnavailable, Reason: why})
		}
	}
	return out
}

func (m *Manager) state(serviceID, node string, sn *svcSnap) NodeState {
	ns := NodeState{NodeID: node, State: StatePending}
	obs := m.nodes.Observe(node)
	m.mu.Lock()
	sent := m.sent[node]
	m.mu.Unlock()
	if !obs.Connected || obs.Status == nil || sent == nil || obs.Status.GetVersion() != sent.version ||
		obs.ConnID != sent.connID || m.cfg.Now().Sub(obs.At) > m.cfg.FreshFor {
		return ns
	}
	for _, l := range obs.Status.GetListeners() {
		if l.GetId() != serviceID {
			continue
		}
		ns.State, ns.Reason = l.GetState(), l.GetReason()
		if l.GetCheckedUnix() > 0 {
			ns.CheckedAt = time.Unix(l.GetCheckedUnix(), 0)
		}
		if l.GetServingSinceUnix() > 0 {
			ns.ServingSince = time.Unix(l.GetServingSinceUnix(), 0)
		}
		ns.Ready = l.GetState() == "serving" && int(l.GetPort()) == sn.port &&
			m.cfg.Now().Sub(ns.ServingSince) >= m.cfg.MinServing
	}
	if ns.Reason == "" {
		ns.Reason = sn.why[node] // e.g. closed because there is no backend
	}
	return ns
}

// ReadyNodes lists the service's ingress nodes confirmed serving (a fresh report of the set last
// sent, the listener open and its end-to-end check passing for MinServing), in the owner's order.
// DNS publishes only these.
func (m *Manager) ReadyNodes(serviceID string) []string {
	var out []string
	for _, s := range m.States(serviceID) {
		if s.Ready {
			out = append(out, s.NodeID)
		}
	}
	return out
}

// noticeReady calls Config.ReadyChanged when any service's ready nodes differ from the last
// sync. Readiness moves with the agents' reports (and MinServing), not only with what a sync
// pushes, so it is compared on every sync, at least every Resync.
func (m *Manager) noticeReady() {
	if m.cfg.ReadyChanged == nil {
		return
	}
	m.mu.Lock()
	ids := make([]string, 0, len(m.snap))
	for id := range m.snap {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	now := make(map[string]string, len(ids))
	for _, id := range ids {
		now[id] = strings.Join(m.ReadyNodes(id), ",")
	}
	m.mu.Lock()
	changed := !maps.Equal(now, m.ready)
	m.ready = now
	m.mu.Unlock()
	if changed {
		m.cfg.ReadyChanged()
	}
}

// sameSet reports whether a and b hold the same strings, in any order.
func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}
