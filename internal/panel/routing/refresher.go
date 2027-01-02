package routing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/panel/presence"
	"github.com/evumi/berth/internal/panel/store"
	"google.golang.org/protobuf/proto"
)

// ErrUnconfirmed means every node accepted the routes but at least one could not see them in
// Traefik's API in time (the agent waits 15 s). The config file is written and Traefik usually
// catches up; callers decide whether that blocks them.
var ErrUnconfirmed = errors.New("Traefik has not confirmed the new routes yet")

// ErrPanelLoopback is safe to show to an administrator preparing a remote ingress.
var ErrPanelLoopback = errors.New("panel HTTP is only reachable on loopback; configure berth-panel --http with the control node's mesh IP and HTTP port before preparing a remote ingress")

// Sender delivers one command to a node's agent and waits for its result.
type Sender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// IngressLister lists online ingress nodes (the scheduler).
type IngressLister interface {
	IngressNodes(ctx context.Context) ([]core.Node, error)
}

// CertKeys decrypts certificate private keys stored encrypted with the master key
// (*secrets.Box satisfies it).
type CertKeys interface {
	OpenCertKey(certID string, cipherText, nonce []byte) ([]byte, error)
}

// Refresher renders the route table and pushes it to ingress agents. It implements
// core.RouteRefresher. Rendering is serialized (r.mu); pushes run outside the lock with one
// queue per node, so versions reach each agent in order and a slow node holds up no one else.
type Refresher struct {
	store   store.Store
	sender  Sender
	ingress IngressLister
	keys    CertKeys
	opts    Options
	log     *slog.Logger
	timeout time.Duration

	mu       sync.Mutex // guards everything below; never held across an agent call
	lastHash string
	lastVer  string
	seq      int64 // last version sequence handed out; persisted in opts.SeqFile
	seqErr   bool  // warned once about an unwritable SeqFile
	now      func() time.Time
	// isControl tells the control node (the panel host) from other ingress nodes; nil: every
	// node is the control node (single node).
	isControl func(core.Node) bool
	warned    map[string]bool      // remote ingress nodes warned about a loopback-only panel
	edge      EdgeSource           // preview protection and toolbar; nil: no edge routes
	storage   StorageSource        // public bucket domains; nil: all go to the panel's proxy
	members   StorageMembersSource // storage cluster members; nil: no cluster
	wafCaps   interface{ WAF(string) bool }
	onPush    func() // called before every push; must not block
	moeCaps   interface{ Moe(string) bool }
	relayCaps RelayCaps // which nodes' agents serve the panel relay; nil: none
	// servingControl is the ID of the control node whose Traefik confirmed routes that end
	// the mesh's names at its own Headscale; the other ingress nodes pass the names on to
	// that node only (relayedPassthrough). It is kept in the store (meshRelayControlKey), so
	// a panel that restarts goes on from it; servingLoaded: it was read.
	servingControl string
	servingLoaded  bool
	nodes          map[string]*nodeState
	// pushed is told every node that confirmed a push (the ingress manager re-verifies the
	// node's backends after a deployment changed instances); nil: nobody.
	pushed func(nodeID string)
	// Direct sandbox data-plane routing (P2d): one static path-prefix route per online node.
	sandboxDataMu     sync.RWMutex
	sandboxDataDomain string
	sandboxDataPorts  SandboxDataPortSource

	// clock decides whether a disconnected node still serves (presence); shared rule with the
	// east-west proxies. refreshAt holds the one-shot re-render armed for each node's window end.
	clock     presence.Clock
	refreshMu sync.Mutex // guards refreshAt; input runs under mu, so it cannot take mu again
	refreshAt map[string]*time.Timer

	// One pending re-push after a failed push (scheduleRetry); later failures coalesce into it.
	retryMu   sync.Mutex
	retryT    *time.Timer
	retryN    int // consecutive failed rounds: the delay doubles from retryBase up to retryMax
	retryBase time.Duration
	retryMax  time.Duration
}

// SandboxDataPortSource reports the active direct sandbox data-plane TCP port for a worker node
// (0 when no active sandboxes are running on that node).
type SandboxDataPortSource interface {
	SandboxDataPort(nodeID string) int
}

// SetSandboxData configures the P2d direct sandbox data-plane hostname (e.g. sbx.<baseDomain>)
// and live node port source (*agentsrv.Registry).
func (r *Refresher) SetSandboxData(domain string, src SandboxDataPortSource) {
	r.sandboxDataMu.Lock()
	r.sandboxDataDomain = strings.ToLower(strings.TrimSpace(domain))
	r.sandboxDataPorts = src
	r.sandboxDataMu.Unlock()
}

// RelayCaps tells whether a node's current agent connection serves the panel relay
// (agentsrv.Registry.Capabilities). Other nodes get the panel backends directly.
type RelayCaps interface {
	PanelRelay(nodeID string) bool
}

// SetRelayCaps installs the relay capability lookup. Call before the first push; nil: no node has
// the relay.
func (r *Refresher) SetRelayCaps(c RelayCaps) {
	r.mu.Lock()
	r.relayCaps = c
	r.mu.Unlock()
}

func (r *Refresher) SetMoeCaps(c interface{ Moe(string) bool }) {
	r.mu.Lock()
	r.moeCaps = c
	r.mu.Unlock()
}
func (r *Refresher) SetWAFCaps(c interface{ WAF(string) bool }) {
	r.mu.Lock()
	r.wafCaps = c
	r.mu.Unlock()
}

// wafRules reports whether the node's agent evaluates WAF custom rules. A capability source
// that does not know the question (WAFRules missing) counts as "no".
func (r *Refresher) wafRules(nodeID string) bool {
	c, ok := r.wafCaps.(interface{ WAFRules(string) bool })
	return ok && c.WAFRules(nodeID)
}

// wafRate reports whether the node's agent enforces rate rules; unknown counts as "no".
func (r *Refresher) wafRate(nodeID string) bool {
	c, ok := r.wafCaps.(interface{ WAFRateLimit(string) bool })
	return ok && c.WAFRateLimit(nodeID)
}

