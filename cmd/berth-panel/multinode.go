package main

// ---------- P1 multi-node wiring (owner: multi-node; mesh, registry, installer) ----------

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/install"
	"github.com/evumi/berth/internal/panel/mesh"
	"github.com/evumi/berth/internal/panel/meshadmin"
	"github.com/evumi/berth/internal/panel/registry"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type multiNodeFlags struct {
	headscaleURL   string
	loginServer    string
	publishedPorts string
	registry       bool
	registryAddr   string
	agentBinaries  string
	offlineGrace   time.Duration
	restoreGrace   time.Duration
	readMaxLag     time.Duration // read entries of replicated databases (deploy.Config.ReadMaxLag)
	insecureHTTP   bool          // install.sh over a non-loopback http panel URL
}

func (m *multiNodeFlags) register() {
	flag.StringVar(&m.headscaleURL, "headscale-url", os.Getenv("BERTH_HEADSCALE_URL"),
		"Headscale REST base URL the panel calls, e.g. http://127.0.0.1:8085 (empty: no mesh, single-node/LAN mode); the API key comes from BERTH_HEADSCALE_API_KEY")
	flag.StringVar(&m.loginServer, "headscale-login-server", os.Getenv("BERTH_HEADSCALE_LOGIN_SERVER"),
		"public Headscale URL nodes log in to (default: --headscale-url)")
	flag.StringVar(&m.publishedPorts, "mesh-published-ports", mesh.DefaultPublishedPorts,
		"port range of published container ports that ingress nodes and other workers (east-west proxies) may reach on workers")
	flag.BoolVar(&m.registry, "registry", false, "run the private image registry on this host (multi-node builds)")
	flag.StringVar(&m.registryAddr, "registry-addr", "",
		"registry address agents use, IP:PORT on the backend network (default: <control node mesh IP>:5000; required without a mesh)")
	flag.StringVar(&m.agentBinaries, "agent-binaries", "",
		"directory with berth-agent-linux-amd64 / -arm64 (and optional berth-builder-linux-*) served at /downloads/ for install.sh and agent self-updates; upgrades install new binaries there (default <data-dir>/agent-binaries)")
	flag.DurationVar(&m.restoreGrace, "restore-grace", 30*time.Minute,
		"after a restore (a panel move or a recovery), how long from the panel's first start nodes that have not reconnected are not failed over: a restored panel cannot tell a node that is slow to find it from one that is down; 0 keeps --offline-grace only")
	flag.DurationVar(&m.offlineGrace, "offline-grace", 2*time.Minute,
		"redeploy services off a node that stays offline this long (negative: never)")
	flag.DurationVar(&m.readMaxLag, "db-read-max-lag", 30*time.Second,
		"replication lag above which a replica leaves the read entries of a replicated PostgreSQL or MySQL (POSTGRES_READ_URL, MYSQL_READ_URL); they fall back to the primary when none is left")
	flag.BoolVar(&m.insecureHTTP, "insecure-http", false,
		"serve install.sh although the panel URL is plain http on a non-loopback host (agents download in clear text; the script warns)")
}

type multiNode struct {
	mesh     *mesh.Manager      // nil without a mesh; its methods are no-ops then
	registry *registry.Registry // nil without a registry
	install  *install.Handler
	docker   func() (*client.Client, error)
	log      *slog.Logger
}

// registrySealer stores the registry password with the master key (AAD names the purpose).
type registrySealer struct{ box *secrets.Box }

const registryKeyID = "system:registry-credentials"

func (s registrySealer) Seal(p []byte) ([]byte, []byte, error) {
	return s.box.SealCertKey(registryKeyID, p)
}
func (s registrySealer) Open(c, n []byte) ([]byte, error) {
	return s.box.OpenCertKey(registryKeyID, c, n)
}

func portOf(addr string) int {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(p)
	return n
}

func (m *multiNodeFlags) setup(c config, db *sqlite.DB, srv *agentsrv.Server, box *secrets.Box, admin func() *meshadmin.Manager, log *slog.Logger) (*multiNode, error) {
	out := &multiNode{log: log.With("component", "multinode"), docker: func() (*client.Client, error) { return client.New(client.FromEnv) }}
	if m.headscaleURL != "" {
		login := m.loginServer
		if login == "" {
			login = m.headscaleURL
		}
		control := []int{portOf(c.grpcAddr)}
		regPort := registry.DefaultPort
		if p := portOf(m.registryAddr); p > 0 {
			regPort = p
		}
		if m.registry {
			control = append(control, regPort)
		}
		var ingressOnly []int
		// Ingress nodes reach the panel's HTTP port only when it listens beyond loopback.
		if h, _, err := net.SplitHostPort(c.httpAddr); err == nil {
			if ip := net.ParseIP(h); ip == nil || !ip.IsLoopback() {
				ingressOnly = append(ingressOnly, portOf(c.httpAddr))
			}
		}
		mgr, err := mesh.New(mesh.Config{
			HeadscaleURL: m.headscaleURL, APIKey: c.mesh.APIKey, LoginServer: login, HTTPClient: c.mesh.HTTPClient(),
			Paused:         func() bool { return admin().Busy() },
			PublishedPorts: m.publishedPorts, ControlPorts: control, IngressControlPorts: ingressOnly,
			// panel relay (routing): ingress nodes must reach the standby panel origins.
			StandbyPanels: func(ctx context.Context) ([]string, error) { return routing.StoredPanelBackends(ctx, db.System()) },
			Log:           log.With("component", "mesh"),
		}, db.System(), srv.Registry())
		if err != nil {
			return nil, err
		}
		out.mesh = mgr
	}
	if m.registry {
		addr := m.registryAddr
		if addr == "" {
			addr = ":" + strconv.Itoa(registry.DefaultPort)
		}
		if h, _, _ := net.SplitHostPort(addr); h == "" && out.mesh == nil {
			return nil, errors.New("--registry without a mesh needs --registry-addr IP:PORT (a LAN address every node reaches)")
		}
		r, err := registry.New(registry.Config{
			Addr: addr, HostFunc: out.mesh.RegistryHost, DataDir: filepath.Join(c.dataDir, "registry"),
			Log: log.With("component", "registry"),
		}, registrySealer{box}, srv.CA().IssueServerCert)
		if err != nil {
			return nil, err
		}
		out.registry = r
	}
	panelURL := c.panelURL
	if panelURL == "" {
		panelURL = "http://" + c.httpAddr
	}
	if _, err := url.Parse(panelURL); err != nil {
		return nil, err
	}
	h, err := install.New(install.Config{
		PanelURL: panelURL, BinDir: m.agentBinaries, Mesh: out.mesh != nil,
		RegistryAddr: func() string { return out.registry.Addr() },
		InsecureHTTP: m.insecureHTTP, HeadscaleVersion: func() string { return admin().Version() },
	})
	if err != nil {
		return nil, fmt.Errorf("installer: %w", err)
	}
	if why := h.Disabled(); why != "" {
		out.log.Warn("install.sh is disabled: " + why)
	}
	out.install = h
	return out, nil
}

// runRegistry keeps the registry container running (no-op without --registry).
func (m *multiNode) runRegistry(ctx context.Context) error {
	if m.registry == nil {
		return nil
	}
	cli, err := m.docker()
	if err != nil {
		m.log.Error("registry: docker client", "err", err)
		return nil
	}
	defer cli.Close()
	return m.registry.Run(ctx, cli)
}
