package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/dataplane"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agent/handover"
	"github.com/evumi/berth/internal/agent/vip"
	"github.com/evumi/berth/internal/agent/vipdns"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/selfupdate"
)

// Host resolver files: containers list their non-loopback servers after the gateway (the
// dataplane forwards other names to them).
const (
	resolvConf        = "/etc/resolv.conf"
	systemdResolvConf = "/run/systemd/resolve/resolv.conf"
)

// NotRootForwarder is why the forwarder is off without root.
const NotRootForwarder = "the agent does not run as root, so it cannot create its virtual IP interface or listen on port 53: east-west traffic stays on HAProxy envproxies"

// Timeouts of the dataplane at the agent's start: reaching it (a unit or process started just
// now included), and its in-place upgrade to the agent's binary.
const (
	dataplaneStartWait   = 20 * time.Second
	dataplaneUpgradeWait = 30 * time.Second
)

// dataplaneCtl is the running agent's link to its dataplane (nil: the forwarder is off). The
// Heartbeat reads it, and a self-update to a binary without a dataplane releases its sockets.
type dataplaneCtl struct {
	client  *dataplane.Client
	sup     *dataplane.Supervisor
	log     *slog.Logger
	dataDir string
	// stopLoop ends the client's reconnect loop and waits for it (nil: none runs).
	stopLoop func()
}

var dpCtl atomic.Pointer[dataplaneCtl]

// dpSup is the dataplane's supervisor even when the forwarder is off (--forwarder off, a
// dataplane that failed at start): a rollback to a binary without the dataplane still stops it
// and removes its unit, which would otherwise crash-loop with that binary.
type dataplaneSup struct {
	sup     *dataplane.Supervisor
	socket  string
	log     *slog.Logger
	dataDir string
}

var dpSup atomic.Pointer[dataplaneSup]

// geteuid is the effective user id (tests swap it).
var geteuid = os.Geteuid

// forwarderHostPrefixes lists the host's networks the VIP range must not overlap (tests swap it).
var forwarderHostPrefixes = hostPrefixes

