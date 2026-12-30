package mesh

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// DefaultUser is the Headscale user that owns every Berth node.
const DefaultUser = "berth"

// tailnetPrefix is Headscale's default IPv4 range; used only as a fallback signal when the
// Headscale API is unreachable.
var tailnetPrefix = netip.MustParsePrefix("100.64.0.0/10")

// tailnetPrefix6 is Headscale's default IPv6 range (one address per node, next to the IPv4).
var tailnetPrefix6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

// Config configures the Manager. The mesh is optional: with HeadscaleURL empty the platform
// stays in single-node/LAN mode and New returns a nil *Manager, whose methods are no-ops.
type Config struct {
	HeadscaleURL string        // REST base, e.g. http://127.0.0.1:8085 (panel → headscale)
	APIKey       string        // from BERTH_HEADSCALE_API_KEY; never logged
	LoginServer  string        // public URL nodes use for `tailscale up --login-server`
	User         string        // Headscale user owning the nodes (default "berth")
	KeyTTL       time.Duration // pre-auth key lifetime (default 10 min)

	PublishedPorts      string // see PolicyOptions
	ControlPorts        []int
	IngressControlPorts []int
	// StandbyPanels returns the standby panel origins to open to ingress nodes (see
	// PolicyOptions.StandbyPanels); nil: none. Read at every Sync.
	StandbyPanels func(ctx context.Context) ([]string, error)

	// LocalAddrs lists this host's addresses; the Headscale node owning one of them is the
	// control node (the panel host). Default: net.InterfaceAddrs.
	LocalAddrs func() ([]netip.Addr, error)
	// SyncInterval between policy reconciliations and join retries (default 30 s).
	SyncInterval time.Duration
	// JoinTimeout bounds one JoinMesh round trip (default 2 min).
	JoinTimeout time.Duration
	HTTPClient  *http.Client
	// Paused, while it returns true, holds back what the panel does on its own (policy syncs,
	// joins): an operation is replacing Headscale. nil: never.
	Paused func() bool
	Log    *slog.Logger
	Now    func() time.Time
}

// Enabled reports whether a Headscale server is configured.
func (c Config) Enabled() bool { return c.HeadscaleURL != "" }

// NodeStore is the slice of store.SystemStore the manager uses.
type NodeStore interface {
	ListNodes(ctx context.Context) ([]core.Node, error)
	Node(ctx context.Context, id string) (*core.Node, error)
	UpdateNodeIfSerial(ctx context.Context, n *core.Node, serial string) error
}

// Sender delivers a command to an agent (agentsrv.Registry).
type Sender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// Manager owns the panel side of the mesh: pre-auth keys, the join flow, the ACL policy and
// node removal. It is safe for concurrent use. A nil *Manager means "mesh not configured".
type Manager struct {
	cfg    Config
	hs     *Client
	nodes  NodeStore
	agents Sender
	log    *slog.Logger

	syncMu     sync.Mutex // one reconciliation at a time
	lastPolicy string

	mu       sync.Mutex
	userID   string
	ready    map[string]string // node id -> tailnet IP the panel verified
	joining  map[string]bool
	joinErr  map[string]string // why a node's last join failed
	tun      map[string]bool   // from Hello
	removed  map[string]bool
	control  string // control node tailnet IP, "" until known
	synced   bool   // a Sync has run, so control is authoritative
	onJoined func(nodeID string)
}

