// Package ingress promotes existing workers without replacing their identity or workloads.
package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/georouting"
	"github.com/evumi/berth/internal/panel/moe"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/waf"
)

type Agents interface {
	Connected(string) bool
	Capabilities(string) agentsrv.Capabilities
	Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	LastHeartbeat(string) (*agentpb.Heartbeat, bool)
	GeoStatus(string) ([]byte, bool)
}
type Config struct {
	Store       store.Store
	Agents      Agents
	WAF         *waf.Manager
	Moe         *moe.Manager
	Geo         *georouting.Manager
	MeshSync    func(context.Context) error
	RefreshNode func(context.Context, string) error
	Preflight   func(context.Context, core.Node) error
	Changed     func()
	PanelHosts  func() []string
	ProbeHost   func() string
	BaseDomain  string
	Log         *slog.Logger
}
type Manager struct {
	c        Config
	dnsCheck chan struct{}
	verify   func(context.Context, core.Node) error
	now      func() time.Time
	log      *slog.Logger
	// backendTimeout bounds one CheckHealth to the candidate's agent, checkBudget the whole
	// verification of a node; recheckDelay is the debounce of RoutesPushed.
	backendTimeout time.Duration
	checkBudget    time.Duration
	recheckDelay   time.Duration

	mu              sync.Mutex
	activatingSince map[string]time.Time // first consecutive activation failure, per node
	checking        map[string]bool      // nodes with a backend verification in flight
	recheckAt       map[string]*time.Timer
	// closed: Run returned (shutdown); no re-check timer is armed or fires after that.
	closed bool
}

func New(c Config) *Manager {
	m := &Manager{c: c, dnsCheck: make(chan struct{}, 1), now: time.Now, activatingSince: map[string]time.Time{},
		checking: map[string]bool{}, recheckAt: map[string]*time.Timer{}, backendTimeout: defaultBackendTimeout, checkBudget: defaultCheckBudget, recheckDelay: defaultRecheckDelay, log: c.Log}
	if m.log == nil {
		m.log = slog.Default()
	}
	m.verify = m.probe
	return m
}

func (m *Manager) Start(ctx context.Context, id string) error {
	n, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return err
	}
	if n.Ingress || n.PreparingIngress() || n.OfflineState != "" {
		return core.ErrConflict
	}
	if n.DedicatedCI || n.Ephemeral {
		return fmt.Errorf("dedicated CI and ephemeral cloud nodes cannot be promoted to ingress: %w", core.ErrInvalid)
	}
	if !m.c.Agents.Connected(id) || !m.c.Agents.Capabilities(id).IngressUpgrade {
		return fmt.Errorf("upgrade and connect this node agent first: %w", core.ErrInvalid)
	}
	if _, err = targetIP(*n); err != nil {
		return err
	}
	if m.c.Preflight != nil {
		if err := m.c.Preflight(ctx, *n); err != nil {
			return err
		}
	}
	// The probe host is what public verification dials by IP with SNI/Host set to it
	// (Manager.probe); it must be a real DNS name the panel's ACME certificate covers, one of
	// PanelHosts, not an IP literal or an unrelated hostname — otherwise the public listener
	// opens before TLS verification can ever catch a misconfiguration.
	probe := m.c.ProbeHost()
	if _, err := netip.ParseAddr(probe); err == nil || !validHost(probe) || !slices.Contains(m.c.PanelHosts(), probe) {
		return fmt.Errorf("the panel's HTTPS hostname (not an IP address) is required to verify this ingress: %w", core.ErrInvalid)
	}
	return m.c.Store.System().SetNodeIngressPhase(ctx, id, n.IngressPhase, "preparing", "")
}

// activationRetryBudget bounds how long a node keeps retrying the final activation commit
// (ten-minute-capped attempts on the 2s tick, so ~30 of them) before the promotion gives up and
// rolls back. A time budget rather than a raw attempt count survives tick jitter (a slow store
// or a long individual attempt) without either retrying far longer than intended or giving up
// after too few real seconds. Long enough to absorb a brief agent/Traefik hiccup, short enough
// that a node does not sit half-admitted — already trusted by route, WAF and geo reconciliation
// (ARCHITECTURE.md §"In-place worker to ingress promotion") — with a loopback-only Traefik that
// never actually committed.
const activationRetryBudget = 1 * time.Minute