// newForwarder connects the agent forwarder (ARCHITECTURE §11 "Agent forwarder", "Dataplane
// process"): the listeners, sessions and DNS run in the dataplane process, which this agent
// starts when it is not running and configures over its control socket; the agent keeps the
// virtual IPs, the iptables rules and the computation of routes. It returns nil and the reason
// when the forwarder cannot run here, which leaves the node on HAProxy envproxies
// (Hello.db_forwarder false); an invalid --vip-range is a configuration error.
func newForwarder(ctx context.Context, cfg Config) (*eastwest.Forward, func(), string, error) {
	log := cfg.Logger.With("component", "forwarder")
	exe, _ := selfupdate.Executable()
	socket := cfg.DataplaneSocket
	if socket == "" {
		socket = filepath.Join(cfg.DataDir, dataplane.SocketName)
	}
	sup := &dataplane.Supervisor{Mode: cfg.DataplaneMode, Exe: exe, DataDir: cfg.DataDir, Socket: socket, Log: log}
	dpSup.Store(&dataplaneSup{sup: sup, socket: socket, log: log, dataDir: cfg.DataDir})
	if cfg.ForwarderOff {
		clearDataplane(ctx, socket, log)
		closeInherited(log)
		return nil, nil, "disabled (--forwarder off)", nil
	}
	rngText := cfg.VIPRange
	if rngText == "" {
		rngText = vip.DefaultRange
	}
	rng, err := netip.ParsePrefix(rngText)
	if err != nil {
		return nil, nil, "", fmt.Errorf("--vip-range %q: %w", rngText, err)
	}
	if err := vipRangeConflict(rng.Masked(), forwarderHostPrefixes); err != nil {
		if rngText == vip.DefaultRange {
			// The default range taken by a host network (a TUN proxy's fake-IP range, say) must
			// not keep a self-updated agent from starting: the node stays on HAProxy envproxies
			// until an operator picks another --vip-range.
			closeInherited(log)
			return nil, nil, err.Error() + "; pass another --vip-range to use the forwarder", nil
		}
		return nil, nil, "", err
	}
	alloc, err := vip.NewAllocator(rng, filepath.Join(cfg.DataDir, "vips.json"))
	if err != nil {
		return nil, nil, "", fmt.Errorf("--vip-range: %w", err)
	}
	if os.Geteuid() != 0 {
		closeInherited(log)
		return nil, nil, NotRootForwarder, nil
	}
	link, err := vip.NewNetlink(vip.DefaultLinkName)
	if err == nil {
		err = link.Ensure()
	}
	if err != nil {
		closeInherited(log)
		return nil, nil, "virtual IP interface: " + err.Error(), nil
	}
	var client *dataplane.Client
	client = dataplane.NewClient(dataplane.ClientConfig{Socket: socket, Log: log, Ensure: sup.Ensure, Done: ctx.Done(),
		// A dataplane that restarted on its own is current; one found stale (an operator
		// replaced the binary) is upgraded before the configuration goes out.
		OnConnect: func(ctx context.Context, h dataplane.Hello) {
			sup.Adopt(h.PID)
			upgradeDataplane(ctx, log, client, h)
		}})
	// Sockets an agent that forwarded in-process handed over on its self-update (the
	// migration to the dataplane): the dataplane takes them over before anything else.
	adopt := takeInherited()
	h, err := client.WaitReady(ctx, dataplaneStartWait)
	if err != nil {
		closeBundles(adopt)
		return nil, nil, "dataplane: " + err.Error(), nil
	}
	if !h.Ready {
		// The node stays on HAProxy envproxies: handed-over sockets close here rather than be
		// served behind them (the dataplane refuses them too).
		closeBundles(adopt)
		if h.Retrying && cfg.restart != nil {
			// It may still turn ready (a loopback configured late in boot). The forwarder is
			// chosen once per agent process, so that is taken up by the next one.
			go restartWhenDataplaneReady(ctx, log, client, cfg.restart, dataplaneReadyPoll)
		} else {
			client.Close()
		}
		return nil, nil, "dataplane: " + h.Reason, nil
	}
	for _, b := range adopt {
		if err := client.Adopt(ctx, b.name, b.files, b.state); err != nil {
			log.Warn("dataplane: handed-over connections could not be taken over; they close", "bundle", b.name, "err", err)
		} else {
			log.Info("dataplane: took over the previous agent's forwarded connections", "bundle", b.name)
		}
	}
	closeBundles(adopt)
	sup.Adopt(h.PID) // a dataplane spawned before this agent's self-update is still its child
	if h.Stale {
		upgradeDataplane(ctx, log, client, h)
	}
	local := eastwest.NewLocalBackends()
	local.OnChange = func(m map[netip.AddrPort]netip.AddrPort) {
		if err := client.SetLocal(m); err != nil && !errors.Is(err, dataplane.ErrDown) {
			log.Warn("dataplane: local backends", "err", err)
		}
	}
	lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		client.Start(lctx)
	}()
	stopLoop := func() {
		client.Retire()
		cancel()
		select {
		case <-loopDone:
		case <-time.After(10 * time.Second):
			log.Warn("dataplane: the client loop did not stop")
		}
	}
	dpCtl.Store(&dataplaneCtl{client: client, sup: sup, log: log, dataDir: cfg.DataDir, stopLoop: stopLoop})
	f := &eastwest.Forward{
		Routes: client.Routes(), External: client.External(), PublicTCP: client.PublicTCP(), DNS: client.DNS(),
		Link: link, Alloc: alloc, Range: rng.Masked(), Local: local,
		Fallback: func() []netip.Addr { return vipdns.ContainerFallback(resolvConf, systemdResolvConf) },
		Options:  func() []string { return eastwest.HostDNSOptions(resolvConf) },
		// The listeners bind ports of their own; one a host service holds on the wildcard
		// address is skipped.
		HostListeners: eastwest.ProcListeners,
		// Podman's aardvark-dns owns the bridge gateways' port 53: the DNS gets addresses of
		// its own there.
		EngineDNS: !cfg.Engine.EngineKind().EmbeddedDNS(), LinkName: vip.DefaultLinkName,
	}
	// Stopping the agent leaves the dataplane and everything it serves running.
	return f, func() { cancel(); client.Close() }, "", nil
}

// dataplaneReadyPoll is how often an agent that started without the forwarder asks a dataplane
// that was still checking whether it can serve now.
const dataplaneReadyPoll = 5 * time.Second

