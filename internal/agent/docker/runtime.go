// Package docker runs user containers on the local Docker Engine through the moby API client.
//
// Every operation that takes a container id refuses containers without the berth.instance label,
// so a bad id from the panel can never stop or read a container the agent does not manage.
package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/stops"
	"github.com/evumi/berth/internal/agentpb"
)

// Options configures a Runtime.
type Options struct {
	// Engine selects Docker (zero value) or Podman and its socket.
	Engine engine.Config
	// Verified is the result of an earlier New on the same engine; set, New does not identify
	// the engine again (the mesh runtime rebuilds itself when the backend address changes).
	Verified  *engine.Info
	BackendIP string // address published ports bind to
	Logger    *slog.Logger
	// ExtraLabels are added to every container and network created (tests use berth.test=1).
	ExtraLabels map[string]string
	// Pulls records which org obtained which registry image (imagegate.go). Share one across
	// the Runtimes of an agent; nil means a fresh in-memory ledger.
	Pulls *PullLedger
	// JobStateDir stores non-secret receipts for recoverable one-off jobs. Empty disables them.
	JobStateDir string
	// Resolver returns the resolver of a container about to be created on an environment
	// network (the agent forwarder's DNS, eastwest.Manager.ContainerResolver); nil keeps
	// Docker's defaults (a legacy container, no berth.resolver label).
	Resolver func(ctx context.Context, network string) *ContainerResolver
	// Stops records which containers an operator stopped; shared by every runtime of an agent,
	// since a mesh join replaces the runtime. nil: this runtime's own, in memory.
	Stops *stops.Ledger
	// SnapshotDial limits S3 endpoints reached for sandbox workspace snapshots.
	SnapshotDial netguard.Policy
	// SandboxCheckpointDir overrides where gVisor memory checkpoints are stored on disk.
	SandboxCheckpointDir string
}

// Runtime is safe for concurrent use.
type Runtime struct {
	cli       *client.Client
	engine    engine.Config
	engineInf engine.Info
	backendIP netip.Addr
	log       *slog.Logger
	extra     map[string]string
	pulls     *PullLedger
	resolver  func(ctx context.Context, network string) *ContainerResolver

	headscaleName atomic.Pointer[string] // SetHeadscaleContainer

	locks keyedMutex
	ports portPicks

	runscMu      sync.Mutex
	runscAt      time.Time
	runscHave    bool
	runscOnce    sync.Once
	rootlessOnce sync.Once
	rootless     bool

	// Podman only: the runsc API service gVisor containers are created through, and the native
	// API for what the Docker-compatible one does not report (engine/libpod.go).
	sandbox *client.Client
	libpod  *engine.Libpod

	redactMu         sync.Mutex
	redactGen        uint64
	redact           map[string][]string              // instance id -> RunContainer.redact (memory only)
	redactHydrated   map[string]bool                  // sbx:<id> hydrated from container env + persisted .redact
	sbxRedactorCache map[string]cachedSandboxRedactor // sbx:<id> -> compiled base redactor
	logRedactorCache map[string]cachedLogRedactor     // container id -> compiled log redactor

	statsMu     sync.Mutex
	prev        map[string]cpuSample
	sbxPrev     map[string]sandboxCPUSample
	cgroupMu    sync.Mutex
	cgroupCache map[string]cgroupMeta

	sbxCacheMu sync.RWMutex
	sbxCache   map[string]cachedSandboxInfo // sandbox_id -> cached container metadata

	volUsage volumeUsageCache

	removed             ttlSet // instance id -> removed by RemoveInstance (teardown.go)
	panelStopped        ttlSet // instance id -> stopped by the panel (StopContainer), short-lived
	stops               *stops.Ledger
	engineProbe         stops.Probe
	jobState            *jobJournal
	jobStop             context.CancelFunc
	jobDone             chan struct{}
	snapshotDial        netguard.Policy
	warmSyncMu          sync.Mutex           // serializes SyncSandboxPool without blocking sandbox ops
	warmClaimMu         sync.Mutex           // serializes warm-pool claim/evict Docker ops (never held across pulls/creates)
	warmMu              sync.Mutex           // protects warmClaims map only (never held across I/O)
	warmClaims          map[string]warmClaim // sandbox_id -> claimed warm container (never returned to pool)
	warmReplenishMu     sync.Mutex
	lastWarmSync        *agentpb.SandboxPoolSync
	warmReplenishTimer  *time.Timer
	warmReplenishCtx    context.Context // ends with stopWarmReplenish
	warmReplenishCancel context.CancelFunc
	warmReplenishClosed bool
	sbxNow             func() time.Time
	nowFn              func() time.Time
	sbxCheckpointDir   string
	sbxVolumeDir       string
	sbxCheckpointProbe func(context.Context) bool

	sbxProcsMu      sync.Mutex
	sbxProcs        map[string]map[string]*sandboxManagedProc // sandbox_id -> proc_id -> handle
	sbxStartups     map[string]*sandboxStartup                // sandbox_id -> supervisor; guarded by sbxProcsMu
	sbxStartupTimes startupTimings                            // zero: defaultStartupTimings
	sbxWatchMu      sync.Mutex
	sbxWatchers     map[string]int // sandbox_id -> active watcher count
	sbxCodeMu       sync.Mutex
	sbxCodeInflight map[string]int    // sandbox_id -> concurrent code ops
	sbxKernelReady  map[string]string // sandbox_id -> container_id whose kernel daemon is ready
}