// One promotion at a time bounds image downloads and probes. Persisted candidates resume
// after a panel restart; each step is idempotent and revalidates the current agent.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	defer m.close()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		nodes, err := m.c.Store.System().ListNodes(ctx)
		if err != nil {
			continue
		}
		for _, n := range nodes {
			// Every non-terminal phase resumes here, "verifying" and "activating" included:
			// promote revalidates from the start, activate retries the commit.
			if !n.PreparingIngress() {
				m.clearActivating(n.ID)
				continue
			}
			m.attempt(ctx, n)
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// close stops the debounced re-checks (RoutesPushed) and refuses new ones: the route refresher
// may still confirm pushes while the panel shuts down, and a check must not start against a
// store that is closing.
func (m *Manager) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for id, t := range m.recheckAt {
		t.Stop()
		delete(m.recheckAt, id)
	}
}

// attempt runs one step of one node's promotion and records the outcome. Separated from Run so
// tests can drive it directly against a fake clock, without a real ticker or real retry delays.
func (m *Manager) attempt(ctx context.Context, n core.Node) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	var err error
	switch n.IngressPhase {
	case "rolling_back":
		err = m.rollback(cctx, n.ID, n.IngressError)
	case "activating":
		err = m.activate(cctx, n.ID)
	default:
		err = m.promote(cctx, n.ID)
	}
	cancel()
	if ctx.Err() != nil {
		return
	}
	current, e := m.c.Store.System().Node(ctx, n.ID)
	if e != nil {
		return
	}
	if current.IngressPhase != "activating" {
		// Reached a terminal phase (ready/failed) or moved on to rolling_back: nothing left to
		// bound here.
		m.clearActivating(n.ID)
	}
	if err == nil {
		return
	}
	message := err.Error()
	if len(message) > 1024 {
		message = message[:1024]
	}
	switch {
	case current.IngressPhase == "activating":
		if m.activationBudgetExceeded(n.ID) {
			m.clearActivating(n.ID)
			_ = m.rollback(ctx, n.ID, message)
			return
		}
		_ = m.c.Store.System().SetNodeIngressPhase(ctx, n.ID, "activating", "activating", message)
	case !current.Ingress && current.IngressPhase != "rolling_back":
		_ = m.c.Store.System().SetNodeIngressPhase(ctx, n.ID, current.IngressPhase, "failed", message)
	}
}

// activationBudgetExceeded reports whether a node has been failing to activate for longer than
// activationRetryBudget, starting the clock on the first failure it sees for that node.
func (m *Manager) activationBudgetExceeded(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	since, ok := m.activatingSince[id]
	if !ok {
		m.activatingSince[id] = m.now()
		return false
	}
	return m.now().Sub(since) >= activationRetryBudget
}
func (m *Manager) clearActivating(id string) {
	m.mu.Lock()
	delete(m.activatingSince, id)
	m.mu.Unlock()
}
func (m *Manager) phase(ctx context.Context, id, phase string) error {
	n, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return err
	}
	return m.c.Store.System().SetNodeIngressPhase(ctx, id, n.IngressPhase, phase, "")
}

// pluginError persists a WAF/JavaScript node error as the current phase's message, best
// effort: a node briefly offline or mid-transition simply keeps whatever message it had.
func (m *Manager) pluginError(ctx context.Context, id, message string) {
	n, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return
	}
	if len(message) > 1024 {
		message = message[:1024]
	}
	_ = m.c.Store.System().SetNodeIngressPhase(ctx, id, n.IngressPhase, n.IngressPhase, message)
}
func (m *Manager) send(ctx context.Context, id string, req *agentpb.ConfigureIngress) error {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	res, err := m.c.Agents.Send(cctx, id, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ConfigureIngress{ConfigureIngress: req}})
	if err != nil {
		return errors.New("ingress command failed; check the agent connection and retry")
	}
	if res.GetIngressCommitted() {
		return errAgentCommitted
	}
	if !res.GetOk() {
		return fmt.Errorf("ingress preparation: %s", res.GetError())
	}
	return nil
}

// errAgentCommitted: the agent refused a reset because its ingress is committed (the commit
// took effect and its acknowledgement was lost).
var errAgentCommitted = errors.New("the node already committed its ingress")

