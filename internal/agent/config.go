// Package agent is the berth-agent runtime: it dials the panel over mTLS, keeps one
// AgentService.Connect stream open, and executes panel commands against the local Docker
// daemon, Traefik and the builder.
package agent

import (
	"context"
	"log/slog"
	"net"
	"path/filepath"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agent/edgelog"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"google.golang.org/grpc"
)

// Config is the agent configuration. Zero fields get defaults in Run.
type Config struct {
	Geo  edge.GeoLocator
	WAF  edge.WAF
	Moe  edge.Moe
	OTel edge.OTelRUM
	// Engine selects the node's container engine and its socket (--container-engine,
	// --engine-socket). The zero value is Docker from the environment.
	Engine            engine.Config
	PanelAddr         string // host:port of the panel's gRPC server (mTLS)
	DataDir           string // node.json, traefik/
	BackendIP         string // default 127.0.0.1
	PublicIP          string
	TraefikAPI        string // default http://127.0.0.1:18082
	TraefikDynamicDir string // default <DataDir>/traefik/dynamic
	// TraefikMetrics is Traefik's Prometheus endpoint, scraped on ingress nodes for per-router
	// request counts (preview sleep). Default http://127.0.0.1:18083/metrics; "off" disables.
	TraefikMetrics string
	Version        string
	Logger         *slog.Logger
	EdgeLogs       *edgelog.Buffer

	// Tuning; defaults suit production.
	HeartbeatInterval time.Duration // default 10s
	MaxConcurrent     int           // concurrent commands, default 16
	MaxStreams        int           // concurrent log streams, default 64
	ReconnectMin      time.Duration // default 1s
	ReconnectMax      time.Duration // default 60s
	DialBudget        time.Duration // wait for a ready panel address, and pause while none is; default 10s
	ResultTTL         time.Duration // idempotency cache, default 10m
	MaxExecSessions   int           // concurrent terminal sessions, default 16

	// P1 multi-node.
	DockerCertsDir    string        // where the panel registry's CA is trusted; default: the engine's certs.d (/etc/docker/certs.d, /etc/containers/certs.d)
	MeshCheckInterval time.Duration // mesh IP / DERP-only check, default 60s
	MeshPeerInterval  time.Duration // mesh peer watcher sampling period, default 10s
	// Control plane over the mesh (docs/CONTROL-PLANE-OVER-MESH.md). MeshProbeInitial is the
	// wait before the first switch attempt of a session, MeshProbeMin/Max bound the backoff
	// between failed attempts, MeshPreferGrace is how long a ready public address waits for the
	// mesh address on reconnect, MeshVerifyTimeout bounds the TCP+TLS check of the mesh address
	// (a timeout means no route or the ACL), MeshTakeoverWindow bounds one takeover.
	MeshProbeInitial   time.Duration // default 5s
	MeshProbeMin       time.Duration // default 30s
	MeshProbeMax       time.Duration // default 10m
	MeshPreferGrace    time.Duration // default 3s
	MeshVerifyTimeout  time.Duration // default 5s
	MeshTakeoverWindow time.Duration // default 10s

	// AllowPrivateDials lets backup uploads reach private, CGNAT/mesh and ULA S3 endpoints
	// (git clones get the same switch through build.Config.AllowPrivateGit).
	AllowPrivateDials bool
	// DialDeny is refused for host-side dials even with AllowPrivateDials (other tenants'
	// containers: NewDialDenyList). nil: the agent builds one when it runs on the local Docker.
	DialDeny *netguard.DenyList
	// BackendCIDR is the LAN range of the nodes' backend addresses, dropped for user containers
	// when the node is not on the mesh. Empty: the interface prefix of a private BackendIP; "off" disables.
	BackendCIDR string

	// restart ends this agent process so the next one starts in its place (run sets it): what a
	// start-up decision that cannot be revisited in place uses once its cause is gone.
	restart func()
	// InPlaceRestart, when it yields, replaces this process with the binary on disk as a
	// self-update does: the loopback listeners stay open (cmd/berth-agent: ReplaceSignal).
	InPlaceRestart <-chan struct{}
	// EdgeAddr is the loopback address of the edge proxy for protected and toolbar hostnames
	// (ingress nodes; internal/agent/edge). Default 127.0.0.1:18090; "off" disables it.
	EdgeAddr string

	// PanelRelayAddr is the loopback address of the panel relay on ingress nodes, which holds
	// requests while no panel is healthy (internal/agent/panelrelay). Default 127.0.0.1:18091;
	// "off" disables it.
	PanelRelayAddr string

	// ConfigPort is the port of the node-local config listener on every environment bridge's
	// gateway (ARCHITECTURE "Config"). Default 7300; negative disables it.
	ConfigPort int
	// KVPort is the port of the project KV proxy on the same gateways (ARCHITECTURE "Project
	// capabilities and Valkey"). Default 7301; negative disables it. It needs the config
	// listener (no KV proxy when ConfigPort is off).
	KVPort int
	// KVReadPort is the port of the KV read endpoint (BERTH_KV_READ_URL) on the same gateways:
	// it forwards to a nearby member of the node's KV cell. Default 7302; negative disables it.
	// It needs the KV proxy.
	KVReadPort int

	// ForwarderOff turns the agent forwarder off (--forwarder off, the rollback): HAProxy
	// envproxies for every environment, containers keep Docker's DNS, no Hello.db_forwarder.
	ForwarderOff bool
	// VIPRange is the forwarder's virtual IP range (default vip.DefaultRange).
	VIPRange string
	// DataplaneMode is how the forwarder's dataplane process is kept running
	// (dataplane.ModeAuto, ModeSystemd, ModeSpawn; --dataplane).
	DataplaneMode string
	// DataplaneSocket is its control socket (default <DataDir>/dataplane.sock).
	DataplaneSocket string

	// FetchStatic recovers a missing local .site bundle on demand from the panel (wired by Run).
	FetchStatic func(ctx context.Context, bundleID, expectedSHA256, destPath string) error
	// ArtifactState sends a scoped request to the panel over the node's mTLS connection.
	ArtifactState func(context.Context, *agentpb.ArtifactStateRequest) (*agentpb.ArtifactStateResponse, error)
	// RawParquetSink uploads 100% full-fidelity edge Parquet micro-batches via presigned S3/R2
	// PUT (or mTLS panel relay in local/encrypted mode); wired automatically by Run.
	RawParquetSink edge.RawParquetSink

	// AllowDedicatedCIRunner opts a dedicated CI-only static host (worker=false, ingress=false)
	// into running non-gVisor ephemeral GitHub Actions runner containers (e.g. via sysbox-runc).
	AllowDedicatedCIRunner bool
	DedicatedCIRuntime     string
}