// wafAPIRoutes reports whether the node's agent understands API routes, exact exclusion paths and
// gateway keys; unknown counts as "no".
func (r *Refresher) wafAPIRoutes(nodeID string) bool {
	c, ok := r.wafCaps.(interface{ WAFAPIRoutes(string) bool })
	return ok && c.WAFAPIRoutes(nodeID)
}

// SetOnPush installs a callback run before every route push (placement-aware DNS follows the
// same instance changes). It must not block.
func (r *Refresher) SetOnPush(f func()) {
	r.mu.Lock()
	r.onPush = f
	r.mu.Unlock()
}

// NewRefresher wires a Refresher. timeout bounds one push to one node (default 60 s; the agent
// waits for Traefik to load the config before it confirms).
func NewRefresher(st store.Store, sender Sender, ingress IngressLister, keys CertKeys, opts Options, log *slog.Logger) *Refresher {
	if log == nil {
		log = slog.Default()
	}
	r := &Refresher{store: st, sender: sender, ingress: ingress, keys: keys, opts: opts, log: log, timeout: 60 * time.Second, now: time.Now,
		warned: map[string]bool{}, nodes: map[string]*nodeState{}, refreshAt: map[string]*time.Timer{},
		retryBase: 2 * time.Second, retryMax: time.Minute}
	r.clock = presence.Clock{Now: func() time.Time { return r.now() }, Grace: opts.DisconnectGrace}
	r.seq = r.loadSeq()
	return r
}

