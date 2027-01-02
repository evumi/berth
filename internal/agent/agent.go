package agent

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/backup"
	"github.com/evumi/berth/internal/agent/dbbrowse"
	"github.com/evumi/berth/internal/agent/dbcontrol"
	"github.com/evumi/berth/internal/agent/dbimport"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/edgelog"
	"github.com/evumi/berth/internal/agent/geoplugin"
	"github.com/evumi/berth/internal/agent/handover"
	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agent/moeplugin"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/otelplugin"
	"github.com/evumi/berth/internal/agent/pitr"
	"github.com/evumi/berth/internal/agent/stops"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agent/wafplugin"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/tcpstat"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

// Send buffers in front of the single writer goroutine. Only heartbeats skip the line: they are
// complete snapshots, while the panel relies on every other message arriving in the order it was
// sent (a command's output before its result).
const (
	beatQueue = 4
	outQueue  = 256
)

const defaultOtelGRPCPort = 7303

var configuredOtelGRPCPort atomic.Int32

func init() { configuredOtelGRPCPort.Store(defaultOtelGRPCPort) }

// SetOtelGRPCPort configures the node-local OTLP/gRPC bridge gateway port (--otel-grpc-port).
// A negative value disables the gRPC bridge listener.
func SetOtelGRPCPort(port int) { configuredOtelGRPCPort.Store(int32(port)) }

type agent struct {
	cfg Config
	// stop is closed when the agent stops (Run's context); nil in tests that build an agent
	// by hand, which never stops.
	stop <-chan struct{}
	log  *slog.Logger
	// tcp samples the panel connections' kernel state; nil in tests that build an agent by hand.
	tcp  *tcpstat.Tracker
	rt   Runtime
	id   *identityHolder
	disp *dispatcher
	node *nodeMetrics
	// routers scrapes Traefik router request counts on ingress nodes (nil elsewhere).
	routers *routerMetrics
	mesh    *meshNode
	peers   meshPeers // the mesh peers' paths and traffic (meshpeers.go)
	// envProxies runs east-west proxies and isolation; nil with a fake runtime.
	envProxies  EnvProxies
	geo         *geoplugin.Manager
	waf         *wafplugin.Manager
	moe         *moeplugin.Manager
	otel        *otelplugin.Manager
	otelRecover func(ctx context.Context, containerID string)
	edge        *edgeRunner  // ingress nodes; nil otherwise
	relay       *relayRunner // ingress nodes; nil otherwise
	// pubIP detects and caches the node's public IP (publicip.go); nil: interface only.
	pubIP     *publicIPWatcher
	endpoints *panelEndpoints
	epoch     *panelEpoch // the newest panel epoch followed (panelepoch.go)
	conns     *panelConns
	// control is what the stream reports about its path (meshcontrol.go).
	control controlState
	// onAdopt runs when the panel acknowledges a stream (HelloAck): the run loop closes an
	// outage there, not when a channel merely got READY (outage.go).
	onAdopt atomic.Pointer[func()]
	hbWake  chan struct{}

	sessMu sync.Mutex
	sess   *session
}

type session struct {
	beats chan *agentpb.AgentMessage // Heartbeat
	out   chan *agentpb.AgentMessage // everything else, in order
	done  chan struct{}
}

// Run connects to the panel and serves commands until ctx is cancelled. It reconnects with
// jittered exponential backoff forever; it returns early only for configuration errors
// (not enrolled, Docker unreachable at start, unusable directories).
func Run(ctx context.Context, cfg Config, deps Deps) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	restart := func() {
		// Duplicate the loopback listeners before shutdown closes them, so the next binary
		// takes them over (cmd/berth-agent execs it with handover.Exec). Forwarded connections
		// live in the dataplane, which this restart does not touch, unless the next binary
		// predates it: then they are handed back and go along.
		if legacyTarget.Load() {
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			releaseDataplane(rctx)
			rcancel()
		}
		if err := handover.Prepare(); err != nil {
			log := cfg.Logger
			if log == nil {
				log = slog.Default()
			}
			log.Warn("listener handover unavailable; this restart may refuse connections briefly", "err", err)
		}
		cancel(ErrRestart)
	}
	go func() {
		select {
		case <-cfg.InPlaceRestart:
			restart()
		case <-ctx.Done():
		}
	}()
	err := run(ctx, cfg, deps, restart)
	if errors.Is(context.Cause(ctx), ErrRestart) {
		return ErrRestart
	}
	return err
}

