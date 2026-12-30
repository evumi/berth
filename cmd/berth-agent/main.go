// Command berth-agent runs on every node and executes panel commands against the local
// container engine: Docker, or rootful Podman with --container-engine podman.
//
//	berth-agent enroll --panel HOST:7001 --token TOKEN --ca-sha256 FP [--data-dir DIR]
//	berth-agent run    --panel HOST:7001 [--data-dir DIR] [--backend-ip IP] [--traefik-api URL]
//	                   [--container-engine docker|podman] [--engine-socket ADDR]
//	berth-agent dataplane [--data-dir DIR] [--socket PATH]   (the forwarder's data plane; the agent starts it)
//	berth-agent trust-registry --server HOST:PORT [--data-dir DIR] [--certs-dir DIR]
//	berth-agent setup-runtime --name runsc --path /usr/local/bin/runsc [--daemon-json FILE] [--remove] [--dry-run]
//	berth-agent setup-runtime --check --name runsc
//
// enroll also reads the token from BERTH_JOIN_TOKEN, so it stays out of argv.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"syscall"

	"github.com/evumi/berth/internal/agent"
	"github.com/evumi/berth/internal/agent/buildclient"
	"github.com/evumi/berth/internal/agent/dataplane"
	"github.com/evumi/berth/internal/agent/dockerconf"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/handover"
	"github.com/evumi/berth/internal/agent/vip"
	"github.com/evumi/berth/internal/buildwire"
	"github.com/evumi/berth/internal/debugsrv"
	"github.com/evumi/berth/internal/selfupdate"
)

var version = "dev"

func main() {
	// A soft memory limit makes the GC return memory after bursts instead of holding the
	// high-water mark (builds run in the separate on-demand berth-builder process).
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(128 << 20)
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "enroll":
		err = enroll(ctx, os.Args[2:])
	case "run":
		err = run(ctx, os.Args[2:])
	case "dataplane":
		err = runDataplane(ctx, os.Args[2:])
	case "trust-registry":
		err = trustRegistry(os.Args[2:])
	case "setup-runtime":
		err = setupRuntime(ctx, os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "berth-agent:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: berth-agent enroll|run|dataplane|trust-registry|setup-runtime|version [flags]")
}

