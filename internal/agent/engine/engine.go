// Package engine selects the node's container engine: Docker (the default) or rootful Podman.
//
// Both are driven with the moby client; under Podman it talks to the Docker-compatible API of
// `podman system service` (podman.socket). What differs between the engines is not the API but
// the host contracts around it (docs/CONTAINER-RUNTIME-EVALUATION.md §2): where Berth's
// firewall chains hook in, the default bridge, the registry trust directory, the log driver and
// how an OCI runtime is registered. Those differences live here, as methods of Kind, so the
// rest of the agent asks the engine instead of assuming Docker.
//
// BuildKit is not part of this: buildkitd is an ordinary container under either engine.
package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Kind names a container engine.
type Kind string

const (
	Docker Kind = "docker"
	Podman Kind = "podman"
)

// DefaultPodmanSocket is rootful Podman's API socket (podman.socket).
const DefaultPodmanSocket = "unix:///run/podman/podman.sock"

// MinPodmanMajor is the oldest Podman major version the agent accepts. Berth leaves keeping a
// container away from the node's other bridge networks to the engine, and Podman does that
// only from 6.0 on (docs/CONTAINER-ENGINE-PLAN.md §2.3).
const MinPodmanMajor = 6

// MinPodmanAPI is the oldest Docker-compatible API version accepted from Podman. An older one
// would have the client silently drop newer create options (a health check's start interval,
// say). Every supported Podman serves it; the check stays so a build that does not is refused
// rather than half-working.
const MinPodmanAPI = "1.44"

// ParseKind reads --container-engine. Empty means Docker.
func ParseKind(s string) (Kind, error) {
	switch Kind(strings.ToLower(strings.TrimSpace(s))) {
	case "", Docker:
		return Docker, nil
	case Podman:
		return Podman, nil
	}
	return "", fmt.Errorf("container engine must be docker or podman, not %q", s)
}

// Name is the engine's name for messages.
func (k Kind) Name() string {
	if k == Podman {
		return "Podman"
	}
	return "Docker"
}

// FirewallHook is the table and chain Berth's forwarded-traffic chains are jumped to from.
//
// Docker evaluates the filter table's DOCKER-USER before its own rules and never rewrites it.
// netavark has no such chain: its iptables driver puts accepts for its networks in the filter
// table's FORWARD, where a rule of Berth's would only win while it stays ahead of them. So on
// Podman the chains live in the mangle table, whose FORWARD runs before every filter chain and
// which netavark does not use: a drop there cannot be bypassed, with either netavark driver.
func (k Kind) FirewallHook() (table, chain string) {
	if k == Podman {
		return "mangle", "FORWARD"
	}
	return "filter", "DOCKER-USER"
}

// CertsDir is where the engine reads per-registry CA certificates.
func (k Kind) CertsDir() string {
	if k == Podman {
		return "/etc/containers/certs.d"
	}
	return "/etc/docker/certs.d"
}

// DefaultNetwork is the engine's default bridge network and its interface.
func (k Kind) DefaultNetwork() (name, bridge string) {
	if k == Podman {
		return "podman", "podman0"
	}
	return "bridge", "docker0"
}

// LogConfig translates a Docker json-file log configuration (max-size, max-file) for this
// engine. Podman's file driver is k8s-file: it accepts max-file but ignores it, and conmon
// starts the one file over at max-size, so the whole budget (size times files) goes to it.
func (k Kind) LogConfig(docker container.LogConfig) container.LogConfig {
	if k != Podman || docker.Type != "json-file" {
		return docker
	}
	out := container.LogConfig{Type: "k8s-file", Config: map[string]string{}}
	size := docker.Config["max-size"]
	if size == "" {
		return out
	}
	files, err := strconv.Atoi(docker.Config["max-file"])
	if err != nil || files < 1 {
		files = 1
	}
	n, unit := size, ""
	if last := size[len(size)-1]; last < '0' || last > '9' {
		n, unit = size[:len(size)-1], size[len(size)-1:]
	}
	v, err := strconv.ParseInt(n, 10, 64)
	if err != nil || v <= 0 || v > 1<<40 {
		out.Config["max-size"] = size
		return out
	}
	out.Config["max-size"] = strconv.FormatInt(v*int64(files), 10) + unit
	return out
}

