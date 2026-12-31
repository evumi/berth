package agent

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/stops"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const ingressContainer = "berth-traefik"
const ingressOwner = "berth.ingress-upgrade"

type ingressSetup struct {
	mu     sync.Mutex
	cfg    Config
	node   string
	cli    *client.Client
	lease  *time.Timer
	closed bool

	// ingressNode is whether the node was an ingress node when the agent started.
	ingressNode bool
	// stops records an operator's stop of Traefik (ingressrecover.go).
	stops *stops.Ledger
	// watched is when the running watch of Traefik's events began.
	watched time.Time
	// engineProbe is set by tests; nil: the probe of cfg.Engine.
	engineProbe stops.Probe

	// upgrade is the image upgrade begun at agent start (traefikupgrade.go); nil: none. Set
	// before the agent takes commands.
	upgrade *traefikUpgrade

	// Trusted-proxies restart (traefiktrust.go): a route push that changes the trusted CIDR
	// set debounces into a single Traefik recreation, serialized with every other Traefik
	// mutation above through mu.
	trustTimer    *time.Timer
	trustPending  []string
	trustDebounce time.Duration // default trustDebounceDefault; a field so tests can shorten it

	// OTLP edge-tracing restart (traefiktrust.go): debounced and serialized through mu.
	tracingTimer   *time.Timer
	tracingPending string
	tracingApplied string
	tracingSet     bool

	// h3 is whether the Traefik container serves HTTP/3 (EdgeStatus.http3): set from the
	// arguments this agent started it with, else read from the container at Hello
	// (refreshHTTP3). nil: not known yet (no container, or Docker did not answer).
	h3Mu sync.Mutex
	h3   *bool
}

// http3Flag is the Traefik argument that serves HTTP/3 (traefikArgs, scripts/install.sh).
const http3Flag = "--entrypoints.websecure.http3"

// http3 reports the last known HTTP/3 state; nil when unknown.
func (p *ingressSetup) http3() *bool {
	if p == nil {
		return nil
	}
	p.h3Mu.Lock()
	defer p.h3Mu.Unlock()
	if p.h3 == nil {
		return nil
	}
	v := *p.h3
	return &v
}

func (p *ingressSetup) setHTTP3(on bool) {
	p.h3Mu.Lock()
	p.h3 = &on
	p.h3Mu.Unlock()
}

// refreshHTTP3 reads the HTTP/3 state from the berth-traefik container's arguments: a node
// promoted by scripts/install.sh runs a Traefik this agent never started. It runs once per
// Hello, never on a timer. Unknown stays unknown when there is no container or Docker fails.
func (p *ingressSetup) refreshHTTP3(ctx context.Context) {
	if p == nil || p.cli == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := p.cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil || c.Container.Config == nil {
		return
	}
	p.setHTTP3(slices.Contains(c.Container.Config.Cmd, http3Flag))
}

func ingressPrepared(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "ingress-enabled"))
	return err == nil && string(b) == "1\n"
}

func loopbackEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil {
		return "", errors.New("ingress requires a loopback HTTP endpoint")
	}
	host, port, err := net.SplitHostPort(u.Host)
	ip, iperr := netip.ParseAddr(host)
	if err != nil || iperr != nil || !ip.IsLoopback() || port == "0" {
		return "", errors.New("ingress requires loopback endpoints with explicit ports")
	}
	return u.Host, nil
}

// traefikArgs builds Traefik's CLI arguments for the ingress container. http3 (served over UDP
// on the same :443, advertised to clients through Alt-Svc; DEPLOYMENT.md "Allow the following
// ports") is enabled only for the committed public listener (mode "public"): a probe listener is
// torn down within two minutes (its two-minute BusyBox timeout) and must not advertise a
// long-lived protocol to real clients, and the private/loopback listener never serves internet
// traffic at all. The websecure entrypoint is always :443, so no
// --entrypoints.websecure.http3.advertisedPort override is needed.
func traefikArgs(mode, listen, api, metrics, dir string) []string {
	args := []string{
		"--entrypoints.web.address=" + listen + ":80", "--entrypoints.websecure.address=" + listen + ":443",
		"--api.insecure=true", "--entrypoints.traefik.address=" + api,
		"--metrics.prometheus=true", "--metrics.prometheus.addrouterslabels=true", "--entrypoints.metrics.address=" + metrics,
		"--metrics.prometheus.entrypoint=metrics", "--providers.file.directory=" + dir,
		"--providers.file.watch=true", "--providers.providersThrottleDuration=200ms", "--log.level=INFO",
	}
	if traefikHTTP3(mode) {
		args = append(args, http3Flag)
	}
	return args
}

// traefikHTTP3: only the committed public listener serves HTTP/3 (see traefikArgs).
func traefikHTTP3(mode string) bool { return mode == "public" }

// errIngressCommitted: a rollback reached an agent whose ingress is already committed.
var errIngressCommitted = errors.New("committed ingress cannot be reset by a rollback")

