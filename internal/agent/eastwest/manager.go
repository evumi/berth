package eastwest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// Docker is what the manager needs from the container engine (dockerAPI in production).
type Docker interface {
	ImagePresent(ctx context.Context, image string) (bool, error)
	PullImage(ctx context.Context, image string) error
	// Networks lists bridge networks named berth-*.
	Networks(ctx context.Context) ([]NetInfo, error)
	// ListProxies lists containers labelled berth.system=envproxy, running or not.
	ListProxies(ctx context.Context) ([]ProxyContainer, error)
	// CreateProxy creates the container, copies cfg in and starts it; it returns the id.
	CreateProxy(ctx context.Context, spec ProxySpec) (string, error)
	// CopyConfig replaces the config file of a proxy container (running or not).
	CopyConfig(ctx context.Context, id string, cfg []byte) error
	// Reload makes a running HAProxy load its config again (SIGUSR2 to the master; existing
	// connections stay on the old workers until they close).
	Reload(ctx context.Context, id string) error
	Start(ctx context.Context, id string) error
	Rename(ctx context.Context, id, name string) error
	Remove(ctx context.Context, id string) error
}

// NetInfo is one berth-* (or sandbox bsx-*) bridge network.
type NetInfo struct {
	Name   string
	Bridge string // Linux interface
	IPv6   bool
	// Sandbox marks berth-sandbox / berth-sbx-* networks; they are included only for IPv6
	// isolation status checks and never receive tenant gateways or BERTH-ISO-* rules.
	Sandbox bool
	// Gateways of an environment network, where the agent serves project config (empty for
	// other berth-* networks, e.g. buildkitd's).
	Gateways []netip.Addr
}

// ProxyContainer is an existing proxy container.
type ProxyContainer struct {
	ID      string
	Name    string
	Labels  map[string]string
	Running bool
	IPs     map[string]netip.Addr // network name -> IPv4 address
}

// ProxySpec is a proxy container to create.
type ProxySpec struct {
	Name    string
	Image   string
	Network string
	Aliases []string
	Labels  map[string]string
	Config  []byte
}

// Config wires a Manager.
type Config struct {
	Docker Docker
	// Isolator programs iptables; nil disables isolation (IsolationOff says why).
	Isolator     *Isolator
	IsolationOff string
	// StateFile keeps the last applied request so a restarted agent restores proxies and their
	// allowlist before the panel pushes again.
	StateFile string
	Image     string // default DefaultImage
	// HostAddrs lists this host's own addresses (default: every interface address).
	HostAddrs  func() ([]netip.Addr, error)
	MeshRanges []netip.Prefix // default DefaultMeshRanges
	// BackendRanges are dropped for user containers (LAN backend addresses of off-mesh nodes).
	BackendRanges []netip.Prefix
	// Partial, when set, is why the rules are incomplete (e.g. the backend range is unknown):
	// the node then reports isolation as not enforced, with this reason, even after an apply.
	Partial string
	// ExtraLabels go on every proxy container (tests: berth.test=1).
	ExtraLabels map[string]string
	// External lists containers with database external ports (DockerAPI); nil: none.
	External ExternalSource
	// ExternalStateFile keeps allowlists set by SetExternalAllowlist across restarts.
	ExternalStateFile string
	// ExternalOff is why external port allowlists are not enforced without an Isolator
	// (default IsolationOff).
	ExternalOff string
	// IngressProbeAddr is the address an ingress listener's end-to-end check dials (tests); nil:
	// the listener's port on loopback, which the allowlist leaves alone.
	IngressProbeAddr func(*agentpb.DBIngressListener) string
	// ConfigPort is the agent's config listener port (internal/agent/configsrv): a container may
	// open TCP connections to its own bridge's gateway on it and on nothing else of the host.
	// 0: no exception.
	ConfigPort int
	// KVPort is the project KV proxy's port on the same gateways (0: none).
	KVPort int
	// KVReadPort is the KV read endpoint's port on the same gateways (0: none).
	KVReadPort int
	// OtelGRPCPort is the optional OTLP/gRPC bridge listener port on the same gateways (0: none).
	OtelGRPCPort int
	// GatewayPorts lists the shared preview database gateway ports per network
	// (configsrv.Server.DatabasePorts); nil: none. SetGatewayPorts sets it after New.
	GatewayPorts func() map[string][]int
	// ReplaceGrace is how long a proxy replaced by one with other aliases keeps running, so
	// clients holding its address in a DNS cache still reach their backends (default
	// DefaultReplaceGrace; negative: removed at once).
	ReplaceGrace time.Duration
	Log          *slog.Logger
	// Forward runs the agent forwarder (forwarder.go); nil: HAProxy envproxies for every
	// listed environment, as before the forwarder (the rollback).
	Forward *Forward
	// Ingress serves database external ingress listeners (ingress.go) on a node without the
	// forwarder: the dataplane's external TLS routes only, no virtual IPs and no DNS (a Podman
	// node whose forwarder is off). Ignored with Forward set.
	Ingress RouteApplier
	// PublicTCP serves L4 passthrough public TCP listeners (public_tcp.go) on a node without
	// the forwarder. Ignored with Forward set.
	PublicTCP RouteApplier
	// Containers lists Berth's containers for the forwarder (legacy containers, local
	// backends); nil with Forward: every environment counts as legacy.
	Containers ContainerSource
}