// EmbeddedDNS reports whether containers get the engine's resolver at 127.0.0.11. Podman's
// aardvark-dns listens on each bridge gateway instead, which keeps the agent's own DNS off the
// gateways: it serves a virtual IP per network there (eastwest.Forward.EngineDNS).
func (k Kind) EmbeddedDNS() bool { return k != Podman }

// Config is the engine selection of one agent process.
type Config struct {
	// Kind is the engine; empty means Docker.
	Kind Kind
	// Socket is the API endpoint (unix:///path, tcp://host:port, or an absolute socket path).
	// Empty: DOCKER_HOST and friends for Docker; CONTAINER_HOST, else DefaultPodmanSocket,
	// for Podman.
	Socket string
}

// Environment fallbacks for an unset Config, so the agent's subcommands, its systemd units and
// the engine-tagged tests select the engine the same way.
const (
	EnvKind   = "BERTH_CONTAINER_ENGINE"
	EnvSocket = "BERTH_ENGINE_SOCKET"
)

// resolve is Kind, else $BERTH_CONTAINER_ENGINE, else Docker.
func (c Config) resolve() (Kind, error) {
	if c.Kind != "" {
		return ParseKind(string(c.Kind))
	}
	k, err := ParseKind(os.Getenv(EnvKind))
	if err != nil {
		return "", fmt.Errorf("%s: %w", EnvKind, err)
	}
	return k, nil
}

// EngineKind is the selected engine. An unknown name counts as Docker here; NewClient, which
// every user of the engine goes through first, refuses it.
func (c Config) EngineKind() Kind {
	if k, err := c.resolve(); err == nil {
		return k
	}
	return Docker
}

// Host is the endpoint the client dials; empty means the moby client's environment default.
func (c Config) Host() string {
	s := strings.TrimSpace(c.Socket)
	if s == "" {
		s = strings.TrimSpace(os.Getenv(EnvSocket))
	}
	if s == "" && c.EngineKind() == Podman {
		if s = strings.TrimSpace(os.Getenv("CONTAINER_HOST")); s == "" {
			s = DefaultPodmanSocket
		}
	}
	if strings.HasPrefix(s, "/") {
		s = "unix://" + s
	}
	return s
}

// NewClient returns a moby client for the selected engine. It does not connect; callers
// negotiate the API version on their first Ping, or rely on the client's lazy negotiation.
func (c Config) NewClient() (*client.Client, error) {
	kind, err := c.resolve()
	if err != nil {
		return nil, err
	}
	host := c.Host()
	var cli *client.Client
	switch {
	case kind == Podman:
		// Not FromEnv: DOCKER_API_VERSION, DOCKER_TLS_VERIFY and DOCKER_CERT_PATH describe a
		// Docker daemon, and a pinned Docker API version is newer than Podman serves.
		cli, err = client.New(client.WithHost(host))
	case host == "":
		cli, err = client.New(client.FromEnv)
	default:
		cli, err = client.New(client.FromEnv, client.WithHost(host))
	}
	if err != nil {
		return nil, fmt.Errorf("%s client: %w", kind.Name(), err)
	}
	return cli, nil
}

// Info is what Verify learned about the running engine.
type Info struct {
	Kind    Kind
	Version string // engine version, e.g. "29.5.2" or "6.2.0"
}

// ErrMismatch means the endpoint is served by the other engine than the one selected.
var ErrMismatch = errors.New("container engine mismatch")

// Verify identifies the engine behind cli and checks it is the selected one and usable. The
// agent refuses to start otherwise: Docker's and Podman's firewall and DNS contracts differ,
// so running one engine with the other's assumptions would leave containers unisolated.
func (c Config) Verify(ctx context.Context, cli *client.Client) (Info, error) {
	want, err := c.resolve()
	if err != nil {
		return Info{}, err
	}
	v, err := cli.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return Info{}, fmt.Errorf("%s version: %w", want.Name(), err)
	}
	info := Info{Kind: Docker, Version: v.Version}
	for _, comp := range v.Components {
		if strings.Contains(strings.ToLower(comp.Name), "podman") {
			info.Kind = Podman
			if comp.Version != "" {
				info.Version = comp.Version
			}
		}
	}
	if info.Kind != want {
		return info, fmt.Errorf("%w: --container-engine is %s but the endpoint is served by %s %s",
			ErrMismatch, want, info.Kind.Name(), info.Version)
	}
	if info.Kind != Podman {
		return info, nil
	}
	if err := checkPodmanVersion(info.Version, v.APIVersion); err != nil {
		return info, err
	}
	// The Docker-compatible /info carries what the preflight needs, so the agent speaks no
	// Podman-specific API.
	sys, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return info, fmt.Errorf("podman info: %w", err)
	}
	return info, podmanPreflight(sys.Info.SecurityOptions, sys.Info.CgroupVersion)
}