// containerDNS asks Options.Resolver for a container's resolver on network.
func (r *Runtime) containerDNS(ctx context.Context, network string) *ContainerResolver {
	if r.resolver == nil || network == "" {
		return nil
	}
	return r.resolver(ctx, network)
}

// New connects to the selected engine (Docker from DOCKER_HOST or the default socket, unless
// opts.Engine says otherwise) and negotiates the API version, so it works with Engine 29
// (API 1.52) and later and with Podman's Docker-compatible API. It refuses an endpoint served
// by the other engine.
func New(ctx context.Context, opts Options) (*Runtime, error) {
	ip := opts.BackendIP
	if ip == "" {
		ip = "127.0.0.1"
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return nil, fmt.Errorf("backend ip: %w", err)
	}
	cli, err := opts.Engine.NewClient()
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	if _, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		cli.Close()
		return nil, fmt.Errorf("%s ping: %w", opts.Engine.EngineKind(), err)
	}
	var inf engine.Info
	if opts.Verified != nil {
		inf = *opts.Verified
	} else if inf, err = opts.Engine.Verify(ctx, cli); err != nil {
		cli.Close()
		return nil, err
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	if opts.Stops == nil {
		opts.Stops = stops.Open("", log)
	}
	pulls := opts.Pulls
	if pulls == nil {
		pulls = NewPullLedger("", log)
	}
	r := &Runtime{
		cli: cli, engine: opts.Engine, engineInf: inf, backendIP: addr, log: log, extra: opts.ExtraLabels, pulls: pulls, resolver: opts.Resolver,
		stops: opts.Stops, engineProbe: stops.EngineProbe(opts.Engine),
		redact: map[string][]string{}, prev: map[string]cpuSample{}, sbxPrev: map[string]sandboxCPUSample{}, snapshotDial: opts.SnapshotDial, warmClaims: map[string]warmClaim{}, sbxCheckpointDir: opts.SandboxCheckpointDir,
	}
	if opts.Engine.EngineKind() == engine.Podman {
		r.libpod = engine.NewLibpod(opts.Engine.Host())
		// The service may start after the agent: the client connects on first use.
		if r.sandbox, err = client.New(client.WithHost(opts.Engine.SandboxHost())); err != nil {
			cli.Close()
			return nil, fmt.Errorf("podman runsc client: %w", err)
		}
	}
	if opts.JobStateDir != "" {
		j, err := openJobJournal(opts.JobStateDir)
		if err != nil {
			cli.Close()
			return nil, fmt.Errorf("job receipts: %w", err)
		}
		r.jobState = j
		jctx, stop := context.WithCancel(ctx)
		r.jobStop, r.jobDone = stop, make(chan struct{})
		go r.watchRecoverableJobs(jctx)
	}
	return r, nil
}

// Close releases the client.
func (r *Runtime) Close() error {
	r.stopWarmReplenish()
	if r.jobStop != nil {
		r.jobStop()
		<-r.jobDone
	}
	if r.sandbox != nil {
		r.sandbox.Close()
	}
	return r.cli.Close()
}

// Engine is the engine this runtime drives, as identified at connect time.
func (r *Runtime) Engine() engine.Info { return r.engineInf }

// Client exposes the underlying client (the builder runs buildkitd containers with it).
func (r *Runtime) Client() *client.Client { return r.cli }

// Capabilities is what the node reports in Hello.
type Capabilities struct {
	// DockerVersion is Hello's docker_version: the engine's bare version under either engine,
	// which is all a panel that predates Engine reads.
	DockerVersion string
	Engine        string // "docker" or "podman"
	EngineVersion string
	Runsc         bool
	NCPU          int
	MemTotalBytes int64
}

// Capabilities queries docker info.
func (r *Runtime) Capabilities(ctx context.Context) (Capabilities, error) {
	info, err := r.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return Capabilities{}, fmt.Errorf("docker info: %w", err)
	}
	_, runsc := info.Info.Runtimes[RuntimeGVisor]
	if r.engine.EngineKind() == engine.Podman {
		// Podman's Docker-compatible create ignores HostConfig.Runtime (6.2), so runsc counts
		// only when the installer registered it and its runsc API service answers with runsc
		// as the default runtime.
		runsc = engine.PodmanRuntimeFound(info.Info.Runtimes[RuntimeGVisor].Path, RuntimeGVisor) && r.sandboxReady(ctx)
	}
	r.runscMu.Lock()
	r.runscHave, r.runscAt = runsc, time.Now()
	r.runscMu.Unlock()
	// Docker's is what agents always sent; Podman's is the one Verify read from the engine.
	version := info.Info.ServerVersion
	if r.engineInf.Kind == engine.Podman && r.engineInf.Version != "" {
		version = r.engineInf.Version
	}
	return Capabilities{
		DockerVersion: version,
		Engine:        string(r.engine.EngineKind()),
		EngineVersion: version,
		Runsc:         runsc,
		NCPU:          info.Info.NCPU,
		MemTotalBytes: info.Info.MemTotal,
	}, nil
}