// New validates cfg and returns a manager, or (nil, nil) when the mesh is not configured.
func New(cfg Config, nodes NodeStore, agents Sender) (*Manager, error) {
	if !cfg.Enabled() {
		return nil, nil
	}
	if u, err := url.Parse(cfg.LoginServer); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return nil, errors.New("mesh: the login server must be an http(s) URL nodes can reach")
	}
	hs, err := NewClient(cfg.HeadscaleURL, cfg.APIKey, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	if cfg.User == "" {
		cfg.User = DefaultUser
	}
	if cfg.KeyTTL <= 0 {
		cfg.KeyTTL = 10 * time.Minute
	}
	if cfg.SyncInterval <= 0 {
		cfg.SyncInterval = 30 * time.Second
	}
	if cfg.JoinTimeout <= 0 {
		cfg.JoinTimeout = 2 * time.Minute
	}
	if cfg.LocalAddrs == nil {
		cfg.LocalAddrs = interfaceAddrs
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if _, err := RenderPolicy(nil, cfg.policyOptions()); err != nil {
		return nil, err
	}
	return &Manager{
		cfg: cfg, hs: hs, nodes: nodes, agents: agents, log: cfg.Log,
		ready: map[string]string{}, joining: map[string]bool{}, tun: map[string]bool{}, removed: map[string]bool{},
	}, nil
}

func (m *Manager) paused() bool { return m.cfg.Paused != nil && m.cfg.Paused() }

func (c Config) policyOptions() PolicyOptions {
	return PolicyOptions{User: c.User, PublishedPorts: c.PublishedPorts, ControlPorts: c.ControlPorts, IngressControlPorts: c.IngressControlPorts}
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

// Client exposes the Headscale client (tests, diagnostics).
func (m *Manager) Client() *Client { return m.hs }

// LoginServer is the URL nodes log in to.
func (m *Manager) LoginServer() string {
	if m == nil {
		return ""
	}
	return m.cfg.LoginServer
}

// OnJoined installs a callback run after a node joined (e.g. kick the deploy queue).
func (m *Manager) OnJoined(f func(nodeID string)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onJoined = f
	m.mu.Unlock()
}

// Ready reports whether the node may receive work: always true without a mesh; with a mesh,
// only once the panel verified the node's tailnet IP (its backend IP) against Headscale.
// Instances placed earlier would publish on an address other nodes cannot reach.
func (m *Manager) Ready(nodeID string) bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.ready[nodeID]
	return ok
}

// ControlIP is the control node's tailnet IPv4 ("" until it joined and a Sync ran).
func (m *Manager) ControlIP() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.control
}

// RegistryHost is where agents reach the panel registry: ControlIP, or until a Sync has run
// (Headscale down at panel start) the host's own tailnet address, as nodes fall back to theirs.
// Without it the image reference and credentials stay empty for as long as Headscale is down.
// Only the registry uses it: the control stream address is announced only once Headscale
// confirmed the host.
func (m *Manager) RegistryHost() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	control, synced := m.control, m.synced
	m.mu.Unlock()
	if synced || control != "" {
		return control
	}
	local, err := m.cfg.LocalAddrs()
	if err != nil {
		return ""
	}
	for _, a := range local {
		if a.Is4() && tailnetPrefix.Contains(a) {
			return a.String()
		}
	}
	return ""
}

func (m *Manager) user(ctx context.Context) (string, error) {
	m.mu.Lock()
	id := m.userID
	m.mu.Unlock()
	if id != "" {
		return id, nil
	}
	u, err := m.hs.EnsureUser(ctx, m.cfg.User)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.userID = u.ID
	m.mu.Unlock()
	return u.ID, nil
}

// PreAuthKey creates a one-time, short-lived pre-auth key tagged for the node's role and returns
// it with the login server. The policy is pushed first: Headscale only accepts tags that the
// policy's tagOwners grant to the key's user.
func (m *Manager) PreAuthKey(ctx context.Context, ingress bool) (key, loginServer string, err error) {
	if m == nil {
		return "", "", errors.New("mesh: not configured")
	}
	uid, err := m.user(ctx)
	if err != nil {
		return "", "", fmt.Errorf("mesh: headscale user: %w", err)
	}
	m.syncMu.Lock()
	havePolicy := m.lastPolicy != ""
	m.syncMu.Unlock()
	if !havePolicy {
		if err := m.Sync(ctx); err != nil {
			return "", "", err
		}
	}
	tags := []string{TagWorker}
	if ingress {
		tags = []string{TagIngress, TagWorker}
	}
	k, err := m.hs.CreatePreAuthKey(ctx, uid, tags, m.cfg.Now().Add(m.cfg.KeyTTL))
	if err != nil {
		return "", "", fmt.Errorf("mesh: create pre-auth key: %w", err)
	}
	return k.Key, m.cfg.LoginServer, nil
}

