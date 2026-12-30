package build

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	bkclient "github.com/moby/buildkit/client"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/buildwire"
	"github.com/evumi/berth/internal/core"
)

// Mode selects how buildkitd runs.
//
//   - ModeRootless: moby/buildkit:<v>-rootless, no added capabilities. Needs unprivileged user
//     namespaces on the host (fails where kernel.apparmor_restrict_unprivileged_userns=1, e.g.
//     stock Ubuntu 24.04, unless an AppArmor profile allows rootlesskit).
//   - ModeStandard: moby/buildkit:<v> with CAP_SYS_ADMIN and CAP_NET_ADMIN, and unconfined
//     seccomp/AppArmor, but not --privileged (no host devices). The container's private cgroup
//     namespace is remounted read-write so runc can create per-step cgroups.
//   - ModeAuto: rootless if it comes up, else standard. The choice is made once per Builder.
type Mode = buildwire.Mode

const (
	ModeAuto     = buildwire.ModeAuto
	ModeRootless = buildwire.ModeRootless
	ModeStandard = buildwire.ModeStandard
)

// Pinned buildkitd images (manifest list digests). Keep the tag in step with the
// github.com/moby/buildkit client version in go.mod.
const (
	BuildkitVersion              = buildwire.BuildkitVersion
	DefaultBuildkitImage         = buildwire.DefaultBuildkitImage
	DefaultBuildkitRootlessImage = buildwire.DefaultBuildkitRootlessImage
)

// Labels on every buildkitd container, volume and network.
const (
	LabelBuildkit = buildwire.LabelBuildkit
	LabelOrg      = buildwire.LabelOrg
	labelImage    = "berth.buildkit.image"
	labelMode     = "berth.buildkit.mode"
	// labelLimits records the resource limits the container was created with, so changed
	// --buildkit-* flags recreate it (a container keeps the limits it was created with).
	labelLimits = "berth.buildkit.limits"
	// Docker cannot add capabilities to an existing container; replace it when idle.
	labelRuntime = "berth.buildkit.runtime"
	// labelPool is "preview" on the preview daemon's container, volume and network.
	labelPool = buildwire.LabelPool
)

// pool selects one buildkitd. Every org has one daemon for production (and every other
// non-preview build) and a separate one for its preview environments, each with its own state
// volume and network: a pull request's build steps can neither write a layer or cache mount
// (Railpack's or a Dockerfile's RUN --mount=type=cache, whose id defaults to its path) that a
// production build later consumes, nor read what production left there.
type pool struct {
	org     string
	preview bool
}

// previewSuffix ends the preview daemon's name. Org ids never contain '.', so <org>.preview is
// never another org's production daemon.
const previewSuffix = ".preview"

func (p pool) id() string {
	if p.preview {
		return p.org + previewSuffix
	}
	return p.org
}

func (p pool) label() string {
	if p.preview {
		return "preview"
	}
	return ""
}

func (p pool) what() string {
	if p.preview {
		return "this org's previews"
	}
	return "this org"
}

// poolOf reads a daemon's pool back from its labels.
func poolOf(labels map[string]string) pool {
	return pool{org: labels[LabelOrg], preview: labels[labelPool] == "preview"}
}

type daemonSpec struct {
	image     string
	args      []string
	addr      string // buildkitd socket inside the container
	stateDir  string
	capAdd    []string
	secOpts   []string
	unmask    bool // empty MaskedPaths/ReadonlyPaths, what `--security-opt systempaths=unconfined` does
	remountCG bool
}

func (m *daemons) spec(mode Mode) daemonSpec {
	sp := m.baseSpec(mode)
	if m.cfg.Engine.EngineKind() == engine.Podman {
		// Under SELinux Podman labels the container container_t, which may not mount /proc
		// for nested runc. container_engine_t is the confined type meant for engines inside
		// containers; label=disable would drop confinement. Part of secOpts so runtimeKey
		// changes and an idle daemon from an older agent is recreated.
		sp.secOpts = append(append([]string(nil), sp.secOpts...), "label=type:container_engine_t")
	}
	return sp
}