// loadSeq reads the persisted sequence. Without one (first start, or an older panel that used
// wall-clock versions) it starts at the current time in milliseconds, which is past those.
func (r *Refresher) loadSeq() int64 {
	if r.opts.SeqFile != "" {
		if b, err := os.ReadFile(r.opts.SeqFile); err == nil {
			if n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return time.Now().UnixMilli()
}

func (r *Refresher) saveSeq() {
	if r.opts.SeqFile == "" {
		return
	}
	tmp := r.opts.SeqFile + ".tmp"
	err := os.WriteFile(tmp, []byte(strconv.FormatInt(r.seq, 10)+"\n"), 0o600)
	if err == nil {
		err = os.Rename(tmp, r.opts.SeqFile)
	}
	if err != nil && !r.seqErr {
		r.seqErr = true
		r.log.Warn("could not persist the route version sequence", "file", r.opts.SeqFile, "err", err)
	}
}

// SetPushed installs the callback told after every push a node confirmed. Call before the
// first push.
func (r *Refresher) SetPushed(f func(nodeID string)) {
	r.mu.Lock()
	r.pushed = f
	r.mu.Unlock()
}

// SetControl installs the control node test (multi-ingress). Call before the first push.
func (r *Refresher) SetControl(f func(core.Node) bool) {
	r.mu.Lock()
	r.isControl = f
	r.mu.Unlock()
}

var _ core.RouteRefresher = (*Refresher)(nil)

// Build loads the route table from the store and renders the control node's document.
func (r *Refresher) Build(ctx context.Context) (*Rendered, error) {
	in, err := r.input(ctx)
	if err != nil {
		return nil, err
	}
	o := r.opts
	if o.StandbyPanelBackends, err = r.PanelBackends(ctx); err != nil {
		return nil, err
	}
	return Render(in, o)
}

// input keeps healthy instances on draining nodes until their replacements are ready, and on
// nodes whose agent stream dropped for as long as presence says they may be back (their
// containers keep running; an agent self-update restart must not empty the routes). Nodes past
// that window and completed offline nodes cannot serve backends.
func (r *Refresher) input(ctx context.Context) (Input, error) {
	in, _, err := r.inputWithNodes(ctx)
	return in, err
}

func (r *Refresher) inputWithNodes(ctx context.Context) (Input, []core.Node, error) {
	rc := newRefreshCache(r.store)
	ctx = withRefreshCache(ctx, rc)
	sys := rc.System()
	insts, err := sys.AllLiveInstances(ctx)
	if err != nil {
		return Input{}, nil, fmt.Errorf("load instances: %w", err)
	}
	nodes, err := sys.ListNodes(ctx)
	if err != nil {
		return Input{}, nil, fmt.Errorf("load nodes: %w", err)
	}
	outOfService := map[string]bool{}
	for _, n := range nodes {
		if !r.clock.Serving(n) {
			outOfService[n.ID] = true
			continue
		}
		if n.Status != core.NodeOnline {
			r.refreshWhenWindowEnds(n)
		}
	}
	insts = slices.DeleteFunc(insts, func(i core.Instance) bool { return outOfService[i.NodeID] })
	domains, err := sys.AllDomains(ctx)
	if err != nil {
		return Input{}, nil, fmt.Errorf("load domains: %w", err)
	}
	certs, err := sys.Certificates(ctx)
	if err != nil {
		return Input{}, nil, fmt.Errorf("load certificates: %w", err)
	}
	services := map[string]core.Service{}
	missing := map[string]bool{}
	for _, i := range insts {
		if _, ok := services[i.ServiceID]; ok || missing[i.ServiceID] {
			continue
		}
		sv, err := rc.Org(i.OrgID).Service(ctx, i.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			missing[i.ServiceID] = true
			continue
		}
		if err != nil {
			return Input{}, nil, fmt.Errorf("load service %s: %w", i.ServiceID, err)
		}
		services[sv.ID] = *sv
	}
	// Certificates remain routable before the first deploy and while a preview is archived.
	for _, d := range domains {
		if _, ok := services[d.ServiceID]; ok || missing[d.ServiceID] {
			continue
		}
		svc, err := rc.Org(d.OrgID).Service(ctx, d.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return Input{}, nil, err
		}
		services[svc.ID] = *svc
	}
	sleeping, previews, err := r.environmentKindsWithStore(ctx, rc, domains)
	if err != nil {
		return Input{}, nil, err
	}
	hasRoutableProd := map[string]bool{}
	for _, i := range insts {
		if !previews[i.EnvironmentID] && Routable(i) {
			hasRoutableProd[i.ServiceID] = true
		}
	}
	sleepingServices := map[string]bool{}
	for _, sv := range services {
		if sv.Deleting || sv.Paused || !sv.Public || !sv.ScaleToZeroActive() {
			continue
		}
		if sv.Sleeping {
			sleepingServices[sv.ID] = true
			continue
		}
		if hasRoutableProd[sv.ID] {
			continue
		}
		// Only route non-sleeping Scale-to-Zero services to the auto-wake page while a
		// TriggerWake deployment is actually in progress (never turn a crashed awake service
		// into an infinite wake loop).
		for _, dm := range domains {
			if dm.ServiceID != sv.ID || previews[dm.EnvironmentID] {
				continue
			}
			if deps, derr := r.store.Org(sv.OrgID).Deployments(ctx, sv.ID, dm.EnvironmentID, 5); derr == nil {
				for _, dep := range deps {
					if dep.Trigger == core.TriggerWake && dep.InProgress() {
						sleepingServices[sv.ID] = true
						break
					}
				}
			}
			break
		}
	}
	statusHosts, err := sys.StatusPageCustomDomains(ctx)
	if err != nil {
		return Input{}, nil, fmt.Errorf("load status page domains: %w", err)
	}
	sandboxRoutes, err := sys.AllActiveSandboxPreviewRoutes(ctx)
	if err != nil {
		return Input{}, nil, fmt.Errorf("load sandbox preview routes: %w", err)
	}
	sandboxRoutes = slices.DeleteFunc(sandboxRoutes, func(sr core.SandboxPreviewRoute) bool {
		return sr.NodeID != "" && outOfService[sr.NodeID]
	})
	in := Input{Instances: insts, Services: services, Domains: domains, Certs: certs, Now: r.now(), Sleeping: sleeping, SleepingServices: sleepingServices, Previews: previews, StatusPageHosts: statusHosts, SandboxPreviewRoutes: sandboxRoutes}
	r.sandboxDataMu.RLock()
	sbxDomain := r.sandboxDataDomain
	sbxPorts := r.sandboxDataPorts
	r.sandboxDataMu.RUnlock()
	if sbxDomain != "" && sbxPorts != nil {
		in.SandboxDataDomain = sbxDomain
		for _, n := range nodes {
			if outOfService[n.ID] || n.BackendIP == "" {
				continue
			}
			port := sbxPorts.SandboxDataPort(n.ID)
			if port <= 0 {
				continue
			}
			in.SandboxDataNodes = append(in.SandboxDataNodes, SandboxDataNode{
				NodeID:      n.ID,
				BackendAddr: net.JoinHostPort(n.BackendIP, strconv.Itoa(port)),
			})
		}
	}
	if r.edge != nil {
		if in.Edge, err = r.edge.EdgeInput(ctx, domains); err != nil {
			return Input{}, nil, fmt.Errorf("edge table: %w", err)
		}
	}
	if r.storage != nil {
		if in.Storage, err = r.storage.StorageHosts(ctx, domains); err != nil {
			return Input{}, nil, fmt.Errorf("storage hosts: %w", err)
		}
	}
	if r.members != nil {
		if in.StorageMembers, err = r.members.StorageMembers(ctx); err != nil {
			return Input{}, nil, fmt.Errorf("storage members: %w", err)
		}
		in.NodeRegions = map[string]string{}
		for _, n := range nodes {
			if n.Region != "" {
				in.NodeRegions[n.ID] = n.Region
			}
		}
	}
	if statics, err := sys.AllLiveStaticDeployments(ctx); err != nil {
		return Input{}, nil, fmt.Errorf("load live static deployments: %w", err)
	} else if len(statics) > 0 {
		in.StaticDeployments = make(map[[2]string]core.LiveStaticDeployment, len(statics))
		for _, sd := range statics {
			key := [2]string{sd.ServiceID, sd.EnvironmentID}
			if _, exists := in.StaticDeployments[key]; !exists {
				in.StaticDeployments[key] = sd
			}
		}
	}
	return in, nodes, nil
}

func (r *Refresher) control(n core.Node) bool { return r.isControl == nil || r.isControl(n) }

// CheckIngressBackend rejects a control-node-only origin before a remote worker
// installs anything or opens ports. Loopback on that worker is not this panel.
func (r *Refresher) CheckIngressBackend(ctx context.Context, n core.Node) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	backend := r.remoteOptions(ctx).PanelBackend
	if !r.control(n) && isLoopbackURL(backend) {
		return fmt.Errorf("%w: %w", ErrPanelLoopback, core.ErrInvalid)
	}
	return nil
}

// remoteOptions are the options of ingress nodes other than the control node: the panel over
// the mesh, and the mesh's public names passed on to the control node's ingress (Headscale
// and its STUN port live on the control node).
func (r *Refresher) remoteOptions(ctx context.Context) Options {
	nodes, err := r.store.System().ListNodes(ctx)
	return r.remoteOptionsWithNodes(ctx, nodes, err)
}

func (r *Refresher) remoteOptionsWithNodes(ctx context.Context, nodes []core.Node, err error) Options {
	o := r.opts
	// Folded into Passthrough with the control node's address: loopback on another node is
	// not the panel.
	o.Passthrough, o.AgentPassthrough = r.relayedPassthrough(ctx, nodes), nil
	switch {
	case o.RemotePanelBackend != "":
		o.PanelBackend = o.RemotePanelBackend
	case o.RemotePanelPort > 0:
		if err != nil {
			break
		}
		for _, n := range nodes {
			ip, err := netip.ParseAddr(n.BackendIP)
			if err == nil && !ip.IsLoopback() && !ip.IsUnspecified() && r.control(n) {
				o.PanelBackend = "http://" + net.JoinHostPort(ip.String(), strconv.Itoa(o.RemotePanelPort))
				break
			}
		}
	}
	return o
}

// environmentKinds finds the preview environments that are asleep or (re)starting, so their
// hostnames without a routed instance point at the panel's wake page instead of a 404, and every
// preview environment, whose hostnames are kept out of search engines.
func (r *Refresher) environmentKinds(ctx context.Context, domains []core.Domain) (asleep, previews map[string]bool, err error) {
	return r.environmentKindsWithStore(ctx, r.store, domains)
}

func (r *Refresher) environmentKindsWithStore(ctx context.Context, st store.Store, domains []core.Domain) (asleep, previews map[string]bool, err error) {
	asleep, previews = map[string]bool{}, map[string]bool{}
	seen := map[string]bool{}
	for _, d := range domains {
		if seen[d.EnvironmentID] {
			continue
		}
		seen[d.EnvironmentID] = true
		e, err := st.Org(d.OrgID).Environment(ctx, d.EnvironmentID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("load environment %s: %w", d.EnvironmentID, err)
		}
		if e.Kind != core.EnvPreview {
			continue
		}
		previews[e.ID] = true
		if e.Status == core.EnvSleeping || e.Status == core.EnvActive || e.Status == core.EnvArchiving || e.Status == core.EnvArchived {
			asleep[e.ID] = true
		}
	}
	return asleep, previews, nil
}

// refreshWhenWindowEnds arms one re-render for the moment a disconnected node's reconnect
// window ends, so its backends leave the routes then even if nothing else changes. A node that
// comes back cancels nothing: the re-render finds it online and keeps it.
func (r *Refresher) refreshWhenWindowEnds(n core.Node) {
	until := r.clock.Until(n)
	if until.IsZero() {
		return
	}
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	if t := r.refreshAt[n.ID]; t != nil {
		t.Stop()
	}
	r.refreshAt[n.ID] = time.AfterFunc(max(until.Sub(r.now()), 0)+time.Second, func() {
		r.refreshMu.Lock()
		delete(r.refreshAt, n.ID)
		r.refreshMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		defer cancel()
		if err := r.RefreshRoutes(ctx); err != nil {
			r.log.Warn("refresh routes after a node's reconnect window", "node", n.ID, "err", err)
		}
	})
}

// RefreshRoutes pushes the current routes to every online ingress node and waits until each
// confirms. It returns an error naming every node that failed.
func (r *Refresher) RefreshRoutes(ctx context.Context) error {
	nodes, err := r.ingress.IngressNodes(ctx)
	if err != nil {
		return err
	}
	r.forgetDeparted(ctx, nodes)
	return r.push(ctx, nodes, false)
}

// Converge pushes the current routes to every online ingress node that has not confirmed them
// yet, and skips the ones that have. A node's backends leave and re-enter every ingress node's
// table (disconnect grace, startup window, a reconnect), so a change seen by one node is a
// change for all of them; callers that cannot tell whether anything changed call this instead
// of pushing to one node only.
func (r *Refresher) Converge(ctx context.Context) error {
	nodes, err := r.ingress.IngressNodes(ctx)
	if err != nil {
		r.scheduleRetry()
		return err
	}
	r.forgetDeparted(ctx, nodes)
	return r.push(ctx, nodes, true)
}

// RefreshNode pushes the current routes to one node (an ingress agent that just connected). A
// reconnect starts the node's degraded accounting afresh: it must confirm again, with a new
// grace period, before deployments stop waiting for it.
func (r *Refresher) RefreshNode(ctx context.Context, nodeID string) error {
	n, err := r.store.System().Node(ctx, nodeID)
	if err != nil {
		n = &core.Node{ID: nodeID}
	}
	r.resetDegraded(ctx, nodeID)
	return r.push(ctx, []core.Node{*n}, false)
}

// forgetDeparted resets the degraded state of nodes that are no longer ingress nodes online
// (disconnected or removed), so a node that comes back is not excused from its first push, nor
// skipped by Converge for a version it confirmed before it left.
func (r *Refresher) forgetDeparted(ctx context.Context, nodes []core.Node) {
	r.mu.Lock()
	var gone []string
	for id, ns := range r.nodes {
		if ns.unconfirmed > 0 || !ns.degradedSince.IsZero() || ns.warned || ns.applied != "" {
			if !slices.ContainsFunc(nodes, func(n core.Node) bool { return n.ID == id }) {
				gone = append(gone, id)
			}
		}
	}
	r.mu.Unlock()
	for _, id := range gone {
		r.resetDegraded(ctx, id)
	}
}

func (r *Refresher) resetDegraded(ctx context.Context, id string) {
	r.mu.Lock()
	ns := r.nodes[id]
	warned := false
	if ns != nil {
		warned = ns.warned
		ns.unconfirmed, ns.degradedSince, ns.applied = 0, time.Time{}, ""
	}
	r.mu.Unlock()
	if warned {
		r.setWarning(ctx, id, ns, false)
	}
}

// snapshot renders the current route table and the message for each node under r.mu, so
// versions are handed out in the order of the store reads they describe. seq is the sequence
// of the version (newer snapshots have a sequence at least as large).
type snapshot struct {
	msgs map[string]*agentpb.ApplyRoutes
	seq  int64
}

func (r *Refresher) snapshot(ctx context.Context, nodes []core.Node) (*snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	in, allNodes, err := r.inputWithNodes(ctx)
	if err != nil {
		return nil, err
	}
	standby, err := r.PanelBackends(ctx)
	if err != nil {
		return nil, err
	}
	base := r.opts
	base.StandbyPanelBackends = standby
	prep := prepareRender(in)
	if len(nodes) == 0 {
		if _, err := prep.render(base); err != nil {
			return nil, err
		}
		return &snapshot{}, nil // rendered only to report a broken table; no version handed out
	}
	// Ingress nodes other than the control node get their own variant (panel over the mesh,
	// the passthrough names sent on to the control node), nodes without a running edge proxy
	// theirs (Options.NoEdge), and nodes
	// whose agent serves the panel relay theirs (Options.PanelRelay). One version covers them
	// all, so it changes when any does.
	type variant struct {
		remote, noEdge, relay, noWAF, noWAFRules, noWAFRate, noWAFAPIRoutes, noMoe, noEdgeStorage, noStaticEdge bool
		noStaticWaiting                                                                         bool
		tag                                                                                     string
	}
	// The version covers every ingress node, not only the ones this push targets, so a push to
	// one node does not change the version of an unchanged table.
	every, err := r.ingress.IngressNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if !slices.ContainsFunc(every, func(e core.Node) bool { return e.ID == n.ID }) {
			every = append(every, n)
		}
	}
	renders := map[variant]*Rendered{}
	of := map[string]variant{}
	var remoteBase Options
	var remoteReady bool
	for _, n := range every {
		v := variant{noMoe: r.moeCaps == nil || !r.moeCaps.Moe(n.ID), noWAF: r.wafCaps == nil || !r.wafCaps.WAF(n.ID), noWAFRules: !r.wafRules(n.ID), noWAFRate: !r.wafRate(n.ID), noWAFAPIRoutes: !r.wafAPIRoutes(n.ID), noEdgeStorage: !r.edgeStorage(n.ID), noStaticEdge: !r.staticEdge(n.ID), noStaticWaiting: !r.staticWaiting(n.ID), remote: !r.control(n), noEdge: !n.EdgeProxy, relay: r.relayCaps != nil && r.relayCaps.PanelRelay(n.ID), tag: errorpage.NodeTag(n.ID)}
		of[n.ID] = v
		if _, ok := renders[v]; ok {
			continue
		}
		o := base
		if v.remote {
			if !remoteReady {
				remoteBase = r.remoteOptionsWithNodes(ctx, allNodes, nil)
				remoteBase.StandbyPanelBackends = standby
				remoteReady = true
			}
			o = remoteBase
		}
		o.NoWAF = v.noWAF
		o.NoWAFRules = v.noWAFRules
		o.NoWAFRate = v.noWAFRate
		o.NoWAFAPIRoutes = v.noWAFAPIRoutes
		o.NoEdgeStorage = v.noEdgeStorage
		o.NoStaticEdge = v.noStaticEdge
		o.NoStaticWaiting = v.noStaticWaiting
		o.NoMoe = v.noMoe
		o.NoEdge, o.NodeTag, o.PanelRelay = v.noEdge, v.tag, v.relay
		o.NodeID = n.ID // the tag is per node, so this variant is this node's alone
		if renders[v], err = prep.render(o); err != nil {
			return nil, err
		}
		if v.remote && isLoopbackURL(o.PanelBackend) && !r.warned[n.ID] {
			r.warned[n.ID] = true
			r.log.Warn("ingress node is not the control node, but the panel is reachable on loopback only: its panel route and ACME HTTP-01 answers will fail; start berth-panel with --http <control node mesh IP>:7000",
				"node", n.ID)
		}
	}
	// Each node's X-Berth-Id names it, so every node has its own document. The hash walks the
	// nodes in ID order to stay deterministic.
	byID := slices.Clone(every)
	slices.SortFunc(byID, func(a, b core.Node) int { return strings.Compare(a.ID, b.ID) })
	hash := renders[of[byID[0].ID]].Hash
	for _, n := range byID[1:] {
		hash = combinedHash(hash, renders[of[n.ID]].Hash)
	}
	ver := r.version(hash)
	certCache := make(map[string]*agentpb.CertFile, len(in.Certs))
	msgs := map[variant]*agentpb.ApplyRoutes{}
	for v, x := range renders {
		if msgs[v], err = r.messageWithCerts(x, ver, certCache); err != nil {
			return nil, err
		}
	}
	if in.Edge != nil && in.Edge.Computed != nil {
		in.Edge.Computed(ver)
	}
	s := &snapshot{msgs: map[string]*agentpb.ApplyRoutes{}, seq: r.seq}
	for _, n := range nodes {
		s.msgs[n.ID] = msgs[of[n.ID]]
	}
	return s, nil
}