func (r *Runtime) hasRunsc(ctx context.Context) (bool, error) {
	r.runscMu.Lock()
	fresh := time.Since(r.runscAt) < time.Minute
	have := r.runscHave
	r.runscMu.Unlock()
	if fresh {
		return have, nil
	}
	c, err := r.Capabilities(ctx)
	return c.Runsc, err
}

func managedFilter() client.Filters {
	return client.Filters{}.Add("label", LabelInstance)
}

// ListManaged returns every managed container, running or not, for Hello reconciliation.
func (r *Runtime) ListManaged(ctx context.Context) ([]*agentpb.RunningContainer, error) {
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: managedFilter()})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := make([]*agentpb.RunningContainer, 0, len(res.Items))
	for _, c := range res.Items {
		out = append(out, &agentpb.RunningContainer{
			StoppedOutside:    r.stoppedOutside(ctx, c),
			InstanceId:        c.Labels[LabelInstance],
			ContainerId:       c.ID,
			State:             string(c.State),
			BackendAddr:       BackendAddrOf(c, r.backendIP),
			ExtraBackendAddrs: ExtraAddrsOf(c, r.backendIP),
			NetworkLost: r.engine.EngineKind() != engine.Podman && c.NetworkSettings != nil &&
				lostNetworkName(c.HostConfig.NetworkMode, c.NetworkSettings.Networks) != "",
		})
	}
	return out, nil
}

// BackendAddrOf is the backend binding (backendIP:published port) of a listed container, ""
// when it has none. External (database) ports are never the backend.
func BackendAddrOf(c container.Summary, backendIP netip.Addr) string {
	ext := externalHostPorts(c.Labels)
	extra := extraPortSet(c.Labels)
	for _, p := range c.Ports {
		if ext[strconv.Itoa(int(p.PublicPort))] || extra[int32(p.PrivatePort)] {
			continue
		}
		if p.PublicPort != 0 && p.Type == "tcp" && (p.IP == backendIP || !p.IP.IsValid()) {
			return netip.AddrPortFrom(backendIP, p.PublicPort).String()
		}
	}
	return ""
}

// ServiceBackends lists the backend addresses of the running containers of a service in an
// environment on this node (queue deliveries go to them).
func (r *Runtime) ServiceBackends(ctx context.Context, envID, serviceID string) ([]string, error) {
	return ServiceBackends(ctx, r.cli, r.backendIP, envID, serviceID)
}

// ServiceBackends is Runtime.ServiceBackends for any client.
func ServiceBackends(ctx context.Context, cli *client.Client, backendIP netip.Addr, envID, serviceID string) ([]string, error) {
	f := client.Filters{}.Add("label", LabelInstance).Add("label", "berth.env="+envID).Add("label", "berth.service="+serviceID).Add("status", "running")
	res, err := cli.ContainerList(ctx, client.ContainerListOptions{Filters: f})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var out []string
	for _, c := range res.Items {
		if c.Labels[LabelManaged] != "1" {
			continue
		}
		if a := BackendAddrOf(c, backendIP); a != "" {
			out = append(out, a)
		}
	}
	return out, nil
}

// EnsureNetwork creates the bridge network if it does not exist. It is idempotent.
func (r *Runtime) EnsureNetwork(ctx context.Context, req *agentpb.EnsureNetwork) error {
	name := req.GetName()
	if err := validateNetworkName(name); err != nil {
		return err
	}
	unlock := r.locks.lock("net:" + name)
	defer unlock()
	if ok, err := r.networkOK(ctx, name); ok || err != nil {
		return err
	}
	labels := map[string]string{}
	maps.Copy(labels, req.GetLabels())
	maps.Copy(labels, r.extra)
	labels[LabelManaged] = "1"
	_, err := r.cli.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver:   "bridge",
		Internal: false,
		Labels:   labels,
		Options:  map[string]string{BridgeNameOption: BridgeName(name)},
	})
	if err != nil && (cerrdefs.IsConflict(err) || cerrdefs.IsAlreadyExists(err)) {
		// created concurrently by someone else
		if ok, ierr := r.networkOK(ctx, name); ok || ierr != nil {
			return ierr
		}
	}
	if err != nil {
		return fmt.Errorf("create network %s: %w", name, err)
	}
	return nil
}

func (r *Runtime) networkOK(ctx context.Context, name string) (bool, error) {
	n, err := r.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect network %s: %w", name, err)
	}
	if n.Network.Driver != "bridge" {
		return false, fmt.Errorf("network %s exists with driver %s", name, n.Network.Driver)
	}
	return true, nil
}