func checkPodmanVersion(v, api string) error {
	major, _, _ := strings.Cut(v, ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return fmt.Errorf("podman version %q not understood", v)
	}
	if n < MinPodmanMajor {
		return fmt.Errorf("podman %s is too old: Berth needs %d.0 or later", v, MinPodmanMajor)
	}
	if apiLess(api, MinPodmanAPI) {
		return fmt.Errorf("podman %s serves Docker API %s: Berth needs %s (Podman %d.0 or later)", v, api, MinPodmanAPI, MinPodmanMajor)
	}
	return nil
}

// apiLess compares "major.minor" API versions; a version that does not parse is less.
func apiLess(a, b string) bool {
	parse := func(s string) (int, int, bool) {
		maj, min, ok := strings.Cut(s, ".")
		x, err1 := strconv.Atoi(maj)
		y, err2 := strconv.Atoi(min)
		return x, y, ok && err1 == nil && err2 == nil
	}
	a1, a2, ok := parse(a)
	if !ok {
		return true
	}
	b1, b2, _ := parse(b)
	return a1 < b1 || a1 == b1 && a2 < b2
}

// podmanPreflight refuses Podman setups Berth's network model cannot work on
// (docs/CONTAINER-RUNTIME-EVALUATION.md §4).
func podmanPreflight(securityOptions []string, cgroupVersion string) error {
	var problems []string
	for _, o := range securityOptions {
		if o == "name=rootless" {
			problems = append(problems, "it runs rootless (Berth's isolation rules, virtual IPs and gateway listeners need bridges in the host network namespace: use the system podman.socket)")
		}
	}
	if cgroupVersion != "2" {
		problems = append(problems, fmt.Sprintf("the host uses cgroup version %q, not 2 (memory, CPU and pids limits need it)", cgroupVersion))
	}
	if len(problems) > 0 {
		return errors.New("podman cannot be used on this node: " + strings.Join(problems, "; "))
	}
	return nil
}

// podmanRuntimeDirs is where containers.conf looks for an OCI runtime by default.
var podmanRuntimeDirs = []string{"/usr/bin", "/usr/sbin", "/usr/local/bin", "/usr/local/sbin", "/sbin", "/bin"}

// PodmanRuntimeInstalled reports whether Podman can run containers with the named OCI runtime
// (gVisor's "runsc").
//
// Docker's /info lists exactly the runtimes registered in daemon.json. Podman's lists every
// runtime containers.conf has a search path for, installed or not, and of that path only the
// first entry. The agent runs on the same host, so it looks for the binary: at the path the
// running service reports (which follows the operator's containers.conf and Berth's drop-in
// once the service loaded them), and, when that is the stock first entry, in the rest of the
// stock search path.
func PodmanRuntimeInstalled(ctx context.Context, cli *client.Client, name string) (bool, error) {
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return false, fmt.Errorf("podman info: %w", err)
	}
	return PodmanRuntimeFound(info.Info.Runtimes[name].Path, name), nil
}

// PodmanRuntimeFound is PodmanRuntimeInstalled for a path already read from /info ("" when
// the runtime is not listed).
//
// The runtime must also be registered by Berth (the drop-in `berth-agent setup-runtime`
// writes): Podman finds a runsc binary on its stock search path without any registration, and
// the installer registers it only after its smoke test passed and removes the registration
// when it fails. Without this, a runsc that does not work on the host would still be used.
func PodmanRuntimeFound(reported, name string) bool {
	return podmanRuntimeFound(reported, name, PodmanConfDir, podmanRuntimeDirs)
}

func podmanRuntimeFound(reported, name, confDir string, dirs []string) bool {
	if reported == "" {
		return false
	}
	if _, err := os.Stat(PodmanRuntimeConf(confDir, name)); err != nil {
		return false
	}
	return podmanRuntimePath(reported, name, dirs) != ""
}