// push renders the routes under the lock and sends them outside it, to every node in
// parallel, so one slow or unconfirming ingress never holds up pushes to the others (nor
// other callers: each node has its own queue, see pushNode). A node that already runs a newer
// version (a previous panel process, or the clock stepped back before the sequence was
// persisted) ignores ours: that is not a confirmation, so the sequence is moved past the
// agent's version and the routes are rendered and pushed again. With skipCurrent a node that
// already confirmed the rendered version is not sent it again (Converge). A push that fails
// for a node still connected arms a retry (scheduleRetry), so no node keeps old routes until
// the next unrelated change.
func (r *Refresher) push(ctx context.Context, nodes []core.Node, skipCurrent bool) error {
	r.mu.Lock()
	onPush := r.onPush
	r.mu.Unlock()
	if onPush != nil {
		onPush()
	}
	if len(nodes) == 0 {
		// Still render: a broken route table is an error even without an ingress node.
		if _, err := r.snapshot(ctx, nil); err != nil {
			return err
		}
		r.log.Warn("no ingress node is online; routes will be pushed when one connects")
		return nil
	}
	results := map[string]error{}
	pending := nodes
	for round := 0; ; round++ {
		snap, err := r.snapshot(ctx, pending)
		if err != nil {
			r.scheduleRetry()
			return err
		}
		type res struct {
			node string
			err  error
		}
		out := make(chan res, len(pending))
		for _, n := range pending {
			go func(id string) { out <- res{id, r.pushNode(ctx, id, snap.msgs[id], snap.seq, skipCurrent)} }(n.ID)
		}
		var stale []core.Node
		var newest int64
		byID := map[string]core.Node{}
		for _, n := range pending {
			byID[n.ID] = n
		}
		for range pending {
			x := <-out
			var se *staleError
			if errors.As(x.err, &se) && round < 2 {
				stale = append(stale, byID[x.node])
				newest = max(newest, se.seq)
				continue
			}
			results[x.node] = x.err
		}
		if len(stale) == 0 {
			break
		}
		r.mu.Lock()
		r.seq = max(r.seq, newest)
		r.lastHash = "" // the next snapshot gets a fresh version past the agent's
		r.mu.Unlock()
		ids := make([]string, len(stale))
		for i, n := range stale {
			ids[i] = n.ID
		}
		r.log.Warn("ingress node(s) run a newer route version; re-pushing with a higher one", "nodes", ids)
		pending = stale
	}
	r.dropDisconnected(ctx, results)
	var failed, unconfirmed []string
	var errs []error
	for id, err := range results {
		switch {
		case err == nil:
		case errors.Is(err, ErrUnconfirmed):
			if r.excused(id) {
				continue
			}
			unconfirmed = append(unconfirmed, id)
		default:
			failed = append(failed, id)
			errs = append(errs, err)
		}
	}
	sort.Strings(failed)
	sort.Strings(unconfirmed)
	if len(failed) > 0 {
		r.scheduleRetry()
	} else {
		r.retrySucceeded()
	}
	if len(failed) > 0 {
		return fmt.Errorf("routes not applied by ingress node(s) %v: %w", failed, errors.Join(errs...))
	}
	if len(unconfirmed) > 0 {
		return fmt.Errorf("ingress node(s) %v: %w", unconfirmed, ErrUnconfirmed)
	}
	return nil
}