func enroll(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	panel := fs.String("panel", "", "panel gRPC address host:port")
	token := fs.String("token", "", "one-time join token")
	fp := fs.String("ca-sha256", "", "panel CA certificate SHA-256 fingerprint")
	dataDir := fs.String("data-dir", "/var/lib/berth/agent", "agent data directory")
	hostname := fs.String("hostname", "", "node name (default: system hostname)")
	_ = fs.Parse(args)
	if *token == "" {
		*token = os.Getenv("BERTH_JOIN_TOKEN")
	}
	if *panel == "" || *token == "" || *fp == "" {
		return errors.New("enroll needs --panel, --token and --ca-sha256")
	}
	if *hostname == "" {
		*hostname, _ = os.Hostname()
	}
	if err := agent.Enroll(ctx, *panel, *token, *fp, *dataDir, *hostname); err != nil {
		return err
	}
	fmt.Println("enrolled; start the agent with: berth-agent run --panel", *panel, "--data-dir", *dataDir)
	return nil
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfg := agent.Config{Version: version, InPlaceRestart: replaceRequests(ctx)}
	fs.StringVar(&cfg.PanelAddr, "panel", "", "panel gRPC address host:port")
	fs.StringVar(&cfg.DataDir, "data-dir", "/var/lib/berth/agent", "agent data directory")
	fs.StringVar(&cfg.BackendIP, "backend-ip", "", "address container ports are published on (default 127.0.0.1; mesh IP on multi-node)")
	fs.StringVar(&cfg.PublicIP, "public-ip", "", "public IP of this node (ingress, and the host shown for database external access; empty: a public default-route address, else the cloud metadata external IP (GCP, AWS, Azure, DigitalOcean, Hetzner))")
	fs.StringVar(&cfg.TraefikAPI, "traefik-api", "", "Traefik API URL (default http://127.0.0.1:18082)")
	fs.StringVar(&cfg.TraefikDynamicDir, "traefik-dynamic-dir", "", "Traefik file provider directory (default <data-dir>/traefik/dynamic)")
	// P1 previews: idle detection from Traefik's per-router request counters.
	fs.StringVar(&cfg.TraefikMetrics, "traefik-metrics", "", "Traefik Prometheus metrics URL for per-router request counts (default http://127.0.0.1:18083/metrics; off disables)")
	fs.StringVar(&cfg.DockerCertsDir, "docker-certs-dir", "", "certs.d directory where the panel registry CA is trusted (default /etc/docker/certs.d; /etc/containers/certs.d with Podman)")
	// ---- container engine (owner: agent-runtime) ----
	engineKind, engineSocket := engineFlags(fs)
	// ---- end container engine ----
	jsonLogs := fs.Bool("json-logs", false, "log as JSON")
	pprofAddr := fs.String("pprof", "", "serve Go pprof profiles on this loopback address, e.g. 127.0.0.1:6061 (empty: off)")
	// ---- builder / agent-runtime flags (security fixes) ----
	builderBin := fs.String("builder-bin", os.Getenv("BERTH_BUILDER_BIN"), "path to the on-demand berth-builder binary (default: berth-builder next to berth-agent; env BERTH_BUILDER_BIN)")
	bkModeDefault := string(buildwire.ModeAuto)
	if value := os.Getenv("BERTH_BUILDKIT_MODE"); value != "" {
		bkModeDefault = value
	}
	bkMode := fs.String("buildkit-mode", bkModeDefault, "buildkitd isolation mode: auto (rootless with standard fallback), rootless (fail closed if user namespaces unavailable), or standard (env BERTH_BUILDKIT_MODE)")
	bkMemMB := fs.Int64("buildkit-memory-mb", 0, "buildkitd memory limit in MiB (0: min(4096, half the host); -1: unlimited)")
	bkCPUs := fs.Float64("buildkit-cpus", 0, "buildkitd CPU limit (0: min(2, half the host's CPUs); -1: unlimited)")
	bkPids := fs.Int64("buildkit-pids", 0, "buildkitd pids limit (0: 4096; -1: unlimited)")
	// ---- builder concurrency (owner: builder) ----
	buildConcurrencyDefault := "1"
	if value := os.Getenv("BERTH_BUILD_CONCURRENCY"); value != "" {
		buildConcurrencyDefault = value
	}
	buildConcurrency := fs.String("build-concurrency", buildConcurrencyDefault, "maximum concurrent builds across all orgs on this node (1..64; env BERTH_BUILD_CONCURRENCY; default 1)")
	// ---- end builder concurrency ----
	allowPrivate := fs.Bool("allow-private-dials", false, "let git clones and backup uploads reach private, CGNAT/mesh and ULA addresses (self-hosted forges or S3)")
	fs.StringVar(&cfg.BackendCIDR, "backend-cidr", "", "LAN range of the nodes' backend addresses that user containers may not reach (default: the interface prefix of a private --backend-ip off the mesh)")
	// ---- end ----
	// ---- edge proxy (preview protection and toolbar; owner: agent-runtime) ----
	fs.StringVar(&cfg.EdgeAddr, "edge", "", "loopback address of the edge proxy for protected and toolbar hostnames, ingress nodes (default 127.0.0.1:18090; off disables it: protected hostnames then answer 503 on this node and toolbars are not injected)")
	// ---- end edge ----
	// ---- panel relay (owner: agent-runtime) ----
	fs.StringVar(&cfg.PanelRelayAddr, "panel-relay", "", "loopback address of the panel relay, ingress nodes (default 127.0.0.1:18091; off disables)")
	// ---- end panel relay ----
	// ---- project config (owner: agent-runtime) ----
	configPort := fs.String("config-port", "7300", "port of the project config listener on every environment bridge's gateway (BERTH_CONFIG_URL); off disables it (apps then read the panel's /v1/config)")
	kvPort := fs.String("kv-port", "7301", "port of the project KV proxy (BERTH_KV_URL) on every environment bridge's gateway; off disables it (needs the config listener)")
	kvReadPort := fs.String("kv-read-port", "7302", "port of the KV read endpoint (BERTH_KV_READ_URL) on every environment bridge's gateway: it forwards to a nearby member of the node's KV cell and may lag the primary; off disables it (needs the KV proxy)")
	otelGRPCPort := fs.String("otel-grpc-port", "7303", "port of the OTLP/gRPC bridge listener on every environment bridge's gateway; off disables it (needs the config listener)")
	// ---- end project config ----
	// ---- agent forwarder (owner: agent-runtime; ARCHITECTURE §11 "Agent forwarder") ----
	forwarder := fs.String("forwarder", "on", "forward east-west traffic and replicated Redis natively through per-service virtual IPs and the agent's DNS on each bridge gateway (on), or keep HAProxy envproxies for every environment (off: the rollback)")
	fs.StringVar(&cfg.VIPRange, "vip-range", vip.DefaultRange, "IPv4 range of the forwarder's virtual IPs (never routed; /8 to /28)")
	fs.StringVar(&cfg.DataplaneMode, "dataplane", dataplane.ModeAuto, "how the forwarder's dataplane process runs: systemd (its own unit, "+dataplane.UnitName+"), spawn (a detached process; no systemd), or auto (systemd when the agent runs under it)")
	// ---- end agent forwarder ----
	// ---- GitHub Actions dedicated CI runner opt-in ----
	allowDedDefault := os.Getenv("BERTH_ALLOW_DEDICATED_CI_RUNNER") == "1" || os.Getenv("BERTH_ALLOW_DEDICATED_CI_RUNNER") == "true"
	fs.BoolVar(&cfg.AllowDedicatedCIRunner, "allow-dedicated-ci-runner", allowDedDefault, "allow non-gVisor dedicated_ci GitHub Actions runner containers on this dedicated CI-only host (worker=false, ingress=false; env BERTH_ALLOW_DEDICATED_CI_RUNNER)")
	fs.StringVar(&cfg.DedicatedCIRuntime, "dedicated-ci-runtime", os.Getenv("BERTH_DEDICATED_CI_RUNTIME"), "optional OCI runtime for dedicated_ci runners (e.g. sysbox-runc; env BERTH_DEDICATED_CI_RUNTIME)")
	// ---- end GitHub Actions runner ----
	_ = fs.Parse(args)
	switch cfg.DataplaneMode {
	case dataplane.ModeAuto, dataplane.ModeSystemd, dataplane.ModeSpawn:
	default:
		return fmt.Errorf("--dataplane must be auto, systemd or spawn, not %q", cfg.DataplaneMode)
	}
	switch *forwarder {
	case "on":
	case "off":
		cfg.ForwarderOff = true
	default:
		return fmt.Errorf("--forwarder must be on or off, not %q", *forwarder)
	}
	concurrency, err := strconv.Atoi(*buildConcurrency)
	if err != nil || concurrency < 1 || concurrency > 64 {
		return errors.New("--build-concurrency / BERTH_BUILD_CONCURRENCY must be an integer between 1 and 64")
	}
	if cfg.PanelAddr == "" {
		return errors.New("run needs --panel")
	}
	switch *configPort {
	case "off":
		cfg.ConfigPort = -1
	default:
		p, err := strconv.Atoi(*configPort)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("--config-port must be a port number or off, not %q", *configPort)
		}
		cfg.ConfigPort = p
	}
	switch *kvPort {
	case "off":
		cfg.KVPort = -1
	default:
		p, err := strconv.Atoi(*kvPort)
		if err != nil || p < 1 || p > 65535 || p == cfg.ConfigPort {
			return fmt.Errorf("--kv-port must be a port number other than --config-port, or off, not %q", *kvPort)
		}
		cfg.KVPort = p
	}
	switch *kvReadPort {
	case "off":
		cfg.KVReadPort = -1
	default:
		p, err := strconv.Atoi(*kvReadPort)
		if err != nil || p < 1 || p > 65535 || p == cfg.ConfigPort || p == cfg.KVPort {
			return fmt.Errorf("--kv-read-port must be a port number other than --config-port and --kv-port, or off, not %q", *kvReadPort)
		}
		cfg.KVReadPort = p
	}
	switch *otelGRPCPort {
	case "off":
		agent.SetOtelGRPCPort(-1)
	default:
		p, err := strconv.Atoi(*otelGRPCPort)
		if err != nil || p < 1 || p > 65535 || p == cfg.ConfigPort || p == cfg.KVPort || p == cfg.KVReadPort {
			return fmt.Errorf("--otel-grpc-port must be a port number other than --config-port, --kv-port and --kv-read-port, or off, not %q", *otelGRPCPort)
		}
		agent.SetOtelGRPCPort(p)
	}
	if cfg.Engine, err = engineConfig(*engineKind, *engineSocket); err != nil {
		return err
	}
	cfg.Logger = newLogger(*jsonLogs)
	if err := debugsrv.Start(ctx, *pprofAddr, cfg.Logger); err != nil {
		return err
	}
	cfg.AllowPrivateDials = *allowPrivate

	// Host-side dials never reach other tenants' containers, even with --allow-private-dials.
	deny, err := agent.NewDialDenyList(cfg)
	if err != nil {
		return err
	}
	cfg.DialDeny = deny
	bcfg := buildclient.Config{
		Binary:                  *builderBin,
		DataDir:                 cfg.DataDir,
		Engine:                  cfg.Engine,
		Logger:                  cfg.Logger,
		AllowPrivateGit:         *allowPrivate,
		AllowPrivateStaticDials: *allowPrivate,
		Mode:                    buildwire.Mode(*bkMode),
		BuildkitPidsLimit:       *bkPids,
		DialDeny:                deny.Rules,
		BuildConcurrency:        concurrency,
		StateDir:                cfg.DataDir,
		JSONLogs:                *jsonLogs,
	}
	if *bkMemMB != 0 {
		bcfg.BuildkitMemoryBytes = *bkMemMB << 20
		if *bkMemMB < 0 {
			bcfg.BuildkitMemoryBytes = -1
		}
	}
	if *bkCPUs != 0 {
		bcfg.BuildkitNanoCPUs = int64(*bkCPUs * 1e9)
		if *bkCPUs < 0 {
			bcfg.BuildkitNanoCPUs = -1
		}
	}
	b := buildclient.New(bcfg)
	defer b.Close()

	err = agent.Run(ctx, cfg, agent.Deps{Builder: b})
	if errors.Is(err, agent.ErrRestart) {
		// UpdateAgent replaced the binary: systemd (Restart=always) starts the new one when this
		// process exits; without a supervisor it replaces this process.
		exe, xerr := selfupdate.Executable()
		if xerr != nil {
			return xerr
		}
		cfg.Logger.Info("restarting with the new agent binary", "supervised", selfupdate.Supervised())
		// Replace the process in place (same PID, so systemd keeps tracking it) and hand the
		// loopback listeners over; exiting would leave them closed for RestartSec.
		if handover.Supported {
			xerr = handover.Exec(exe)
			cfg.Logger.Warn("in-place restart failed; exiting for the supervisor instead", "err", xerr)
		}
		return selfupdate.Restart(exe)
	}
	if errors.Is(err, agent.ErrNotEnrolled) {
		return errors.New("this node is not enrolled yet: run `berth-agent enroll` with the command from the panel")
	}
	return err
}