// DefaultReplaceGrace outlasts the DNS hold of the database proxies (2 s) and of most clients.
const DefaultReplaceGrace = 15 * time.Second

// Manager applies ApplyEnvProxies and keeps proxies and isolation rules in place. It is safe
// for concurrent use; applies are serialized.
type Manager struct {
	cfg Config

	mu      sync.Mutex
	version string
	req     *agentpb.ApplyEnvProxies
	written map[string]string // container id -> config hash last copied in
	served  map[string]Proxy  // container id -> the proxy its config was written for
	// retiring are replaced proxies still running out ReplaceGrace, by container id.
	retiring map[string]retiring
	now      func() time.Time
	after    func(time.Duration, func())
	spawn    func(func()) // runs a reconcile in the background (tests: inline)

	isoMu    sync.Mutex
	isoOK    bool
	isoErr   string
	sbxIsoOK bool
	// sandbox egress proxy and allowlist-only container IPs (under mu)
	sbxProxyPort  int
	sbxGateway    netip.Addr
	sbxProxies    []BridgePort
	sbxBlockedIPs map[string][]netip.Addr
	// database external access (external.go); extOK and friends under isoMu, the rest under mu
	extOK       bool
	extErr      string
	extCount    int
	extOverride map[string][]docker.ExternalSpec
	extPending  map[string]pendingExternal

	fwd forwardState
	// ingress: database external ingress listeners (ingress.go). Under mu.
	ingress ingressState
	// ingressSeen is the last status built, for a reader that must not wait for mu.
	ingressSeen atomic.Pointer[agentpb.DBIngressStatus]
	// pubTCP: Phase 2 forwarded L4 TCP public port listeners (public_tcp.go). Under mu.
	pubTCP publicTCPState
}

// SetGatewayPorts sets Config.GatewayPorts (the config server is built after the Manager).
func (m *Manager) SetGatewayPorts(f func() map[string][]int) {
	m.mu.Lock()
	m.cfg.GatewayPorts = f
	m.mu.Unlock()
}

// SetOtelGRPCPort sets Config.OtelGRPCPort for bridge gateway isolation rules.
func (m *Manager) SetOtelGRPCPort(port int) {
	m.mu.Lock()
	m.cfg.OtelGRPCPort = port
	m.mu.Unlock()
}

// New builds a Manager. Call Init before serving.
func New(cfg Config) *Manager {
	if cfg.Image == "" {
		cfg.Image = DefaultImage
	}
	if cfg.HostAddrs == nil {
		cfg.HostAddrs = interfaceAddrs
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.ReplaceGrace == 0 {
		cfg.ReplaceGrace = DefaultReplaceGrace
	}
	m := &Manager{cfg: cfg, written: map[string]string{}, served: map[string]Proxy{}, retiring: map[string]retiring{},
		req: &agentpb.ApplyEnvProxies{}, now: time.Now, after: func(d time.Duration, f func()) { time.AfterFunc(d, f) },
		spawn: func(f func()) { go f() }}
	if cfg.Isolator == nil {
		m.isoErr = cfg.IsolationOff
		if m.isoErr == "" {
			m.isoErr = "isolation is not configured"
		}
		m.extErr = cfg.ExternalOff
		if m.extErr == "" {
			m.extErr = m.isoErr
		}
	}
	m.fwd.retireAt = map[string]time.Time{}
	m.loadExternalState()
	return m
}

// ErrStale is returned (as a warning) for a version older than the applied one.
var ErrStale = errors.New("stale env proxy version ignored")

// Isolation reports whether the isolation rules are in place, and why not.
func (m *Manager) Isolation() (bool, string) {
	m.isoMu.Lock()
	defer m.isoMu.Unlock()
	return m.isoOK, m.isoErr
}

// SandboxIsolation reports whether BERTH-SBX-FWD and BERTH-SBX-IN are programmed on this node.
func (m *Manager) SandboxIsolation() bool {
	m.isoMu.Lock()
	defer m.isoMu.Unlock()
	return m.sbxIsoOK
}

// SetSandboxProxy opens (port > 0) or closes (port == 0) the allowlist proxy port on the
// bsx-egress bridge gateway and immediately rewrites the firewall chains.
func (m *Manager) SetSandboxProxy(ctx context.Context, port int, gw netip.Addr) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sbxProxyPort = port
	m.sbxGateway = gw
	if port <= 0 || !gw.IsValid() {
		m.sbxProxies = nil
	} else {
		m.sbxProxies = []BridgePort{{Bridge: SandboxBridgeName, Addr: gw.Unmap(), Port: port}}
	}
	return m.rulesLocked(ctx)
}