func (m *daemons) baseSpec(mode Mode) daemonSpec {
	if mode == ModeRootless {
		return daemonSpec{
			image:    m.cfg.BuildkitRootlessImage,
			addr:     "unix:///run/user/1000/buildkit/buildkitd.sock",
			args:     []string{"--addr", "unix:///run/user/1000/buildkit/buildkitd.sock"},
			stateDir: "/home/user/.local/share/buildkit",
			// Rootless buildkitd sets up its own user namespace and mounts; these profiles
			// block the syscalls it needs. No capabilities are added.
			secOpts: []string{"seccomp=unconfined", "apparmor=unconfined"},
			unmask:  true,
		}
	}
	return daemonSpec{
		image:    m.cfg.BuildkitImage,
		addr:     "unix:///run/buildkit/buildkitd.sock",
		args:     []string{"--addr", "unix:///run/buildkit/buildkitd.sock"},
		stateDir: "/var/lib/buildkit",
		// Linux 6.8 requires NET_ADMIN for BPF_PROG_QUERY, including cgroup device
		// filters used by nested runc. The daemon still uses its own bridge, never host networking.
		capAdd:    []string{"SYS_ADMIN", "NET_ADMIN"},
		secOpts:   []string{"seccomp=unconfined", "apparmor=unconfined"},
		remountCG: true,
	}
}

func (sp daemonSpec) runtimeKey() string {
	settings := fmt.Sprintf("%q/%q/%t/%t/oom=%d", sp.capAdd, sp.secOpts, sp.unmask, sp.remountCG, core.OOMScoreDisposable)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(settings)))
}

type daemon struct {
	mu       sync.Mutex // held while ensuring or stopping the container
	active   int        // builds in flight; guarded by daemons.mu
	lastUsed time.Time  // guarded by daemons.mu
}

// daemons runs one buildkitd container per pool (org, preview or not).
type daemons struct {
	docker *client.Client
	cfg    *Config
	log    *slog.Logger

	mu     sync.Mutex
	orgs   map[pool]*daemon
	mode   Mode        // resolved mode once auto has decided
	lastCA *registryCA // remembered panel registry CA so non-push callers don't churn running daemons

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func newDaemons(docker *client.Client, cfg *Config, log *slog.Logger) *daemons {
	return &daemons{docker: docker, cfg: cfg, log: log, orgs: map[pool]*daemon{}, mode: cfg.Mode, stop: make(chan struct{})}
}

func (m *daemons) containerName(p pool) string { return m.cfg.NamePrefix + p.id() }

func (m *daemons) volumeName(p pool, mode Mode) string {
	return m.containerName(p) + "-state-" + string(mode)
}

func (m *daemons) get(p pool) *daemon {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.orgs[p]
	if !ok {
		d = &daemon{}
		m.orgs[p] = d
	}
	return d
}

// acquire makes sure the pool's buildkitd runs and returns a connected client. release must be
// called when the build is done; the reaper never stops a daemon with builds in flight.
func (m *daemons) acquire(ctx context.Context, p pool, out *lineWriter) (*bkclient.Client, func(), error) {
	return m.acquireWithCA(ctx, p, nil, out)
}

func (m *daemons) acquireWithCA(ctx context.Context, p pool, ca *registryCA, out *lineWriter) (*bkclient.Client, func(), error) {
	d := m.get(p)
	if err := waitBuildkitLock(ctx, &d.mu, out); err != nil {
		return nil, nil, err
	}
	defer d.mu.Unlock()

	c, err := m.ensureWithCA(ctx, p, ca, out)
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	d.active++
	d.lastUsed = time.Now()
	m.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = c.Close()
			m.mu.Lock()
			d.active--
			d.lastUsed = time.Now()
			m.mu.Unlock()
		})
	}
	return c, release, nil
}