func run(ctx context.Context, cfg Config, deps Deps, restart func()) error {
	cfg.restart = restart
	explicitBackend := cfg.BackendIP != ""
	cfg.defaults()
	if cfg.PanelAddr == "" {
		return errors.New("panel address is required")
	}
	ident, err := LoadIdentity(cfg.DataDir)
	if err != nil {
		return err
	}
	ident.Ingress = ident.Ingress || ingressPrepared(cfg.DataDir)
	holder, err := newIdentityHolder(ident)
	if err != nil {
		return err
	}
	// P1: a node that joined the mesh publishes on its mesh IP, also after a restart.
	joiner := &mesh.Joiner{Exec: deps.MeshExec, TempDir: cfg.DataDir}
	ms, joined := loadMeshState(cfg.DataDir)
	if joined && !explicitBackend {
		mctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		ip, err := joiner.MeshIP(mctx)
		cancel()
		if err != nil {
			cfg.Logger.Warn("mesh IP unavailable at start; using the last known one", "err", err, "mesh_ip", ms.MeshIP)
			ip = ms.MeshIP
		}
		cfg.BackendIP = ip
	}
	rt := deps.Runtime
	// The east-west manager is built after the runtime; new containers ask it for the agent
	// resolver once it exists.
	var resolver containerResolver
	if rt == nil {
		d, err := newMeshRuntime(ctx, docker.Options{
			Engine:    cfg.Engine,
			BackendIP: cfg.BackendIP, Logger: cfg.Logger,
			Pulls:       docker.NewPullLedger(filepath.Join(cfg.DataDir, "image-pulls.json"), cfg.Logger),
			JobStateDir: filepath.Join(cfg.DataDir, "jobs"),
			Resolver:    resolver.dns,
			Stops:       stops.Open(filepath.Join(cfg.DataDir, "stopped-containers.json"), cfg.Logger),
		})
		if err != nil {
			return err
		}
		defer d.Close()
		rt = d
	}
	pusher := deps.Pusher
	if pusher == nil && deps.Runtime == nil {
		p, err := newDockerPusher(cfg.Engine)
		if err != nil {
			return err
		}
		defer p.Close()
		pusher = p
	}
	envProxies := deps.EnvProxies
	var proxyLoop interface {
		Run(ctx context.Context, every time.Duration)
	}
	otelPort := int(configuredOtelGRPCPort.Load())
	if cfg.ConfigPort < 0 {
		otelPort = -1
	}
	if envProxies == nil && deps.Runtime == nil {
		m, closeFn, err := newEnvProxies(ctx, cfg, otelPort)
		if err != nil {
			return err
		}
		defer closeFn()
		envProxies, proxyLoop = m, m
		resolver.set(m)
	}
	// A new buildkitd network gets the isolation rules before its first build.
	if hb, ok := deps.Builder.(interface {
		SetNetworkHook(func(context.Context) error)
	}); ok {
		if r, ok := envProxies.(interface{ Refresh(context.Context) error }); ok {
			hb.SetNetworkHook(r.Refresh)
		}
	}
	dd := cfg.DialDeny
	if dd == nil && deps.Runtime == nil {
		if dd, err = NewDialDenyList(cfg); err != nil {
			return err
		}
	}
	var dialDenyFn func() ([]netguard.Rule, error)
	if dd != nil {
		dialDenyFn = dd.Rules
	}
	download := newSelfUpdater(cfg.Version, cfg.Logger, func() []byte { return []byte(ident.CAPEM) }, func() {})
	otel := otelplugin.New(ctx, otelplugin.Config{
		DataDir:        cfg.DataDir,
		Version:        cfg.Version,
		NodeID:         ident.NodeID,
		GRPCPort:       otelPort,
		EdgeListenAddr: otelplugin.DefaultEdgeListenAddr,
		HTTP:           download.client,
		DialDeny:       dialDenyFn,
	})
	defer otel.Close()

	// Project config: served on each environment bridge's gateway (configserver.go).
	cfgSrv := deps.Config
	var cfgLoop interface {
		Run(ctx context.Context, every time.Duration)
	}
	if cfgSrv == nil && deps.Runtime == nil && cfg.ConfigPort > 0 {
		s, closeFn, err := newConfigServer(ctx, cfg, envProxies, ident.NodeID, otel, otelPort)
		if err != nil {
			return err
		}
		defer closeFn()
		cfgSrv, cfgLoop = s, s
	}
	mn := &meshNode{joiner: joiner, dataDir: cfg.DataDir, rt: rt, backend: cfg.BackendIP, explicit: explicitBackend, joined: joined}
	if joined {
		mn.meshIP = cfg.BackendIP
	}
	if deps.Runtime == nil && geteuid() == 0 {
		boot := newMeshBoot(cfg.Engine.EngineKind())
		mn.prepareBoot = func(ctx context.Context) {
			if err := boot.ensure(ctx); err != nil {
				cfg.Logger.Warn("could not prepare the host for a reboot: containers may fail to start before the mesh address exists", "err", err)
			}
		}
		if joined {
			mn.prepareBoot(ctx)
		}
	}
	routes := &traefik.Writer{
		Dir:       cfg.TraefikDynamicDir,
		StateFile: filepath.Join(cfg.DataDir, "traefik", "routes-state.json"),
		APIURL:    cfg.TraefikAPI,
	}
	if err := routes.Init(); err != nil {
		return err
	}
	reserveTraefikPorts(cfg) // never a database external port (extports.go)
	if cfg.ConfigPort > 0 {
		docker.ReserveHostPorts(cfg.ConfigPort) // nor the config listener's
	}
	if cfg.KVPort > 0 {
		docker.ReserveHostPorts(cfg.KVPort) // nor the KV proxy's
	}
	if cfg.KVReadPort > 0 {
		docker.ReserveHostPorts(cfg.KVReadPort) // nor the KV read endpoint's
	}
	if otelPort > 0 {
		docker.ReserveHostPorts(otelPort) // nor the OTLP/gRPC bridge listener's
	}
	docker.ReserveHostPorts(17318) // nor the Traefik OTLP loopback listener's
	var geo *geoplugin.Manager
	var waf *wafplugin.Manager
	var moe *moeplugin.Manager
	if ident.Ingress {
		geo = geoplugin.New(ctx, cfg.DataDir)
		defer geo.Close()
		waf = wafplugin.New(ctx, wafplugin.Config{DataDir: cfg.DataDir, Version: cfg.Version, HTTP: download.client})
		defer waf.Close()
		moe = moeplugin.New(ctx, moeplugin.Config{DataDir: cfg.DataDir, Version: cfg.Version, HTTP: download.client})
		defer moe.Close()
	}
	cfg.Geo = geo
	cfg.WAF = waf
	cfg.Moe = moe
	cfg.OTel = otel
	if ident.Ingress {
		cfg.EdgeLogs = edgelog.New()
	}
	// Edge can adopt a listener before the authenticated panel client exists.
	var staticDispatcher atomic.Pointer[dispatcher]
	if cfg.FetchStatic == nil {
		cfg.FetchStatic = func(ctx context.Context, bundleID, expectedSHA256, destPath string) error {
			d := staticDispatcher.Load()
			if d == nil {
				return errors.New("panel connection unavailable")
			}
			return d.fetchStaticBundleByID(ctx, bundleID, expectedSHA256, destPath)
		}
	}
	if cfg.ArtifactState == nil {
		cfg.ArtifactState = func(ctx context.Context, req *agentpb.ArtifactStateRequest) (*agentpb.ArtifactStateResponse, error) {
			d := staticDispatcher.Load()
			if d == nil {
				return nil, errors.New("panel connection unavailable")
			}
			client, err := d.staticClient()
			if err != nil {
				return nil, err
			}
			return client.ArtifactState(ctx, req)
		}
	}
	if cfg.RawParquetSink == nil {
		cfg.RawParquetSink = newPanelRawParquetSink(
			func() (agentpb.AgentServiceClient, error) {
				d := staticDispatcher.Load()
				if d == nil {
					return nil, errors.New("panel connection unavailable")
				}
				return d.staticClient()
			},
			func() netguard.Policy {
				d := staticDispatcher.Load()
				if d == nil {
					return netguard.Policy{AllowPrivate: cfg.AllowPrivateDials}
				}
				return d.staticDial
			},
			nil,
		)
	}
	edgeRun := startEdgeWith(ctx, cfg, ident.NodeID, ident.Ingress, routes, deps.EdgeListen, deps.EdgeListenRetry)
	defer edgeRun.close()
	relayRun := startRelay(ctx, cfg, ident.Ingress, routes)
	defer relayRun.close()
	// Every enabled listener has now adopted its socket; release disabled ones.
	handover.CloseUnused()

	endpoints, err := openPanelEndpoints(cfg.DataDir, cfg.PanelAddr)
	if err != nil {
		return err
	}
	endpoints.log = cfg.Logger
	endpoints.logFlagRetired()
	epoch, err := openPanelEpoch(cfg.DataDir)
	if err != nil {
		return err
	}
	// A panel move this node was in the middle of when it restarted goes on.
	panelMove := newPanelMover(cfg.DataDir)
	go panelMove.resume(context.WithoutCancel(ctx))
	// So does an operation on Headscale the machine's restart cut off.
	headscaleOp := newHeadscaleOps(panelMove, func(name string) {
		if n, ok := rt.(HeadscaleNamer); ok {
			n.SetHeadscaleContainer(name)
		}
	})
	go headscaleOp.resume(context.WithoutCancel(ctx))
	a := &agent{
		cfg:       cfg,
		stop:      ctx.Done(),
		log:       cfg.Logger.With("node_id", ident.NodeID),
		tcp:       tcpstat.NewTracker(cfg.Logger.With("node_id", ident.NodeID), tcpstat.Options{}),
		rt:        rt,
		id:        holder,
		node:      &nodeMetrics{procRoot: "/proc", diskPath: cfg.DataDir},
		mesh:      mn,
		endpoints: endpoints,
		epoch:     epoch,
		control:   controlState{min: cfg.MeshProbeMin, max: cfg.MeshProbeMax},

		envProxies: envProxies,
		edge:       edgeRun,
		geo:        geo,
		waf:        waf,
		moe:        moe,
		otel:       otel,
		relay:      relayRun,
		hbWake:     make(chan struct{}, 1),
	}
	otel.SetSender(a.send)
	// The public IP for Hello and Heartbeat. Cloud metadata is asked only by the real agent
	// (tests with a fake runtime must not depend on the host they run on).
	a.pubIP = &publicIPWatcher{explicit: cfg.PublicIP, route: defaultRouteAddr}
	if deps.Runtime == nil {
		a.pubIP.metadata = func(ctx context.Context) string { return cloudMetadataIP(ctx, metadataClient, metadataHost) }
	}
	if ip := a.pubIP.refresh(ctx); ip != "" && cfg.PublicIP == "" {
		a.log.Info("detected public IP", "public_ip", ip)
	}
	go a.pubIP.run(ctx, publicIPRefresh)
	bk := deps.Backup
	// The address policy of backup storage endpoints; point-in-time recovery uses the same one.
	bkDial := netguard.Policy{AllowPrivate: cfg.AllowPrivateDials}
	if bk == nil {
		r, err := backup.New(cfg.Engine)
		if err != nil {
			return err
		}
		r.Dial = netguard.Policy{AllowPrivate: cfg.AllowPrivateDials}
		if dd != nil {
			r.Dial.Deny = dd.Rules
		}
		bkDial = r.Dial
		defer r.Close()
		bk = r
	}
	if ident.Ingress {
		a.routers = &routerMetrics{url: cfg.TraefikMetrics, log: a.log}
	}
	a.disp = &dispatcher{
		log:      a.log,
		edgeLogs: cfg.EdgeLogs,
		rt:       rt,
		dataDir:  cfg.DataDir,
		builder:  deps.Builder,
		backup:   bk,
		health:   &health.Checker{State: rt},
		routes:   routes,
		mesh:     joiner,
		cache:    newResultCache(cfg.ResultTTL),
		cmdSem:   make(chan struct{}, cfg.MaxConcurrent),
		logSem:   make(chan struct{}, cfg.MaxStreams),
		jobSem:    make(chan struct{}, 32),
		httpSem:   make(chan struct{}, 64),
		runnerSem: make(chan struct{}, 8),
		send:     a.send,
		streams:  map[string]context.CancelFunc{},

		meshNode: mn,
		nodeID:   ident.NodeID,
		certsDir: cfg.DockerCertsDir,
		caPEM: func() []byte {
			id, _ := holder.get()
			return []byte(id.CAPEM)
		},
		pusher: pusher,

		envProxies: envProxies,
		extPorts:   &externalPortGuard{},
		config:     cfgSrv,
		endpoints:  endpoints,
		panelMove:  panelMove,
		headscale:  headscaleOp,
		geo:        geo,
		waf:        waf,
		moe:        moe,
		otel:       otel,
	}
	if deps.Runtime == nil {
		if cli, err := cfg.Engine.NewClient(); err == nil {
			defer cli.Close()
			cs, _ := rt.(health.ContainerSecrets)
			rebuildOtelContainers(ctx, cli, cs, otel, a.log)
			recoverFn := func(rctx context.Context, containerID string) {
				recoverOtelContainer(rctx, cli, cs, otel, containerID, a.log)
			}
			a.otelRecover = recoverFn
			a.disp.otelRecover = recoverFn
			if runtime.GOOS == "linux" {
				a.disp.ingress = &ingressSetup{cfg: cfg, node: ident.NodeID, cli: cli, ingressNode: ident.Ingress,
					stops: stops.Open(filepath.Join(cfg.DataDir, ingressStopsFile), a.log)}
				otel.SetOnEdgeTracing(a.disp.ingress.updateTracingEndpoint)
				if ingressPrepared(cfg.DataDir) && !a.disp.ingress.committed() {
					if _, err := a.disp.ingress.configure(ctx, false, false); err != nil {
						a.log.Warn("unfinished ingress could not be closed; retrying in background")
						a.disp.ingress.lease = time.AfterFunc(time.Second, a.disp.ingress.expire)
					}
				} else {
					a.disp.ingress.startTraefikUpgrade(ctx)
				}
				a.disp.ingress.startRecovery(ctx)
				defer a.disp.ingress.close()
			}
			vk, browse := &valkey.Runner{Docker: cli}, &dbbrowse.Runner{Docker: cli}
			defer vk.Close()
			defer browse.Close()
			a.disp.valkey, a.disp.browse = vk, browse
			// Redact (optional): rt is the Runtime external_tls_rotate's new private key must
			// be added to (its redaction set lives there, not in this standalone client); rt
			// implements dbcontrol.Redactor through *docker.Runtime or the mesh wrapper.
			redact, _ := rt.(dbcontrol.Redactor)
			a.disp.control = &dbcontrol.Runner{Docker: cli, Redact: redact, AgentResolver: func(ctx context.Context, network string) bool {
				return resolver.dns(ctx, network) != nil
			}}
			vol := &volcopy.Runner{Docker: cli}
			a.disp.volumes = &volumeRunner{runtime: vol}
			// Share the volcopy runner so per-volume locks serialize node migrations,
			// PITR prepares, Redis restores, and volume backups on the same volume.
			if br, ok := a.disp.backup.(*backup.Runner); ok {
				br.Volumes = vol
			}
			// Point-in-time recovery connects to the same storage endpoints backups do, under the
			// same address policy.
			pr := pitr.NewRunner(cli, vol, bkDial, a.log)
			defer pr.Close()
			a.disp.pitr = pr
			a.disp.exportSem = make(chan struct{}, 1)
			a.disp.importSem = make(chan struct{}, 1)
			a.disp.dbImport = &dbimport.Runner{Docker: cli, Kill: func(ctx context.Context, execID, containerID string) error {
				_, err := docker.KillExecTree(ctx, cli, execID, containerID)
				return err
			}}
			a.disp.dbImportSem = make(chan struct{}, 2)
			if ds, ok := a.disp.builder.(interface{ SetDocker(*client.Client) }); ok {
				ds.SetDocker(cli)
			}
		}
	} else if deps.Valkey != nil {
		a.disp.valkey = deps.Valkey
	}
	a.disp.ingressListenersReady = func() bool { return edgeRun.status().GetRunning() && relayRun.available() }
	a.disp.updater = newSelfUpdater(cfg.Version, a.log, a.disp.caPEM, restart)
	if bp, ok := a.disp.builder.(interface{ BinaryPath() (string, error) }); ok {
		a.disp.updater.builderExe = func(agentExe string) string {
			if p, err := bp.BinaryPath(); err == nil && p != "" {
				return p
			}
			return filepath.Join(filepath.Dir(agentExe), "berth-builder")
		}
	}
	if bs, ok := a.disp.builder.(interface{ StopIfIdle(context.Context) }); ok {
		a.disp.updater.onBuilderUpdated = bs.StopIfIdle
	}
	if deps.SelfUpdate != nil {
		deps.SelfUpdate(a.disp.updater)
	}
	// Now, or when a retried bind succeeds (a loopback that was not there at startup).
	edgeRun.attach(a.disp.edgeStarted)
	if relayRun != nil && relayRun.srv != nil {
		a.disp.relay = relayRun.srv
	}
	execer, _ := rt.(Execer)
	a.disp.exec = newExecManager(a.log, execer, execLimits{MaxSessions: cfg.MaxExecSessions}, a.send)
	if sd, ok := rt.(interface{ SetSnapshotDial(netguard.Policy) }); ok {
		sd.SetSnapshotDial(bkDial)
	}
	if sbxRT, ok := rt.(SandboxRuntime); ok {
		fw, _ := envProxies.(SandboxFirewall)
		proxyPolicy := netguard.Policy{AllowPrivate: false, Deny: dialDenyFn}
		backendIPFn := func() string {
			b, _, _ := a.mesh.snapshot()
			return b
		}
		isoFn := func() bool {
			ok, _ := a.isolation()
			return ok
		}
		a.disp.sandboxes = newSandboxManager(a.log, sbxRT, fw, isoFn, backendIPFn, proxyPolicy, a.send)
		a.disp.sandboxes.SetNodeID(ident.NodeID)
		a.disp.sandboxes.SetOnDataPort(func() {
			select {
			case a.hbWake <- struct{}{}:
			default:
			}
		})
		if cfg.DataDir != "" {
			a.disp.sandboxes.SetProxyStateFile(filepath.Join(cfg.DataDir, "sandbox-egress-proxy.json"))
		}
		a.disp.sandboxes.Restore(ctx)
		defer a.disp.sandboxes.Close()
	}
	if rrt, ok := rt.(EphemeralRunnerRuntime); ok {
		a.disp.runnerRt = rrt
		a.disp.runnerOpt = func() docker.RunnerRuntimeOpts {
			return docker.RunnerRuntimeOpts{
				SandboxEgressIsolation: a.sandboxEgressIsolation(),
				AllowDedicatedCI:       cfg.AllowDedicatedCIRunner,
				DedicatedCIRuntime:     cfg.DedicatedCIRuntime,
			}
		}
	}

	conns := &panelConns{conns: map[string]*grpc.ClientConn{}, dial: func(addr string) []grpc.DialOption {
		// The mesh control address is verified strictly: the certificate must cover it.
		strict := addr == endpoints.meshAddr()
		return append([]grpc.DialOption{
			grpc.WithTransportCredentials(a.tcp.Credentials(credentials.NewTLS(holder.clientTLS(hostOnly(addr), strict)), func(net.Conn) string { return addr })),
			grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
			// An editable app's build request carries its files (up to 8 MiB); gRPC's default is 4 MiB.
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16 << 20)),
		}, deps.DialOptions...)
	}}
	defer conns.closeAll()
	// Flush buffered raw Parquet micro-batches BEFORE conns.closeAll() tears down panel gRPC.
	defer edgeRun.flushAndStopRawIngest()
	a.conns = conns
	a.disp.staticDial = bkDial
	a.disp.staticClient = func() (agentpb.AgentServiceClient, error) {
		cc := a.conns.current()
		if cc == nil {
			return nil, errors.New("panel connection unavailable")
		}
		return agentpb.NewAgentServiceClient(cc), nil
	}
	staticDispatcher.Store(a.disp)
	if sb, ok := a.disp.builder.(interface {
		SetStaticUploader(func(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error)
	}); ok {
		sb.SetStaticUploader(a.disp.uploadStaticBundle)
	}
	addrs, _, ver := endpoints.dialList(a.dialMesh())
	if _, err := conns.use(addrs[0]); err != nil {
		return err
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wg.Add(4)
	go func() { defer wg.Done(); a.meshLoop(ctx) }()
	go func() { defer wg.Done(); a.eventsLoop(ctx) }()
	go func() { defer wg.Done(); a.renewLoop(ctx, conns.current) }()
	go func() { defer wg.Done(); a.sweepLoop(ctx) }()
	wg.Go(func() { a.tcp.Run(ctx) })
	wg.Go(func() { a.peers.loop(ctx, a.log, a.cfg.MeshPeerInterval, a.meshPeerStatus) })
	if proxyLoop != nil {
		wg.Go(func() { ; proxyLoop.Run(ctx, 30*time.Second) })
	}
	if ing, ok := envProxies.(DBIngress); ok && ing.Ingress() {
		if p, ok := envProxies.(interface {
			RunIngressProbes(context.Context, time.Duration)
		}); ok {
			wg.Go(func() { p.RunIngressProbes(ctx, 20*time.Second) })
		}
	}
	if cfgLoop != nil {
		wg.Go(func() { ; cfgLoop.Run(ctx, 30*time.Second) })
		if q, ok := cfgLoop.(interface{ RunQueues(context.Context) }); ok {
			wg.Go(func() { ; q.RunQueues(ctx) }) // queue and alarm deliveries
		}
	}
	if a.disp.sandboxes != nil {
		wg.Go(func() { a.disp.sandboxes.RunWatchdog(ctx) })
	}

	attempt, unreachable, idx := 0, 0, 0
	var down outage
	for {
		// A changed list restarts at its first address, so a new endpoint is tried right away.
		// The mesh control address leads once the node joined; it is preferred on every
		// reconnect, so a restart of either side comes back on the private path.
		addrs, prefer, v := endpoints.dialList(a.dialMesh())
		if v != ver {
			ver, idx = v, 0
			conns.retain(addrs)
		}
		if idx >= len(addrs) {
			idx = 0
		}
		i, err := conns.ready(ctx, addrs, idx, cfg.DialBudget, prefer, cfg.MeshPreferGrace)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			// Nothing answered: the panel is down or moving. Waiting on gRPC's own backoff
			// here once kept agents from a panel that was already back for over a minute;
			// rounds stay a dial budget apart instead, with jitter so agents spread out.
			delay := backoff(unreachable, cfg.ReconnectMin, max(cfg.ReconnectMin, cfg.DialBudget))
			unreachable++
			a.control.releaseHold() // a held-off mesh address beats no panel at all
			probe := down.failedRound(time.Now(), err)
			a.log.Warn("panel unreachable, retrying", "panels", addrs, "err", err, "in", delay.Round(time.Millisecond),
				"down", time.Since(down.start).Round(time.Second), "round", down.rounds)
			if probe {
				// In the background: probing (up to its budget) never delays the next dial.
				snap := down
				go a.logOutageProbe(ctx, snap, slices.Clone(addrs), a.peers.summary())
			}
			if !sleepCtx(ctx, delay) {
				return nil
			}
			continue
		}
		unreachable, idx = 0, i
		addr := addrs[idx]
		a.log.Info("dialing panel", "panel", addr, "path", a.pathOf(addr))
		var adopted atomic.Bool
		restored := a.restoredLogger(ctx, down, addr, &adopted)
		a.onAdopt.Store(&restored)
		start := time.Now()
		conn, err := conns.use(addr)
		if err == nil {
			addr, err = a.session(ctx, agentpb.NewAgentServiceClient(conn), addr)
		}
		if ctx.Err() != nil {
			return nil
		}
		lasted := time.Since(start)
		a.onAdopt.Store(nil)
		if lasted > time.Minute {
			attempt = 0
		}
		if addr == endpoints.meshAddr() {
			a.control.endedMeshSession(lasted, err)
		}
		delay := backoff(attempt, cfg.ReconnectMin, cfg.ReconnectMax)
		attempt++
		if i := slices.Index(addrs, addr); i >= 0 {
			idx = i // the session may have moved to the mesh address
		}
		idx = nextPanelAddr(len(addrs), idx, lasted)
		a.log.Warn("panel stream ended, reconnecting", append([]any{"panel", addr, "path", a.pathOf(addr), "err", err, "in", delay.Round(time.Millisecond),
			"lasted", lasted.Round(time.Second), "adopted", adopted.Load()}, a.tcp.Attrs(addr)...)...)
		// A stream the panel never adopted does not end the outage: it goes on, with this error.
		if adopted.Load() || lasted > time.Minute || !down.active() {
			down.begin(time.Now(), err)
		} else {
			down.streamFailed(err)
		}
		if !sleepCtx(ctx, delay) {
			return nil
		}
	}
}