// restartWhenDataplaneReady restarts the agent once a dataplane that could not serve when the
// agent started can (it kept checking, or was restarted). Whether the forwarder is on is
// decided at start and everything built after it depends on the answer, so the agent takes the
// same path as a self-update: the next process starts with the forwarder on, and the loopback
// listeners are handed over. It ends without a restart when the dataplane gives up checking.
func restartWhenDataplaneReady(ctx context.Context, log *slog.Logger, client *dataplane.Client, restart func(), every time.Duration) {
	defer client.Close()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h, err := client.Connect(ctx)
		switch {
		case err != nil: // restarting: ask again
		case h.Ready:
			log.Warn("the dataplane can serve now, which it could not when this agent started: restarting the agent to turn the forwarder on")
			restart()
			return
		case !h.Retrying:
			log.Warn("the dataplane stopped checking whether it can serve; the forwarder stays off", "reason", h.Reason)
			return
		}
	}
}

// newIngressDataplane serves database external ingress listeners (ARCHITECTURE §14) on a Podman
// node whose forwarder is off (it is on by default there: ARCHITECTURE §11 "Podman nodes").
// A listener needs only the dataplane's external TLS routes, which listen on the host's
// addresses, and the allowlist rules the isolator writes into INPUT: no virtual IPs, no DNS, no
// route bound to a bridge. So the dataplane is started and connected as the forwarder
// does, but only its external section is ever used. It returns nil and the reason when the
// listeners cannot be served here (Hello.db_ingress false).
func newIngressDataplane(ctx context.Context, cfg Config) (eastwest.RouteApplier, func(), string) {
	s := dpSup.Load()
	if s == nil || cfg.ForwarderOff {
		return nil, nil, "disabled (--forwarder off)"
	}
	if geteuid() != 0 {
		return nil, nil, NotRootForwarder
	}
	log := s.log
	var client *dataplane.Client
	client = dataplane.NewClient(dataplane.ClientConfig{Socket: s.socket, Log: log, Ensure: s.sup.Ensure, Done: ctx.Done(),
		OnConnect: func(ctx context.Context, h dataplane.Hello) {
			s.sup.Adopt(h.PID)
			upgradeDataplane(ctx, log, client, h)
		}})
	h, err := client.WaitReady(ctx, dataplaneStartWait)
	if err != nil {
		return nil, nil, "dataplane: " + err.Error()
	}
	if !h.Ready {
		client.Close()
		return nil, nil, "dataplane: " + h.Reason
	}
	s.sup.Adopt(h.PID)
	if h.Stale {
		upgradeDataplane(ctx, log, client, h)
	}
	// A data dir that ran the forwarder before (a Docker install the node left for Podman) may
	// leave routes and gateway DNS in a dataplane that outlived it: they would keep answering
	// on the bridges. The external listeners are not touched; the manager owns them.
	if err := errors.Join(client.ApplyRoutes(nil), client.ApplyDNS(map[string]vipdns.Network{})); err != nil {
		log.Warn("dataplane: leftover routes and DNS could not be cleared", "err", err)
	}
	lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		client.Start(lctx)
	}()
	stopLoop := func() {
		client.Retire()
		cancel()
		select {
		case <-loopDone:
		case <-time.After(10 * time.Second):
			log.Warn("dataplane: the client loop did not stop")
		}
	}
	dpCtl.Store(&dataplaneCtl{client: client, sup: s.sup, log: log, dataDir: s.dataDir, stopLoop: stopLoop})
	return client.External(), func() { cancel(); client.Close() }, ""
}

// vipRangeConflict refuses a --vip-range that overlaps the mesh or a network of this host:
// its addresses would shadow real ones (the forwarder's own /32s on berth-vip are fine).
func vipRangeConflict(rng netip.Prefix, ifaces func() ([]netip.Prefix, error)) error {
	for _, m := range eastwest.DefaultMeshRanges {
		if m.Overlaps(rng) {
			return fmt.Errorf("--vip-range %s overlaps the mesh range %s", rng, m)
		}
	}
	ps, err := ifaces()
	if err != nil {
		return nil // nothing to compare with; the range is still checked against the mesh
	}
	for _, p := range ps {
		if p.Addr().Is4() && p.Bits() < 32 && p.Masked().Overlaps(rng) {
			return fmt.Errorf("--vip-range %s overlaps %s, a network of this host", rng, p.Masked())
		}
	}
	return nil
}