func (m *Manager) promote(ctx context.Context, id string) (result error) {
	original, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return err
	}
	opened := original.IngressPhase == "opening" || original.IngressPhase == "verifying"
	defer func() {
		if result == nil || !opened {
			return
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		n, e := m.c.Store.System().Node(rctx, id)
		// A node that reached "activating" is not rolled back here: the commit may have landed
		// without its acknowledgement, so Run retries activate (bounded by
		// activationRetryBudget, which rolls back when it runs out).
		if e == nil && !n.Ingress && n.IngressPhase != "activating" {
			_ = m.rollback(rctx, id, result.Error())
		}
	}()
	if m.c.Preflight != nil {
		if err := m.c.Preflight(ctx, *original); err != nil {
			return err
		}
	}
	if err := m.phase(ctx, id, "preparing"); err != nil {
		return err
	}
	if err := m.send(ctx, id, &agentpb.ConfigureIngress{}); err != nil {
		return err
	}
	opened = false
	if m.c.MeshSync != nil {
		if err := m.c.MeshSync(ctx); err != nil {
			return errors.New("mesh policy synchronization failed")
		}
	}
	if err := m.phase(ctx, id, "plugins"); err != nil {
		return err
	}
	m.c.WAF.OnHello(id)
	m.c.Moe.OnHello(id)
	var req *agentpb.ConfigureIngress
	for {
		var ready bool
		var err error
		req, ready, err = m.plugins(ctx, id)
		if err != nil {
			return err
		}
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			return errors.New("ingress components did not become ready; check Edge and plugin status, then retry")
		case <-time.After(2 * time.Second):
		}
	}
	if err := m.phase(ctx, id, "routes"); err != nil {
		return err
	}
	if err := m.c.RefreshNode(ctx, id); err != nil {
		return errors.New("certificates and routes were not confirmed; retry after fixing route errors")
	}
	// Settings may have changed while routes were applied. The local agent independently
	// checks the requested plugin versions and the current process's route confirmation.
	latest, ready, err := m.plugins(ctx, id)
	if err != nil || !ready || !proto.Equal(latest, req) {
		return errors.New("plugin configuration changed; retry preparation")
	}
	if err = m.phase(ctx, id, "opening"); err != nil {
		return err
	}
	opened = true
	req.Public = true
	if err = m.send(ctx, id, req); err != nil {
		return err
	}
	if err = m.c.RefreshNode(ctx, id); err != nil {
		return errors.New("public Traefik has not confirmed routes; retry")
	}
	if err = m.phase(ctx, id, "verifying"); err != nil {
		return err
	}
	n, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return err
	}
	if err = m.verify(ctx, *n); err != nil {
		return err
	}
	// Per-hostname backend verification, still in "verifying": its results decide which
	// hostnames the DNS view offers, never whether the node becomes an ingress. A store or
	// listing error here is logged and the hostnames stay "unchecked" (re-check later).
	if _, err := m.recordBackends(ctx, *n); err != nil && !errors.Is(err, core.ErrConflict) {
		m.log.Warn("ingress backend verification", "node", id, "err", err)
	}
	if err = m.phase(ctx, id, "activating"); err != nil {
		return err
	}
	return m.activate(ctx, id)
}