// dialMesh reports whether the mesh control address belongs in the dial order: this node has
// a mesh address (joined, or joined before a restart) and no short mesh session just ended.
func (a *agent) dialMesh() bool {
	_, ip, _ := a.mesh.snapshot()
	return ip != "" && !a.control.heldOff()
}

// pathOf names the path of a panel address for logs: mesh for the control plane's mesh
// address, else public.
func (a *agent) pathOf(addr string) string {
	if addr != "" && addr == a.endpoints.meshAddr() {
		return "mesh"
	}
	return "public"
}

// sleepCtx waits for d and reports false when ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// backoff is full-jitter exponential backoff.
func backoff(attempt int, min, max time.Duration) time.Duration {
	d := min
	for i := 0; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return min/2 + time.Duration(rand.Int64N(int64(d-min/2)+1))
}

// stream is one Connect stream with its writer, heartbeat and reader goroutines.
type stream struct {
	addr   string
	sess   *session
	cancel context.CancelFunc
	done   chan struct{} // closed once the reader ended and the goroutines are gone
	err    error         // why, valid after done
	acked  chan struct{} // closed on the panel's HelloAck: the stream was adopted
	ackMu  sync.Once
	// adopt runs once, on the first message the panel sends on the stream (only a registered
	// conn gets any): results move here before that message is dispatched.
	adopt sync.Once
}