// dropDisconnected removes failed pushes to nodes that are no longer connected ingress nodes:
// a node that disconnects during a push drops out like one that was gone before it (it gets
// the routes on reconnect, RefreshNode), instead of failing the caller.
func (r *Refresher) dropDisconnected(ctx context.Context, results map[string]error) {
	failed := false
	for _, err := range results {
		if err != nil && !errors.Is(err, ErrUnconfirmed) {
			failed = true
		}
	}
	if !failed || ctx.Err() != nil {
		return
	}
	cur, err := r.ingress.IngressNodes(ctx)
	if err != nil {
		return
	}
	for id, err := range results {
		if err == nil || errors.Is(err, ErrUnconfirmed) || slices.ContainsFunc(cur, func(n core.Node) bool { return n.ID == id }) {
			continue
		}
		// A node being promoted to ingress (preparing...verifying) is never in IngressNodes
		// (Ingress is set only after verification), but it is online and expected to confirm
		// routes; a real push failure there must reach the promotion manager, not be excused as
		// a disconnect.
		if n, e := r.store.System().Node(ctx, id); e == nil && n.PreparingIngress() {
			continue
		}
		r.log.Info("ingress node disconnected during a route push; it gets the routes when it reconnects", "node", id, "err", err)
		delete(results, id)
		r.resetDegraded(ctx, id)
	}
}