// SetSandboxProxies replaces the active set of allowlist proxy listeners across sandbox bridges
// (single bsx-egress on Docker, per-sandbox bsx-<short8> bridges on Podman) and immediately
// rewrites the firewall chains.
func (m *Manager) SetSandboxProxies(ctx context.Context, proxies []BridgePort) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sbxProxyPort = 0
	m.sbxGateway = netip.Addr{}
	m.sbxProxies = append([]BridgePort(nil), proxies...)
	return m.rulesLocked(ctx)
}

// SeedSandboxBlockedFwdIPs records an allowlist sandbox's container IPs (IPv4 and IPv6) before
// Init writes the initial BERTH-SBX-FWD/IN chains, keeping surviving containers fail-closed across
// agent restarts without any open window.
func (m *Manager) SeedSandboxBlockedFwdIPs(sandboxID string, ips []netip.Addr) {
	cleaned := dedupeValidAddrs(ips)
	if sandboxID == "" || len(cleaned) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sbxBlockedIPs == nil {
		m.sbxBlockedIPs = map[string][]netip.Addr{}
	}
	m.sbxBlockedIPs[sandboxID] = cleaned
}

// SetSandboxBlockedFwdIP blocks direct forwarded egress and host DNS for an allowlist-mode
// sandbox container IP so it can only exit through the agent's allowlist proxy.
func (m *Manager) SetSandboxBlockedFwdIP(ctx context.Context, sandboxID string, ip netip.Addr) error {
	return m.SetSandboxBlockedFwdIPs(ctx, sandboxID, []netip.Addr{ip})
}

// SetSandboxBlockedFwdIPs blocks direct forwarded egress and host DNS for all IPv4 and IPv6
// addresses of an allowlist-mode sandbox container.
func (m *Manager) SetSandboxBlockedFwdIPs(ctx context.Context, sandboxID string, ips []netip.Addr) error {
	cleaned := dedupeValidAddrs(ips)
	if sandboxID == "" || len(cleaned) == 0 {
		return errors.New("allowlist sandbox requires at least one valid container IP")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sbxBlockedIPs == nil {
		m.sbxBlockedIPs = map[string][]netip.Addr{}
	}
	m.sbxBlockedIPs[sandboxID] = cleaned
	return m.rulesLocked(ctx)
}

// ClearSandboxBlockedFwdIP removes a sandbox's direct-forward block after it is destroyed.
func (m *Manager) ClearSandboxBlockedFwdIP(ctx context.Context, sandboxID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sbxBlockedIPs[sandboxID]; !ok {
		return nil
	}
	delete(m.sbxBlockedIPs, sandboxID)
	return m.rulesLocked(ctx)
}

// ClearSandboxBlockedIPsByAddr removes any stale blocked-forward entries matching ips (e.g. when
// the container engine reuses a previously blocked IP for a new non-allowlist internet sandbox).
func (m *Manager) ClearSandboxBlockedIPsByAddr(ctx context.Context, ips []netip.Addr) error {
	if len(ips) == 0 {
		return nil
	}
	target := make(map[netip.Addr]bool, len(ips))
	for _, ip := range ips {
		ip = ip.Unmap().WithZone("")
		if ip.IsValid() {
			target[ip] = true
		}
	}
	if len(target) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for sbxID, cur := range m.sbxBlockedIPs {
		kept := cur[:0]
		for _, ip := range cur {
			if target[ip.Unmap().WithZone("")] {
				changed = true
				continue
			}
			kept = append(kept, ip)
		}
		if len(kept) == 0 {
			delete(m.sbxBlockedIPs, sbxID)
		} else {
			m.sbxBlockedIPs[sbxID] = kept
		}
	}
	if !changed {
		return nil
	}
	return m.rulesLocked(ctx)
}

func dedupeValidAddrs(ips []netip.Addr) []netip.Addr {
	seen := map[netip.Addr]bool{}
	var out []netip.Addr
	for _, ip := range ips {
		ip = ip.Unmap().WithZone("")
		if !ip.IsValid() || ip.IsLoopback() || seen[ip] {
			continue
		}
		seen[ip] = true
		out = append(out, ip)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Less(out[j]) })
	return out
}