// openStream dials client's stream, sends Hello and starts the goroutines that serve it.
// Commands it receives are dispatched like on any other stream; their results go to the
// agent's current session (the panel matches results by request id, not by stream).
func (a *agent) openStream(ctx context.Context, client agentpb.AgentServiceClient, addr string) (*stream, error) {
	sctx, sdone := context.WithCancel(ctx)
	// The gRPC stream has a context of its own, ended after sctx (below): an agent that stops
	// closes its side first, and cancelling the stream would reset it instead.
	gctx, gcancel := context.WithCancel(context.WithoutCancel(ctx))
	cancel := func() { sdone(); gcancel() }
	// Until the goodbye below is in charge the two end together: opening the stream and
	// sending Hello must stay interruptible.
	early := context.AfterFunc(sctx, gcancel)
	st, err := client.Connect(gctx)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("connect: %w", err)
	}
	hello, err := a.hello(sctx, addr)
	if err != nil {
		cancel()
		return nil, err
	}
	if err := st.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Hello{Hello: hello}}); err != nil {
		cancel()
		return nil, fmt.Errorf("send hello: %w", err)
	}
	a.log.Info("connected to panel", "panel", addr, "path", a.pathOf(addr), "containers", len(hello.GetContainers()))
	s := &session{
		beats: make(chan *agentpb.AgentMessage, beatQueue),
		out:   make(chan *agentpb.AgentMessage, outQueue),
		done:  make(chan struct{}),
	}
	r := &stream{addr: addr, sess: s, cancel: cancel, done: make(chan struct{}), acked: make(chan struct{})}
	errc := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(3)
	sent := make(chan struct{}) // the sender is gone: nothing else writes to the stream
	// Not stopped in time: sctx ended during setup and the stream is already reset, which the
	// goroutine below then only repeats.
	early()
	go func() {
		<-sctx.Done()
		// The agent itself is stopping (a restart, an update, a shutdown): say so. The panel
		// reads the half-close as an orderly end and ends the stream; a reset looks to it like
		// a dropped connection. Any other end of sctx (a failed stream, a takeover) has
		// nothing to announce and resets the stream at once, as a send stuck on a dead
		// connection needs.
		if a.stopping() {
			t := time.NewTimer(goodbyeWait)
			select {
			case <-sent: // CloseSend must not run beside Send
				if st.CloseSend() == nil {
					select {
					case <-r.done:
					case <-t.C:
					}
				}
			case <-t.C:
			}
			t.Stop()
		}
		gcancel()
	}()
	// the only goroutine that calls st.Send after Hello; a waiting heartbeat goes first, so a
	// burst of logs cannot make the node look dead
	go func() {
		defer wg.Done()
		defer close(sent)
		for {
			var m *agentpb.AgentMessage
			select {
			case m = <-s.beats:
			default:
				select {
				case <-sctx.Done():
					return
				case m = <-s.beats:
				case m = <-s.out:
				}
			}
			if err := st.Send(m); err != nil {
				errc <- fmt.Errorf("send: %w", err)
				cancel()
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		a.heartbeatLoop(sctx, s)
	}()
	go func() {
		defer wg.Done()
		a.detectionLoop(sctx)
	}()
	go func() {
		defer close(r.done)
		defer wg.Wait()
		defer cancel()
		defer close(s.done)
		for {
			msg, err := st.Recv()
			if err != nil {
				select {
				case werr := <-errc:
					r.err = werr
				default:
					if errors.Is(err, io.EOF) {
						r.err = errors.New("panel closed the stream")
					} else {
						r.err = fmt.Errorf("recv: %w", err)
					}
				}
				return
			}
			if ack := msg.GetHelloAck(); ack != nil {
				// A replaced panel refuses this node itself; one that did not (it cannot verify
				// the proof, or lost its state) is still not obeyed.
				if stale, err := a.epoch.observe(ack.GetPanelEpoch()); stale || err != nil {
					if err == nil {
						err = fmt.Errorf("panel %s has epoch %d, older than the panel this node follows: it was replaced", addr, ack.GetPanelEpoch().GetEpoch())
					}
					a.log.Error("leaving the panel", "panel", addr, "err", err)
					r.err = err
					return
				}
				r.adopt.Do(func() { a.setSess(s, nil) })
				r.ackMu.Do(func() { close(r.acked) })
				if f := a.onAdopt.Load(); f != nil {
					(*f)()
				}
				a.log.Debug("panel adopted the stream", "panel", addr, "remote", ack.GetRemoteAddr(), "path", ack.GetPath())
				continue
			}
			if sctx.Err() != nil {
				continue // leaving: nothing new is started; the panel sends it to the next stream
			}
			// The registry's resend of a command in flight can beat the HelloAck to this stream;
			// its result must not go to the old stream the panel already cancelled.
			r.adopt.Do(func() { a.setSess(s, nil) })
			a.disp.handle(ctx, sctx, msg)
		}
	}()
	return r, nil
}

// goodbyeWait bounds a stopping agent's goodbye: its sender leaving, then the panel ending the
// stream it half-closed.
const goodbyeWait = 2 * time.Second

// stopping reports whether the agent as a whole is ending (Run's context), as opposed to one
// stream or session of it.
func (a *agent) stopping() bool {
	select {
	case <-a.stop:
		return true
	default:
		return false
	}
}

// setSess makes s the session results and heartbeats go to; a nil s clears it only when cur
// is still the current one (a replaced session must not clear its successor).
func (a *agent) setSess(s, cur *session) {
	a.sessMu.Lock()
	if s != nil || a.sess == cur {
		a.sess = s
	}
	a.sessMu.Unlock()
}

// session serves one control stream on addr until it ends and returns the address it ended
// on. While the stream is not on the control plane's mesh address, a prober looks for that
// path and the stream is taken over to it once the panel adopted the new one.
func (a *agent) session(ctx context.Context, client agentpb.AgentServiceClient, addr string) (string, error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if a.disp.volumes != nil {
		a.disp.volumes.setClient(client)
		defer a.disp.volumes.setClient(nil)
	}
	cur, err := a.openStream(sctx, client, addr)
	if err != nil {
		return addr, err
	}
	a.control.dialed(addr)
	a.endpoints.noteDialed(addr)
	cur.adopt.Do(func() {}) // current from the start; a late first message must not reclaim it
	a.setSess(cur.sess, nil)
	defer func() { a.setSess(nil, cur.sess) }()

	requests := make(chan *switchRequest)
	var curMu sync.Mutex
	curAddr := func() string {
		curMu.Lock()
		defer curMu.Unlock()
		return cur.addr
	}
	prober := make(chan struct{})
	defer func() { cancel(); <-prober }()
	go func() { defer close(prober); a.meshProber(sctx, curAddr, requests) }()
	for {
		select {
		case <-cur.done:
			return cur.addr, cur.err
		case req := <-requests:
			next, client, err := a.takeover(sctx, cur, req.addr)
			req.done <- err
			if err != nil {
				continue
			}
			curMu.Lock()
			cur = next
			curMu.Unlock()
			if a.disp.volumes != nil {
				a.disp.volumes.setClient(client)
			}
		}
	}
}

// takeover opens a second stream on the verified mesh address and waits for the panel's
// HelloAck on it: the registry replaces a node's connection on a new Hello, acknowledges it
// and ends the old stream ("connection replaced"). Only the ack counts; the old stream ending
// for any other reason inside the window proves nothing (a panel that pushed a mesh address
// always acks, so there is no older panel to fall back to a heuristic for). Until then both
// streams are served. If the new stream ends first (refused) or the window passes without an
// ack (a different panel behind that address), the new stream is closed and cur keeps serving.
func (a *agent) takeover(ctx context.Context, cur *stream, addr string) (*stream, agentpb.AgentServiceClient, error) {
	conn, err := a.conns.conn(addr)
	if err != nil {
		return nil, nil, err
	}
	client := agentpb.NewAgentServiceClient(conn)
	next, err := a.openStream(ctx, client, addr)
	if err != nil {
		return nil, nil, err
	}
	// Results and logs stay on cur until the panel adopts next (its first message on
	// next, see openStream): a refused or stalled stream is never adopted, and the panel only
	// resends what was lost on cur once it cancels cur, which it does on adopting next.
	window := time.NewTimer(a.cfg.MeshTakeoverWindow)
	defer window.Stop()
	select {
	case <-next.acked:
		if _, err := a.conns.use(addr); err != nil { // renewals now run over the mesh connection
			a.log.Warn("mesh connection lost right after the takeover", "err", err)
		}
		a.setSess(next.sess, nil)
		a.control.switched(addr)
		a.log.Info("control stream moved to the mesh address", "panel", addr, "old", cur.addr)
		return next, client, nil
	case <-next.done:
		err = fmt.Errorf("panel refused the stream on %s: %w", addr, next.err)
	case <-window.C:
		err = fmt.Errorf("the panel behind %s did not acknowledge the stream within %v", addr, a.cfg.MeshTakeoverWindow)
	}
	next.cancel()
	<-next.done
	a.setSess(cur.sess, nil) // next may have been adopted by a message without the ack
	return nil, nil, err
}

// send queues m on the current session. It returns false (dropping m) when there is no session
// or ctx ends; results stay in the idempotency cache, so the panel's retry still gets them.
func (a *agent) send(ctx context.Context, m *agentpb.AgentMessage) bool {
	a.sessMu.Lock()
	s := a.sess
	a.sessMu.Unlock()
	if s == nil {
		return false
	}
	select {
	case s.out <- m:
		return true
	case <-s.done:
		return false
	case <-ctx.Done():
		return false
	}
}

// edgeStatus is EdgeStatus for Hello and Heartbeat with the HTTP/3 state the ingress setup
// knows (nil field: unknown, docs/EDGE-OVERVIEW.md).
func (a *agent) edgeStatus() *agentpb.EdgeStatus {
	s := a.edge.status()
	if s != nil {
		s.Http3 = a.disp.ingress.http3()
	}
	return s
}

// geoStatusReport is Heartbeat.geo_status_json: the GeoStatus the panel's geo manager reads
// plus when the database was loaded, which only the edge overview uses (older agents omit it).
func geoStatusReport(g *geoplugin.Manager) any {
	st := g.Status()
	var at int64
	if t := g.LoadedAt(); !t.IsZero() && st.State == "ready" {
		at = t.Unix()
	}
	return struct {
		core.GeoStatus
		LoadedAtUnix int64 `json:"loaded_at_unix,omitempty"`
	}{st, at}
}

func (a *agent) hello(ctx context.Context, dialAddr string) (*agentpb.Hello, error) {
	ident, _ := a.id.get()
	caps, err := a.rt.Capabilities(ctx)
	if err != nil {
		return nil, err
	}
	containers, err := a.rt.ListManaged(ctx)
	if err != nil {
		return nil, err
	}
	var jobs []*agentpb.RunningJob
	if jr, okJR := a.rt.(JobRunner); okJR {
		if jobs, err = jr.ListJobs(ctx); err != nil {
			a.log.Warn("list job containers for hello", "err", err)
			jobs = nil
		}
	}
	var sandboxesRunning []*agentpb.RunningSandbox
	if a.disp.sandboxes != nil {
		if sandboxesRunning, err = a.disp.sandboxes.ListSandboxes(ctx); err != nil {
			a.log.Warn("list sandbox containers for hello", "err", err)
			sandboxesRunning = nil
		}
	}
	_, tunErr := os.Stat("/dev/net/tun")
	a.disp.ingress.refreshHTTP3(ctx)
	panelAddrs := a.endpoints.pushedList()
	_, switchErr := a.control.snapshot()
	backend, _, relayed := a.mesh.snapshot()
	tsVersion := a.mesh.tailscaleVersion(ctx)
	iso, isoErr := a.isolation()
	ext, extErr, extN := a.externalAllowlist()
	var builderVersion string
	if bv, ok := a.disp.builder.(interface{ BuilderVersion(context.Context) string }); ok {
		builderVersion = bv.BuilderVersion(ctx)
	}
	return &agentpb.Hello{
		PanelEpoch:              a.epoch.seen(),
		Isolation:               iso,
		IsolationError:          isoErr,
		ExternalAllowlist:       ext,
		ExternalAllowlistError:  extErr,
		ExternalPorts:           int32(extN),
		NodeId:                  ident.NodeID,
		Version:                 a.cfg.Version,
		DockerVersion:           caps.DockerVersion,
		ContainerEngine:         caps.Engine,
		EngineVersion:           caps.EngineVersion,
		Runsc:                   caps.Runsc,
		Tun:                     tunErr == nil,
		BackendIp:               backend,
		MeshRelayed:             relayed,
		PublicIp:                a.publicIP(),
		Ingress:                 ident.Ingress,
		CpuMilli:                int32(caps.NCPU * 1000),
		MemoryMb:                int32(caps.MemTotalBytes >> 20),
		Containers:              containers,
		Jobs:                    jobs,
		Edge:                    a.edgeStatus(),
		GeoRouting:              true,
		GeoCity:                 true,
		EdgeLogs:                true,
		EdgeLogHistory:          true,
		EdgeLatencyMetrics:      true,
		IngressUpgrade:          a.disp.ingress != nil,
		Waf:                     true,
		WafRules:                true,
		WafRateLimit:            true,
		EdgeStorage:             true,
		EdgePow:                 true,
		EdgeCheckV2:             true,
		AttackDetection:         true,
		WafIpBlocks:             true,
		WafScanGroups:           true,
		WafApiRoutes:            true,
		FeatureFlags:            true,
		StaticEdge:              true,
		StaticWaiting:           true,
		StaticBuild:             a.disp.builder != nil,
		Moe:                     true,
		Otel:                    true,
		Config:                  a.configStatus(),
		S3Gateway:               a.configStatus().GetRunning(), // the S3 gateway rides on the config listeners
		S3Keys:                  a.configStatus().GetRunning(),
		Arch:                    runtime.GOARCH,
		SelfUpdate:              a.disp.updater != nil,
		PanelEndpoints:          panelAddrs,
		PanelEndpointsSupported: true,
		PanelEndpointsRetired:   a.endpoints.retiredList(),
		PanelEndpointsRetiredSupported: true,
		PanelEpochSupported:     true,
		PanelMoveIn:             a.disp.panelMove != nil && a.disp.panelMove.root(),
		PanelHeadscale:          a.disp.headscale != nil && a.disp.headscale.root(),
		TailscaleVersion:        tsVersion,
		MeshControlSupported:    true,
		MeshControlAddr:         a.endpoints.meshAddr(),
		ControlDialAddr:         dialAddr,
		ControlSwitchError:      switchErr,
		PanelRelay:              a.relay.available(),
		ListenerHandover:        handover.Supported,
		ShortEnvironmentDns:     true,
		ShortServiceDns:         true,
		PreviewBuildIsolation:   true,
		VolumeTransfer:          a.disp.volumes != nil && a.disp.volumes.runtime != nil,
		DatabaseImport:          a.disp.dbImport != nil && a.disp.volumes != nil,
		DatabasePitr:            a.disp.pitr != nil && a.disp.volumes != nil,
		BackupEncryption:        true,
		BackupRestore:           a.disp.backup != nil,
		VolumeBackup:            a.disp.backup != nil && a.disp.volumes != nil && a.disp.volumes.runtime != nil,
		ContainerFiles:          supportsContainerFiles(a.rt),
		ContainerHealthcheck:    supportsContainerFiles(a.rt), // the same real Docker runtimes
		ServiceConfig:           supportsContainerFiles(a.rt),
		JobServiceConfig:        supportsContainerFiles(a.rt),
		SharedVolumes:           supportsContainerFiles(a.rt), // the volume owner check is the Docker runtime's
		InstanceDiagnostics:     supportsDiagnostics(a.rt),
		ExtraPorts:              supportsExtraPorts(a.rt),
		ContainerRecovery:       supportsRecovery(a.rt),
		RuntimeHealthRecovery:   supportsRecovery(a.rt),
		InstanceProxies:         true,
		DuckdbWriterCheck:       supportsWriterCheck(a.rt),
		DbForwarder:             a.dbForwarder(),
		DbForwarderExternalTls:  a.dbForwarder(),
		DbIngress:               a.dbIngress(),
		DbReadRoutes:            true,
		DbWriteRoute:            true,
		DbSelect:                true,
		RegionalCells:           true,
		Dataplane:               dataplaneStatus(),
		DbForwarderOffReason:    a.dbForwarderOffReason(),
		PublicUdp:               true,
		PublicTcpForwarder:      a.publicTCPForwarder(),
		PublicTcpProxyProtocol:  a.publicTCPForwarder(),
		BuilderVersion:          builderVersion,
		Sandboxes:               a.disp.sandboxes != nil,
		SandboxEgressIsolation:  a.sandboxEgressIsolation(),
		SandboxesRunning:        sandboxesRunning,
		SandboxStartup:          a.disp.sandboxes.StartupSupported(),
		SandboxCheckpoint:       a.disp.sandboxes != nil && a.disp.sandboxes.CheckpointSupported(ctx),
		CpuSignature:            docker.CPUSignature(),
		SandboxDataPort:         a.disp.sandboxes.DataPort(),
		EphemeralRunner:         a.disp.runnerRt != nil,
		DedicatedCiRunner:       a.disp.runnerRt != nil && a.cfg.AllowDedicatedCIRunner,
	}, nil
}

func (a *agent) sandboxEgressIsolation() bool {
	if a.disp != nil && a.disp.sandboxes != nil {
		return a.disp.sandboxes.EgressIsolation()
	}
	if fw, ok := a.envProxies.(SandboxFirewall); ok {
		return fw.SandboxIsolation()
	}
	return false
}

func supportsWriterCheck(rt Runtime) bool {
	_, ok := rt.(ImageWriterVerifier)
	return ok
}

func supportsRecovery(rt Runtime) bool {
	_, ok := rt.(ContainerRecoverer)
	return ok
}

func supportsDiagnostics(rt Runtime) bool {
	_, ok := rt.(InstanceDiagnoser)
	return ok
}

// Injected runtimes must not advertise file installation they may silently ignore.
func supportsContainerFiles(rt Runtime) bool {
	switch rt.(type) {
	case *docker.Runtime, *meshRuntime:
		return true
	default:
		return false
	}
}

// supportsExtraPorts: only the Docker runtime (and the mesh wrapper around it) publishes
// RunContainer.extra_ports; an injected runtime would drop them.
func supportsExtraPorts(rt Runtime) bool {
	switch rt.(type) {
	case *docker.Runtime, *meshRuntime:
		return true
	default:
		return false
	}
}

// isolation reports the east-west isolation state for Hello and Heartbeat.
func (a *agent) isolation() (bool, string) {
	if a.envProxies == nil {
		return false, "east-west proxies are not available with this runtime"
	}
	return a.envProxies.Isolation()
}

// dbIngress is Hello.db_ingress.
func (a *agent) dbIngress() bool {
	i, ok := a.envProxies.(DBIngress)
	return ok && i.Ingress()
}

// publicTCPForwarder is Hello.public_tcp_forwarder and Hello.public_tcp_proxy_protocol.
func (a *agent) publicTCPForwarder() bool {
	p, ok := a.envProxies.(PublicTCPProxy)
	return ok && p.PublicTCPForwarder()
}

// dbIngressStatus is Heartbeat.db_ingress (nil: none).
func (a *agent) dbIngressStatus() *agentpb.DBIngressStatus {
	if i, ok := a.envProxies.(DBIngress); ok && i.Ingress() {
		return i.DBIngressStatus()
	}
	return nil
}

// externalAllowlist reports the database external access allowlist state.
func (a *agent) externalAllowlist() (bool, string, int) {
	if e, ok := a.envProxies.(ExternalPorts); ok {
		return e.ExternalAllowlist()
	}
	return false, "database external access is not available with this runtime", 0
}

func (a *agent) heartbeatLoop(ctx context.Context, s *session) {
	t := time.NewTicker(a.cfg.HeartbeatInterval)
	defer t.Stop()
	a.node.sample() // prime the CPU delta
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.hbWake:
		}
		n := a.node.sample()
		// Stats, system containers' memory, and sandbox stats run side by side under bounded
		// deadlines so slow sandbox sampling never starves heartbeats or trips panel HeartbeatTimeout.
		sctx, cancel := context.WithTimeout(ctx, a.cfg.HeartbeatInterval)
		sysc := a.systemMemory(sctx, n)
		sbxTimeout := min(a.cfg.HeartbeatInterval/2, 5*time.Second)
		if sbxTimeout <= 0 {
			sbxTimeout = 5 * time.Second
		}
		sbxCtx, sbxCancel := context.WithTimeout(sctx, sbxTimeout)
		sbxCh := make(chan []*agentpb.SandboxStats, 1)
		go func() {
			defer sbxCancel()
			sbxCh <- a.disp.sandboxes.Stats(sbxCtx)
		}()
		stats, err := a.rt.Stats(sctx)
		if err != nil {
			a.log.Warn("container stats", "err", err)
		}
		sys := <-sysc
		sbxStats := <-sbxCh
		cancel()
		var memory *agentpb.MemoryBreakdown
		// Without workload stats the breakdown would file every workload under "other".
		if err == nil && sys != nil {
			rss, _ := a.node.selfRSS()
			memory = memoryBreakdown(n, rss, stats, *sys)
		}
		_, meshIP, relayed := a.mesh.snapshot()
		iso, isoErr := a.isolation()
		ext, extErr, extN := a.externalAllowlist()
		dialAddr, switchErr := a.control.snapshot()
		legacy, legacyKnown := a.legacyResolvers(ctx)
		edgeSt := a.edgeStatus()
		var trafficDeltas []*agentpb.EdgeTrafficDelta
		var checkDeltas []*agentpb.EdgeCheckDelta
		if edgeSt != nil {
			trafficDeltas = a.edge.drainTrafficDeltas()
			edgeSt.TrafficDeltas = trafficDeltas
			checkDeltas = a.edge.drainCheckDeltas()
			edgeSt.CheckDeltas = checkDeltas
		}
		hb := &agentpb.Heartbeat{
			ControlDialAddr:        dialAddr,
			ControlSwitchError:     switchErr,
			Isolation:              iso,
			IsolationError:         isoErr,
			ExternalAllowlist:      ext,
			ExternalAllowlistError: extErr,
			ExternalPorts:          int32(extN),
			MeshIp:                 meshIP,
			MeshRelayed:            relayed,
			TailscaleVersion:       a.mesh.joiner.Version(),
			DbIngress:              a.dbIngressStatus(),
			PublicIp:               a.publicIP(),
			AtUnix:                 time.Now().Unix(),
			CpuUsedMilli:           n.cpuUsedMilli,
			MemoryUsedMb:           n.memUsedMB,
			DiskFreeMb:             n.diskFreeMB,
			DiskTotalMb:            n.diskTotalMB,
			Containers:             stats,
			Edge:                   edgeSt,
			Memory:                 memory,
			LegacyResolvers:        legacy,
			LegacyResolversUnknown: !legacyKnown,
			Dataplane:              dataplaneStatus(),
			S3Gateway:              a.s3GatewayStatus(),
			SandboxEgressIsolation: a.sandboxEgressIsolation(),
			ActiveSandboxes:        a.disp.sandboxes.ActiveCount(),
			SandboxStats:           sbxStats,
			SandboxDataPort:        a.disp.sandboxes.DataPort(),
			SandboxUsageDeltas:     a.disp.sandboxes.DrainUsageDeltas(),
		}
		if a.moe != nil {
			hb.MoeStatusJson, _ = json.Marshal(a.moe.Status())
		}
		if a.otel != nil && a.otel.ShouldReport() {
			hb.OtelStatusJson, _ = json.Marshal(a.otel.Status())
		}
		if a.geo != nil {
			hb.GeoStatusJson, _ = json.Marshal(geoStatusReport(a.geo))
		}
		if a.waf != nil {
			status := a.waf.Status()
			// The capacity (32 active profiles) is enforced by the edge's routing table, not
			// the plugin process, so which profiles are over it is reported from there.
			if srv := a.edge.server(); srv != nil {
				status.DroppedProfiles = srv.DroppedWAFProfiles()
				status.Health = srv.WAFHealth()
			}
			hb.WafStatusJson, _ = json.Marshal(status)
			if events := a.waf.Events(); len(events) > 0 {
				b, _ := json.Marshal(events)
				if !a.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_WafEventsJson{WafEventsJson: b}}) {
					// The stream ended between the two: the events wait for the next one.
					a.waf.Requeue(events)
				}
			}
		}
		if sample, err := a.routers.sampleHTTP(ctx); err == nil && sample != nil {
			hb.RouterRequests = successfulRouterRequests(sample)
			hb.RouterHttp = sample.routers
			hb.RouterHttpAtUnixNano = sample.at.UnixNano()
			hb.TraefikStartedAt = sample.started
		}
		if ctx.Err() != nil {
			a.edge.requeueTrafficDeltas(trafficDeltas)
			a.edge.requeueCheckDeltas(checkDeltas)
			return
		}
		select {
		case s.beats <- &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: hb}}:
		case <-ctx.Done():
			a.edge.requeueTrafficDeltas(trafficDeltas)
			a.edge.requeueCheckDeltas(checkDeltas)
			return
		}
	}
}