// RunContainer creates and starts a container, or returns the existing one for the same
// instance id, and reports the published backend address.
func (r *Runtime) RunContainer(ctx context.Context, req *agentpb.RunContainer) (*agentpb.RunContainerResult, error) {
	if err := validateRun(req); err != nil {
		return nil, err
	}
	unlock := r.locks.lock("inst:" + req.GetInstanceId())
	defer unlock()
	if r.wasRemoved(req.GetInstanceId()) {
		return nil, errors.New("this instance was removed by the panel; it is not started again")
	}

	// Container file contents (database TLS keys) are redacted like RunContainer.redact: the
	// panel only lists them in r.red, which does not reach this agent's log stream.
	if vals := append(append([]string(nil), req.GetRedact()...), fileSecrets(req.GetFiles())...); len(vals) > 0 {
		r.redactMu.Lock()
		if r.redact == nil {
			r.redact = map[string][]string{}
		}
		r.redact[req.GetInstanceId()] = vals
		r.redactGen++
		r.redactMu.Unlock()
	}

	runtime := ""
	if req.GetUseRunsc() {
		ok, err := r.hasRunsc(ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("runsc requested but the gVisor runtime is not registered with the container engine")
		}
		runtime = RuntimeGVisor
	}

	id, err := r.findInstance(ctx, req.GetInstanceId())
	if err != nil {
		return nil, err
	}
	var freshVolumes map[string]bool
	if id == "" {
		freshVolumes = r.newVolumes(ctx, req)
	}
	for attempt := 1; ; attempt++ {
		created := false
		release := func() {}
		if id == "" {
			var ports []uint16
			if req.GetContainerPort() > 0 {
				if ports, release, err = r.pickBackendPorts(ctx, 1+len(req.GetExtraPorts())); err != nil {
					return nil, err
				}
			}
			id, created, err = r.createInstance(ctx, req, runtime, ports, freshVolumes)
			if err != nil {
				release()
				return nil, err
			}
		}
		if created {
			r.fixNewVolumes(ctx, id, req, freshVolumes)
		}
		err = r.startStopped(ctx, id, req, created)
		release()
		if err != nil && created && portTaken(err) && attempt < 3 {
			id = "" // startStopped removed it: create again on another port
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}

	if req.GetContainerPort() <= 0 && len(req.GetExternalPorts()) == 0 {
		return &agentpb.RunContainerResult{ContainerId: id, ImageVolumes: r.imageVolumePaths(ctx, id, req)}, nil
	}
	// The binding appears once the container is running; it can lag start by a moment.
	deadline := time.Now().Add(5 * time.Second)
	pollWait := 10 * time.Millisecond
	for {
		ins, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("inspect container: %w", err)
		}
		if req.GetContainerPort() > 0 {
			if addr, ok := backendAddr(ins.Container, req.GetContainerPort(), r.backendIP); ok {
				if extra, ok := extraBackendAddrs(ins.Container, req.GetExtraPorts(), r.backendIP); ok {
					return &agentpb.RunContainerResult{ContainerId: id, BackendAddr: addr, ExtraBackendAddrs: extra,
						ExternalHostPorts: publishedExternal(ins.Container, req.GetExternalPorts()),
						ImageVolumes:      imageVolumePathsFromMounts(ins.Container.Mounts, req)}, nil
				}
			}
		} else {
			if ext := publishedExternal(ins.Container, req.GetExternalPorts()); len(ext) == len(req.GetExternalPorts()) {
				return &agentpb.RunContainerResult{ContainerId: id, ExternalHostPorts: ext,
					ImageVolumes: imageVolumePathsFromMounts(ins.Container.Mounts, req)}, nil
			}
		}
		if st := ins.Container.State; st != nil && !st.Running && !st.Restarting {
			return nil, fmt.Errorf("container exited during start (exit code %d)", st.ExitCode)
		}
		if time.Now().After(deadline) {
			return nil, errors.New("container port was not published")
		}
		t := time.NewTimer(pollWait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		pollWait = min(pollWait*2, 100*time.Millisecond)
	}
}

// createInstance creates the container of req (hostPorts: its fixed backend port, then one per
// extra port; empty or 0 for Docker's pick). created is false when a container of the instance
// already had the name.
func (r *Runtime) createInstance(ctx context.Context, req *agentpb.RunContainer, runtime string, hostPorts []uint16, freshVolumes map[string]bool) (id string, created bool, err error) {
	org := req.GetLabels()[LabelOrg]
	unlockImg := r.pulls.lockImage(req.GetImage())
	defer unlockImg() // held through create, so the tag checked is the tag created from
	imgRef, imgLabels, err := admit(ctx, cliImages{r}, r.pulls, req.GetImage(), ownerOf(req.GetLabels()), req.GetRegistryAuth())
	if err != nil {
		return "", false, err
	}
	if err := imageOrgAllowed(req.GetImage(), imgLabels, org); err != nil {
		return "", false, err
	}
	// Checked again under the image lock: a pull since VerifyImageWriter may have moved the tag.
	if w := req.GetRequiredWriter(); w != "" && !ListsWriter(imgLabels[WriterLabel], w) {
		return "", false, fmt.Errorf("the image does not declare the %s DuckDB writer protocol in its %s label", w, WriterLabel)
	}
	opts := createOptions(req, r.backendIP, runtime)
	r.engineLogConfig(opts.HostConfig)
	if r.engine.EngineKind() == engine.Podman && len(freshVolumes) > 0 {
		user := req.GetUser()
		if user == "" {
			// The image's USER; an image that cannot be read keeps the default mounts.
			if im, err := r.cli.ImageInspect(ctx, imgRef); err == nil && im.Config != nil {
				user = im.Config.User
			}
		}
		podmanOwnedVolumes(opts.HostConfig, req, user, freshVolumes, r.log)
	}
	opts.Config.Image = imgRef // a pinned platform image found under another name: its id
	withResolver(&opts, r.containerDNS(ctx, req.GetNetwork()))
	for i, cp := range append([]int32{req.GetContainerPort()}, req.GetExtraPorts()...) {
		if i < len(hostPorts) {
			pinBackendPort(&opts, cp, hostPorts[i])
		}
	}
	maps.Copy(opts.Config.Labels, r.extra)
	res, err := r.create(ctx, opts)
	if cerrdefs.IsConflict(err) {
		// name taken: ours (lost cache) or a foreign container
		ins, ierr := r.cli.ContainerInspect(ctx, req.GetName(), client.ContainerInspectOptions{})
		if ierr == nil && ins.Container.Config != nil && ins.Container.Config.Labels[LabelInstance] == req.GetInstanceId() {
			return ins.Container.ID, false, nil
		}
		return "", false, fmt.Errorf("container name %s is already in use", req.GetName())
	}
	if err != nil {
		return "", false, fmt.Errorf("create container: %w", err)
	}
	if err := r.checkRuntime(ctx, res.ID, runtime); err != nil {
		return "", false, err
	}
	return res.ID, true, nil
}

// create creates a container. On Podman a gVisor container goes through the runsc API service
// (its compat create cannot select a runtime) with SELinux labelling off: runsc refuses an OCI
// spec that carries a process label. The sandbox is the confinement; the runsc processes still
// run as container_runtime_t. Everything after create goes through the main socket.
func (r *Runtime) create(ctx context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if r.sandbox == nil || opts.HostConfig == nil || opts.HostConfig.Runtime != RuntimeGVisor {
		return r.cli.ContainerCreate(ctx, opts)
	}
	hc := *opts.HostConfig
	hc.SecurityOpt = append(slices.Clone(hc.SecurityOpt), "label=disable")
	opts.HostConfig = &hc
	return r.sandbox.ContainerCreate(ctx, opts)
}

// sandboxReady reports whether Podman's runsc API service runs and creates with runsc.
func (r *Runtime) sandboxReady(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rt, err := engine.NewLibpod(r.engine.SandboxHost()).DefaultRuntime(ctx)
	ok := err == nil && rt == RuntimeGVisor
	if !ok {
		r.runscOnce.Do(func() {
			r.log.Warn("gVisor is not used on this Podman node: its runsc API service is not answering with runsc", "socket", r.engine.SandboxHost(), "runtime", rt, "err", err)
		})
	}
	return ok
}

// checkRuntime removes a container the engine created with another runtime than the one asked
// for: an engine that drops the runtime must not leave a tenant outside the sandbox. Podman's
// compat inspect always says "oci", so its native inspect is read there.
func (r *Runtime) checkRuntime(ctx context.Context, id, want string) error {
	if want == "" {
		return nil
	}
	got, err := r.containerRuntime(ctx, id)
	if err == nil && got == want {
		return nil
	}
	_, _ = r.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil {
		return fmt.Errorf("inspect the new container's runtime: %w", err)
	}
	return fmt.Errorf("the container engine created the container with runtime %q instead of %s; it was removed", got, want)
}

func (r *Runtime) containerRuntime(ctx context.Context, id string) (string, error) {
	if r.libpod != nil {
		c, err := r.libpod.Inspect(ctx, id)
		return c.RuntimeName(), err
	}
	ins, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil || ins.Container.HostConfig == nil {
		return "", err
	}
	return ins.Container.HostConfig.Runtime, nil
}

// startStopped starts the container unless it runs already. A container this call created is
// removed when it cannot start, so a retry starts clean.
func (r *Runtime) startStopped(ctx context.Context, id string, req *agentpb.RunContainer, created bool) error {
	ins, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect container: %w", err)
	}
	if ins.Container.State != nil && ins.Container.State.Running {
		return nil
	}
	if err := r.copyFiles(ctx, id, req.GetFiles()); err != nil {
		if created {
			_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		return err
	}
	if err := r.copyConfigFiles(ctx, id, req.GetConfigFiles()); err != nil {
		if created {
			_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		return err
	}
	if lost := r.lostNetwork(ins.Container); lost != "" {
		if err := r.reconnect(ctx, ins.Container, lost, req.GetNetworkAliases()); err != nil {
			return err
		}
	}
	if err := r.startContainer(ctx, id); err != nil {
		if created {
			_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		return fmt.Errorf("start container: %w", withRunscStartHint(err))
	}
	return nil
}

// runscStartHint explains gVisor's opaque start failure: runsc exits 128 on container start
// failures, often when the command or entrypoint binary does not exist in the image.
const runscStartHint = "exit status 128; often a missing command or entrypoint binary (for example no /bin/sh in a distroless image), or another OCI start error"

// withRunscStartHint appends runscStartHint to a runsc "exit status 128" start error and keeps
// the original wrapped; any other error is returned unchanged.
func withRunscStartHint(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if !strings.Contains(msg, "runsc") || !strings.Contains(msg, "exit status 128") {
		return err
	}
	return fmt.Errorf("%w (%s)", err, runscStartHint)
}

// copyFiles writes the instance's files into the stopped container before it starts. It is a
// no-op without files, so containers that have none are not touched.
func (r *Runtime) copyFiles(ctx context.Context, id string, files []*agentpb.ContainerFile) error {
	if len(files) == 0 {
		return nil
	}
	tarball, err := filesArchive(files)
	if err != nil {
		return err
	}
	if _, err := r.cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{
		DestinationPath: "/", Content: tarball, CopyUIDGID: true,
	}); err != nil {
		return fmt.Errorf("copy files into container: %w", err)
	}
	return nil
}

func (r *Runtime) findInstance(ctx context.Context, instanceID string) (string, error) {
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelInstance+"="+instanceID),
	})
	if err != nil {
		return "", fmt.Errorf("list containers: %w", err)
	}
	for _, c := range res.Items {
		if c.State == container.StateRemoving || c.State == container.StateDead {
			continue
		}
		return c.ID, nil
	}
	return "", nil
}