// Sync reconciles the control node detection, the ready set and the ACL policy with the
// current panel nodes and Headscale nodes. The policy is pushed only when it changed.
func (m *Manager) Sync(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if m.paused() {
		return nil
	}
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	hsNodes, err := m.hs.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("mesh: list headscale nodes: %w", err)
	}
	ips := map[string]bool{}
	for _, n := range hsNodes {
		for _, a := range n.IPAddresses {
			ips[a] = true
		}
	}
	control := ""
	if local, err := m.cfg.LocalAddrs(); err == nil {
		for _, a := range local {
			if a.Is4() && ips[a.String()] {
				control = a.String()
				break
			}
		}
	}
	nodes, err := m.nodes.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("mesh: list nodes: %w", err)
	}
	m.mu.Lock()
	m.control, m.synced = control, true
	present := map[string]bool{}
	var pn []PolicyNode
	controlListed := false
	for _, n := range nodes {
		present[n.ID] = true
		if m.removed[n.ID] || !ips[n.BackendIP] {
			delete(m.ready, n.ID)
			continue
		}
		m.ready[n.ID] = n.BackendIP
		isControl := control != "" && n.BackendIP == control
		controlListed = controlListed || isControl
		pn = append(pn, PolicyNode{ID: n.ID, IP: n.BackendIP, Ingress: n.Ingress || n.PreparingIngress(), Worker: n.Worker, Control: isControl})
	}
	for id := range m.removed {
		if !present[id] {
			delete(m.removed, id)
		}
	}
	m.mu.Unlock()
	if control != "" && !controlListed {
		// The panel host is in the tailnet without an agent of its own.
		pn = append(pn, PolicyNode{ID: "control", IP: control, Control: true})
	}
	opt := m.cfg.policyOptions()
	if m.cfg.StandbyPanels != nil {
		// Failing closes nothing: the policy is left as it is until the list can be read.
		if opt.StandbyPanels, err = m.cfg.StandbyPanels(ctx); err != nil {
			return fmt.Errorf("mesh: read standby panels: %w", err)
		}
	}
	doc, err := RenderPolicy(pn, opt)
	if err != nil {
		return err
	}
	policy := string(doc)
	if policy == m.lastPolicy {
		return nil
	}
	current, err := m.hs.Policy(ctx)
	if err != nil {
		return fmt.Errorf("mesh: read policy: %w", err)
	}
	if current != policy {
		if err := m.hs.SetPolicy(ctx, policy); err != nil {
			return fmt.Errorf("mesh: apply policy: %w", err)
		}
		m.log.Info("mesh policy applied", "nodes", len(pn), "control", control)
	}
	m.lastPolicy = policy
	return nil
}

// OnHello is wired into agentsrv.Hooks.OnHello. A node whose backend IP is not one of its
// Headscale addresses gets a JoinMesh right away (in the background).
func (m *Manager) OnHello(ctx context.Context, node core.Node, hello *agentpb.Hello) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.tun[node.ID] = hello.GetTun()
	m.mu.Unlock()
	m.ensureJoined(context.WithoutCancel(ctx), node.ID, hello.GetBackendIp(), hello.GetTun())
}

// NodeChanged re-syncs after a node's backend IP or relay state changed (heartbeat).
func (m *Manager) NodeChanged(nodeID string) {
	if m == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.Sync(ctx); err != nil {
		m.log.Warn("mesh sync after node change", "node", nodeID, "err", err)
	}
}

func (m *Manager) ensureJoined(ctx context.Context, nodeID, backendIP string, tun bool) {
	m.mu.Lock()
	if m.joining[nodeID] || m.removed[nodeID] {
		m.mu.Unlock()
		return
	}
	m.joining[nodeID] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.joining, nodeID)
		m.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(ctx, m.cfg.JoinTimeout)
	defer cancel()
	hsNodes, err := m.hs.ListNodes(ctx)
	if err != nil {
		// Headscale is down: keep a node that already reports a tailnet address usable.
		if a, perr := netip.ParseAddr(backendIP); perr == nil && tailnetPrefix.Contains(a) {
			m.markReady(nodeID, backendIP)
		}
		m.log.Warn("mesh: headscale unreachable; join check postponed", "node", nodeID, "err", err)
		return
	}
	for _, n := range hsNodes {
		if backendIP != "" && n.HasIP(backendIP) {
			m.markReady(nodeID, backendIP)
			if err := m.Sync(ctx); err != nil {
				m.log.Warn("mesh sync", "err", err)
			}
			return
		}
	}
	if !tun {
		m.log.Warn("node cannot join the mesh: /dev/net/tun is missing; it receives no work", "node", nodeID)
		return
	}
	if m.paused() {
		return // Run retries
	}
	err = m.join(ctx, nodeID)
	m.mu.Lock()
	delete(m.joinErr, nodeID)
	if err != nil {
		if m.joinErr == nil {
			m.joinErr = map[string]string{}
		}
		m.joinErr[nodeID] = err.Error()
	}
	m.mu.Unlock()
	if err != nil {
		m.log.Warn("mesh join failed; will retry", "node", nodeID, "err", err)
	}
}