// systemMemory reads the memory of Berth's own containers in the background. It yields nil
// when the runtime cannot list them or the host memory is unknown; the heartbeat then carries
// no breakdown and the panel shows only memory_used_mb.
func (a *agent) systemMemory(ctx context.Context, n nodeSample) <-chan *docker.SystemMemory {
	out := make(chan *docker.SystemMemory, 1)
	r, ok := a.rt.(SystemMemoryReader)
	if !ok || n.memTotalMB == 0 {
		out <- nil
		return out
	}
	go func() {
		sys, err := r.SystemMemory(ctx)
		if err != nil {
			a.log.Warn("system container memory", "err", err)
			out <- nil
			return
		}
		out <- &sys
	}()
	return out
}

// meshLoop refreshes the mesh IP and DERP-only detection once the node joined.
func (a *agent) meshLoop(ctx context.Context) {
	t := time.NewTicker(a.cfg.MeshCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		rctx, cancel := context.WithTimeout(ctx, a.cfg.MeshCheckInterval)
		if err := a.mesh.refresh(rctx); err != nil && ctx.Err() == nil {
			a.log.Warn("mesh status", "err", err)
		}
		cancel()
	}
}

func (a *agent) eventsLoop(ctx context.Context) {
	attempt := 0
	for {
		start := time.Now()
		err := a.rt.Events(ctx, func(ev *agentpb.ContainerEvent) {
			a.containersChanged(ev)
			switch ev.GetAction() {
			case "stop", "die", "destroy", "kill", "oom":
				if a.disp != nil && ev.GetContainerId() != "" {
					a.disp.invalidateInvoke(ev.GetContainerId())
				}
			}
			if ev.GetAction() == "destroy" && ev.GetInstanceId() != "" && a.otel != nil {
				a.otel.UnregisterInstance(ev.GetInstanceId())
			} else if ev.GetAction() == "start" && a.otel != nil && a.otelRecover != nil && ev.GetContainerId() != "" {
				if ev.GetInstanceId() == "" || !a.otel.HasInstance(ev.GetInstanceId()) {
					a.otelRecover(ctx, ev.GetContainerId())
				}
			}
			a.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Event{Event: ev}})
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			attempt = 0
		}
		// The containers that went down with the engine wait for this connection.
		delay := backoff(attempt, time.Second, 5*time.Second)
		attempt++
		a.log.Warn("docker events stream ended", "err", err, "retry_in", delay.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (a *agent) renewLoop(ctx context.Context, conn func() grpc.ClientConnInterface) {
	check := func() {
		renewed, err := renew(ctx, conn(), a.id, a.cfg.DataDir, time.Now())
		if err != nil {
			a.log.Warn("certificate renewal failed", "err", err)
		} else if renewed {
			_, leaf := a.id.get()
			a.log.Info("certificate renewed", "not_after", leaf.NotAfter)
		}
	}
	check()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			check()
		}
	}
}