func encodeAuth(a *agentpb.RegistryAuth) (string, error) {
	if a == nil || (a.GetUsername() == "" && a.GetPassword() == "") {
		return "", nil
	}
	return authconfig.Encode(registry.AuthConfig{
		Username:      a.GetUsername(),
		Password:      a.GetPassword(),
		ServerAddress: a.GetServer(),
	})
}

// LabelOrg is the org label the panel sets on containers and the builder sets on images.
const LabelOrg = "berth.org"

// LocalImagePrefix starts the tag of images built on this node (berth/<service>:<deployment>).
const LocalImagePrefix = "berth/"

func isLocalBuild(image string) bool {
	if strings.HasPrefix(image, LocalImagePrefix) {
		return true
	}
	n, err := reference.ParseNormalizedNamed(image)
	return err == nil && strings.HasPrefix(reference.FamiliarName(n), LocalImagePrefix)
}

// imageOrgAllowed keeps one org from running another org's build that happens to be in the
// node's image store (by its berth/ tag or by image id): an image the builder labelled with an
// org runs only in a container of that org, and a berth/ image must carry the label.
func imageOrgAllowed(image string, imageLabels map[string]string, containerOrg string) error {
	owner, labelled := imageLabels[LabelOrg]
	if !labelled && !isLocalBuild(image) {
		return nil // a registry image that Berth did not build
	}
	if owner == "" || containerOrg == "" || owner != containerOrg {
		return fmt.Errorf("%w: image %s does not belong to this org", ErrInvalid, image)
	}
	return nil
}