var errDaemonExited = errors.New("buildkitd exited")

func (m *daemons) ensure(ctx context.Context, p pool, out *lineWriter) (*bkclient.Client, error) {
	return m.ensureWithCA(ctx, p, nil, out)
}

func (m *daemons) ensureWithCA(ctx context.Context, p pool, ca *registryCA, out *lineWriter) (*bkclient.Client, error) {
	m.mu.Lock()
	mode := m.mode
	if ca != nil && ca.server != "" && len(ca.caPEM) > 0 {
		m.lastCA = &registryCA{server: ca.server, caPEM: append([]byte(nil), ca.caPEM...)}
	} else if m.lastCA != nil {
		ca = m.lastCA
	}
	m.mu.Unlock()

	if mode == ModeAuto {
		// An existing daemon records the mode an earlier probe settled on; reuse it instead of
		// probing (and recreating the container) again after an agent restart.
		if info, err := m.docker.ContainerInspect(ctx, m.containerName(p), client.ContainerInspectOptions{}); err == nil && info.Container.Config != nil {
			l := info.Container.Config.Labels
			for _, known := range []Mode{ModeRootless, ModeStandard} {
				if l[labelMode] == string(known) && l[labelImage] == m.spec(known).image {
					m.setMode(known)
					mode = known
				}
			}
		}
	}
	if mode != ModeAuto {
		return m.ensureModeWithCA(ctx, p, mode, ca, out)
	}
	c, err := m.ensureModeWithCA(ctx, p, ModeRootless, ca, out)
	if err == nil {
		m.setMode(ModeRootless)
		return c, nil
	}
	if !errors.Is(err, errDaemonExited) {
		return nil, err
	}
	m.log.Warn("rootless buildkitd does not start on this host, falling back to standard mode with CAP_SYS_ADMIN; set --buildkit-mode=rootless on multi-tenant hosts or allow rootlesskit in AppArmor (Ubuntu 24.04)", "err", err)
	out.Line("warning: rootless buildkitd unavailable on this node, falling back to standard buildkitd (elevated build capabilities); pass --buildkit-mode=rootless to fail closed")
	if err := m.removeContainer(ctx, m.containerName(p)); err != nil {
		return nil, err
	}
	_, _ = m.docker.VolumeRemove(ctx, m.volumeName(p, ModeRootless), client.VolumeRemoveOptions{})
	c, err = m.ensureModeWithCA(ctx, p, ModeStandard, ca, out)
	if err == nil {
		m.setMode(ModeStandard)
	}
	return c, err
}

func (m *daemons) setMode(mode Mode) {
	m.mu.Lock()
	if m.mode == ModeAuto {
		m.mode = mode
	}
	m.mu.Unlock()
}

func (m *daemons) ensureMode(ctx context.Context, p pool, mode Mode, out *lineWriter) (*bkclient.Client, error) {
	return m.ensureModeWithCA(ctx, p, mode, nil, out)
}