// replaceMarker is in the text of every agent that answers SIGUSR2 by starting the binary on disk
// in its own place. The installer looks for it in the running one before it sends the signal,
// which ends an agent that does not know it.
const replaceMarker = "BERTH_AGENT_REPLACES_ON_SIGUSR2"

// replaceRequests yields once SIGUSR2 arrives.
func replaceRequests(ctx context.Context) <-chan struct{} {
	sig, out := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(sig, syscall.SIGUSR2)
	go func() {
		defer signal.Stop(sig)
		select {
		case <-sig:
			slog.Info("asked to start the agent binary on disk in place", "marker", replaceMarker)
			close(out)
		case <-ctx.Done():
		}
	}()
	return out
}

// runDataplane runs the forwarder's data plane (ARCHITECTURE §11 "Dataplane process"): the
// listeners, forwarded sessions, gateway DNS and external TLS ports, configured by the agent over
// <data-dir>/dataplane.sock and independent of the agent's own restarts.
// engineFlags registers --container-engine and --engine-socket; both fall back to
// BERTH_CONTAINER_ENGINE and BERTH_ENGINE_SOCKET, then to Docker from the environment.
func engineFlags(fs *flag.FlagSet) (kind, socket *string) {
	kind = fs.String("container-engine", "", "container engine: docker or podman (rootful; env "+engine.EnvKind+"; default docker). The agent refuses to start when the socket is served by the other engine")
	socket = fs.String("engine-socket", "", "container engine API endpoint (env "+engine.EnvSocket+"; default: DOCKER_HOST or /var/run/docker.sock for docker, CONTAINER_HOST or "+engine.DefaultPodmanSocket+" for podman)")
	return kind, socket
}