func (c *Config) defaults() {
	if c.BackendIP == "" {
		c.BackendIP = "127.0.0.1"
	}
	if c.TraefikAPI == "" {
		c.TraefikAPI = "http://127.0.0.1:18082"
	}
	switch c.TraefikMetrics {
	case "":
		c.TraefikMetrics = "http://127.0.0.1:18083/metrics"
	case "off":
		c.TraefikMetrics = ""
	}
	if c.TraefikDynamicDir == "" {
		c.TraefikDynamicDir = filepath.Join(c.DataDir, "traefik", "dynamic")
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = 10 * time.Second
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = 16
	}
	if c.MaxStreams <= 0 {
		c.MaxStreams = 64
	}
	if c.ReconnectMin <= 0 {
		c.ReconnectMin = time.Second
	}
	if c.ReconnectMax <= 0 {
		c.ReconnectMax = 60 * time.Second
	}
	if c.DialBudget <= 0 {
		c.DialBudget = 10 * time.Second
	}
	if c.ResultTTL <= 0 {
		c.ResultTTL = 10 * time.Minute
	}
	if c.DockerCertsDir == "" {
		c.DockerCertsDir = c.Engine.EngineKind().CertsDir()
	}
	switch c.EdgeAddr {
	case "":
		c.EdgeAddr = "127.0.0.1:18090"
	case "off":
		c.EdgeAddr = ""
	}
	switch c.PanelRelayAddr {
	case "":
		c.PanelRelayAddr = "127.0.0.1:18091"
	case "off":
		c.PanelRelayAddr = ""
	}
	if c.ConfigPort == 0 {
		c.ConfigPort = 7300
	}
	if c.KVPort == 0 {
		c.KVPort = 7301
	}
	if c.KVReadPort == 0 {
		c.KVReadPort = 7302
	}
	if c.ConfigPort < 0 {
		c.KVPort = -1
	}
	if c.KVPort < 0 {
		c.KVReadPort = -1
	}
	if c.MeshCheckInterval <= 0 {
		c.MeshCheckInterval = time.Minute
	}
	if c.MeshPeerInterval <= 0 {
		c.MeshPeerInterval = 10 * time.Second
	}
	if c.MeshProbeInitial <= 0 {
		c.MeshProbeInitial = 5 * time.Second
	}
	if c.MeshProbeMin <= 0 {
		c.MeshProbeMin = 30 * time.Second
	}
	if c.MeshProbeMax <= 0 {
		c.MeshProbeMax = 10 * time.Minute
	}
	if c.MeshPreferGrace <= 0 {
		c.MeshPreferGrace = 3 * time.Second
	}
	if c.MeshVerifyTimeout <= 0 {
		c.MeshVerifyTimeout = 5 * time.Second
	}
	if c.MeshTakeoverWindow <= 0 {
		c.MeshTakeoverWindow = 10 * time.Second
	}
}

