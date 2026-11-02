package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/backup"
	"github.com/evumi/berth/internal/agent/dbbrowse"
	"github.com/evumi/berth/internal/agent/dbcontrol"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/edgelog"
	"github.com/evumi/berth/internal/agent/geoplugin"
	"github.com/evumi/berth/internal/agent/handover"
	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agent/moeplugin"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agent/wafplugin"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

// outQueue is the per-session send buffer in front of the single writer goroutine.
const outQueue = 256

type agent struct {
	cfg  Config
	log  *slog.Logger
	rt   Runtime
	id   *identityHolder
	disp *dispatcher
	node *nodeMetrics
	// routers scrapes Traefik router request counts on ingress nodes (nil elsewhere).
	routers *routerMetrics
	mesh    *meshNode
	// envProxies runs east-west proxies and isolation; nil with a fake runtime.
	envProxies EnvProxies
	geo        *geoplugin.Manager
	waf        *wafplugin.Manager
	moe        *moeplugin.Manager
	edge       *edgeRunner  // ingress nodes; nil otherwise
	relay      *relayRunner // ingress nodes; nil otherwise
	// pubIP detects and caches the node's public IP (publicip.go); nil: interface only.
	pubIP     *publicIPWatcher
	endpoints *panelEndpoints

	sessMu sync.Mutex
	sess   *session
}

type session struct {
	out  chan *agentpb.AgentMessage
	done chan struct{}
}

// Run connects to the panel and serves commands until ctx is cancelled. It reconnects with
// jittered exponential backoff forever; it returns early only for configuration errors
// (not enrolled, Docker unreachable at start, unusable directories).
func Run(ctx context.Context, cfg Config, deps Deps) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	err := run(ctx, cfg, deps, func() {
		// Duplicate the loopback listeners before shutdown closes them, so the next binary
		// takes them over (cmd/berth-agent execs it with handover.Exec).
		if err := handover.Prepare(); err != nil {
			log := cfg.Logger
			if log == nil {
				log = slog.Default()
			}
			log.Warn("listener handover unavailable; this restart may refuse connections briefly", "err", err)
		}
		cancel(ErrRestart)
	})
	if errors.Is(context.Cause(ctx), ErrRestart) {
		return ErrRestart
	}
	return err
}