// activate commits the public listener. The admin-owned ingress flag and "ready" are written
// only once the Agent acknowledged the commit; from then on ordinary route/plugin/geo
// reconciliation includes the node (Changed). Retrying activation after a restart is safe even
// if the Agent already committed it.
func (m *Manager) activate(ctx context.Context, id string) error {
	req, ready, err := m.plugins(ctx, id)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("waiting for ingress components")
	}
	if err = m.c.RefreshNode(ctx, id); err != nil {
		return err
	}
	req.Public, req.Commit = true, true
	if err = m.send(ctx, id, req); err != nil {
		return err
	}
	if err = m.c.RefreshNode(ctx, id); err != nil {
		return err
	}
	if err = m.phase(ctx, id, "ready"); err != nil {
		return err
	}
	if m.c.Changed != nil {
		m.c.Changed()
	}
	return nil
}
func (m *Manager) rollback(ctx context.Context, id, message string) error {
	n, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return err
	}
	// Only "ready" sets the ingress flag (the Agent acknowledged the commit): such a node has a
	// committed public listener and must not be rolled back. Everything before, "activating"
	// included, can be.
	if n.Ingress {
		return core.ErrConflict
	}
	if len(message) > 1024 {
		message = message[:1024]
	}
	if err = m.c.Store.System().SetNodeIngressPhase(ctx, id, n.IngressPhase, "rolling_back", message); err != nil {
		return err
	}
	// Reset: this promotion never committed (rollback only ever runs before "ready"), so the
	// agent should stop looking like an ingress node after its next restart too, not just for
	// the rest of this process's lifetime.
	if err = m.send(ctx, id, &agentpb.ConfigureIngress{Reset_: true}); err != nil {
		if errors.Is(err, errAgentCommitted) {
			// The node listens publicly for good and refuses every reset: rolling back can
			// never finish. Go back to activating with a fresh budget; the commit is
			// idempotent and its acknowledgement is what was missing.
			m.clearActivating(id)
			return m.c.Store.System().SetNodeIngressPhase(ctx, id, "rolling_back", "activating", "the node already committed its ingress; finishing the activation")
		}
		return err
	}
	return m.c.Store.System().SetNodeIngressPhase(ctx, id, "rolling_back", "failed", message)
}
func (m *Manager) plugins(ctx context.Context, id string) (*agentpb.ConfigureIngress, bool, error) {
	w, err := m.c.WAF.Settings(ctx)
	if err != nil {
		return nil, false, err
	}
	j, err := m.c.Moe.Settings(ctx)
	if err != nil {
		return nil, false, err
	}
	g, err := m.c.Geo.Settings(ctx)
	if err != nil {
		return nil, false, err
	}
	req := &agentpb.ConfigureIngress{WafEnabled: w.Enabled, MoeEnabled: j.Enabled, GeoEnabled: g.Enabled, GeoRevision: g.Revision}
	// A WAF/JavaScript reconciliation failure (wrong agent release, unsupported architecture,
	// artifact staging, the agent refusing the command) otherwise never surfaces here: this loop
	// would just keep waiting until its context budget runs out and report the generic "did not
	// become ready" error. Surface the real cause into the phase message as soon as it is known.
	if w.Enabled {
		if e := m.c.WAF.NodeError(id); e != "" {
			m.pluginError(ctx, id, "WAF: "+e)
			return req, false, nil
		}
	}
	if j.Enabled {
		if e := m.c.Moe.NodeError(id); e != "" {
			m.pluginError(ctx, id, "JavaScript: "+e)
			return req, false, nil
		}
	}
	hb, ok := m.c.Agents.LastHeartbeat(id)
	if !ok || !m.c.Agents.Connected(id) || !hb.GetEdge().GetRunning() || !m.c.Agents.Capabilities(id).PanelRelay {
		return req, false, nil
	}
	n, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if n.OfflineState != "" {
		return nil, false, core.ErrConflict
	}
	for _, p := range []struct {
		enabled bool
		data    []byte
	}{{w.Enabled, hb.WafStatusJson}, {j.Enabled, hb.MoeStatusJson}} {
		if !p.enabled {
			continue
		}
		var s core.WAFPluginStatus
		if json.Unmarshal(p.data, &s) != nil || s.State != "running" || !s.Isolated || s.Version != n.Version {
			return req, false, nil
		}
	}
	data, _ := m.c.Agents.GeoStatus(id)
	var s core.GeoStatus
	_ = json.Unmarshal(data, &s)
	if !g.Enabled && s.State != "" && s.State != "disabled" {
		res, e := m.c.Agents.Send(ctx, id, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_GeoIp{GeoIp: &agentpb.SetGeoIP{Enabled: false, Revision: g.Revision}}})
		if e != nil || !res.GetOk() {
			return req, false, errors.New("could not stop disabled GeoIP preparation")
		}
		return req, false, nil
	}
	if g.Enabled {
		if s.State != "ready" || s.Revision != g.Revision || s.Version != core.GeoDatabaseVersion {
			res, e := m.c.Agents.Send(ctx, id, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_GeoIp{GeoIp: &agentpb.SetGeoIP{Enabled: true, Version: core.GeoDatabaseVersion, Revision: g.Revision}}})
			if e != nil || !res.GetOk() {
				return req, false, errors.New("GeoIP preparation failed")
			}
			return req, false, nil
		}
	}
	return req, true, nil
}