// nodeState is what the refresher knows about one ingress node.
type nodeState struct {
	sem chan struct{} // one push at a time per node, so versions reach it in order
	// sentSeq/sentErr: the newest snapshot pushed to the node and its result. A push of an
	// older snapshot that waited behind it is covered by it (it was rendered later, from a
	// store that already had the older caller's changes) and is not sent.
	sentSeq int64
	sentErr error
	// applied is the version the node last confirmed; "" once it left or reconnected (its
	// agent may hold anything then).
	applied string
	// unconfirmed counts consecutive pushes the node accepted but did not confirm; at
	// DegradedAfter the node is degraded since degradedSince.
	unconfirmed   int
	degradedSince time.Time
	warned        bool // WarnRoutesUnconfirmed was added to the node's warnings
}

func (r *Refresher) nodeState(id string) *nodeState {
	r.mu.Lock()
	defer r.mu.Unlock()
	ns := r.nodes[id]
	if ns == nil {
		ns = &nodeState{sem: make(chan struct{}, 1)}
		r.nodes[id] = ns
	}
	return ns
}

// pushNode sends one snapshot to one node, after the pushes to that node queued before it.
// With skipCurrent a node that already confirmed msg's version gets nothing.
func (r *Refresher) pushNode(ctx context.Context, id string, msg *agentpb.ApplyRoutes, seq int64, skipCurrent bool) error {
	ns := r.nodeState(id)
	select {
	case ns.sem <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", id, ctx.Err())
	}
	defer func() { <-ns.sem }()
	r.mu.Lock()
	covered, prev := ns.sentSeq > seq, ns.sentErr
	current := ns.applied != "" && ns.applied == msg.GetVersion()
	r.mu.Unlock()
	if covered {
		return prev
	}
	if skipCurrent && current {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, r.timeout)
	err := r.pushOne(cctx, id, msg)
	timedOut := cctx.Err() != nil
	cancel()
	if ctx.Err() != nil && err != nil {
		// Cut short by this caller's own context: says nothing about the node, so it is not
		// recorded (and covers no older push queued behind it, whose caller still waits).
		return err
	}
	if err != nil && timedOut {
		// Connected but no answer within the push timeout (a hung agent or Traefik): like an
		// unconfirmed push, it counts towards the degraded state instead of failing every
		// caller forever.
		err = fmt.Errorf("%s: no answer within %s: %w", id, r.timeout, ErrUnconfirmed)
	}
	r.record(ctx, id, ns, seq, msg.GetVersion(), err)
	return err
}

// record keeps the node's last result and its degraded state.
func (r *Refresher) record(ctx context.Context, id string, ns *nodeState, seq int64, version string, err error) {
	var se *staleError
	r.mu.Lock()
	if seq >= ns.sentSeq && !errors.As(err, &se) {
		ns.sentSeq, ns.sentErr = seq, err
		if err == nil {
			ns.applied = version
		}
	}
	now := r.now()
	degraded, recovered := false, false
	pushed := r.pushed
	switch {
	case err == nil:
		ns.unconfirmed = 0
		recovered = !ns.degradedSince.IsZero() || ns.warned
		ns.degradedSince = time.Time{}
	case errors.Is(err, ErrUnconfirmed):
		ns.unconfirmed++
		if ns.unconfirmed >= r.degradedAfter() && ns.degradedSince.IsZero() {
			ns.degradedSince = now
			r.log.Warn("ingress node keeps not confirming routes: marked degraded; deployments stop waiting for it after the grace period, and pushes continue",
				"node", id, "unconfirmed_pushes", ns.unconfirmed, "grace", r.degradedGrace())
		}
		degraded = !ns.degradedSince.IsZero()
	}
	r.mu.Unlock()
	switch {
	case degraded:
		r.setWarning(ctx, id, ns, true)
	case recovered:
		r.log.Info("ingress node confirms routes again", "node", id)
		r.setWarning(ctx, id, ns, false)
	}
	if err == nil && pushed != nil {
		pushed(id)
	}
	if err == nil {
		r.controlConfirmed(ctx, id)
	}
}