// PullImage pulls image with optional registry credentials. When ctx carries tenant scope via
// WithPullOrg (PullImage.OrgId / ProjectId), the pulled digest is recorded in PullLedger under
// that principal (or "*" for anonymous pulls) so RunContainer's admitImage skips a redundant
// second pull.
func (r *Runtime) PullImage(ctx context.Context, image string, auth *agentpb.RegistryAuth) error {
	if isLocalBuild(image) {
		return invalid("image %s is built on the node and never pulled", image)
	}
	unlock := r.pulls.lockImage(image)
	defer unlock()
	if ref, found, err := findPinned(ctx, cliImages{r}, image); err == nil && found {
		// RunContainer takes it from the store too (admit), so the registry is not needed.
		r.log.Info("pinned platform image present on the node; not asking the registry", "image", image, "local", ref)
		if fn := PullProgress(ctx); fn != nil {
			fn(PullEvent{Status: "Status: present on this node (" + ref + "), the registry was not asked"})
		}
		return nil
	}
	if err := r.pull(ctx, image, auth); err != nil {
		return err
	}
	if owner := pullOrgFromContext(ctx); owner.org != "" && r.pulls != nil {
		if id, _, found, err := (cliImages{r}).inspectImage(ctx, image); err == nil && found {
			r.pulls.record(id, principalFor(owner, auth))
		}
	}
	return nil
}

// VerifyImageRevision inspects metadata only. Digest pinning prevents a concurrent pull
// from moving a tag between this verification and the eventual container creation.
func (r *Runtime) VerifyImageRevision(ctx context.Context, image, expected string) error {
	if expected == "" {
		return invalid("expected image revision is required")
	}
	if err := checkImageRef(image); err != nil {
		return err
	}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return err
	}
	if _, pinned := named.(reference.Canonical); !pinned {
		return invalid("image revision verification requires a digest-pinned image")
	}
	_, labels, found, err := (cliImages{r: r}).inspectImage(ctx, image)
	if err != nil {
		return fmt.Errorf("verify image revision: %w", err)
	}
	if !found {
		return fmt.Errorf("verify image revision: pulled image not found")
	}
	actual := labels["org.opencontainers.image.revision"]
	if actual == "" {
		return fmt.Errorf("verify image revision: image revision label is missing")
	}
	if actual != expected {
		// Do not echo untrusted image metadata into deployment errors or logs.
		return fmt.Errorf("verify image revision: image revision label does not match expected revision")
	}
	return nil
}

// WriterLabel lists the DuckDB writer protocols an image implements, comma separated.
const WriterLabel = "dev.berth.duckdb.writer"

// VerifyImageWriter checks that the local image declares the writer protocol in WriterLabel.
// Like VerifyImageRevision it never echoes the image's metadata.
func (r *Runtime) VerifyImageWriter(ctx context.Context, image, writer string) error {
	if writer == "" {
		return invalid("writer protocol is required")
	}
	if err := checkImageRef(image); err != nil {
		return err
	}
	_, labels, found, err := (cliImages{r: r}).inspectImage(ctx, image)
	if err != nil {
		return fmt.Errorf("verify image writer: %w", err)
	}
	if !found {
		return fmt.Errorf("verify image writer: image not found")
	}
	if !ListsWriter(labels[WriterLabel], writer) {
		return fmt.Errorf("the image does not declare the %s DuckDB writer protocol in its %s label", writer, WriterLabel)
	}
	return nil
}