func (m *daemons) ensureModeWithCA(ctx context.Context, p pool, mode Mode, ca *registryCA, out *lineWriter) (*bkclient.Client, error) {
	name := m.containerName(p)
	sp := m.spec(mode)
	mirrorConfig, mirrorHash, skippedMirrors, err := m.registryConfig(ctx, ca)
	if err != nil {
		return nil, err
	}
	if skippedMirrors > 0 {
		out.Line(fmt.Sprintf("buildkitd: ignoring %d plain-HTTP Docker registry mirror(s); Docker Hub is reached over HTTPS", skippedMirrors))
	}
	if len(mirrorConfig) > 0 {
		sp.args = append(sp.args, "--config", buildkitMirrorConfigPath)
	}
	var caPEM []byte
	if ca != nil && strings.TrimSpace(ca.server) != "" && len(bytes.TrimSpace(ca.caPEM)) > 0 {
		caPEM = ca.caPEM
	}

	info, err := m.docker.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
		out.Line("starting buildkitd for " + p.what())
		if err := m.createWithCA(ctx, p, mode, sp, out, mirrorConfig, caPEM, mirrorHash); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, fmt.Errorf("build: inspect buildkitd: %w", err)
	default:
		ctr := info.Container
		var labels map[string]string
		if ctr.Config != nil {
			labels = ctr.Config.Labels
		}
		stale := !daemonCurrent(labels, p, mode, sp.image, m.limitsKey(), sp.runtimeKey()) || labels[labelMirrors] != mirrorHash
		if stale && m.busy(p) && labels[labelImage] == sp.image && labels[labelMode] == string(mode) &&
			labels[LabelBuildkit] == "1" && poolOf(labels) == p {
			// Limits, runtime settings or mirrors changed: recreate once builds finish.
			m.log.Info("buildkitd configuration changed; recreating it when its builds finish", "org", p.org, "preview", p.preview)
			stale = false
		}
		if stale {
			// Replace the container for new settings, keeping the pool's cache volume.
			if err := m.removeContainer(ctx, name); err != nil {
				return nil, err
			}
			out.Line("starting buildkitd for " + p.what())
			if err := m.createWithCA(ctx, p, mode, sp, out, mirrorConfig, caPEM, mirrorHash); err != nil {
				return nil, err
			}
		} else if ctr.State == nil || !ctr.State.Running {
			out.Line("starting buildkitd for " + p.what())
			// A previous copy/start attempt may have failed after creating the container.
			if err := m.copyRegistryConfig(ctx, name, mirrorConfig, caPEM); err != nil {
				return nil, err
			}
			if _, err := m.docker.ContainerStart(ctx, name, client.ContainerStartOptions{}); err != nil {
				return nil, fmt.Errorf("build: start buildkitd: %w", err)
			}
		}
	}

	// Every time: an earlier build may have started the daemon and stopped before this finished.
	if sp.remountCG {
		if err := m.execSimple(ctx, name, []string{"mount", "-o", "remount,rw", "/sys/fs/cgroup"}); err != nil {
			return nil, fmt.Errorf("build: prepare buildkitd cgroups: %w", err)
		}
	}
	var connected *bkclient.Client
	err = runStage(ctx, out, "connecting to buildkitd", func() error {
		var connectErr error
		connected, connectErr = m.connect(ctx, name, sp.addr)
		return connectErr
	})
	return connected, err
}

func (m *daemons) create(ctx context.Context, p pool, mode Mode, sp daemonSpec, out *lineWriter, mirrorConfig []byte, mirrorHash string) error {
	return m.createWithCA(ctx, p, mode, sp, out, mirrorConfig, nil, mirrorHash)
}