func run(ctx context.Context, cfg Config, deps Deps, restart func()) error {
	explicitBackend := cfg.BackendIP != ""
	cfg.defaults()
	if cfg.PanelAddr == "" {
		return errors.New("panel address is required")
	}
	ident, err := LoadIdentity(cfg.DataDir)
	if err != nil {
		return err
	}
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
	if rt == nil {
		d, err := newMeshRuntime(ctx, docker.Options{
			BackendIP: cfg.BackendIP, Logger: cfg.Logger,
			Pulls:       docker.NewPullLedger(filepath.Join(cfg.DataDir, "image-pulls.json"), cfg.Logger),
			JobStateDir: filepath.Join(cfg.DataDir, "jobs"),
		})
		if err != nil {
			return err
		}
		defer d.Close()
		rt = d
	}
	pusher := deps.Pusher
	if pusher == nil && deps.Runtime == nil {
		p, err := newDockerPusher()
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
	if envProxies == nil && deps.Runtime == nil {
		m, closeFn, err := newEnvProxies(ctx, cfg)
		if err != nil {
			return err
		}
		defer closeFn()
		envProxies, proxyLoop = m, m
	}
	// A new buildkitd network gets the isolation rules before its first build.
	if hb, ok := deps.Builder.(interface {
		SetNetworkHook(func(context.Context) error)
	}); ok {
		if r, ok := envProxies.(interface{ Refresh(context.Context) error }); ok {
			hb.SetNetworkHook(r.Refresh)
		}
	}
	// Project config: served on each environment bridge's gateway (configserver.go).
	cfgSrv := deps.Config
	var cfgLoop interface {
		Run(ctx context.Context, every time.Duration)
	}
	if cfgSrv == nil && deps.Runtime == nil && cfg.ConfigPort > 0 {
		s, closeFn, err := newConfigServer(ctx, cfg, envProxies, ident.NodeID)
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
	var geo *geoplugin.Manager
	var waf *wafplugin.Manager
	var moe *moeplugin.Manager
	if ident.Ingress {
		geo = geoplugin.New(ctx, cfg.DataDir)
		defer geo.Close()
		download := newSelfUpdater(cfg.Version, cfg.Logger, func() []byte { return []byte(ident.CAPEM) }, func() {})
		waf = wafplugin.New(ctx, wafplugin.Config{DataDir: cfg.DataDir, Version: cfg.Version, HTTP: download.client})
		defer waf.Close()
		moe = moeplugin.New(ctx, moeplugin.Config{DataDir: cfg.DataDir, Version: cfg.Version, HTTP: download.client})
		defer moe.Close()
	}
	cfg.Geo = geo
	cfg.WAF = waf
	cfg.Moe = moe
	if ident.Ingress {
		cfg.EdgeLogs = edgelog.New()
	}
	edgeRun := startEdge(ctx, cfg, ident.NodeID, ident.Ingress, routes)
	defer edgeRun.close()
	relayRun := startRelay(ctx, cfg, ident.Ingress, routes)
	defer relayRun.close()
	// Every enabled listener has now adopted its socket; release disabled ones.
	handover.CloseUnused()

	endpoints, err := openPanelEndpoints(cfg.DataDir, cfg.PanelAddr)
	if err != nil {
		return err
	}
	a := &agent{
		cfg:       cfg,
		log:       cfg.Logger.With("node_id", ident.NodeID),
		rt:        rt,
		id:        holder,
		node:      &nodeMetrics{procRoot: "/proc", diskPath: cfg.DataDir},
		mesh:      mn,
		endpoints: endpoints,

		envProxies: envProxies,
		edge:       edgeRun,
		geo:        geo,
		waf:        waf,
		moe:        moe,
		relay:      relayRun,
	}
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
	if bk == nil {
		r, err := backup.New()
		if err != nil {
			return err
		}
		r.Dial = netguard.Policy{AllowPrivate: cfg.AllowPrivateDials}
		dd := cfg.DialDeny
		if dd == nil && deps.Runtime == nil {
			if dd, err = NewDialDenyList(cfg); err != nil {
				return err
			}
		}
		if dd != nil {
			r.Dial.Deny = dd.Rules
		}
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
		builder:  deps.Builder,
		backup:   bk,
		health:   &health.Checker{State: rt},
		routes:   routes,
		mesh:     joiner,
		cache:    newResultCache(cfg.ResultTTL),
		cmdSem:   make(chan struct{}, cfg.MaxConcurrent),
		logSem:   make(chan struct{}, cfg.MaxStreams),
		jobSem:   make(chan struct{}, 32),
		httpSem:  make(chan struct{}, 64),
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
		geo:        geo,
		waf:        waf,
		moe:        moe,
	}
	if deps.Runtime == nil {
		if cli, err := client.New(client.FromEnv); err == nil {
			defer cli.Close()
			a.disp.valkey = &valkey.Runner{Docker: cli}
			a.disp.browse = &dbbrowse.Runner{Docker: cli}
			// Redact (optional): rt is the Runtime external_tls_rotate's new private key must
			// be added to (its redaction set lives there, not in this standalone client); rt
			// implements dbcontrol.Redactor through *docker.Runtime or the mesh wrapper.
			redact, _ := rt.(dbcontrol.Redactor)
			a.disp.control = &dbcontrol.Runner{Docker: cli, Redact: redact}
			a.disp.volumes = &volumeRunner{runtime: &volcopy.Runner{Docker: cli}}
			a.disp.exportSem = make(chan struct{}, 1)
			a.disp.importSem = make(chan struct{}, 1)
		}
	} else if deps.Valkey != nil {
		a.disp.valkey = deps.Valkey
	}
	a.disp.updater = newSelfUpdater(cfg.Version, a.log, a.disp.caPEM, restart)
	if deps.SelfUpdate != nil {
		deps.SelfUpdate(a.disp.updater)
	}
	if edgeRun != nil && edgeRun.srv != nil {
		a.disp.edge = edgeRun.srv
	}
	if relayRun != nil && relayRun.srv != nil {
		a.disp.relay = relayRun.srv
	}
	execer, _ := rt.(Execer)
	a.disp.exec = newExecManager(a.log, execer, execLimits{MaxSessions: cfg.MaxExecSessions}, a.send)

	conns := &panelConns{conns: map[string]*grpc.ClientConn{}, dial: func(addr string) []grpc.DialOption {
		return append([]grpc.DialOption{
			grpc.WithTransportCredentials(credentials.NewTLS(holder.clientTLS(hostOnly(addr)))),
			grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
			// An editable app's build request carries its files (up to 8 MiB); gRPC's default is 4 MiB.
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16 << 20)),
		}, deps.DialOptions...)
	}}
	defer conns.closeAll()
	addrs, ver := endpoints.dialList()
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
	if proxyLoop != nil {
		wg.Add(1)
		go func() { defer wg.Done(); proxyLoop.Run(ctx, 30*time.Second) }()
	}
	if cfgLoop != nil {
		wg.Add(1)
		go func() { defer wg.Done(); cfgLoop.Run(ctx, 30*time.Second) }()
		if q, ok := cfgLoop.(interface{ RunQueues(context.Context) }); ok {
			wg.Add(1)
			go func() { defer wg.Done(); q.RunQueues(ctx) }() // queue and alarm deliveries
		}
	}

	attempt, unreachable, idx := 0, 0, 0
	for {
		// A changed list restarts at its first address, so a new endpoint is tried right away.
		addrs, v := endpoints.dialList()
		if v != ver {
			ver, idx = v, 0
			conns.retain(addrs)
		}
		i, err := conns.ready(ctx, addrs, idx, cfg.DialBudget)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			// Nothing answered: the panel is down or moving. Waiting on gRPC's own backoff
			// here once kept agents from a panel that was already back for over a minute;
			// rounds stay a dial budget apart instead, with jitter so agents spread out.
			delay := backoff(unreachable, cfg.ReconnectMin, max(cfg.ReconnectMin, cfg.DialBudget))
			unreachable++
			a.log.Warn("panel unreachable, retrying", "panels", addrs, "err", err, "in", delay.Round(time.Millisecond))
			if !sleepCtx(ctx, delay) {
				return nil
			}
			continue
		}
		unreachable, idx = 0, i
		addr := addrs[idx]
		a.log.Info("dialing panel", "panel", addr)
		start := time.Now()
		conn, err := conns.use(addr)
		if err == nil {
			err = a.session(ctx, agentpb.NewAgentServiceClient(conn))
		}
		if ctx.Err() != nil {
			return nil
		}
		lasted := time.Since(start)
		if lasted > time.Minute {
			attempt = 0
		}
		delay := backoff(attempt, cfg.ReconnectMin, cfg.ReconnectMax)
		attempt++
		idx = nextPanelAddr(len(addrs), idx, lasted)
		a.log.Warn("panel stream ended, reconnecting", "panel", addr, "err", err, "in", delay.Round(time.Millisecond))
		if !sleepCtx(ctx, delay) {
			return nil
		}
	}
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