func (a *agent) sweepLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.disp.cache.sweep()
			if ro, ok := a.disp.builder.(interface{ ReapOrphanBuildkit(context.Context) }); ok {
				rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				ro.ReapOrphanBuildkit(rctx)
				cancel()
			}
			if a.disp.sandboxes != nil {
				rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				a.disp.sandboxes.ReapOrphanNetworks(rctx)
				cancel()
			}
		}
	}
}

// rebuildOtelContainers recovers bridge token registrations and redactors (including
// berth.files mounted secrets) for all non-removing/non-dead containers labelled
// berth.otel.enabled=1 so agent restarts and container crash-restarts keep valid tokens.
func rebuildOtelContainers(ctx context.Context, cli *client.Client, cs health.ContainerSecrets, otel *otelplugin.Manager, log *slog.Logger) {
	if cli == nil || otel == nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	f := client.Filters{}.Add("label", otelplugin.LabelOtelEnabled+"=1")
	res, err := cli.ContainerList(rctx, client.ContainerListOptions{All: true, Filters: f})
	if err != nil || len(res.Items) == 0 {
		return
	}
	snaps := make([]otelplugin.ContainerSnapshot, 0, len(res.Items))
	for _, c := range res.Items {
		if c.State == container.StateRemoving || c.State == container.StateDead {
			continue
		}
		if snap, ok := inspectOtelContainer(rctx, cli, cs, c.ID, log); ok {
			snaps = append(snaps, snap)
		}
	}
	if n := otel.RebuildFromContainers(snaps); n > 0 && log != nil {
		log.Info("rebuilt OTel container tokens after agent restart", "containers", n)
	}
}