// JoinError is why the node's last attempt to join failed ("": it did not).
func (m *Manager) JoinError(nodeID string) string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.joinErr[nodeID]
}

func (m *Manager) markReady(nodeID, ip string) {
	m.mu.Lock()
	m.ready[nodeID] = ip
	m.mu.Unlock()
}

func (m *Manager) join(ctx context.Context, nodeID string) error {
	n, err := m.nodes.Node(ctx, nodeID)
	if err != nil {
		return err
	}
	key, login, err := m.PreAuthKey(ctx, n.Ingress)
	if err != nil {
		return err
	}
	m.log.Info("asking node to join the mesh", "node", nodeID, "ingress", n.Ingress)
	// Tags come from the pre-auth key; advertising them as well makes Headscale reject the
	// registration ("requested tags ... are invalid or not permitted").
	res, err := m.agents.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Mesh{Mesh: &agentpb.JoinMesh{
		LoginServer: login, AuthKey: key,
	}}})
	if err != nil {
		return err
	}
	if !res.GetOk() {
		return fmt.Errorf("agent: %s", res.GetError())
	}
	ip := res.GetMesh().GetMeshIp()
	if a, err := netip.ParseAddr(ip); err != nil || !a.Is4() {
		return fmt.Errorf("agent reported an invalid mesh IP %q", ip)
	}
	if n, err = m.nodes.Node(ctx, nodeID); err != nil {
		return err
	}
	n.BackendIP = ip
	n.MeshRelayed = res.GetMesh().GetRelayed()
	// CAS: a node removed while it joined is not recreated.
	if err := m.nodes.UpdateNodeIfSerial(ctx, n, n.CertSerial); err != nil {
		return fmt.Errorf("save node: %w", err)
	}
	m.markReady(nodeID, ip)
	m.log.Info("node joined the mesh", "node", nodeID, "mesh_ip", ip, "relayed", n.MeshRelayed)
	if err := m.Sync(ctx); err != nil {
		m.log.Warn("mesh sync after join", "err", err)
	}
	m.mu.Lock()
	cb := m.onJoined
	m.mu.Unlock()
	if cb != nil {
		cb(nodeID)
	}
	return nil
}

// NodeRemoved deletes the node from Headscale and drops it from the policy. Wire it into
// agentsrv.Hooks.OnNodeRemoved (it runs before the node row is deleted).
func (m *Manager) NodeRemoved(ctx context.Context, nodeID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.removed[nodeID] = true
	delete(m.ready, nodeID)
	m.mu.Unlock()
	n, err := m.nodes.Node(ctx, nodeID)
	if err == nil && n.BackendIP != "" {
		if hsNodes, err := m.hs.ListNodes(ctx); err == nil {
			for _, h := range hsNodes {
				if h.HasIP(n.BackendIP) {
					if err := m.hs.DeleteNode(ctx, h.ID); err != nil {
						m.log.Warn("mesh: delete headscale node", "node", nodeID, "err", err)
					}
				}
			}
		} else {
			m.log.Warn("mesh: list headscale nodes", "err", err)
		}
	}
	if err := m.Sync(ctx); err != nil {
		m.log.Warn("mesh sync after node removal", "err", err)
	}
}

// Run reconciles every SyncInterval: policy, and join retries for online nodes that are not in
// the mesh yet. It returns when ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	if m == nil {
		return nil
	}
	t := time.NewTicker(m.cfg.SyncInterval)
	defer t.Stop()
	for {
		if err := m.Sync(ctx); err != nil && ctx.Err() == nil {
			m.log.Warn("mesh sync", "err", err)
		}
		if nodes, err := m.nodes.ListNodes(ctx); err == nil {
			for _, n := range nodes {
				m.mu.Lock()
				tun, seen := m.tun[n.ID]
				m.mu.Unlock()
				if n.Status == core.NodeOnline && seen && !m.Ready(n.ID) {
					go m.ensureJoined(ctx, n.ID, n.BackendIP, tun)
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}