func engineConfig(kind, socket string) (engine.Config, error) {
	c := engine.Config{Socket: socket}
	if kind != "" { // empty: engine.Config falls back to the environment, then Docker
		k, err := engine.ParseKind(kind)
		if err != nil {
			return c, fmt.Errorf("--container-engine: %w", err)
		}
		c.Kind = k
	}
	return c, nil
}

func runDataplane(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("dataplane", flag.ExitOnError)
	dataDir := fs.String("data-dir", "/var/lib/berth/agent", "agent data directory (the control socket lives there)")
	socket := fs.String("socket", "", "control socket (default <data-dir>/"+dataplane.SocketName+")")
	jsonLogs := fs.Bool("json-logs", false, "log as JSON")
	protocol := fs.Bool("protocol", false, "print the control protocol version and exit (the agent checks a binary has the dataplane)")
	_ = fs.Parse(args)
	if *protocol {
		fmt.Println(dataplane.Protocol)
		return nil
	}
	// Its own budget: the agent's limit covers builds; this process holds sockets only.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(256 << 20)
	}
	return dataplane.Main(ctx, dataplane.MainConfig{DataDir: *dataDir, Socket: *socket, Version: version, Log: newLogger(*jsonLogs).With("component", "dataplane")})
}

func newLogger(json bool) *slog.Logger {
	if json {
		return slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}

// trustRegistry writes the panel CA (from node.json, pinned at enrollment) into Docker's certs.d
// for the panel registry. install.sh runs it; the agent also does it before each registry pull.
func trustRegistry(args []string) error {
	fs := flag.NewFlagSet("trust-registry", flag.ExitOnError)
	server := fs.String("server", "", "registry host:port")
	dataDir := fs.String("data-dir", "/var/lib/berth/agent", "agent data directory")
	certsDir := fs.String("certs-dir", "", "certs.d directory (default /etc/docker/certs.d; /etc/containers/certs.d with --container-engine podman)")
	engineKind, engineSocket := engineFlags(fs)
	_ = fs.Parse(args)
	if *server == "" {
		return errors.New("trust-registry needs --server")
	}
	ec, err := engineConfig(*engineKind, *engineSocket)
	if err != nil {
		return err
	}
	if *certsDir == "" {
		*certsDir = ec.EngineKind().CertsDir()
	}
	id, err := agent.LoadIdentity(*dataDir)
	if err != nil {
		return err
	}
	return agent.TrustRegistry(*certsDir, *server, []byte(id.CAPEM))
}

// ---- setup-runtime subcommand (owner: agent-runtime) ----

// setupRuntime adds or removes a container runtime (e.g. gVisor's "runsc") in Docker's
// daemon.json, or — with --check — reports whether the running Docker daemon already advertises
// one with Berth's required options. runsc uses hostinet inside Docker's container network
// namespace for embedded DNS compatibility; --check confirms Docker loaded that setting.
func setupRuntime(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("setup-runtime", flag.ExitOnError)
	name := fs.String("name", "", "container runtime name (e.g. runsc)")
	path := fs.String("path", "", "absolute path to the runtime binary (required unless --remove or --check)")
	daemonJSON := fs.String("daemon-json", "/etc/docker/daemon.json", "path to Docker's daemon.json")
	remove := fs.Bool("remove", false, "remove the runtime entry instead of adding/updating it")
	dryRun := fs.Bool("dry-run", false, "print the resulting daemon.json to stdout; write nothing")
	check := fs.Bool("check", false, "check Docker's loaded runtime (including runsc DNS compatibility), without editing daemon.json")
	confDir := fs.String("containers-conf-dir", engine.PodmanConfDir, "Podman: containers.conf drop-in directory the runtime is registered in")
	engineKind, engineSocket := engineFlags(fs)
	_ = fs.Parse(args)
	ec, err := engineConfig(*engineKind, *engineSocket)
	if err != nil {
		return err
	}

	if *name == "" {
		return errors.New("setup-runtime needs --name")
	}
	if err := dockerconf.ValidateName(*name); err != nil {
		return err
	}

	if *check {
		have, err := dockerconf.CheckRuntime(ctx, ec, *name)
		if err != nil {
			return err
		}
		if !have {
			fmt.Println("absent or incompatible")
			os.Exit(3)
		}
		fmt.Println("present")
		return nil
	}

	if !*remove {
		if *path == "" {
			return errors.New("setup-runtime needs --path (unless --remove or --check)")
		}
		if err := dockerconf.ValidatePath(*path); err != nil {
			return err
		}
	}

	if ec.EngineKind() == engine.Podman {
		// Podman: Berth's own drop-in, never the operator's containers.conf.
		if *dryRun {
			if *remove {
				return nil
			}
			doc, err := engine.RenderPodmanRuntime(*name, *path)
			if err != nil {
				return err
			}
			fmt.Print(string(doc))
			return nil
		}
		changed, _, err := engine.ApplyPodmanRuntime(*confDir, *name, *path, *remove)
		switch {
		case err != nil:
			return err
		case !changed:
			fmt.Println("unchanged")
		case *remove:
			fmt.Println("removed")
		default:
			fmt.Println("changed: restart podman.service to load the runtime")
		}
		return nil
	}

	res, err := dockerconf.Apply(*daemonJSON, *name, *path, *remove, *dryRun)
	if err != nil {
		if errors.Is(err, dockerconf.ErrInvalidJSON) {
			fmt.Fprintln(os.Stderr, "berth-agent:", err)
			os.Exit(2)
		}
		return err
	}

	if *dryRun {
		fmt.Println(string(res.JSON))
		return nil
	}
	switch {
	case !res.Changed:
		fmt.Println("unchanged")
	case *remove:
		fmt.Println("removed")
	default:
		fmt.Println("changed: reload Docker to load the runtime")
	}
	return nil
}

// ---- end setup-runtime ----