// Builder builds a git source into an image (implemented by internal/agent/build). log receives
// raw build output; the agent redacts it (Build.redact, build secrets, git token) before sending.
type Builder interface {
	Build(ctx context.Context, req *agentpb.Build, log func(chunk []byte)) (*agentpb.BuildResult, error)
}

// Runtime is what the agent needs from the container runtime; *docker.Runtime implements it.
type Runtime interface {
	Capabilities(ctx context.Context) (docker.Capabilities, error)
	ListManaged(ctx context.Context) ([]*agentpb.RunningContainer, error)
	EnsureNetwork(ctx context.Context, req *agentpb.EnsureNetwork) error
	RunContainer(ctx context.Context, req *agentpb.RunContainer) (*agentpb.RunContainerResult, error)
	StopContainer(ctx context.Context, req *agentpb.StopContainer) error
	RemoveContainer(ctx context.Context, containerID string) error
	PullImage(ctx context.Context, image string, auth *agentpb.RegistryAuth) error
	ContainerRunning(ctx context.Context, containerID string) (bool, string, error)
	Logs(ctx context.Context, req *agentpb.StreamLogs, emit func(docker.LogLine)) error
	Events(ctx context.Context, emit func(*agentpb.ContainerEvent)) error
	Stats(ctx context.Context) ([]*agentpb.ContainerStats, error)
}

// ImageWriterVerifier checks an image's dev.berth.duckdb.writer label before a DuckDB writer
// starts (*docker.Runtime). Optional: without it such containers are refused.
type ImageWriterVerifier interface {
	VerifyImageWriter(ctx context.Context, image, writer string) error
}

// ConfigServer is the node-local project config service (*configsrv.Server).
type ConfigServer interface {
	Apply(ctx context.Context, req *agentpb.SetConfig) error
	// Network makes sure the network's gateway is served and returns its config URL ("" when
	// it is not).
	Network(ctx context.Context, name string) string
	Status() *agentpb.ConfigStatus
}

// InstanceRemover removes every container of an instance and refuses later starts of it
// (*docker.Runtime). Optional: without it RemoveContainer{instance_id} is refused.
type InstanceRemover interface {
	RemoveInstance(ctx context.Context, instanceID string) error
}

// ContainerRecoverer starts an exited container Docker gave up on (*docker.Runtime).
// Optional: without it RecoverContainer is refused and Hello does not advertise it.
type ContainerRecoverer interface {
	RecoverContainer(ctx context.Context, req *agentpb.RecoverContainer) (*agentpb.RecoverContainerResult, error)
}

// DataRemover removes what deleted services and environments leave besides containers
// (*docker.Runtime). Optional: without it RemoveVolumes and RemoveNetwork are refused.
type DataRemover interface {
	RemoveVolumes(ctx context.Context, req *agentpb.RemoveVolumes) ([]string, error)
	RemoveNetwork(ctx context.Context, req *agentpb.RemoveNetwork) error
}

// BackupRunner dumps a database container to S3 (implemented by internal/agent/backup).
type BackupRunner interface {
	Run(ctx context.Context, req *agentpb.RunBackup) (*agentpb.BackupResult, error)
}