type stateFile struct {
	Version string          `json:"version"`
	Request json.RawMessage `json:"request"`
	// Redis holds ProxiedService.redis by "<env index>/<service index>" of Request, outside it:
	// an agent from before the forwarder (v0.1.12) reads Request with a strict protojson and
	// would drop the whole set for that one field it does not know (an agent-only downgrade),
	// while encoding/json ignores this one.
	Redis map[string]json.RawMessage `json:"redis,omitempty"`
}

func redisKey(env, svc int) string { return strconv.Itoa(env) + "/" + strconv.Itoa(svc) }

// splitRedis moves the Redis routes out of req (a clone the caller owns) into the state file's
// side field.
func splitRedis(req *agentpb.ApplyEnvProxies) (map[string]json.RawMessage, error) {
	var out map[string]json.RawMessage
	for i, e := range req.GetEnvs() {
		for j, s := range e.GetServices() {
			r := s.GetRedis()
			if r == nil {
				continue
			}
			b, err := protojson.Marshal(r)
			if err != nil {
				return nil, err
			}
			if out == nil {
				out = map[string]json.RawMessage{}
			}
			out[redisKey(i, j)] = b
			s.Redis = nil
		}
	}
	return out, nil
}

// mergeRedis puts the side field's Redis routes back into req. An entry that does not decode or
// names no service is dropped (the panel's next push brings it back).
func mergeRedis(req *agentpb.ApplyEnvProxies, rs map[string]json.RawMessage) {
	for i, e := range req.GetEnvs() {
		for j, s := range e.GetServices() {
			b, ok := rs[redisKey(i, j)]
			if !ok {
				continue
			}
			r := &agentpb.RedisRoute{}
			if (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, r) == nil {
				s.Redis = r
			}
		}
	}
}

// readStateFile decodes a state file of this agent, an older one, or one written before the
// Redis routes moved out of the request (they are read from either place).
func readStateFile(b []byte) (string, *agentpb.ApplyEnvProxies, error) {
	var st stateFile
	req := &agentpb.ApplyEnvProxies{}
	if err := json.Unmarshal(b, &st); err != nil {
		return "", nil, err
	}
	// Unknown fields are dropped, not fatal: a state file written by a newer agent (a rollback)
	// must not leave this one with an empty set.
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(st.Request, req); err != nil {
		return "", nil, err
	}
	mergeRedis(req, st.Redis)
	return st.Version, req, nil
}

// Init restores the last applied set (if any) and programs the isolation rules. Errors are
// logged, not returned: a node without proxies or isolation still runs user containers.
func (m *Manager) Init(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.StateFile != "" {
		if b, err := os.ReadFile(m.cfg.StateFile); err == nil {
			if version, req, err := readStateFile(b); err == nil {
				m.version, m.req = version, req
			} else {
				m.cfg.Log.Warn("ignoring an unreadable env proxy state file", "file", m.cfg.StateFile)
			}
		}
	}
	m.loadIngressLocked()
	m.loadPublicTCPLocked()
	if err := m.reconcileLocked(ctx); err != nil {
		m.cfg.Log.Warn("env proxies at start", "err", err)
	}
	m.publishIngressStatusLocked()
}

// Apply replaces the proxy set. A stale version returns the applied version and a warning.
// ok=false (err) means at least one proxy could not be brought in line; the panel retries.
func (m *Manager) Apply(ctx context.Context, req *agentpb.ApplyEnvProxies) (*agentpb.EnvProxiesResult, string, error) {
	if req.GetVersion() == "" {
		return nil, "", errors.New("env proxy version is required")
	}
	if _, err := Plan(req); err != nil {
		return nil, "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.version != "" && versionLess(req.GetVersion(), m.version) {
		ok, why := m.Isolation()
		return &agentpb.EnvProxiesResult{Version: m.version, Isolation: ok, IsolationError: why},
			fmt.Sprintf("%v: %s < applied %s", ErrStale, req.GetVersion(), m.version), nil
	}
	m.version, m.req = req.GetVersion(), req
	if err := m.saveLocked(); err != nil {
		return nil, "", err
	}
	err := m.reconcileLocked(ctx)
	ok, why := m.Isolation()
	res := &agentpb.EnvProxiesResult{Version: req.GetVersion(), Isolation: ok, IsolationError: why}
	if err != nil {
		return res, "", err
	}
	return res, "", nil
}