// upgradeDataplane re-executes a dataplane whose binary is older than the one on disk (the
// agent's, after a self-update), which hands its listeners and sessions to the new one.
func upgradeDataplane(ctx context.Context, log *slog.Logger, c *dataplane.Client, h dataplane.Hello) {
	if c == nil || !h.Stale {
		return
	}
	log.Info("dataplane: upgrading to the agent's binary", "pid", h.PID, "from", h.Version)
	nh, err := c.Upgrade(ctx, dataplaneUpgradeWait)
	if err != nil {
		log.Warn("dataplane upgrade failed", "err", err)
		return
	}
	log.Info("dataplane upgraded in place", "pid", nh.PID, "version", nh.Version, "stale", nh.Stale)
}

// clearDataplane empties a dataplane left running (--forwarder off): its connections close,
// as they did when the in-agent forwarder was turned off, and HAProxy envproxies take over.
func clearDataplane(ctx context.Context, socket string, log *slog.Logger) {
	c := dataplane.NewClient(dataplane.ClientConfig{Socket: socket, Log: log})
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := c.Connect(cctx); err != nil {
		return
	}
	defer c.Close()
	err := errors.Join(c.ApplyRoutes(nil), c.ApplyExternal(nil), c.ApplyDNS(map[string]vipdns.Network{}))
	if err != nil {
		log.Warn("dataplane: could not be cleared", "err", err)
		return
	}
	log.Info("dataplane cleared (--forwarder off): its forwarded connections closed")
}

type inheritedBundle struct {
	name  string
	files []*os.File
	state []byte
}

// Bundle names of an agent that forwarded in-process (and of the release back to one).
const (
	handoverForwarder = dataplane.BundleForwarder
	handoverDNS       = dataplane.BundleDNS
)

func takeInherited() []inheritedBundle {
	var out []inheritedBundle
	for _, name := range []string{handoverForwarder, handoverDNS} {
		if files, state, ok := handover.Take(name); ok {
			out = append(out, inheritedBundle{name, files, state})
		}
	}
	return out
}

func closeBundles(bs []inheritedBundle) {
	for _, b := range bs {
		for _, f := range b.files {
			if f != nil {
				_ = f.Close()
			}
		}
	}
}

func closeInherited(log *slog.Logger) {
	if bs := takeInherited(); len(bs) > 0 {
		closeBundles(bs)
		log.Warn("forwarder off: connections handed over by the previous agent closed")
	}
}

// releaseDataplane runs before a self-update to a binary without the dataplane (a rollback):
// the dataplane hands its east-west listeners, sessions and DNS sockets back, they are stashed
// for the next binary (which forwards in-process and takes them as the agent it replaced
// would have handed them over), and the dataplane is stopped for good.
func releaseDataplane(ctx context.Context) {
	d := dpCtl.Load()
	if d == nil {
		stopIdleDataplane(ctx)
		return
	}
	// First stop the reconnect loop: once the dataplane released its sockets and its unit is
	// gone, a reconnect would push the configuration again and Ensure would write and enable
	// the unit once more, for a binary that has no dataplane (a crash loop, enabled at boot).
	if d.stopLoop != nil {
		d.stopLoop()
	}
	pid := d.client.State().Hello.PID
	rel, err := d.client.Release(ctx)
	if err != nil {
		d.log.Warn("dataplane release failed; its connections close when it stops", "err", err)
	}
	for _, b := range rel {
		if err := handover.Stash(b.Name, b.Files, b.State); err != nil {
			for _, f := range b.Files {
				if f != nil {
					_ = f.Close()
				}
			}
			d.log.Warn("dataplane release: bundle not passed on", "bundle", b.Name, "err", err)
		}
	}
	d.client.Close()
	if err := d.sup.Stop(ctx, pid); err != nil {
		d.log.Warn("dataplane could not be stopped", "err", err)
	}
	downgradeStateFile(d.log, d.dataDir)
	d.log.Info("dataplane released its connections for the previous agent binary and was stopped")
}