// meshRelayControlKey is the system setting naming the control node that confirmed its
// routes (servingControl). It names a node, so it means nothing to a panel on another
// machine: one that was moved or restored elsewhere starts without it, which is the one
// time the other nodes must wait (see relayedPassthrough).
const meshRelayControlKey = "mesh_relay_control"

// servingControlID reads servingControl once. The caller holds r.mu.
func (r *Refresher) servingControlID(ctx context.Context) string {
	if !r.servingLoaded {
		b, err := r.store.System().SystemSetting(ctx, meshRelayControlKey)
		if err == nil {
			r.servingControl = strings.TrimSpace(string(b))
		}
		// A failed read is asked again; "not set" is an answer.
		r.servingLoaded = err == nil || errors.Is(err, core.ErrNotFound)
	}
	return r.servingControl
}

// controlConfirmed notes that the control node confirmed routes from this panel, the first
// time for that node, and renders again for the other ingress nodes, which may pass the
// mesh's names on to it from now on. It is remembered across restarts of the panel: a
// restart must not take the names away from the other ingress nodes until the control
// node's agent is back.
func (r *Refresher) controlConfirmed(ctx context.Context, id string) {
	r.mu.Lock()
	isControl := r.isControl
	skip := len(r.opts.passthrough()) == 0 || isControl == nil || r.servingControlID(ctx) == id
	r.mu.Unlock()
	if skip {
		return
	}
	n, err := r.store.System().Node(ctx, id)
	if err != nil || !isControl(*n) {
		return
	}
	if err := r.store.System().PutSystemSetting(context.WithoutCancel(ctx), meshRelayControlKey, []byte(id)); err != nil {
		r.log.Warn("remember that the control node serves the mesh's names", "err", err)
	}
	r.mu.Lock()
	first := r.servingControl != id
	r.servingControl, r.servingLoaded = id, true
	r.mu.Unlock()
	if !first {
		return
	}
	time.AfterFunc(0, func() {
		cctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		defer cancel()
		if err := r.Converge(cctx); err != nil && !errors.Is(err, ErrUnconfirmed) {
			r.log.Warn("push the mesh's names to the other ingress nodes", "err", err)
		}
	})
}

// scheduleRetry arms one Converge after a failed push or render. Retries coalesce into one
// timer, the delay doubles while they keep failing, and each retry renders the store afresh,
// so it never sends a snapshot older than what a node already has (pushNode orders versions).
func (r *Refresher) scheduleRetry() {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	if r.retryT != nil {
		return
	}
	d := min(r.retryBase<<min(r.retryN, 10), r.retryMax)
	r.retryN++
	r.retryT = time.AfterFunc(d, func() {
		r.retryMu.Lock()
		r.retryT = nil
		r.retryMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		defer cancel()
		if err := r.Converge(ctx); err != nil && !errors.Is(err, ErrUnconfirmed) {
			r.log.Warn("re-push routes after a failed push", "err", err)
		}
	})
}

func (r *Refresher) retrySucceeded() {
	r.retryMu.Lock()
	r.retryN = 0
	r.retryMu.Unlock()
}

// WarnRoutesUnconfirmed is the node warning of a degraded ingress node.
const WarnRoutesUnconfirmed = "This ingress node's Traefik keeps not confirming route updates (check the agent's --traefik-api and Traefik's logs). Deployments no longer wait for it after a grace period, so it may route to stopped instances until it catches up."

// setWarning adds or removes WarnRoutesUnconfirmed on the node row, writing only that warning
// (never the whole row, which would undo a concurrent status or Hello write). It is re-added on
// every degraded push in case a Hello rewrote the warnings meanwhile.
func (r *Refresher) setWarning(ctx context.Context, id string, ns *nodeState, on bool) {
	if err := r.store.System().SetNodeWarning(context.WithoutCancel(ctx), id, WarnRoutesUnconfirmed, on); err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			r.log.Warn("update ingress node warnings", "node", id, "err", err)
		}
		return
	}
	r.mu.Lock()
	ns.warned = on
	r.mu.Unlock()
}

// excused reports whether an unconfirmed node has been degraded for longer than the grace
// period: it no longer counts as "must confirm" (pushes to it continue).
func (r *Refresher) excused(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ns := r.nodes[id]
	return ns != nil && !ns.degradedSince.IsZero() && r.now().Sub(ns.degradedSince) >= r.degradedGrace()
}