func (m *daemons) createWithCA(ctx context.Context, p pool, mode Mode, sp daemonSpec, out *lineWriter, mirrorConfig, caPEM []byte, mirrorHash string) error {
	name := m.containerName(p)
	labels := m.labels(p)
	labels[labelImage] = sp.image
	labels[labelMode] = string(mode)
	labels[labelLimits] = m.limitsKey()
	labels[labelRuntime] = sp.runtimeKey()
	labels[labelMirrors] = mirrorHash

	volume := m.volumeName(p, mode)
	if _, err := m.docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: volume, Labels: m.labels(p)}); err != nil {
		return fmt.Errorf("build: buildkitd volume: %w", err)
	}
	// A network of its own: the daemon shares no bridge with user containers, other orgs or
	// the org's other pool.
	if err := m.ensureNetwork(ctx, p, name); err != nil {
		return err
	}

	if err := m.pullIfMissing(ctx, sp.image, out); err != nil {
		return err
	}
	hc := &container.HostConfig{
		NetworkMode:  container.NetworkMode(name),
		CgroupnsMode: container.CgroupnsModePrivate,
		CapAdd:       sp.capAdd,
		SecurityOpt:  sp.secOpts,
		Mounts:       []mount.Mount{{Type: mount.TypeVolume, Source: volume, Target: sp.stateDir}},
		LogConfig:    m.cfg.Engine.EngineKind().LogConfig(container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "2"}}),
		OomScoreAdj:  core.OOMScoreDisposable, // build steps inherit it
		Resources:    m.resources(),
	}
	if sp.unmask {
		hc.MaskedPaths, hc.ReadonlyPaths = []string{}, []string{}
		if m.cfg.Engine.EngineKind() == engine.Podman {
			// Podman's Docker-compatible API ignores empty masked/readonly path lists (the
			// container keeps the default masks, and buildkitd's runc cannot mount /proc for
			// build steps); its own spelling is honoured.
			hc.SecurityOpt = append(append([]string(nil), hc.SecurityOpt...), "unmask=ALL")
		}
	}
	_, err := m.docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image:  sp.image,
			Cmd:    sp.args,
			Labels: labels,
		},
		HostConfig: hc,
	})
	if err != nil && !cerrdefs.IsConflict(err) {
		return fmt.Errorf("build: create buildkitd: %w", err)
	}
	if err := m.copyRegistryConfig(ctx, name, mirrorConfig, caPEM); err != nil {
		return err
	}
	if len(mirrorConfig) > 0 && len(caPEM) == 0 {
		out.Line("buildkitd: using administrator-configured registry mirrors")
	}
	if _, err := m.docker.ContainerStart(ctx, name, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("build: start buildkitd: %w", err)
	}
	return nil
}

// ensureNetwork creates the daemon's bridge with a docker.BridgePrefix interface name, so the
// east-west isolation wildcard rule covers it from the first packet instead of from the next
// reconcile. An older network without that name is recreated (no container is attached: the
// daemon is being created). Then the isolation rules are refreshed through NetworkHook.
func (m *daemons) ensureNetwork(ctx context.Context, p pool, name string) error {
	bridge := docker.BridgeName(name)
	res, err := m.docker.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	switch {
	case err == nil && docker.NetworkBridge(m.cfg.Engine.EngineKind() == engine.Podman, name, res.Network.ID, res.Network.Options) == bridge:
		return m.networkReady(ctx)
	case err == nil:
		if _, err := m.docker.NetworkRemove(ctx, name, client.NetworkRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("build: replace buildkitd network: %w", err)
		}
	case !cerrdefs.IsNotFound(err):
		return fmt.Errorf("build: buildkitd network: %w", err)
	}
	_, err = m.docker.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver:  "bridge",
		Labels:  m.labels(p),
		Options: map[string]string{bridgeNameOption: bridge},
	})
	if err != nil && !cerrdefs.IsConflict(err) && !cerrdefs.IsAlreadyExists(err) {
		return fmt.Errorf("build: buildkitd network: %w", err)
	}
	return m.networkReady(ctx)
}

const bridgeNameOption = docker.BridgeNameOption

func (m *daemons) networkReady(ctx context.Context) error {
	m.mu.Lock()
	hook := m.cfg.NetworkHook
	m.mu.Unlock()
	if hook == nil {
		return nil
	}
	if err := hook(ctx); err != nil {
		// The bth- wildcard already covers the bridge when the chains exist; the node reports
		// missing isolation on its own.
		m.log.Warn("refreshing isolation rules for buildkitd network", "err", err)
	}
	return nil
}

// resources are the daemon's limits; New fills in the defaults.
func (m *daemons) resources() container.Resources {
	r := container.Resources{}
	if v := m.cfg.BuildkitMemoryBytes; v > 0 {
		r.Memory, r.MemorySwap = v, v
	}
	if v := m.cfg.BuildkitNanoCPUs; v > 0 {
		r.NanoCPUs = v
	}
	if v := m.cfg.BuildkitPidsLimit; v > 0 {
		r.PidsLimit = &v
	}
	return r
}