// recoverOtelContainer re-registers a single OTel-enabled container (e.g. on container
// start events or after RecoverContainer) if it was not yet in the token store.
func recoverOtelContainer(ctx context.Context, cli *client.Client, cs health.ContainerSecrets, otel *otelplugin.Manager, containerID string, log *slog.Logger) {
	if cli == nil || otel == nil || containerID == "" {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snap, ok := inspectOtelContainer(rctx, cli, cs, containerID, log)
	if !ok {
		return
	}
	if n := otel.RebuildFromContainers([]otelplugin.ContainerSnapshot{snap}); n > 0 && log != nil {
		log.Info("recovered OTel container token", "container", containerID, "instance", snap.Labels["berth.instance"])
	}
}

func inspectOtelContainer(ctx context.Context, cli *client.Client, cs health.ContainerSecrets, containerID string, log *slog.Logger) (otelplugin.ContainerSnapshot, bool) {
	ins, err := cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil || ins.Container.Config == nil {
		return otelplugin.ContainerSnapshot{}, false
	}
	if ins.Container.State != nil && (ins.Container.State.Status == container.StateRemoving || ins.Container.State.Status == container.StateDead) {
		return otelplugin.ContainerSnapshot{}, false
	}
	labels := ins.Container.Config.Labels
	if labels[otelplugin.LabelOtelEnabled] != "1" {
		return otelplugin.ContainerSnapshot{}, false
	}
	var extraRedact []string
	if cs != nil {
		vals, err := cs.ContainerSecrets(ctx, containerID)
		if err != nil {
			if log != nil {
				log.Warn("skipping OTel registration: failed to read container secrets", "container", containerID, "err", err)
			}
			return otelplugin.ContainerSnapshot{}, false
		}
		extraRedact = append(extraRedact, vals...)
	}
	if filesLabel := labels[docker.LabelFiles]; filesLabel != "" && len(extraRedact) == 0 {
		// Fallback when cs is nil (or skipped unmanaged test containers): read berth.files directly
		// from the container filesystem and fail closed if any labeled secret file is unreadable.
		fv, err := readContainerFileSecrets(ctx, cli, containerID, filesLabel)
		if err != nil {
			if log != nil {
				log.Warn("skipping OTel registration: failed to read container file secrets", "container", containerID, "err", err)
			}
			return otelplugin.ContainerSnapshot{}, false
		}
		extraRedact = append(extraRedact, fv...)
	}
	var attached []string
	if ins.Container.NetworkSettings != nil {
		for name := range ins.Container.NetworkSettings.Networks {
			attached = append(attached, name)
		}
	}
	var mode string
	if ins.Container.HostConfig != nil {
		mode = string(ins.Container.HostConfig.NetworkMode)
	}
	return otelplugin.ContainerSnapshot{
		Network:     docker.ContainerNetwork(mode, attached),
		Labels:      labels,
		Env:         ins.Container.Config.Env,
		ExtraRedact: extraRedact,
	}, true
}

// readContainerFileSecrets reads the contents of every path recorded in the container's
// berth.files label from docker.FilesDir, mirroring docker/files.go's fail-closed redaction.
func readContainerFileSecrets(ctx context.Context, cli *client.Client, containerID, label string) ([]string, error) {
	if label == "" {
		return nil, nil
	}
	var paths []string
	if err := json.Unmarshal([]byte(label), &paths); err != nil {
		return nil, fmt.Errorf("container files label: %w", err)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	res, err := cli.CopyFromContainer(ctx, containerID, client.CopyFromContainerOptions{SourcePath: docker.FilesDir})
	if err != nil {
		return nil, fmt.Errorf("read container files for redaction: %w", err)
	}
	defer res.Content.Close()

	const maxFileBytes = 64 << 10
	want := make(map[string]bool, len(paths))
	for _, p := range paths {
		want[p] = true
	}
	tr := tar.NewReader(res.Content)
	var out []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read container files: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		p := path.Join(path.Dir(docker.FilesDir), h.Name)
		if !want[p] {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, maxFileBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read container file: %w", err)
		}
		if len(b) > maxFileBytes {
			return nil, fmt.Errorf("container file %s larger than %d bytes", p, maxFileBytes)
		}
		if len(b) > 0 {
			out = append(out, string(b))
		}
		delete(want, p)
	}
	if len(want) > 0 {
		return nil, fmt.Errorf("container files missing from %s: %d", docker.FilesDir, len(want))
	}
	return out, nil
}