// Degraded lists the ingress nodes currently degraded (diagnostics, tests).
func (r *Refresher) Degraded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for id, ns := range r.nodes {
		if !ns.degradedSince.IsZero() {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func (r *Refresher) degradedAfter() int {
	if r.opts.DegradedAfter > 0 {
		return r.opts.DegradedAfter
	}
	return 3
}

func (r *Refresher) degradedGrace() time.Duration {
	if r.opts.DegradedGrace > 0 {
		return r.opts.DegradedGrace
	}
	return 2 * time.Minute
}

// staleError: the agent ignored the push because it applied a newer version.
type staleError struct {
	node, version string
	seq           int64 // the agent version's sequence (0: not one of ours)
}

func (e *staleError) Error() string {
	return fmt.Sprintf("%s: runs route version %s, newer than the one pushed", e.node, e.version)
}

// pushOne applies routes on one node. An unconfirmed apply is retried once (the agent rewrites
// the same version and polls Traefik again) before it is reported as ErrUnconfirmed.
func (r *Refresher) pushOne(ctx context.Context, nodeID string, msg *agentpb.ApplyRoutes) error {
	var err error
	for range 2 {
		err = r.pushOnce(ctx, nodeID, msg)
		if !errors.Is(err, ErrUnconfirmed) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

func (r *Refresher) pushOnce(ctx context.Context, nodeID string, msg *agentpb.ApplyRoutes) error {
	res, err := r.sender.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Routes{Routes: msg}})
	if err != nil {
		return fmt.Errorf("%s: %w", nodeID, err)
	}
	if !res.GetOk() {
		return fmt.Errorf("%s: %s", nodeID, res.GetError())
	}
	rr := res.GetRoutes()
	if rr == nil || rr.GetConfirmed() {
		return nil
	}
	// The agent already runs a newer version: it ignored ours, so nothing is confirmed.
	if v := rr.GetVersion(); v != "" && v != msg.GetVersion() {
		return &staleError{node: nodeID, version: v, seq: VersionSeq(v)}
	}
	if res.GetError() != "" {
		r.log.Warn("routes not confirmed", "node", nodeID, "detail", res.GetError())
	}
	return fmt.Errorf("%s: %w", nodeID, ErrUnconfirmed)
}

// version is monotonic (agents ignore older ones) and stays the same while the content hash
// does, so re-pushing unchanged routes is a no-op for agents. The sequence is a persisted
// counter, not the clock, so a restart or a clock step never goes backwards.
func (r *Refresher) version(hash string) string {
	if hash != r.lastHash {
		r.lastHash = hash
		return r.bump()
	}
	return r.lastVer
}

// bump hands out the next sequence for the current content and persists it.
func (r *Refresher) bump() string {
	r.seq++
	r.saveSeq()
	r.lastVer = fmt.Sprintf("%016d-%s", r.seq, r.lastHash[:min(16, len(r.lastHash))])
	return r.lastVer
}

// VersionSeq is the sequence part of a version this package produced (0 otherwise).
func VersionSeq(v string) int64 {
	head, _, _ := strings.Cut(v, "-")
	n, err := strconv.ParseInt(head, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func combinedHash(a, b string) string {
	h := sha256.Sum256([]byte(a + "|" + b))
	return hex.EncodeToString(h[:])
}

func isLoopbackURL(u string) bool {
	pu, err := url.Parse(u)
	if err != nil {
		return false
	}
	h := pu.Hostname()
	ip, err := netip.ParseAddr(h)
	return h == "localhost" || (err == nil && ip.IsLoopback())
}

// message builds ApplyRoutes for one rendered document.
func (r *Refresher) message(rend *Rendered, ver string) (*agentpb.ApplyRoutes, error) {
	return r.messageWithCerts(rend, ver, nil)
}

func (r *Refresher) messageWithCerts(rend *Rendered, ver string, certCache map[string]*agentpb.CertFile) (*agentpb.ApplyRoutes, error) {
	m := &agentpb.ApplyRoutes{
		Version:        ver,
		TraefikYaml:    rend.YAML,
		ExpectServices: rend.ExpectServices,
		PanelRelay:     rend.PanelRelay,
		ClientIpPolicy: rend.ClientIPPolicy,
	}
	if rend.Edge != nil {
		e := proto.Clone(rend.Edge).(*agentpb.ApplyEdge)
		e.Version = ver
		m.Edge = e
	}
	if len(rend.Certs) > 0 {
		m.Certs = make([]*agentpb.CertFile, 0, len(rend.Certs))
	}
	for _, c := range rend.Certs {
		if certCache != nil {
			if cf, ok := certCache[c.ID]; ok {
				m.Certs = append(m.Certs, cf)
				continue
			}
		}
		key, err := r.keys.OpenCertKey(c.ID, c.KeyCipher, c.KeyNonce)
		if err != nil {
			return nil, fmt.Errorf("decrypt key of certificate %s: %w", c.ID, err)
		}
		cf := &agentpb.CertFile{Name: safe(c.ID), CertPem: c.CertPEM, KeyPem: key}
		if certCache != nil {
			certCache[c.ID] = cf
		}
		m.Certs = append(m.Certs, cf)
	}
	return m, nil
}

// websecurePort is the TLS entrypoint of every ingress node's Traefik.
const websecurePort = "443"

// relayedPassthrough are the passthrough routes of an ingress node other than the control
// node: the same names, sent to the control node's ingress on its public address, which
// passes them to Headscale. A mesh name whose DNS points at such a node therefore still
// reaches Headscale; after a panel move that is the old panel's machine, until the record is
// changed. The public address, not the mesh one: the mesh must not be needed to reach its own
// control plane. Without a control node that is an ingress node with a known public address
// there is nothing to pass the names to, and they get no route (as before). The caller
// holds r.mu.
func (r *Refresher) relayedPassthrough(ctx context.Context, nodes []core.Node) []Passthrough {
	// Only to a control node whose ingress is known to end the names at its own Headscale:
	// one that confirmed routes from a panel on that machine, now or before this panel
	// restarted. A control node that never did is the new machine right after a panel move
	// (or a restore elsewhere): its Traefik still has the routes the old panel gave it as an
	// ordinary ingress node, the names passed on to the old machine. If the old machine were
	// told first to pass them on to the new one, the two would pass a connection back and
	// forth without end. That window ends with the new control node's first confirmation;
	// a restart of the panel on the same machine opens none.
	own := r.opts.passthrough()
	if len(own) == 0 {
		return nil
	}
	serving := r.servingControlID(ctx)
	for _, n := range nodes {
		if !n.Ingress || !r.control(n) || n.ID != serving {
			continue
		}
		for _, raw := range []string{n.PublicIP, n.PublicAddress} {
			ip, err := netip.ParseAddr(strings.TrimSpace(raw))
			if err != nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			out := make([]Passthrough, len(own))
			for i, p := range own {
				out[i] = Passthrough{Name: p.Name, Host: p.Host, Backend: net.JoinHostPort(ip.Unmap().String(), websecurePort)}
			}
			return out
		}
	}
	return nil
}