// limitsKey is the labelLimits value for the configured limits.
func (m *daemons) limitsKey() string {
	r := m.resources()
	pids := int64(0)
	if r.PidsLimit != nil {
		pids = *r.PidsLimit
	}
	return fmt.Sprintf("mem=%d,cpu=%d,pids=%d", r.Memory, r.NanoCPUs, pids)
}

// daemonCurrent reports whether an existing buildkitd container (by its labels) matches what
// would be created now.
func daemonCurrent(labels map[string]string, p pool, mode Mode, image, limits, runtimeConfig string) bool {
	return labels != nil && labels[labelImage] == image && labels[labelMode] == string(mode) &&
		labels[LabelBuildkit] == "1" && labels[LabelOrg] == p.org && labels[labelPool] == p.label() &&
		labels[labelLimits] == limits && labels[labelRuntime] == runtimeConfig
}

// busy reports builds in flight on the pool's daemon.
func (m *daemons) busy(p pool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.orgs[p]
	return d != nil && d.active > 0
}

func (m *daemons) labels(p pool) map[string]string {
	l := map[string]string{LabelBuildkit: "1", LabelOrg: p.org}
	if p.preview {
		l[labelPool] = p.label()
	}
	maps.Copy(l, m.cfg.Labels)
	return l
}

func (m *daemons) pullIfMissing(ctx context.Context, ref string, out *lineWriter) error {
	if _, err := m.docker.ImageInspect(ctx, ref); err == nil {
		return nil
	}
	return runStage(ctx, out, "pulling buildkitd image "+ref, func() error {
		return m.pullWithProgress(ctx, ref, out)
	})
}

func waitBuildkitLock(ctx context.Context, mu *sync.Mutex, out *lineWriter) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	if mu.TryLock() {
		return nil
	}
	started := time.Now()
	out.Line("waiting for another build of this org to prepare buildkitd")
	stop := waitNotice(ctx, out, "waiting for another build of this org to prepare buildkitd", 15*time.Second)
	defer stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for buildkitd preparation: %w", context.Cause(ctx))
		case <-tick.C:
			if mu.TryLock() {
				out.Line(fmt.Sprintf("buildkitd preparation lock acquired after %s", elapsed(time.Since(started))))
				return nil
			}
		}
	}
}

func (m *daemons) removeContainer(ctx context.Context, name string) error {
	_, err := m.docker.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("build: remove buildkitd: %w", err)
	}
	return nil
}

// execSimple runs argv in the container and fails on a non-zero exit.
func (m *daemons) execSimple(ctx context.Context, name string, argv []string) error {
	return execSimple(ctx, m.docker, name, argv)
}

func execSimple(ctx context.Context, cli docker.ExecClient, name string, argv []string) error {
	ex, err := cli.ExecCreate(ctx, name, client.ExecCreateOptions{Cmd: argv, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return err
	}
	att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	_, _ = stdcopy.StdCopy(io.Discard, &limitedBuffer{b: &stderr, n: 4096}, att.Reader)
	att.Close()
	code, err := docker.ExecExit(ctx, cli, ex.ID)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("%s: exit %d: %s", argv[0], code, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// connect dials buildkitd through `buildctl dial-stdio` exec'd in the container, so the daemon
// listens only on a unix socket inside its own container: no TCP port, no host socket, nothing
// a user container can reach. This is what buildkit's docker-container:// helper does, minus
// the dependency on the docker CLI.
func (m *daemons) connect(ctx context.Context, name, addr string) (*bkclient.Client, error) {
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		return execDial(ctx, m.docker, name, []string{"buildctl", "--addr", addr, "dial-stdio"})
	}
	c, err := bkclient.New(ctx, "", bkclient.WithContextDialer(dial))
	if err != nil {
		return nil, fmt.Errorf("build: buildkit client: %w", err)
	}
	deadline := time.Now().Add(m.cfg.StartTimeout)
	pollDelay := 50 * time.Millisecond
	const maxPollDelay = 250 * time.Millisecond
	for {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err = c.ListWorkers(pctx)
		cancel()
		if err == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			_ = c.Close()
			return nil, ctx.Err()
		}
		if info, ierr := m.docker.ContainerInspect(ctx, name, client.ContainerInspectOptions{}); ierr == nil &&
			info.Container.State != nil && !info.Container.State.Running {
			_ = c.Close()
			return nil, fmt.Errorf("%w (exit code %d)", errDaemonExited, info.Container.State.ExitCode)
		}
		if time.Now().After(deadline) {
			_ = c.Close()
			return nil, fmt.Errorf("build: buildkitd not ready after %s: %w", m.cfg.StartTimeout, err)
		}
		t := time.NewTimer(pollDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			_ = c.Close()
			return nil, ctx.Err()
		case <-t.C:
		}
		pollDelay = min(pollDelay*2, maxPollDelay)
	}
}

// ---- idle reaper ----

func (m *daemons) startReaper() {
	interval := max(min(m.cfg.IdleTimeout/4, time.Minute), time.Second)
	m.wg.Go(func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-t.C:
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				m.reap(ctx)
				cancel()
			}
		}
	})
}