func (p *ingressSetup) configure(ctx context.Context, public, commit bool) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.configureLocked(ctx, public, commit)
}
func (p *ingressSetup) configureLocked(ctx context.Context, public, commit bool) (bool, error) {
	if p.committed() && !public {
		return false, errors.New("committed ingress cannot be downgraded by preparation")
	}
	api, err := loopbackEndpoint(p.cfg.TraefikAPI)
	if err != nil {
		return false, err
	}
	metrics, err := loopbackEndpoint(p.cfg.TraefikMetrics)
	if err != nil {
		return false, err
	}
	if _, err = loopbackEndpoint("http://" + p.cfg.EdgeAddr); err != nil {
		return false, err
	}
	if _, err = loopbackEndpoint("http://" + p.cfg.PanelRelayAddr); err != nil {
		return false, err
	}
	mode := "private"
	if public {
		mode = "probe"
		if commit || p.committed() {
			mode = "public"
		}
	}
	image := traefikImageRef(p.cfg.Engine.EngineKind())
	existing, err := p.cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil && !errdefs.IsNotFound(err) {
		return false, errors.New("cannot inspect Traefik")
	}
	if err == nil {
		c := existing.Container
		if c.Config == nil || c.Config.Labels[ingressOwner] != p.node {
			return false, errors.New("port owner already exists; refusing to replace an unmanaged Traefik")
		}
		if c.Config.Labels[ingressOwner+".mode"] == mode && (!public || !isPreviousTraefikImage(c.Config.Image)) {
			if c.State == nil || !c.State.Running {
				if _, err = p.cli.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
					return false, errors.New("cannot start Traefik")
				}
			}
			p.setHTTP3(traefikHTTP3(mode))
			return p.finish(public, commit)
		}
		if !public && isBerthTraefikImage(c.Config.Image) {
			// Closing runs at agent start, at shutdown and when a probe expires: it must not
			// wait for a registry. The next opening moves the container to the pinned image.
			image = c.Config.Image
		} else if err = p.ensureTraefikImage(ctx); err != nil {
			return false, err
		}
		if _, err = p.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
			return false, errors.New("cannot replace prepared Traefik")
		}
	} else {
		if public && (!commit || !ingressPrepared(p.cfg.DataDir)) {
			return false, errors.New("prepare Traefik before opening ingress")
		}
		// Bind all interfaces temporarily to detect existing services before installation.
		for _, addr := range []string{":80", ":443", api, metrics} {
			ln, e := net.Listen("tcp", addr)
			if e != nil {
				return false, errors.New("ingress ports are already occupied")
			}
			ln.Close()
		}
		// The public container also binds UDP 443 (HTTP/3), which neither the private nor the
		// probe container does: found only at the commit, it could no longer be rolled back.
		pc, e := net.ListenPacket("udp", ":443")
		if e != nil {
			return false, errors.New("ingress ports are already occupied (UDP 443, used for HTTP/3)")
		}
		pc.Close()
		if err = p.ensureTraefikImage(ctx); err != nil {
			return false, err
		}
	}
	dir, err := filepath.Abs(p.cfg.TraefikDynamicDir)
	if err != nil {
		return false, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	listen := "127.0.0.1"
	if public {
		listen = ""
	}
	args := traefikArgs(mode, listen, api, metrics, dir)
	// An earlier route push (or a second promotion attempt) may already have a trusted-proxies
	// or OTLP tracing endpoint file; a fresh Traefik gets no chance to carry them forward from
	// a running container (traefiktrust.go only rewrites an existing one), so bake them in at creation too.
	args = traefikTrustArgs(args, readTrustedProxiesFile(p.cfg.DataDir))
	args = traefikTracingArgs(args, readTracingEndpointFile(p.cfg.DataDir))
	var entrypoint []string
	restartPolicy := container.RestartPolicy{Name: "unless-stopped"}
	if mode == "probe" {
		// The fixed Alpine image includes BusyBox. The container enforces the deadline
		// even if the Agent is killed; no shell or host watchdog is required.
		entrypoint = []string{"/bin/busybox", "timeout", "-s", "TERM", "-k", "5", "120", "traefik"}
		restartPolicy = container.RestartPolicy{Name: "no"}
	}
	kind := p.cfg.Engine.EngineKind()
	binds, mounts := ingressDynamicMount(kind, dir)
	c, err := p.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: ingressContainer,
		Config:     &container.Config{Image: image, Entrypoint: entrypoint, Cmd: args, Labels: map[string]string{"berth.system": "traefik", ingressOwner: p.node, ingressOwner + ".mode": mode}},
		HostConfig: &container.HostConfig{NetworkMode: "host", RestartPolicy: restartPolicy, Binds: binds, Mounts: mounts, LogConfig: kind.LogConfig(container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "2"}})},
	})
	if err != nil {
		return false, errors.New("cannot create Traefik")
	}
	if _, err = p.cli.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
		return false, errors.New("cannot start Traefik; check occupied ports")
	}
	p.setHTTP3(slices.Contains(args, http3Flag))
	return p.finish(public, commit)
}