// ListsWriter reports whether a WriterLabel value names writer.
func ListsWriter(label, writer string) bool {
	for w := range strings.SplitSeq(label, ",") {
		if strings.TrimSpace(w) == writer {
			return true
		}
	}
	return false
}

func (r *Runtime) pull(ctx context.Context, image string, auth *agentpb.RegistryAuth) error {
	if _, err := parseImage(image); err != nil {
		return err
	}
	enc, err := encodeAuth(auth)
	if err != nil {
		return fmt.Errorf("registry auth: %w", err)
	}
	resp, err := r.cli.ImagePull(ctx, image, client.ImagePullOptions{RegistryAuth: enc})
	if err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	defer resp.Close()
	if fn := PullProgress(ctx); fn != nil {
		return pullMessages(ctx, resp, image, fn)
	}
	if err := resp.Wait(ctx); err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	return nil
}

func parseImage(image string) (string, error) {
	if err := checkImageRef(image); err != nil {
		return "", err
	}
	return image, nil
}

// inspectManaged inspects a container and refuses unmanaged ones. found=false means not found.
func (r *Runtime) inspectManaged(ctx context.Context, id string) (container.InspectResponse, bool, error) {
	if id == "" {
		return container.InspectResponse{}, false, invalid("container_id is required")
	}
	res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return container.InspectResponse{}, false, nil
	}
	if err != nil {
		return container.InspectResponse{}, false, fmt.Errorf("inspect container: %w", err)
	}
	if res.Container.Config == nil || res.Container.Config.Labels[LabelInstance] == "" {
		return container.InspectResponse{}, false, fmt.Errorf("container %s is not managed by berth", id)
	}
	return res.Container, true, nil
}

// StopContainer sends SIGTERM and SIGKILL after the grace period. A missing container is fine.
func (r *Runtime) StopContainer(ctx context.Context, req *agentpb.StopContainer) error {
	ins, found, err := r.inspectManaged(ctx, req.GetContainerId())
	if err != nil || !found {
		return err
	}
	grace := int(req.GetGraceSeconds())
	if grace <= 0 {
		grace = defaultStopWait
	}
	// Under the instance lock, with a mark RestartCleanExit refuses: the start-up check that is
	// still running (nothing cancels it when the panel gives up on the deployment) must not start
	// the container again between this stop and the removal that follows.
	if inst := ins.Config.Labels[LabelInstance]; containerName.MatchString(inst) {
		unlock := r.locks.lock("inst:" + inst)
		defer unlock()
		r.markPanelStopped(inst)
	}
	r.stops.Own(ins.ID)
	if req.GetKeepStopped() {
		r.stops.Hold(ins.ID, time.Now()) // before the stop, which may finish after an error
	}
	_, err = r.cli.ContainerStop(ctx, ins.ID, client.ContainerStopOptions{Timeout: &grace})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("stop container: %w", err)
	}
	return nil
}

// RemoveContainer force-removes a container and its anonymous volumes. Named volumes are never
// removed by Docker on container removal, so service data survives.
func (r *Runtime) RemoveContainer(ctx context.Context, containerID string) error {
	ins, found, err := r.inspectManaged(ctx, containerID)
	if err != nil || !found {
		return err
	}
	_, err = r.cli.ContainerRemove(ctx, ins.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove container: %w", err)
	}
	if inst := ins.Config.Labels[LabelInstance]; inst != "" {
		r.redactMu.Lock()
		delete(r.redact, inst)
		delete(r.logRedactorCache, ins.ID)
		r.redactGen++
		r.redactMu.Unlock()
	}
	r.invalidateCgroupMeta(ins.ID)
	return nil
}

// ContainerRunning implements health.ContainerState.
func (r *Runtime) ContainerRunning(ctx context.Context, containerID string) (bool, string, error) {
	ins, found, err := r.inspectManaged(ctx, containerID)
	if err != nil {
		return false, "", err
	}
	if !found {
		return false, "container not found", nil
	}
	st := ins.State
	if st == nil {
		return false, "unknown state", nil
	}
	// A restarting container keeps its fixed address (hostport.go) and may still come up
	// (an app that retries its own initialization): keep probing. A crash loop ends soon
	// anyway, as exited, after the restart policy's last retry.
	if st.Running || st.Restarting {
		return true, "", nil
	}
	detail := fmt.Sprintf("%s (exit code %d)", st.Status, st.ExitCode)
	if st.OOMKilled {
		detail += ", out of memory"
	}
	return false, detail, nil
}

// RestartCleanExit implements health.ContainerRestarter. Inspect and start happen under the
// instance lock, like RecoverContainer, so a removal or a redeploy cannot interleave.
func (r *Runtime) RestartCleanExit(ctx context.Context, containerID string) (bool, error) {
	ins, found, err := r.inspectManaged(ctx, containerID)
	if err != nil || !found {
		return false, err
	}
	inst := ins.Config.Labels[LabelInstance]
	if !containerName.MatchString(inst) {
		return false, nil
	}
	unlock := r.locks.lock("inst:" + inst)
	defer unlock()
	if r.wasRemoved(inst) || r.wasPanelStopped(inst) {
		return false, nil
	}
	ins, found, err = r.inspectManaged(ctx, containerID)
	if err != nil || !found {
		return false, err
	}
	st := ins.State
	if st == nil || st.Running || st.Restarting || st.Paused || st.Status != "exited" || st.ExitCode != 0 {
		return false, nil
	}
	if _, err := r.startReconnected(ctx, ins, nil); err != nil {
		return false, err
	}
	return true, nil
}