func (a *agent) session(ctx context.Context, client agentpb.AgentServiceClient) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if a.disp.volumes != nil {
		a.disp.volumes.setClient(client)
		defer a.disp.volumes.setClient(nil)
	}
	stream, err := client.Connect(sctx)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	hello, err := a.hello(sctx)
	if err != nil {
		return err
	}
	if err := stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Hello{Hello: hello}}); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	a.log.Info("connected to panel", "containers", len(hello.GetContainers()))

	s := &session{out: make(chan *agentpb.AgentMessage, outQueue), done: make(chan struct{})}
	a.sessMu.Lock()
	a.sess = s
	a.sessMu.Unlock()
	defer func() {
		a.sessMu.Lock()
		if a.sess == s {
			a.sess = nil
		}
		a.sessMu.Unlock()
		close(s.done)
	}()

	errc := make(chan error, 2)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Add(2)
	// the only goroutine that calls stream.Send after Hello
	go func() {
		defer wg.Done()
		for {
			select {
			case <-sctx.Done():
				return
			case m := <-s.out:
				if err := stream.Send(m); err != nil {
					errc <- fmt.Errorf("send: %w", err)
					cancel()
					return
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		a.heartbeatLoop(sctx, s)
	}()

	for {
		msg, err := stream.Recv()
		if err != nil {
			select {
			case werr := <-errc:
				return werr
			default:
			}
			if errors.Is(err, io.EOF) {
				return errors.New("panel closed the stream")
			}
			return fmt.Errorf("recv: %w", err)
		}
		a.disp.handle(ctx, sctx, msg)
	}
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

func (a *agent) hello(ctx context.Context) (*agentpb.Hello, error) {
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
	_, tunErr := os.Stat("/dev/net/tun")
	panelAddrs := a.endpoints.pushedList()
	backend, _, relayed := a.mesh.snapshot()
	iso, isoErr := a.isolation()
	ext, extErr, extN := a.externalAllowlist()
	return &agentpb.Hello{
		Isolation:               iso,
		IsolationError:          isoErr,
		ExternalAllowlist:       ext,
		ExternalAllowlistError:  extErr,
		ExternalPorts:           int32(extN),
		NodeId:                  ident.NodeID,
		Version:                 a.cfg.Version,
		DockerVersion:           caps.DockerVersion,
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
		Edge:                    a.edge.status(),
		GeoRouting:              true,
		EdgeLogs:                true,
		EdgeLogHistory:          true,
		Waf:                     true,
		Moe:                     true,
		Config:                  a.configStatus(),
		Arch:                    runtime.GOARCH,
		SelfUpdate:              a.disp.updater != nil,
		PanelEndpoints:          panelAddrs,
		PanelEndpointsSupported: true,
		PanelRelay:              a.relay.available(),
		ListenerHandover:        handover.Supported,
		ShortEnvironmentDns:     true,
		ShortServiceDns:         true,
		PreviewBuildIsolation:   true,
		VolumeTransfer:          a.disp.volumes != nil && a.disp.volumes.runtime != nil,
		ContainerFiles:          supportsContainerFiles(a.rt),
		ContainerRecovery:       supportsRecovery(a.rt),
		RuntimeHealthRecovery:   supportsRecovery(a.rt),
	}, nil
}

func supportsRecovery(rt Runtime) bool {
	_, ok := rt.(ContainerRecoverer)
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

// isolation reports the east-west isolation state for Hello and Heartbeat.
func (a *agent) isolation() (bool, string) {
	if a.envProxies == nil {
		return false, "east-west proxies are not available with this runtime"
	}
	return a.envProxies.Isolation()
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
		}
		n := a.node.sample()
		// Stats and the system containers' memory share one deadline and run side by side, so
		// the breakdown adds no delay to the heartbeat.
		sctx, cancel := context.WithTimeout(ctx, a.cfg.HeartbeatInterval)
		sysc := a.systemMemory(sctx, n)
		stats, err := a.rt.Stats(sctx)
		if err != nil {
			a.log.Warn("container stats", "err", err)
		}
		sys := <-sysc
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
		hb := &agentpb.Heartbeat{
			Isolation:              iso,
			IsolationError:         isoErr,
			ExternalAllowlist:      ext,
			ExternalAllowlistError: extErr,
			ExternalPorts:          int32(extN),
			MeshIp:                 meshIP,
			MeshRelayed:            relayed,
			PublicIp:               a.publicIP(),
			AtUnix:                 time.Now().Unix(),
			CpuUsedMilli:           n.cpuUsedMilli,
			MemoryUsedMb:           n.memUsedMB,
			DiskFreeMb:             n.diskFreeMB,
			Containers:             stats,
			Edge:                   a.edge.status(),
			Memory:                 memory,
		}
		if a.moe != nil {
			hb.MoeStatusJson, _ = json.Marshal(a.moe.Status())
		}
		if a.geo != nil {
			hb.GeoStatusJson, _ = json.Marshal(a.geo.Status())
		}
		if a.waf != nil {
			hb.WafStatusJson, _ = json.Marshal(a.waf.Status())
			if events := a.waf.Events(); len(events) > 0 {
				b, _ := json.Marshal(events)
				a.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_WafEventsJson{WafEventsJson: b}})
			}
		}
		if sample, err := a.routers.sampleHTTP(ctx); err == nil && sample != nil {
			hb.RouterRequests = successfulRouterRequests(sample)
			hb.RouterHttp = sample.routers
			hb.RouterHttpAtUnixNano = sample.at.UnixNano()
			hb.TraefikStartedAt = sample.started
		}
		select {
		case s.out <- &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: hb}}:
		case <-ctx.Done():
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
			a.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Event{Event: ev}})
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			attempt = 0
		}
		delay := backoff(attempt, time.Second, 30*time.Second)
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
		}
	}
}