// ingressDynamicMount mounts Traefik's dynamic configuration directory read-only at its own
// path. Podman on an SELinux host confines the container, and a directory under the agent's
// data dir is not labelled for containers, so Traefik could not read it: "z" has Podman
// relabel the directory (shared), and of its Docker-compatible API only the Binds form carries
// the option. Where SELinux is off it does nothing. Docker keeps the mount it always had.
func ingressDynamicMount(kind engine.Kind, dir string) (binds []string, mounts []mount.Mount) {
	if kind == engine.Podman && !strings.Contains(dir, ":") {
		return []string{dir + ":" + dir + ":ro,z"}, nil
	}
	return nil, []mount.Mount{{Type: mount.TypeBind, Source: dir, Target: dir, ReadOnly: true}}
}

func (p *ingressSetup) mark() (bool, error) {
	if ingressPrepared(p.cfg.DataDir) {
		return false, nil
	}
	return true, atomicfile.Write(filepath.Join(p.cfg.DataDir, "ingress-enabled"), []byte("1\n"), 0600)
}

func (d *dispatcher) ingressPluginsReady(r *agentpb.ConfigureIngress) error {
	if r.WafEnabled && (d.waf == nil || !pluginRunning(d.waf.Status(), d.ingress.cfg.Version)) {
		return errors.New("WAF is not ready")
	}
	if r.MoeEnabled && (d.moe == nil || !pluginRunning(d.moe.Status(), d.ingress.cfg.Version)) {
		return errors.New("JavaScript plugin is not ready")
	}
	if r.GeoEnabled {
		if d.geo == nil {
			return errors.New("GeoIP is not ready")
		}
		s := d.geo.Status()
		if s.State != "ready" || s.Version != core.GeoDatabaseVersion || s.Revision != r.GeoRevision {
			return errors.New("GeoIP is not ready")
		}
	}
	return nil
}
func pluginRunning(s core.WAFPluginStatus, version string) bool {
	return s.State == "running" && s.Isolated && s.Version == version
}

func (p *ingressSetup) committed() bool {
	b, err := os.ReadFile(filepath.Join(p.cfg.DataDir, "ingress-committed"))
	return err == nil && string(b) == "1\n"
}
func (p *ingressSetup) finish(public, commit bool) (bool, error) {
	restart, err := p.mark()
	if err != nil {
		return false, err
	}
	if public && commit {
		if err = atomicfile.Write(filepath.Join(p.cfg.DataDir, "ingress-committed"), []byte("1\n"), 0600); err != nil {
			return false, err
		}
	}
	if p.lease != nil {
		p.lease.Stop()
		p.lease = nil
	}
	if public && !p.committed() {
		p.lease = time.AfterFunc(2*time.Minute, p.expire)
	}
	return restart, nil
}
func (p *ingressSetup) expire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.committed() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := p.configureLocked(ctx, false, false); err != nil {
		p.lease = time.AfterFunc(10*time.Second, p.expire)
	}
}

// reset undoes an in-progress promotion that never committed: the panel rolls it back after a
// failed attempt (manager.rollback), and this agent must stop looking like an ingress node
// after its next restart. It removes the owned Traefik container and the durable
// ingress-enabled marker. It refuses, like a downgrade, once this agent has actually committed
// (a lost commit ACK means the panel's view of "never committed" cannot be trusted): only the
// panel's own ConfigureIngress(public=false) can move a genuinely committed node back to
// private-only. Edge, relay and the plugin managers are wired once at agent startup from the
// durable marker (see agent.go), not from this struct, so they keep running in this process
// until the next restart; see DEPLOYMENT.md for the manual follow-up.
func (p *ingressSetup) reset(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.committed() {
		return errIngressCommitted
	}
	if p.lease != nil {
		p.lease.Stop()
		p.lease = nil
	}
	existing, err := p.cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil && !errdefs.IsNotFound(err) {
		return errors.New("cannot inspect Traefik")
	}
	if err == nil {
		c := existing.Container
		if c.Config == nil || c.Config.Labels[ingressOwner] != p.node {
			return errors.New("port owner already exists; refusing to remove an unmanaged Traefik")
		}
		if _, err = p.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
			return errors.New("cannot remove Traefik")
		}
	}
	if err = os.Remove(filepath.Join(p.cfg.DataDir, "ingress-enabled")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
func (p *ingressSetup) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.lease != nil {
		p.lease.Stop()
	}
	if p.trustTimer != nil {
		p.trustTimer.Stop()
	}
	if p.tracingTimer != nil {
		p.tracingTimer.Stop()
	}
	if ingressPrepared(p.cfg.DataDir) && !p.committed() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = p.configureLocked(ctx, false, false)
	}
}