// stopIdleDataplane stops, for a binary without the dataplane, a dataplane this agent does not
// forward through (--forwarder off, or it failed at start): it serves nothing, but its unit
// would restart it with that binary forever.
func stopIdleDataplane(ctx context.Context) {
	s := dpSup.Load()
	if s == nil {
		return
	}
	pid := 0
	c := dataplane.NewClient(dataplane.ClientConfig{Socket: s.socket, Log: s.log})
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if h, err := c.Connect(cctx); err == nil {
		pid = h.PID
		c.Close()
	}
	cancel()
	if stopped, err := s.sup.StopInstalled(ctx, pid); err != nil {
		s.log.Warn("dataplane could not be stopped", "err", err)
	} else if stopped {
		s.log.Info("dataplane stopped for the previous agent binary")
	}
	downgradeStateFile(s.log, s.dataDir)
}

// downgradeStateFile: the older agent rejects a state file with fields it does not know and
// would start with an empty set, closing the connections it is about to take over.
func downgradeStateFile(log *slog.Logger, dataDir string) {
	if err := eastwest.DowngradeStateFile(filepath.Join(dataDir, "envproxies-state.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warn("env proxy state file not rewritten for the previous agent binary", "err", err)
	}
}

// dataplaneStatus reports Heartbeat.dataplane / Hello.dataplane (nil with the forwarder off).
func dataplaneStatus() *agentpb.DataplaneStatus {
	d := dpCtl.Load()
	if d == nil {
		return nil
	}
	st := d.client.State()
	out := &agentpb.DataplaneStatus{Up: st.Up, Error: st.Err}
	if st.Up {
		out.Version, out.Pid, out.StartedUnix, out.Stale = st.Hello.Version, int32(st.Hello.PID), st.Hello.Started.Unix(), st.Hello.Stale
		if !st.Hello.Ready {
			out.Up, out.Error = false, st.Hello.Reason
		}
	} else if !st.DownSince.IsZero() {
		out.DownSinceUnix = st.DownSince.Unix()
	}
	if s := st.Status; s != nil {
		out.Routes, out.ExternalRoutes, out.Sessions = int32(s.Routes), int32(s.External), s.Sessions
	}
	return out
}

// containerResolver hands docker.Options.Resolver to the east-west manager, which is built
// after the runtime. Until it is set (and with the forwarder off) containers keep Docker's DNS.
type containerResolver struct {
	m atomic.Pointer[eastwest.Manager]
}

func (r *containerResolver) set(m *eastwest.Manager) { r.m.Store(m) }

func (r *containerResolver) dns(ctx context.Context, network string) *docker.ContainerResolver {
	if m := r.m.Load(); m != nil {
		return m.ContainerResolver(ctx, network)
	}
	return nil
}

// dbForwarder reports Hello.db_forwarder (and db_forwarder_external_tls): the forwarder runs
// (root, its interface, the dataplane serving port 53).
func (a *agent) dbForwarder() bool {
	f, ok := a.envProxies.(interface{ Forwarder() bool })
	return ok && f.Forwarder()
}

// forwarderOff is why newForwarder left the forwarder off (Hello.db_forwarder_off_reason).
var forwarderOff atomic.Pointer[string]

// dbForwarderOffReason is Hello.db_forwarder_off_reason: empty while the forwarder runs.
func (a *agent) dbForwarderOffReason() string {
	if a.dbForwarder() {
		return ""
	}
	if p := forwarderOff.Load(); p != nil && *p != "" {
		return *p
	}
	return "the agent's east-west manager is not running (no Docker connection at start)"
}

// legacyResolvers reports Heartbeat.legacy_resolvers (nil with the forwarder off) and whether
// it is known (Heartbeat.legacy_resolvers_unknown).
func (a *agent) legacyResolvers(ctx context.Context) ([]*agentpb.LegacyResolverEnv, bool) {
	if l, ok := a.envProxies.(interface {
		LegacyResolvers(context.Context) ([]*agentpb.LegacyResolverEnv, bool)
	}); ok {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return l.LegacyResolvers(ctx)
	}
	return nil, true
}

// containersChanged lets the forwarder drop its local backend addresses when a container
// starts, stops or dies (its port and address may move to another container).
func (a *agent) containersChanged(ev *agentpb.ContainerEvent) {
	switch ev.GetAction() {
	case "start", "stop", "die", "oom":
	default:
		return
	}
	if c, ok := a.envProxies.(interface{ ContainersChanged() }); ok {
		c.ContainersChanged()
	}
}