// Run re-reconciles every interval: a proxy removed by hand or a Docker restart (new container
// addresses, flushed DOCKER-USER) is repaired without waiting for the panel.
func (m *Manager) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 30 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.mu.Lock()
		if m.cfg.Isolator != nil {
			m.cfg.Isolator.Invalidate()
		}
		err := m.reconcileLocked(ctx)
		m.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			m.cfg.Log.Warn("env proxies", "err", err)
		}
	}
}

// Refresh reconciles now, e.g. right after a new berth-* network appeared (a buildkitd
// network), so the isolation rules do not wait for the next tick.
func (m *Manager) Refresh(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reconcileLocked(ctx)
}

// DowngradeStateFile rewrites the state file at path for an agent of the first forwarder
// version (in-process, before the dataplane), which the self-update hands the forwarded
// connections back to: the Redis routes go back into the request, which that agent reads them
// from, without RedisRoute.external, which it rejects as unknown (starting with an empty set,
// closing every forwarded connection it just took over).
func DowngradeStateFile(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	version, req, err := readStateFile(b)
	if err != nil {
		return err
	}
	for _, e := range req.GetEnvs() {
		for _, s := range e.GetServices() {
			if r := s.GetRedis(); r != nil {
				r.External = nil
			}
		}
	}
	reqJSON, err := protojson.Marshal(req)
	if err != nil {
		return err
	}
	out, err := json.Marshal(stateFile{Version: version, Request: reqJSON})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (m *Manager) saveLocked() error {
	if m.cfg.StateFile == "" {
		return nil
	}
	req := persistable(m.req)
	redis, err := splitRedis(req)
	if err != nil {
		return err
	}
	reqJSON, err := protojson.Marshal(req)
	if err != nil {
		return err
	}
	b, err := json.Marshal(stateFile{Version: m.version, Request: reqJSON, Redis: redis})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.cfg.StateFile), 0o700); err != nil {
		return err
	}
	tmp := m.cfg.StateFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.cfg.StateFile)
}

// replacedSuffix marks a proxy that is being replaced by a container with other aliases: the
// old one keeps answering until the new one runs, and for ReplaceGrace after that. It holds an
// underscore, which an alias (aliasRE) never does, so no service's own proxy can carry it. Older
// agents used "-replaced"; a leftover of that name is no longer wanted and is removed as such.
const replacedSuffix = "_replaced"

// retiring is a replaced proxy: its name, and the backends its config still forwards to (its
// allowlist until it goes).
type retiring struct {
	name     string
	network  string
	backends []netip.AddrPort
	until    time.Time
}