// PitrRunner executes the PostgreSQL point-in-time recovery commands (internal/agent/pitr).
type PitrRunner interface {
	Archive(ctx context.Context, req *agentpb.PitrArchive) (*agentpb.PitrArchiveStatus, error)
	BaseBackup(ctx context.Context, req *agentpb.PitrBaseBackup) (*agentpb.PitrBaseResult, error)
	RestorePrepare(ctx context.Context, req *agentpb.PitrRestorePrepare) (*agentpb.PitrRestoreResult, error)
	RestoreFinish(ctx context.Context, req *agentpb.PitrRestoreFinish) (*agentpb.PitrRestoreResult, error)
}

// EnvProxies is what the agent needs from the east-west package (*eastwest.Manager).
type EnvProxies interface {
	// Apply returns ok=false (err) when a proxy could not be brought in line; a warning for a
	// stale version.
	Apply(ctx context.Context, req *agentpb.ApplyEnvProxies) (*agentpb.EnvProxiesResult, string, error)
	// Isolation reports whether the isolation rules are in place, and why not.
	Isolation() (bool, string)
}

// DBIngress is the database external ingress part of the east-west manager
// (*eastwest.Manager); optional, an EnvProxies without it refuses ApplyDBIngress.
type DBIngress interface {
	// Ingress reports whether this node can serve ingress listeners (Hello.db_ingress).
	Ingress() bool
	ApplyDBIngress(ctx context.Context, req *agentpb.ApplyDBIngress) (*agentpb.DBIngressStatus, error)
	DBIngressStatus() *agentpb.DBIngressStatus
}

// PublicTCPProxy is the Phase 2 L4 TCP forwarder part of the east-west manager
// (*eastwest.Manager); optional, an EnvProxies without it refuses ApplyPublicTCPProxy.
type PublicTCPProxy interface {
	PublicTCPForwarder() bool
	ApplyPublicTCPProxy(ctx context.Context, req *agentpb.ApplyPublicTCPProxy) (*agentpb.PublicTCPProxyStatus, error)
	PublicTCPStatus() *agentpb.PublicTCPProxyStatus
}

// ExternalPorts is the database external access part of the east-west manager
// (*eastwest.Manager); optional, an EnvProxies without it refuses external ports.
type ExternalPorts interface {
	// PrepareExternal writes the allowlist rules of a container about to be created; call
	// done once RunContainer returned.
	PrepareExternal(ctx context.Context, instanceID, network string, ports []*agentpb.ExternalPort) (done func(), err error)
	SetExternalAllowlist(ctx context.Context, req *agentpb.SetExternalAllowlist) error
	// ExternalAllowlist: enforced, why not, external ports on the node.
	ExternalAllowlist() (bool, string, int)
}

// Deps are the collaborators Run uses. Nil fields get real implementations, except Builder:
// without one, Build commands fail with "builder not available".
type Deps struct {
	Builder  Builder
	Runtime  Runtime       // nil: connect to the local Docker daemon
	MeshExec mesh.Executor // nil: run the real tailscale CLI
	Backup   BackupRunner  // nil: dump through the local Docker daemon (internal/agent/backup)
	Pusher   ImagePusher   // nil: the local Docker daemon (only when Runtime is nil too)
	// EnvProxies runs east-west proxies and the isolation rules (internal/agent/eastwest).
	// nil: the real one when Runtime is nil too, else ApplyEnvProxies is refused.
	EnvProxies EnvProxies
	// Config serves /v1/config to containers (internal/agent/configsrv). nil: the real one when
	// Runtime is nil too, else SetConfig is refused and Hello reports no config.
	Config ConfigServer
	// Valkey runs ValkeyExec (internal/agent/valkey). nil: the real one when Runtime is nil
	// too, else ValkeyExec is refused.
	Valkey ValkeyRunner
	// DialOptions are appended to the panel dial options (tests).
	DialOptions []grpc.DialOption
	// SelfUpdate lets tests replace the updater's executable, version check and client.
	SelfUpdate func(*selfUpdater)
	// EdgeListen replaces the edge proxy's bind, and EdgeListenRetry the pace of its retries
	// (tests: an address that cannot be bound at startup).
	EdgeListen      func(*edge.Server) (net.Listener, error)
	EdgeListenRetry edgeListenRetry
}