// reap stops running buildkitd containers (of this Builder's name prefix) that have no build in
// flight and were last used, or started, more than IdleTimeout ago. Volumes stay, so the cache
// survives.
func (m *daemons) reap(ctx context.Context) {
	list, err := m.docker.ContainerList(ctx, client.ContainerListOptions{
		Filters: client.Filters{}.Add("label", LabelBuildkit+"=1").Add("status", "running"),
	})
	if err != nil {
		m.log.Warn("buildkitd reaper: list containers", "err", err)
		return
	}
	for _, s := range list.Items {
		p := poolOf(s.Labels)
		if p.org == "" || !hasName(s.Names, m.containerName(p)) {
			continue
		}
		d := m.get(p)
		if !d.mu.TryLock() {
			continue // being ensured right now
		}
		m.mu.Lock()
		active, last := d.active, d.lastUsed
		m.mu.Unlock()
		if last.IsZero() {
			// Started by an earlier agent process: count from its start time.
			if info, err := m.docker.ContainerInspect(ctx, s.ID, client.ContainerInspectOptions{}); err == nil && info.Container.State != nil {
				if t, err := time.Parse(time.RFC3339Nano, info.Container.State.StartedAt); err == nil {
					last = t
				}
			}
		}
		if active == 0 && !last.IsZero() && time.Since(last) > m.cfg.IdleTimeout {
			timeout := 10
			if _, err := m.docker.ContainerStop(ctx, s.ID, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
				m.log.Warn("buildkitd reaper: stop", "org", p.org, "preview", p.preview, "err", err)
			} else {
				m.log.Info("stopped idle buildkitd", "org", p.org, "preview", p.preview)
			}
		}
		d.mu.Unlock()
	}
}

// RunningDaemons reports how many buildkitd containers owned by this Builder are currently
// running, so berth-builder only exits once its idle reaper has stopped them all.
func (b *Builder) RunningDaemons(ctx context.Context) (int, error) {
	m := b.daemons
	list, err := m.docker.ContainerList(ctx, client.ContainerListOptions{
		Filters: client.Filters{}.Add("label", LabelBuildkit+"=1").Add("status", "running"),
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range list.Items {
		p := poolOf(s.Labels)
		if p.org != "" && hasName(s.Names, m.containerName(p)) {
			n++
		}
	}
	return n, nil
}

func hasName(names []string, want string) bool {
	for _, n := range names {
		if strings.TrimPrefix(n, "/") == want {
			return true
		}
	}
	return false
}

func (m *daemons) close() {
	m.stopOnce.Do(func() { close(m.stop) })
	m.wg.Wait()
}

type limitedBuffer struct {
	b *bytes.Buffer
	n int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.n - l.b.Len(); room > 0 {
		if len(p) > room {
			l.b.Write(p[:room])
		} else {
			l.b.Write(p)
		}
	}
	return len(p), nil
}