// ContainerHealth implements health.ContainerHealth: Docker's health status of a managed
// container and the output of its latest check. "" unless Berth set the check
// (LabelHealthcheck): an image's own HEALTHCHECK is not the user's Berth configuration.
func (r *Runtime) ContainerHealth(ctx context.Context, containerID string) (string, string, error) {
	ins, found, err := r.inspectManaged(ctx, containerID)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", errors.New("container not found")
	}
	if ins.State == nil || ins.State.Health == nil || ins.Config == nil || ins.Config.Labels[LabelHealthcheck] != "1" {
		return "", "", nil
	}
	h := ins.State.Health
	out := ""
	if n := len(h.Log); n > 0 && h.Log[n-1] != nil {
		out = h.Log[n-1].Output
	}
	return string(h.Status), out, nil
}

// ContainerEnv implements health.ContainerEnv: one variable of a managed container's environment,
// for an engine probe's password. The value stays on the agent.
func (r *Runtime) ContainerEnv(ctx context.Context, containerID, key string) (string, bool, error) {
	ins, found, err := r.inspectManaged(ctx, containerID)
	if err != nil || !found || ins.Config == nil {
		return "", false, err
	}
	for _, kv := range ins.Config.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true, nil
		}
	}
	return "", false, nil
}

// ContainerLogSecrets splits the container's secrets the same way Logs does: non-env secrets
// (RunContainer.redact, container files) and secret-named env values stay strict, while short
// non-secret-named env values are returned in tokenOnly (whole-token matching).
func (r *Runtime) ContainerLogSecrets(ctx context.Context, containerID string) (strict, tokenOnly []string, err error) {
	ins, found, err := r.inspectManaged(ctx, containerID)
	if err != nil || !found || ins.Config == nil {
		return nil, nil, err
	}
	r.redactMu.Lock()
	base := append([]string(nil), r.redact[ins.Config.Labels[LabelInstance]]...)
	r.redactMu.Unlock()
	fv, err := r.fileSecrets(ctx, ins.ID, ins.Config.Labels[LabelFiles])
	if err != nil {
		return nil, nil, err
	}
	base = append(base, fv...)
	envVals := envSecrets(ins.Config.Env, ins.Config.Labels[LabelRedactEnv])
	strict, tokenOnly = splitContainerSecrets(base, envVals, ins.Config.Env)
	return strict, tokenOnly, nil
}

// ContainerSecrets implements health.ContainerSecrets: the values the agent redacts from this
// container's logs (RunContainer.redact seen by this agent and its own secret env variables), so
// a probe detail that echoes one never leaves the agent (rule 5).
func (r *Runtime) ContainerSecrets(ctx context.Context, containerID string) ([]string, error) {
	ins, found, err := r.inspectManaged(ctx, containerID)
	if err != nil || !found || ins.Config == nil {
		return nil, err
	}
	r.redactMu.Lock()
	values := append([]string(nil), r.redact[ins.Config.Labels[LabelInstance]]...)
	r.redactMu.Unlock()
	values = append(values, envSecrets(ins.Config.Env, ins.Config.Labels[LabelRedactEnv])...)
	fv, err := r.fileSecrets(ctx, ins.ID, ins.Config.Labels[LabelFiles])
	if err != nil {
		return nil, err
	}
	return append(values, fv...), nil
}

// AddRedact extends instanceID's ad hoc redaction set (the one RunContainer.redact and
// RunContainer.files seed) with more values, without touching the container: dbcontrol's
// external_tls_rotate uses it for the new private key it writes into a running proxy, which
// RunContainer never saw. A log reader that starts after the rotate is already covered by the
// dynamic file re-read in fileSecrets (LabelFiles); this also protects one already streaming.
func (r *Runtime) AddRedact(instanceID string, values []string) {
	if instanceID == "" || len(values) == 0 {
		return
	}
	r.redactMu.Lock()
	if r.redact == nil {
		r.redact = map[string][]string{}
	}
	r.redact[instanceID] = append(r.redact[instanceID], values...)
	r.redactGen++
	r.redactMu.Unlock()
}

// fileSecrets returns the contents of the container's files (LabelFiles) for redaction, read
// back from the container so they survive an agent restart as env values do. Without the label
// there is nothing to read. A read failure is an error: a stream that could leak the files is
// not opened.
func (r *Runtime) fileSecrets(ctx context.Context, containerID, label string) ([]string, error) {
	if label == "" {
		return nil, nil
	}
	res, err := r.cli.CopyFromContainer(ctx, containerID, client.CopyFromContainerOptions{SourcePath: FilesDir})
	if err != nil {
		if r.libpod == nil {
			return nil, fmt.Errorf("read container files for redaction: %w", err)
		}
		// Podman cannot read a gVisor container's files from the host (execio.go).
		arch, xerr := ExecReadTar(ctx, r.cli, containerID, FilesDir, 4<<20)
		if xerr != nil {
			return nil, fmt.Errorf("read container files for redaction: %w (in the container: %v)", err, xerr)
		}
		return secretsFromFilesArchive(arch, label)
	}
	defer res.Content.Close()
	return secretsFromFilesArchive(res.Content, label)
}

type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