func (m *Manager) reconcileLocked(ctx context.Context) error {
	existing, err := m.cfg.Docker.ListProxies(ctx)
	if err != nil {
		return err
	}
	if m.cfg.Forward != nil {
		m.observeLocked(ctx)
	}
	plan, err := Plan(m.haproxyRequestLocked(existing))
	if err != nil {
		return err // validated on Apply; only a hand-edited state file gets here
	}
	nets, err := m.cfg.Docker.Networks(ctx)
	if err != nil {
		m.setIsolation(false, "list networks: "+err.Error())
		m.setSandboxIsolation(false)
		return err
	}
	netByName := map[string]NetInfo{}
	for _, n := range nets {
		if n.Sandbox {
			continue
		}
		netByName[n.Name] = n
	}
	var errs []error
	// The forwarder's routes and external rules come first so the rules document written after
	// each new container (below) is the complete one.
	if m.cfg.Forward != nil {
		if err := m.forwardLocked(nets); err != nil {
			errs = append(errs, err)
		}
	} else if m.cfg.Ingress != nil {
		m.ingressOnlyLocked()
	}
	if m.publicTCPApplier() != nil {
		m.preparePublicTCPLocked()
	}
	// A new proxy joins DNS the moment it runs, and its traffic to the backends is dropped until
	// its allowlist entry exists: write the rules and reload it right away so its backends do not
	// wait out the remaining proxy creations before becoming healthy.
	afterCreate := func(id string) bool {
		if m.cfg.Isolator == nil {
			return false
		}
		if m.isolateLocked(ctx, plan, nets) != nil {
			return false // the final pass below reports a failure and retries reload
		}
		return m.cfg.Docker.Reload(ctx, id) == nil
	}
	started, err := m.containersLocked(ctx, plan, existing, netByName, afterCreate)
	if err != nil {
		errs = append(errs, err)
	}
	isoErr := m.isolateLocked(ctx, plan, nets)
	if m.externalApplier() != nil {
		// After the rules: an external port's allowlist is in place before it listens.
		if err := m.applyExternalLocked(); err != nil {
			errs = append(errs, err)
		}
	}
	if m.publicTCPApplier() != nil {
		if err := m.applyPublicTCPLocked(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := isoErr; err != nil {
		errs = append(errs, err)
	} else if m.cfg.Isolator != nil {
		// A proxy's address is known only once it runs, so its allowlist entry comes after
		// its first health checks, which the rules dropped: reload it so its backends start
		// fresh instead of waiting out the checks' rise time.
		for _, id := range started {
			if err := m.cfg.Docker.Reload(ctx, id); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// containersLocked brings the proxy containers in line with plan and returns the ids of the
// containers it started that still need a post-isolation reload.
func (m *Manager) containersLocked(ctx context.Context, plan []Proxy, existing []ProxyContainer, nets map[string]NetInfo, afterCreate func(id string) bool) ([]string, error) {
	var started []string
	byName := map[string]ProxyContainer{}
	ids := map[string]bool{}
	for _, c := range existing {
		byName[c.Name] = c
		ids[c.ID] = true
	}
	for id := range m.retiring {
		if !ids[id] {
			delete(m.retiring, id)
		}
	}
	want := map[string]bool{}
	var errs []error
	pulled := false
	for _, p := range plan {
		want[p.Name] = true
		cfg := p.Config()
		hash := ConfigHash(cfg)
		key := p.Key(m.cfg.Image)
		c, have := byName[p.Name]
		if have && c.Labels[LabelKey] == key {
			if !c.Running {
				if err := m.cfg.Docker.CopyConfig(ctx, c.ID, cfg); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
					continue
				}
				if err := m.cfg.Docker.Start(ctx, c.ID); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
					continue
				}
				started = append(started, c.ID)
				m.written[c.ID], m.served[c.ID] = hash, p
				continue
			}
			if m.written[c.ID] != hash {
				err := m.cfg.Docker.CopyConfig(ctx, c.ID, cfg)
				if err == nil {
					err = m.cfg.Docker.Reload(ctx, c.ID)
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
					continue
				}
				m.written[c.ID] = hash
			}
			m.served[c.ID] = p
			continue
		}
		if _, ok := nets[p.Network]; !ok {
			errs = append(errs, fmt.Errorf("%s: network %s does not exist on this node", p.Name, p.Network))
			continue
		}
		if !pulled {
			if err := m.ensureImage(ctx); err != nil {
				return started, errors.Join(append(errs, err)...)
			}
			pulled = true
		}
		reason := "new service"
		if have {
			reason = replaceReason(c, p)
			// Aliases or image changed: start the new container before the old one goes.
			if old, ok := byName[p.Name+replacedSuffix]; ok {
				_ = m.cfg.Docker.Remove(ctx, old.ID)
				delete(byName, old.Name)
				m.forget(old.ID)
			}
			if err := m.cfg.Docker.Rename(ctx, c.ID, p.Name+replacedSuffix); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
				continue
			}
			byName[p.Name+replacedSuffix] = c
		}
		labels := map[string]string{}
		maps.Copy(labels, m.cfg.ExtraLabels)
		maps.Copy(labels, p.Labels)
		labels[LabelSystem] = SystemProxy
		labels[LabelAliases] = strings.Join(p.Aliases(), ",")
		labels[LabelKey] = key
		id, err := m.cfg.Docker.CreateProxy(ctx, ProxySpec{
			Name: p.Name, Image: m.cfg.Image, Network: p.Network, Aliases: p.Aliases(), Labels: labels, Config: cfg,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
			if have && m.cfg.Docker.Rename(ctx, c.ID, p.Name) == nil {
				delete(byName, p.Name+replacedSuffix) // keep serving with the old aliases
			}
			continue
		}
		m.written[id], m.served[id] = hash, p
		if have && m.cfg.ReplaceGrace > 0 {
			network, backends := p.Network, p.Backends()
			if prev, ok := m.served[c.ID]; ok {
				network, backends = prev.Network, prev.Backends()
			}
			m.retiring[c.ID] = retiring{name: p.Name + replacedSuffix, network: network, backends: backends,
				until: m.now().Add(m.cfg.ReplaceGrace)}
			m.after(m.cfg.ReplaceGrace, m.reconcileLater)
		}
		m.cfg.Log.Info("env proxy started", "name", p.Name, "aliases", strings.Join(p.Aliases(), ","), "reason", reason)
		if !afterCreate(id) {
			started = append(started, id)
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if want[n] {
			continue
		}
		c := byName[n]
		if r, ok := m.retiring[c.ID]; ok && r.name == n && m.now().Before(r.until) {
			continue
		}
		if err := m.cfg.Docker.Remove(ctx, c.ID); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", n, err))
			continue
		}
		m.forget(c.ID)
		if !strings.HasSuffix(n, replacedSuffix) {
			m.cfg.Log.Info("env proxy removed", "name", n)
		}
	}
	return started, errors.Join(errs...)
}

// replaceReason says what made a running proxy need a new container (the only event that gives
// a service's proxy a new address), for the agent log.
func replaceReason(c ProxyContainer, p Proxy) string {
	have := map[string]bool{}
	for a := range strings.SplitSeq(c.Labels[LabelAliases], ",") {
		if a != "" {
			have[a] = true
		}
	}
	want := map[string]bool{}
	var added, removed []string
	for _, a := range p.Aliases() {
		want[a] = true
		if !have[a] {
			added = append(added, a)
		}
	}
	for a := range have {
		if !want[a] {
			removed = append(removed, a)
		}
	}
	sort.Strings(removed)
	if len(added) == 0 && len(removed) == 0 {
		return "image or network changed"
	}
	return "aliases +[" + strings.Join(added, ",") + "] -[" + strings.Join(removed, ",") + "]"
}

func (m *Manager) forget(id string) {
	delete(m.written, id)
	delete(m.served, id)
	delete(m.retiring, id)
}

// reconcileLater removes the proxies whose grace ended.
func (m *Manager) reconcileLater() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.reconcileLocked(ctx); err != nil {
		m.cfg.Log.Warn("env proxies", "err", err)
	}
}

const pullTimeout = 10 * time.Minute

func (m *Manager) ensureImage(ctx context.Context) error {
	ok, err := m.cfg.Docker.ImagePresent(ctx, m.cfg.Image)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	// The manager lock is held: a registry that stops answering must not stop rule rewrites.
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	if err := m.cfg.Docker.PullImage(ctx, m.cfg.Image); err != nil {
		return fmt.Errorf("pull env proxy image: %w", err)
	}
	return nil
}

// isolateLocked rewrites the iptables chains from the current proxies (their addresses are
// read back from Docker, so a restarted proxy with a new address keeps working).
func (m *Manager) isolateLocked(ctx context.Context, plan []Proxy, nets []NetInfo) error {
	if m.cfg.Isolator == nil {
		n := 0
		if rules, err := m.externalRulesLocked(ctx, netsByName(nets)); err == nil {
			n = len(rules)
		}
		m.setExternal(false, m.extErr, n)
		return nil
	}
	in := RuleInput{
		MeshRanges:       m.cfg.MeshRanges,
		BackendRanges:    m.cfg.BackendRanges,
		ConfigPort:       m.cfg.ConfigPort,
		KVPort:           m.cfg.KVPort,
		KVReadPort:       m.cfg.KVReadPort,
		OtelGRPCPort:     m.cfg.OtelGRPCPort,
		SandboxProxyPort: m.sbxProxyPort,
		SandboxGateway:   m.sbxGateway,
		SandboxProxies:   append([]BridgePort(nil), m.sbxProxies...),
	}
	for _, ips := range m.sbxBlockedIPs {
		for _, ip := range ips {
			if ip.IsValid() {
				in.SandboxBlockedFwdIPs = append(in.SandboxBlockedFwdIPs, ip)
			}
		}
	}
	if f := m.cfg.Forward; f != nil {
		in.VIPRange, in.VIPRoutes, in.DNSGateways, in.VIPNAT = f.Range, m.fwd.vipRules, m.dnsGateways(nets), m.fwd.nat
	}
	netByName := map[string]NetInfo{}
	ipv6 := false
	sbxIPv6 := false
	var dbPorts map[string][]int
	if m.cfg.GatewayPorts != nil {
		dbPorts = m.cfg.GatewayPorts()
	}
	for _, n := range nets {
		if n.Sandbox {
			sbxIPv6 = sbxIPv6 || n.IPv6
			continue
		}
		netByName[n.Name] = n
		in.Bridges = append(in.Bridges, n.Bridge)
		ipv6 = ipv6 || n.IPv6
		for _, g := range n.Gateways {
			in.ConfigGateways = append(in.ConfigGateways, BridgeAddr{Bridge: n.Bridge, Addr: g})
			for _, p := range dbPorts[n.Name] {
				in.GatewayPorts = append(in.GatewayPorts, BridgePort{Bridge: n.Bridge, Addr: g, Port: p})
			}
		}
	}
	hosts, err := m.cfg.HostAddrs()
	if err != nil {
		m.setIsolation(false, "list host addresses: "+err.Error())
		m.setSandboxIsolation(false)
		m.setExternal(false, "list host addresses: "+err.Error(), m.extCountLocked())
		return err
	}
	in.HostAddrs = hosts
	ext, err := m.externalRulesLocked(ctx, netByName)
	if err != nil {
		m.setExternal(false, err.Error(), m.extCountLocked())
		return err
	}
	in.External = ext
	cs, err := m.cfg.Docker.ListProxies(ctx)
	if err != nil {
		m.setIsolation(false, "list proxies: "+err.Error())
		m.setSandboxIsolation(false)
		m.setExternal(false, "list proxies: "+err.Error(), len(ext))
		return err
	}
	byName := map[string]ProxyContainer{}
	for _, c := range cs {
		byName[c.Name] = c
	}
	for _, p := range plan {
		c, ok := byName[p.Name]
		n, nok := netByName[p.Network]
		if !ok || !nok {
			continue
		}
		ip := c.IPs[p.Network]
		if !ip.IsValid() {
			continue
		}
		in.Proxies = append(in.Proxies, ProxyRule{Bridge: n.Bridge, IP: ip, Backends: p.Backends()})
	}
	for _, id := range sortedKeys(m.retiring) {
		r := m.retiring[id]
		c, ok := byName[r.name]
		n, nok := netByName[r.network]
		if !ok || !nok || c.ID != id || !c.IPs[r.network].IsValid() {
			continue
		}
		in.Proxies = append(in.Proxies, ProxyRule{Bridge: n.Bridge, IP: c.IPs[r.network], Backends: r.backends})
	}
	v6err, err := m.cfg.Isolator.Apply(ctx, in)
	if err != nil {
		m.setIsolation(false, err.Error())
		m.setSandboxIsolation(false)
		m.setExternal(false, err.Error(), len(ext))
		return fmt.Errorf("isolation rules: %w", err)
	}
	// Docker publishes external ports on :: too, so a failed IPv6 document leaves them open
	// to IPv6 clients whenever the host has a reachable IPv6 address.
	if v6err != nil && hasGlobalIPv6(hosts) {
		m.setExternal(false, "IPv6 rules: "+v6err.Error(), len(ext))
	} else {
		m.setExternal(true, "", len(ext))
	}
	if v6err != nil && ipv6 {
		m.setIsolation(false, "IPv6 rules: "+v6err.Error())
		m.setSandboxIsolation(false)
		return fmt.Errorf("isolation rules (IPv6): %w", v6err)
	}
	// BERTH-SBX-FWD drops every RFC1918/CGNAT/link-local/metadata/host/backend range regardless of
	// partial LAN detection, so sandbox egress isolation is active once Apply succeeded — UNLESS a
	// sandbox bridge has IPv6 enabled and ip6tables failed.
	if v6err != nil && sbxIPv6 {
		m.setSandboxIsolation(false)
		m.cfg.Log.Warn("sandbox egress isolation disabled: sandbox bridge has IPv6 enabled but ip6tables failed", "err", v6err)
	} else {
		m.setSandboxIsolation(true)
	}
	if m.cfg.Partial != "" {
		m.setIsolation(false, "partial: "+m.cfg.Partial)
		return nil
	}
	m.setIsolation(true, "")
	return nil
}

func (m *Manager) setSandboxIsolation(ok bool) {
	m.isoMu.Lock()
	m.sbxIsoOK = ok
	m.isoMu.Unlock()
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func netsByName(nets []NetInfo) map[string]NetInfo {
	out := make(map[string]NetInfo, len(nets))
	for _, n := range nets {
		if n.Sandbox {
			continue
		}
		out[n.Name] = n
	}
	return out
}

func (m *Manager) setIsolation(ok bool, why string) {
	m.isoMu.Lock()
	changed := m.isoOK != ok || m.isoErr != why
	m.isoOK, m.isoErr = ok, why
	m.isoMu.Unlock()
	if changed && !ok {
		m.cfg.Log.Warn("container network isolation is NOT enforced", "reason", why)
	}
}

// versionLess compares the panel's fixed-width versions; plain string order otherwise.
func versionLess(a, b string) bool {
	ai, aerr := strconv.ParseUint(a, 10, 64)
	bi, berr := strconv.ParseUint(b, 10, 64)
	if aerr == nil && berr == nil {
		return ai < bi
	}
	return a < b
}

func interfaceAddrs() ([]netip.Addr, error) {
	as, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range as {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr())
		}
	}
	return out, nil
}
