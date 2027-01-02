package agentsrv

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

// ErrNodeOffline is returned by Send when the node is not connected (and does not reconnect
// within the grace period).
var ErrNodeOffline = errors.New("node is not connected")

// ErrOutcomeUnknown: a non-retriable command may or may not have run on the node.
var ErrOutcomeUnknown = errors.New("outcome unknown")

// ErrRecoveryUnsupported is returned by Send for RecoverContainer to an agent that does not
// advertise it (older agents keep Docker's restart policy as the only recovery).
var ErrRecoveryUnsupported = errors.New("container recovery refused: upgrade this node agent to support it")

// ErrPitrUnsupported: the node's agent predates the PostgreSQL point-in-time recovery commands.
var ErrPitrUnsupported = errors.New("point-in-time recovery requires an upgraded agent on the database's node")

// ErrExtraPortsUnsupported: the node's agent predates RunContainer.extra_ports.
var ErrExtraPortsUnsupported = errors.New("extra ports refused: upgrade this node agent to publish database replication ports")

// containerProbe is CheckHealth.probe for a Docker health check (internal/agent/health).
const containerProbe = "container"

// ErrHealthcheckUnsupported: the node's agent predates RunContainer.healthcheck_command.
var ErrHealthcheckUnsupported = errors.New("health command refused: the agent on this node is too old to run a background service's health.command; upgrade the agent, or remove health.command")

// ErrWriterCheckUnsupported: the node's agent predates RunContainer.required_writer.
var ErrWriterCheckUnsupported = errors.New("DuckDB writer refused: upgrade this node agent to verify the image's writer label")

// ErrSharedVolumesUnsupported: the node's agent predates VolumeMount.from_service. It would mount
// the shared volume without checking that the panel shared it with this service.
var ErrSharedVolumesUnsupported = errors.New("shared volume refused: upgrade this node agent to mount a volume another service shares")

// ErrStaticEdgeUnsupported: the node's agent predates zero-container static site serving.
var ErrStaticEdgeUnsupported = errors.New("static site staging refused: upgrade this ingress node agent to support static sites")

// ErrStaticBuildUnsupported: the node's agent predates zero-image static site builds.
var ErrStaticBuildUnsupported = errors.New("static site build refused: upgrade this builder node agent to support static builds")

// ErrPublicUDPUnsupported: the node's agent predates UDP ExternalPort publishing and iptables rules.
var ErrPublicUDPUnsupported = errors.New("public UDP port refused: upgrade this node agent to support UDP port publishing")

// ErrPublicTCPForwarderUnsupported: the node's agent does not advertise L4 TCP forwarder support.
var ErrPublicTCPForwarderUnsupported = errors.New("forwarded TCP port refused: this node's dataplane TCP forwarder is unavailable or the agent needs an upgrade")

// ErrPublicTCPProxyProtocolUnsupported: the node's agent does not support PROXY protocol v2.
var ErrPublicTCPProxyProtocolUnsupported = errors.New("PROXY protocol v2 refused: upgrade this node agent to support PROXY protocol")

// ErrSandboxesUnsupported: the node's agent predates isolated sandbox support.
var ErrSandboxesUnsupported = errors.New("sandbox command refused: upgrade this node agent to support isolated sandboxes")

// ErrSandboxEgressUnsupported: the node's agent does not enforce BERTH-SBX egress firewall isolation.
var ErrSandboxEgressUnsupported = errors.New("sandbox egress refused: this node does not enforce sandbox egress firewall isolation")

// ErrSandboxStartupUnsupported: the node's agent does not supervise sandbox startup processes.
var ErrSandboxStartupUnsupported = errors.New("sandbox startup process refused: this node's agent is too old; upgrade it first")

var idEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewID returns prefix + 20 random base32 characters (lowercase, so it is usable in Docker
// names and image tags).
func NewID(prefix string) string {
	b := make([]byte, 13)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + strings.ToLower(idEnc.EncodeToString(b)[:20])
}

// NewRequestID returns a fresh command request id.
func NewRequestID() string { return NewID("req_") }

// Hooks are callbacks into the orchestrator. Each may be nil. They are called from their own
// goroutines and must not block for long.
type Hooks struct {
	OnWAFEvents func(nodeID string, data []byte)
	// OnWAFDetections takes a core.WAFDetectionReport (AgentMessage.waf_detections_json).
	OnWAFDetections func(nodeID string, data []byte)
	// OnOtelBatch persists one compressed telemetry batch from a node and returns an ack
	// (sent asynchronously on the stream without blocking heartbeats).
	OnOtelBatch func(ctx context.Context, nodeID string, b *agentpb.OtelTelemetryBatch) *agentpb.OtelBatchAck
	// OnHello runs after a node connected and its row was updated. Reconciliation and route
	// pushes go here.
	OnHello func(ctx context.Context, node core.Node, hello *agentpb.Hello)
	// OnEvent receives container lifecycle events.
	OnEvent func(nodeID string, ev *agentpb.ContainerEvent)
	// OnDisconnect runs when a node's stream ends. Unlike the others it is called inline,
	// before a new stream of the node can register (so it never follows that stream's OnHello):
	// it must only record the loss and start work elsewhere.
	OnDisconnect func(nodeID string)
	// OnNodeRemoved runs after RemoveNode revoked a node.
	OnNodeRemoved func(ctx context.Context, nodeID string)
	// OnNodeChanged runs after a heartbeat changed the node's mesh IP (now its backend IP) or
	// its DERP-only state (P1 mesh).
	OnNodeChanged func(nodeID string)
	// OnEdgeChanged runs after a heartbeat changed whether an ingress node's edge proxy runs
	// (routes for that node are rendered differently).
	OnEdgeChanged func(nodeID string)
	// OnSandboxDataPortChanged runs when a worker starts or changes its direct sandbox data-plane port.
	OnSandboxDataPortChanged func(nodeID string)
	// OnSandboxUsageDeltas delivers per-sandbox direct data-plane activity and transfer deltas from Heartbeat.
	OnSandboxUsageDeltas func(nodeID string, deltas []*agentpb.SandboxUsageDelta)
}

type conn struct {
	geoStatus             []byte // latest ready state on this connection only, guarded by Registry.mu
	previewBuildIsolation bool   // immutable capability from this connection's Hello
	// isolation: the container network isolation rules are in force (Hello, then each heartbeat;
	// guarded by Registry.mu).
	isolation    bool
	isolationErr string
	caps         Capabilities
	// legacy: the latest Heartbeat.legacy_resolvers on this connection (Registry.mu); nil
	// until its first heartbeat, so a fresh connection is never read as "no legacy containers".
	legacy     []*agentpb.LegacyResolverEnv
	legacySeen bool
	// dataplane: the latest Hello/Heartbeat.dataplane (Registry.mu); nil: none reported.
	dataplane *agentpb.DataplaneStatus
	// ingress: the latest database external ingress status (Heartbeat.db_ingress or the result of
	// ApplyDBIngress) and when it arrived (Registry.mu); connID names this connection, so a
	// reconnected agent is told apart from the one a set was sent to.
	ingress   *agentpb.DBIngressStatus
	ingressAt time.Time
	// hbAt is when the latest heartbeat of this connection arrived (Registry.mu).
	hbAt time.Time
	// sandboxStats caches the latest heartbeat CPU/RAM telemetry for running sandboxes on this node.
	// Nil whenever no sandboxes are active on this node (zero idle overhead).
	sandboxStats map[string]core.SandboxLiveUsage
	connID       uint64
	nodeID       string
	version      string // the agent's version (Hello)
	// sendStuck: a send to the agent did not finish in time and the stream was cancelled for
	// it (send). The agent stopped reading: a drop, though the panel ended the stream.
	sendStuck atomic.Bool
	// routesSent and routesConfirmed are versions of ApplyRoutes on this connection (Registry.mu).
	routesSent, routesConfirmed string
	mu                          sync.Mutex // grpc streams forbid concurrent Send
	stream                      agentpb.AgentService_ConnectServer
	done                        chan struct{}
	cancel                      context.CancelFunc

	// Panel endpoints the agent has (Hello, then each successful push).
	pushMu      sync.Mutex
	epMu        sync.Mutex
	epSupported bool
	// epochSupported: the agent keeps panel epochs (Hello.panel_epoch_supported).
	epochSupported bool
	// moveIn: the agent can set its node up as the panel's new home (Hello.panel_move_in).
	moveIn    bool
	headscale bool
	endpoints []string
	retired   []string // the retired list last pushed to the agent
	// Control plane over the mesh (docs/CONTROL-PLANE-OVER-MESH.md): whether the agent takes
	// a mesh control address and the one it has (epMu); the stream's peer address and what the
	// agent reports about its dial (Registry.mu, heartbeats update it).
	meshSupported bool
	meshControl   string
	remoteAddr    string
	dialAddr      string
	switchErr     string
	// hb is the latest heartbeat received on this connection (Registry.mu); nil until the first.
	hb *agentpb.Heartbeat
	// otelSem bounds concurrent OTel batch ingestions per node stream so heartbeats stay unblocked.
	otelSem chan struct{}
}

// ControlStatus describes the node's live control stream: Path is derived from the peer
// address the panel sees ("mesh" inside the tailnet ranges, else "public"), never from
// config or the node's mesh state. DialAddr and SwitchError are what the agent reports
// (empty for older agents).
type ControlStatus struct {
	Path        string `json:"path"`
	RemoteAddr  string `json:"remote_addr"`
	DialAddr    string `json:"dial_addr,omitempty"`
	SwitchError string `json:"switch_error,omitempty"`
}

// Tailnet ranges (Headscale's defaults; the same ones internal/panel/mesh uses). A peer
// address inside them reached the panel through the mesh.
var tailnetPrefixes = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}

// ControlPathOf classifies a peer address.
func ControlPathOf(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	if a, err := netip.ParseAddr(host); err == nil {
		a = a.Unmap()
		for _, p := range tailnetPrefixes {
			if p.Contains(a) {
				return "mesh"
			}
		}
	}
	return "public"
}

// ControlStatus of the node's current connection; false when it is not connected.
func (r *Registry) ControlStatus(nodeID string) (ControlStatus, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil {
		return ControlStatus{}, false
	}
	return ControlStatus{Path: ControlPathOf(c.remoteAddr), RemoteAddr: c.remoteAddr, DialAddr: c.dialAddr, SwitchError: c.switchErr}, true
}

// recordControl keeps the agent's dial report current from heartbeats (only agents that
// know the fields send them; older ones leave the Hello values).
func (r *Registry) recordControl(c *conn, hb *agentpb.Heartbeat) {
	if !c.meshSupported {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if hb.GetControlDialAddr() != "" {
		c.dialAddr = hb.GetControlDialAddr()
	}
	c.switchErr = hb.GetControlSwitchError()
}

// dialed is the address the agent last reported to have dialed. Heartbeats change it
// (recordControl) until the stream's reader ends, which can be after Connect's loop.
func (r *Registry) dialed(c *conn) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return c.dialAddr
}

// sendTimeout bounds one Send on an agent stream. gRPC flow control blocks Send while the
// agent does not read; past this the stream is torn down so commands queued behind it (for
// every org on that node) fail fast and the agent reconnects. Stored atomically so tests
// that shorten it cannot race with background cancel/hangup sends.
var sendTimeoutNanos atomic.Int64

func init() {
	sendTimeoutNanos.Store(int64(20 * time.Second))
}

func currentSendTimeout() time.Duration {
	return time.Duration(sendTimeoutNanos.Load())
}

func (c *conn) send(m *agentpb.PanelMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := time.AfterFunc(currentSendTimeout(), func() {
		c.sendStuck.Store(true) // before the cancel: the handler reads it when its context ends
		c.cancel()
	})
	err := c.stream.Send(m)
	if !t.Stop() && err == nil {
		err = errors.New("agent stream send timed out")
	}
	return err
}

type subscriber struct {
	ch chan *agentpb.LogChunk
}

// Registry tracks connected agents. It is safe for concurrent use.
type Registry struct {
	st    store.Store
	log   *slog.Logger
	grace time.Duration
	now   func() time.Time

	mu      sync.Mutex
	conns   map[string]*conn
	connSeq uint64
	waiters map[string][]chan struct{} // node -> closed on (re)connect
	pending map[string]chan *agentpb.CommandResult
	// restarting: when a node last answered an UpdateAgent command that makes it restart
	// (takeRestart); gone once the restart was seen or the node connected again.
	restarting   map[string]time.Time
	streams      map[string]map[*subscriber]struct{}
	heartbeat    map[string]*agentpb.Heartbeat
	hooks        Hooks
	execs        execTable        // terminal streams (exec.go)
	sandboxExecs sandboxExecTable // sandbox exec streams (sandbox_exec.go)

	metrics *metricsAgg
}

func newRegistry(st store.Store, log *slog.Logger, grace time.Duration) *Registry {
	r := &Registry{
		st: st, log: log, grace: grace, now: time.Now,
		conns: map[string]*conn{}, waiters: map[string][]chan struct{}{},
		pending: map[string]chan *agentpb.CommandResult{}, restarting: map[string]time.Time{}, streams: map[string]map[*subscriber]struct{}{},
		heartbeat: map[string]*agentpb.Heartbeat{},
	}
	r.metrics = newMetricsAgg(st, log)
	return r
}

func (r *Registry) setHooks(h Hooks) {
	r.mu.Lock()
	r.hooks = h
	r.mu.Unlock()
}

func (r *Registry) getHooks() Hooks {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hooks
}

// Connected reports whether the node has a live stream.
func (r *Registry) Connected(nodeID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.conns[nodeID]
	return ok
}

// ConnectedNodes lists node ids with a live stream.
func (r *Registry) ConnectedNodes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.conns))
	for id := range r.conns {
		out = append(out, id)
	}
	return out
}

// MemoryUsedMB returns node memory in use from the node's last known heartbeat, also one from
// before a reconnect: the scheduler would otherwise take a just-reconnected node for empty.
func (r *Registry) MemoryUsedMB(nodeID string) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	hb, ok := r.heartbeat[nodeID]
	if !ok {
		return 0, false
	}
	return int(hb.GetMemoryUsedMb()), true
}

// DiskMB returns the node's data disk size and free space from its last known heartbeat (also
// one from before a reconnect, like MemoryUsedMB). ok is false without a heartbeat or when the
// agent is too old to report its disk size.
func (r *Registry) DiskMB(nodeID string) (total, free int, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	hb, has := r.heartbeat[nodeID]
	if !has || hb.GetDiskTotalMb() <= 0 {
		return 0, 0, false
	}
	return int(hb.GetDiskTotalMb()), int(hb.GetDiskFreeMb()), true
}

// EdgeCacheStatus is a node's edge response cache as of its last heartbeat
// (docs/EDGE-CACHE.md); false when the node reported none (older agent, not connected).
type EdgeCacheStatus struct {
	Enabled     bool            `json:"enabled"`
	Hits        int64           `json:"hits"`
	Misses      int64           `json:"misses"`
	Stale       int64           `json:"stale"`
	Revalidated int64           `json:"revalidated"`
	Bypass      int64           `json:"bypass"`
	MemoryBytes int64           `json:"memory_bytes"`
	DiskBytes   int64           `json:"disk_bytes"`
	Entries     int64           `json:"entries"`
	Evictions   int64           `json:"evictions"`
	Hosts       []EdgeCacheHost `json:"hosts"`
}

type EdgeCacheHost struct {
	Host   string `json:"host"`
	Hits   int64  `json:"hits"`
	Misses int64  `json:"misses"`
}

func (r *Registry) EdgeCacheStatus(nodeID string) (EdgeCacheStatus, bool) {
	hb, _ := r.LastHeartbeat(nodeID)
	c := hb.GetEdge().GetCache()
	if c == nil {
		return EdgeCacheStatus{}, false
	}
	out := EdgeCacheStatus{Enabled: c.GetEnabled(), Hits: c.GetHits(), Misses: c.GetMisses(), Stale: c.GetStale(), Revalidated: c.GetRevalidated(), Bypass: c.GetBypass(),
		MemoryBytes: c.GetMemoryBytes(), DiskBytes: c.GetDiskBytes(), Entries: c.GetEntries(), Evictions: c.GetEvictions(), Hosts: []EdgeCacheHost{}}
	for _, h := range c.GetHosts() {
		out.Hosts = append(out.Hosts, EdgeCacheHost{Host: h.GetHost(), Hits: h.GetHits(), Misses: h.GetMisses()})
	}
	return out, true
}

// HTTPRate is the node's application request rate from its last two scrapes (metricsAgg).
func (r *Registry) HTTPRate(nodeID string) (HTTPRate, bool) {
	return r.metrics.HTTPRate(nodeID, r.now())
}

// RecentUsage is metricsAgg.RecentUsage at the registry's clock.
func (r *Registry) RecentUsage(want map[string]string, window time.Duration) map[string]InstanceUsage {
	return r.metrics.RecentUsage(want, r.now(), window)
}

// DomainRates is metricsAgg.DomainRates at the registry's clock.
func (r *Registry) DomainRates(maxAge time.Duration) (map[string]float64, bool) {
	return r.metrics.DomainRates(r.now(), maxAge)
}

// EdgeLoad is metricsAgg.EdgeLoad at the registry's clock.
func (r *Registry) EdgeLoad(maxAge time.Duration) (map[[2]string]EdgeServiceLoad, bool) {
	return r.metrics.EdgeLoad(r.now(), maxAge)
}

// LastHeartbeat returns the latest heartbeat of the node's current connection; false when it is
// not connected or has not sent one on this connection yet. Callers read edge and plugin
// readiness from it, which a heartbeat from before a reconnect (an agent restart) cannot vouch for.
func (r *Registry) LastHeartbeat(nodeID string) (*agentpb.Heartbeat, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil || c.hb == nil {
		return nil, false
	}
	return c.hb, true
}

// Subscribe receives LogChunks tagged with streamID (the request_id of a Build or StreamLogs
// command). Subscribe before sending the command. Chunks are dropped, with a warning, if the
// subscriber falls more than 4096 chunks behind: a slow browser must not stall the agent stream.
func (r *Registry) Subscribe(streamID string) (<-chan *agentpb.LogChunk, func()) {
	s := &subscriber{ch: make(chan *agentpb.LogChunk, 4096)}
	r.mu.Lock()
	if r.streams[streamID] == nil {
		r.streams[streamID] = map[*subscriber]struct{}{}
	}
	r.streams[streamID][s] = struct{}{}
	r.mu.Unlock()
	var once sync.Once
	return s.ch, func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.streams[streamID], s)
			if len(r.streams[streamID]) == 0 {
				delete(r.streams, streamID)
			}
			r.mu.Unlock()
		})
	}
}

// Isolation reports whether the node's agent enforces container network isolation, as of its
// latest Hello or heartbeat, and why not. A node without a live stream is not isolated.
func (r *Registry) Isolation(nodeID string) (bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil {
		return false, "not connected"
	}
	return c.isolation, c.isolationErr
}

// PreviewBuildIsolation reports only the current connection's advertised capability.
func (r *Registry) PreviewBuildIsolation(nodeID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	return c != nil && c.previewBuildIsolation
}

// Capabilities are what the current connection's Hello advertised (never a version guess).
type Capabilities struct {
	IngressUpgrade bool
	EdgeLogHistory bool
	EdgeLogs       bool
	GeoRouting     bool
	// GeoCity: understands SetGeoIP.city.
	GeoCity bool
	WAF     bool
	// WAFRules: evaluates WAFProfile.rules at the edge.
	WAFRules bool
	// WAFRateLimit: counts requests for rules that carry a rate (WAFRules agents without it
	// skip those rules).
	WAFRateLimit bool
	// S3Gateway: runs the environment-local S3 gateway (EnvConfig.storage).
	S3Gateway bool
	// S3Keys: the gateway has a read port and signs for the member it forwards to (Hello.s3_keys).
	S3Keys bool
	// EdgeStorage: serves EdgeHost.storage (public bucket domains as edge storage hosts).
	EdgeStorage bool
	// EdgePow: enforces EdgeHost.attack_mode_json (WASM SHA-256 Proof-of-Work Attack Mode).
	EdgePow bool
	// EdgeCheckV2: grades the browser check (AttackModeProfile.adaptive and v2) and reports
	// EdgeStatus.check_deltas.
	EdgeCheckV2 bool
	// AttackDetection: scores clients and enforces EdgeHost.waf_detection_json and SetWAFBans.
	AttackDetection bool
	// WAFIPBlocks: takes entries of the IP block list (WAFBan.block).
	WAFIPBlocks bool
	// WAFScanGroups: takes PanelMessage.waf_sightings_json.
	WAFScanGroups bool
	// WAFAPIRoutes: understands api_routes, path_match and gateway keys.
	WAFAPIRoutes bool
	// FeatureFlags: serves /v1/flags on the config listener and /_berth/flags on Berth Edge.
	FeatureFlags bool
	// StaticEdge: serves EdgeHost.static (zero-container static site packfiles).
	StaticEdge    bool
	StaticWaiting bool
	// StaticBuild: supports Build.static_site (zero-image BuildKit tar export).
	StaticBuild      bool
	Moe              bool
	OTel             bool
	PanelRelay       bool
	ListenerHandover bool
	VolumeTransfer   bool
	ContainerFiles   bool
	// ServiceConfig: understands RunContainer.config_files and RunContainer.entrypoint.
	ServiceConfig bool
	// JobServiceConfig: applies user, entrypoint and config_files to RunJob containers.
	JobServiceConfig bool
	// SharedVolumes: understands VolumeMount.from_service and checks a container's volumes
	// against its service (Hello.shared_volumes).
	SharedVolumes bool
	// InstanceDiagnostics: understands DiagnoseInstance (Hello.instance_diagnostics).
	InstanceDiagnostics bool
	// ContainerHealthcheck: understands RunContainer.healthcheck_command (probe "container").
	ContainerHealthcheck bool
	// ExtraPorts: understands RunContainer.extra_ports.
	ExtraPorts bool
	// ContainerRecovery: understands RecoverContainer.
	ContainerRecovery bool
	// InstanceProxies: keeps ProxiedService.instance aliases in proxy containers of their own.
	InstanceProxies       bool
	RuntimeHealthRecovery bool
	// DuckDBWriterCheck: verifies RunContainer.required_writer against the image label.
	DuckDBWriterCheck bool
	// DBForwarder: forwards east-west traffic and replicated Redis itself (ProxiedService.redis,
	// ARCHITECTURE §11 "Agent forwarder").
	DBForwarder bool
	// DBForwarderExternalTLS: the forwarder runs in the dataplane process and serves a
	// replicated Redis's external TLS port (RedisRoute.external).
	DBForwarderExternalTLS bool
	// DBReadRoutes: the agent serves DatabaseControl proxy_read and RedisRoute.read_members
	// (Hello.db_read_routes).
	DBReadRoutes bool
	// DBWriteRoute: the agent serves DatabaseControl proxy_route (Hello.db_write_route).
	DBWriteRoute bool
	// DBSelect: the agent lists an instance's databases and browses and queries the one a
	// request names (Hello.db_select).
	DBSelect bool
	// RegionalCells: understands the per-node EnvKV/EnvQueues backends of regional Valkey cells
	// and EnvKV.read_backend (Hello.regional_cells). False: it is sent the home cell only.
	RegionalCells bool
	// DBForwarderOffReason: why DBForwarder is false, as the agent says (Hello).
	DBForwarderOffReason string
	// DatabaseImport: understands RunImport and FetchImport.
	DatabaseImport bool
	// DBIngress: serves database external ingress listeners (ApplyDBIngress).
	DBIngress bool
	// DatabasePitr: understands the PostgreSQL point-in-time recovery commands.
	DatabasePitr bool
	// PublicUDP: supports direct UDP port publishing and UDP iptables/hashlimit rules.
	PublicUDP bool
	// PublicTCPForwarder: serves forwarded L4 TCP public ports via ApplyPublicTCPProxy.
	PublicTCPForwarder bool
	// PublicTCPProxyProtocol: supports HAProxy PROXY protocol v2 on forwarded TCP listeners.
	PublicTCPProxyProtocol bool
	// Sandboxes: supports isolated sandbox lifecycle, exec, files, preview ports and snapshots.
	Sandboxes bool
	// SandboxEgressIsolation: BERTH-SBX-FWD/IN firewall chains are programmed for bsx-egress.
	SandboxEgressIsolation bool
	// SandboxStartup: supervises CreateSandbox.startup.
	SandboxStartup bool
	// Runsc: node has gVisor (runsc) runtime available (Hello.runsc).
	Runsc bool
	// SandboxCheckpoint: startup smoke probe verified gVisor memory checkpoint/restore works.
	SandboxCheckpoint bool
	// CPUSignature: normalized CPU arch + ISA signature for cross-node checkpoint compatibility.
	CPUSignature string
	// SandboxDataPort: active TCP port of the worker's lazy direct sandbox data-plane server (0 = stopped).
	SandboxDataPort int
	// EphemeralRunner: agent supports RunEphemeralRunner / StopEphemeralRunner commands.
	EphemeralRunner bool
	// DedicatedCIRunner: agent explicitly opted into dedicated_ci mode (--allow-dedicated-ci-runner).
	DedicatedCIRunner bool
}

// Capabilities of the node's current connection; the zero value when it is not connected.
func (r *Registry) Capabilities(nodeID string) Capabilities {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.conns[nodeID]; c != nil {
		return c.caps
	}
	return Capabilities{}
}

// SupportsStaticEdge reports whether the node's connected agent advertised Hello.static_edge.
func (r *Registry) SupportsStaticEdge(nodeID string) bool {
	return r.Capabilities(nodeID).StaticEdge
}

// SupportsStaticBuild reports whether the node's connected agent advertised Hello.static_build.
func (r *Registry) SupportsStaticBuild(nodeID string) bool {
	return r.Capabilities(nodeID).StaticBuild
}

// SupportsWAFRules reports whether the node's connected agent evaluates custom WAF rules.
func (r *Registry) SupportsWAFRules(nodeID string) bool { return r.Capabilities(nodeID).WAFRules }

// SupportsEdgePow reports whether the node's connected agent enforces Edge PoW Attack Mode.
func (r *Registry) SupportsEdgePow(nodeID string) bool { return r.Capabilities(nodeID).EdgePow }

// SupportsEdgeCheckV2 reports whether the node's connected agent grades the browser check.
func (r *Registry) SupportsEdgeCheckV2(nodeID string) bool {
	return r.Capabilities(nodeID).EdgeCheckV2
}

// SupportsAttackDetection reports whether the node's connected agent runs attack detection.
func (r *Registry) SupportsAttackDetection(nodeID string) bool {
	return r.Capabilities(nodeID).AttackDetection
}

// SupportsWAFIPBlocks reports whether the node's connected agent enforces the IP block list.
func (r *Registry) SupportsWAFIPBlocks(nodeID string) bool {
	return r.Capabilities(nodeID).WAFIPBlocks
}

// SupportsFeatureFlags reports whether the node's connected agent serves /v1/flags and /_berth/flags.
func (r *Registry) SupportsFeatureFlags(nodeID string) bool {
	return r.Capabilities(nodeID).FeatureFlags
}

// SupportsWAFRateLimit reports whether the node's connected agent enforces rate rules.
func (r *Registry) SupportsWAFRateLimit(nodeID string) bool {
	return r.Capabilities(nodeID).WAFRateLimit
}

// SupportsExtraPorts reports whether the node's connected agent understands extra ports
// (RunContainer.extra_ports, ProxiedService.extra_ports).
func (r *Registry) SupportsExtraPorts(nodeID string) bool { return r.Capabilities(nodeID).ExtraPorts }

// SupportsInstanceProxies reports whether the node's connected agent keeps instance aliases
// (ProxiedService.instance) in proxy containers of their own.
func (r *Registry) SupportsInstanceProxies(nodeID string) bool {
	return r.Capabilities(nodeID).InstanceProxies
}

// SupportsDBForwarder reports whether the node's connected agent advertised Hello.db_forwarder.
func (r *Registry) SupportsDBForwarder(nodeID string) bool {
	return r.Capabilities(nodeID).DBForwarder
}

// DBForwarderState reads the node's connection and its forwarder capabilities under one lock.
// Separate Connected and SupportsDBForwarder calls can straddle a disconnect, and the empty
// capabilities of a node that just dropped would then read as an agent that does not forward.
func (r *Registry) DBForwarderState(nodeID string) (connected, forwarder, externalTLS bool, offReason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil {
		return false, false, false, ""
	}
	return true, c.caps.DBForwarder, c.caps.DBForwarderExternalTLS, c.caps.DBForwarderOffReason
}

// DBForwarderOffReason is why the node's connected agent does not forward databases itself
// (Hello.db_forwarder_off_reason; empty when it does, or an agent too old to say).
func (r *Registry) DBForwarderOffReason(nodeID string) string {
	return r.Capabilities(nodeID).DBForwarderOffReason
}

// SupportsRegionalCells reports whether the node's connected agent advertised
// Hello.regional_cells.
func (r *Registry) SupportsRegionalCells(nodeID string) bool {
	return r.Capabilities(nodeID).RegionalCells
}

// SupportsDBReadRoutes reports whether the node's connected agent advertised Hello.db_read_routes.
func (r *Registry) SupportsDBReadRoutes(nodeID string) bool {
	return r.Capabilities(nodeID).DBReadRoutes
}

// SupportsDBWriteRoute reports whether the node's connected agent advertised Hello.db_write_route.
func (r *Registry) SupportsDBWriteRoute(nodeID string) bool {
	return r.Capabilities(nodeID).DBWriteRoute
}

// SupportsDBSelect reports whether the node's connected agent advertised Hello.db_select.
func (r *Registry) SupportsDBSelect(nodeID string) bool {
	return r.Capabilities(nodeID).DBSelect
}

// SupportsDBForwarderExternalTLS reports whether the node's connected agent serves replicated
// Redis external TLS ports in its dataplane (Hello.db_forwarder_external_tls).
func (r *Registry) SupportsDBForwarderExternalTLS(nodeID string) bool {
	return r.Capabilities(nodeID).DBForwarderExternalTLS
}

// SupportsPublicUDP reports whether the node's connected agent supports UDP ExternalPorts.
func (r *Registry) SupportsPublicUDP(nodeID string) bool {
	return r.Capabilities(nodeID).PublicUDP
}

// SupportsPublicTCPForwarder reports whether the node's connected agent supports ApplyPublicTCPProxy.
func (r *Registry) SupportsPublicTCPForwarder(nodeID string) bool {
	return r.Capabilities(nodeID).PublicTCPForwarder
}

// SupportsPublicTCPProxyProtocol reports whether the node's connected agent supports PROXY protocol v2.
func (r *Registry) SupportsPublicTCPProxyProtocol(nodeID string) bool {
	return r.Capabilities(nodeID).PublicTCPProxyProtocol
}

// Sandboxes reports whether the node's connected agent advertised Hello.sandboxes.
func (r *Registry) Sandboxes(nodeID string) bool {
	return r.Capabilities(nodeID).Sandboxes
}

// SandboxEgressIsolation reports whether the node's connected agent enforces sandbox egress
// firewall isolation (BERTH-SBX-FWD/IN).
func (r *Registry) SandboxEgressIsolation(nodeID string) bool {
	caps := r.Capabilities(nodeID)
	return caps.Sandboxes && caps.SandboxEgressIsolation
}

// SandboxStartup reports whether the node's connected agent supervises sandbox startup processes.
func (r *Registry) SandboxStartup(nodeID string) bool {
	caps := r.Capabilities(nodeID)
	return caps.Sandboxes && caps.SandboxStartup
}

// SupportsEphemeralRunner reports whether the node's agent can run isolated gVisor GitHub runners.
func (r *Registry) SupportsEphemeralRunner(nodeID string) bool {
	caps := r.Capabilities(nodeID)
	return caps.EphemeralRunner && caps.Runsc && caps.SandboxEgressIsolation
}

// SupportsDedicatedCIRunner reports whether the node's agent explicitly opted into dedicated CI execution.
func (r *Registry) SupportsDedicatedCIRunner(nodeID string) bool {
	caps := r.Capabilities(nodeID)
	return caps.EphemeralRunner && caps.DedicatedCIRunner
}

// maxHeartbeatSandboxStats caps how many per-sandbox telemetry rows one heartbeat can allocate.
const maxHeartbeatSandboxStats = 1024

// SandboxUsage returns the latest heartbeat CPU/RAM telemetry for one running sandbox on nodeID.
func (r *Registry) SandboxUsage(nodeID, sandboxID string) (core.SandboxLiveUsage, bool) {
	if nodeID == "" || sandboxID == "" {
		return core.SandboxLiveUsage{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil || c.sandboxStats == nil || r.now().Sub(c.hbAt) > heartbeatStale {
		return core.SandboxLiveUsage{}, false
	}
	u, ok := c.sandboxStats[sandboxID]
	return u, ok
}

// HasRunsc reports whether the node's connected agent advertised gVisor (Hello.runsc).
func (r *Registry) HasRunsc(nodeID string) bool {
	return r.Capabilities(nodeID).Runsc
}

// SandboxCheckpoint reports whether the node's connected agent passed its startup memory
// checkpoint/restore smoke probe (Hello.sandbox_checkpoint).
func (r *Registry) SandboxCheckpoint(nodeID string) bool {
	caps := r.Capabilities(nodeID)
	return caps.Sandboxes && caps.SandboxCheckpoint
}

// CPUSignature returns the node's normalized CPU architecture + ISA signature.
func (r *Registry) CPUSignature(nodeID string) string {
	return r.Capabilities(nodeID).CPUSignature
}

// SandboxDataPort returns the active TCP port of the node's direct sandbox data-plane HTTP/WS
// listener (0 when no sandboxes are running on that node or unsupported).
func (r *Registry) SandboxDataPort(nodeID string) int {
	return r.Capabilities(nodeID).SandboxDataPort
}

func (r *Registry) connCaps(c *conn) Capabilities {
	r.mu.Lock()
	defer r.mu.Unlock()
	return c.caps
}

// DBIngressObservation is what the panel knows of a node's database external ingress.
type DBIngressObservation struct {
	Connected bool
	Capable   bool   // the connected agent advertised Hello.db_ingress
	ConnID    uint64 // the connection the status came from
	Status    *agentpb.DBIngressStatus
	At        time.Time // when Status arrived (zero: none yet)
}

// DBIngress reports the node's ingress capability and last reported listener status.
func (r *Registry) DBIngress(nodeID string) DBIngressObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil {
		return DBIngressObservation{}
	}
	return DBIngressObservation{Connected: true, Capable: c.caps.DBIngress, ConnID: c.connID, Status: c.ingress, At: c.ingressAt}
}

// RecordDBIngress stores the status an ApplyDBIngress result carried, if the node is still on
// the connection it was sent over.
func (r *Registry) RecordDBIngress(nodeID string, connID uint64, st *agentpb.DBIngressStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.conns[nodeID]; c != nil && c.connID == connID {
		c.ingress, c.ingressAt = st, r.now()
	}
}

// DataplaneDown reports whether the node's connected agent last said its dataplane does not
// answer (or cannot serve). Its forwarded connections may still be open, but no route change
// reaches them, so nothing should be moved onto it meanwhile.
func (r *Registry) DataplaneDown(nodeID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	return c != nil && c.caps.DBForwarderExternalTLS && c.dataplane != nil && !c.dataplane.GetUp()
}

// LegacyResolvers returns the environments the node's current connection last reported with
// containers created before the agent resolver (Heartbeat.legacy_resolvers). known is false
// when the node is not connected or has not sent a heartbeat on this connection yet: callers
// must then assume legacy containers may exist.
func (r *Registry) LegacyResolvers(nodeID string) (envs []*agentpb.LegacyResolverEnv, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil || !c.legacySeen {
		return nil, false
	}
	return c.legacy, true
}

// Send delivers cmd to the node and waits for the matching CommandResult. A request id is
// assigned when cmd has none. The wait ends with ctx. If the stream drops while waiting, Send
// waits up to the reconnect grace for the agent to come back and resends the same request id
// (agents deduplicate by request id). Database queries and HTTP invocations are not replayed:
// their external side effects have no durable request receipt across an agent restart.
// A result with ok=false is returned as a result, not an error.
func (r *Registry) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if cmd.RequestId == "" {
		cmd.RequestId = NewRequestID()
	}
	ch := make(chan *agentpb.CommandResult, 1)
	r.mu.Lock()
	r.pending[cmd.RequestId] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, cmd.RequestId)
		r.mu.Unlock()
	}()

	for {
		c, err := r.waitConn(ctx, nodeID)
		if err != nil {
			return nil, err
		}
		if job := cmd.GetRunJob().GetContainer(); (len(job.GetConfigFiles()) > 0 || len(job.GetEntrypoint()) > 0 || job.GetUser() != "") && !c.caps.JobServiceConfig {
			return nil, errors.New("service config refused: upgrade this node agent to run jobs with the service's config files, entrypoint and user")
		}
		if cmd.GetRunJob() != nil {
			n, err := r.st.System().Node(ctx, nodeID)
			if err != nil {
				return nil, fmt.Errorf("check job node: %w", err)
			}
			// Cordon only stops new placement: work the scheduler pins to a cordoned node
			// (a predeploy beside its pinned deployment) still runs there, and command jobs
			// already pick an uncordoned replica. A node being taken offline takes no job.
			if n.OfflineState != core.NodeInService {
				return nil, errors.New("job start refused: the selected node is being taken offline")
			}
		}
		// Recheck every retry: a reconnect may replace a capable agent with an older binary.
		if cmd.GetBuild().GetPreview() && !c.previewBuildIsolation {
			return nil, errors.New("preview build refused: upgrade this node agent to support preview build cache isolation")
		}
		// An older agent drops these fields and would run the service as the image's user (often
		// root), without its files or with the image's entrypoint.
		if run := cmd.GetRun(); (len(run.GetConfigFiles()) > 0 || len(run.GetEntrypoint()) > 0 || run.GetUser() != "") && !c.caps.ServiceConfig {
			return nil, errors.New("service config refused: upgrade this node agent to support config files, entrypoint and user overrides")
		}
		if len(cmd.GetRun().GetFiles()) > 0 && !c.caps.ContainerFiles {
			return nil, errors.New("container files refused: upgrade this node agent to support container file installation")
		}
		// An older agent would drop the health command and fail (or skip) the liveness check.
		// A container probe on such an agent answers "invalid backend address", which the
		// runtime loop would take for an unhealthy instance and restart.
		if !c.caps.ContainerHealthcheck && (len(cmd.GetRun().GetHealthcheckCommand()) > 0 ||
			cmd.GetHealth().GetProbe() == containerProbe || cmd.GetRecoverContainer().GetHealth().GetProbe() == containerProbe) {
			return nil, ErrHealthcheckUnsupported
		}
		// An older agent would drop extra_ports and return no address for them: a D2 member on it
		// could not be reached from another node, so it is refused instead of half started.
		if len(cmd.GetRun().GetExtraPorts()) > 0 && !c.caps.ExtraPorts {
			return nil, ErrExtraPortsUnsupported
		}
		// An older agent ignores required_writer and would start an unverified writer.
		if cmd.GetRun().GetRequiredWriter() != "" && !c.caps.DuckDBWriterCheck {
			return nil, ErrWriterCheckUnsupported
		}
		// An older agent would mount another service's volume without the owner check.
		if !c.caps.SharedVolumes && slices.ContainsFunc(cmd.GetRun().GetVolumes(), func(v *agentpb.VolumeMount) bool { return v.GetFromService() != "" }) {
			return nil, ErrSharedVolumesUnsupported
		}
		if cmd.GetEdgeLogs() != nil && (!c.caps.EdgeLogs || !c.caps.EdgeLogHistory) {
			return nil, ErrEdgeLogsUnsupported
		}
		if cmd.GetConfigureIngress() != nil && !c.caps.IngressUpgrade {
			return nil, errors.New("ingress upgrade requires an upgraded agent")
		}
		if cmd.GetRunImport() != nil && !c.caps.DatabaseImport {
			return nil, errors.New("database import requires an upgraded agent on the database's node")
		}
		if (cmd.GetPitrArchive() != nil || cmd.GetPitrBaseBackup() != nil || cmd.GetPitrRestorePrepare() != nil || cmd.GetPitrRestoreFinish() != nil) && !c.caps.DatabasePitr {
			return nil, ErrPitrUnsupported
		}
		if cmd.GetGeoIp() != nil && !c.caps.GeoRouting {
			return nil, errors.New("GeoIP requires an upgraded agent")
		}
		if rc := cmd.GetRecoverContainer(); rc != nil && (!c.caps.ContainerRecovery || (rc.GetHealth() != nil && !c.caps.RuntimeHealthRecovery)) {
			return nil, ErrRecoveryUnsupported
		}
		if (cmd.GetStageStaticBundle() != nil || cmd.GetPruneStaticBundles() != nil) && !c.caps.StaticEdge {
			return nil, ErrStaticEdgeUnsupported
		}
		if cmd.GetBuild().GetStaticSite() && !c.caps.StaticBuild {
			return nil, ErrStaticBuildUnsupported
		}
		if hasUDPExternalPort(cmd.GetRun().GetExternalPorts()) || hasUDPExternalPort(cmd.GetExternalAllowlist().GetExternalPorts()) {
			if !c.caps.PublicUDP {
				return nil, ErrPublicUDPUnsupported
			}
		}
		if pt := cmd.GetPublicTcpProxy(); pt != nil {
			if !c.caps.PublicTCPForwarder {
				return nil, ErrPublicTCPForwarderUnsupported
			}
			for _, l := range pt.GetListeners() {
				if l.GetProxyProtocol() && !c.caps.PublicTCPProxyProtocol {
					return nil, ErrPublicTCPProxyProtocolUnsupported
				}
			}
		}
		if cs := cmd.GetCreateSandbox(); cs != nil {
			caps := r.connCaps(c)
			if !caps.Sandboxes {
				return nil, ErrSandboxesUnsupported
			}
			if mode := cs.GetNetworkMode(); mode != "" && mode != string(core.SandboxNetworkIsolated) && !caps.SandboxEgressIsolation {
				return nil, ErrSandboxEgressUnsupported
			}
			if cs.GetStartup() != nil && !caps.SandboxStartup {
				return nil, ErrSandboxStartupUnsupported
			}
		}
		if fk := cmd.GetForkSandbox(); fk != nil {
			caps := r.connCaps(c)
			if !caps.Sandboxes {
				return nil, ErrSandboxesUnsupported
			}
			if mode := fk.GetTarget().GetNetworkMode(); mode != "" && mode != string(core.SandboxNetworkIsolated) && !caps.SandboxEgressIsolation {
				return nil, ErrSandboxEgressUnsupported
			}
		}
		if ss := cmd.GetStartSandbox(); ss != nil {
			caps := r.connCaps(c)
			if !caps.Sandboxes {
				return nil, ErrSandboxesUnsupported
			}
			if mode := ss.GetSpec().GetNetworkMode(); mode != "" && mode != string(core.SandboxNetworkIsolated) && !caps.SandboxEgressIsolation {
				return nil, ErrSandboxEgressUnsupported
			}
			if ss.GetSpec().GetStartup() != nil && !caps.SandboxStartup {
				return nil, ErrSandboxStartupUnsupported
			}
		}
		if rs := cmd.GetResumeSandbox(); rs != nil {
			caps := r.connCaps(c)
			if !caps.Sandboxes {
				return nil, ErrSandboxesUnsupported
			}
			if mode := rs.GetFallbackSpec().GetNetworkMode(); mode != "" && mode != string(core.SandboxNetworkIsolated) && !caps.SandboxEgressIsolation {
				return nil, ErrSandboxEgressUnsupported
			}
			if rs.GetFallbackSpec().GetStartup() != nil && !caps.SandboxStartup {
				return nil, ErrSandboxStartupUnsupported
			}
		}
		if cmd.GetDestroySandbox() != nil || cmd.GetSandboxFileOp() != nil ||
			cmd.GetSandboxExposePort() != nil || cmd.GetSandboxSnapshotOp() != nil ||
			cmd.GetSandboxPoolSync() != nil || cmd.GetSandboxUsage() != nil ||
			cmd.GetStopSandbox() != nil || cmd.GetStartSandbox() != nil ||
			cmd.GetPauseSandbox() != nil || cmd.GetResumeSandbox() != nil ||
			cmd.GetRevertSandbox() != nil || cmd.GetForkSandbox() != nil ||
			cmd.GetSyncSandboxAuth() != nil || cmd.GetSandboxProcessOp() != nil ||
			cmd.GetSandboxCodeOp() != nil {
			if !r.connCaps(c).Sandboxes {
				return nil, ErrSandboxesUnsupported
			}
		}
		r.noteRoutes(c, cmd.GetRoutes(), nil)
		if err := c.send(cmd); err != nil {
			if cmd.GetDatabaseQuery() != nil {
				return nil, errors.New("database query delivery unknown")
			}
			if cmd.GetInvokeHttp() != nil {
				return nil, errors.New("HTTP invocation delivery unknown")
			}
			if cmd.GetRunImport() != nil {
				return nil, fmt.Errorf("database import delivery: %w", ErrOutcomeUnknown)
			}
			// The stream is broken; the receive side will notice and close done.
			select {
			case <-c.done:
			case <-ctx.Done():
				return nil, fmt.Errorf("send to node %s: %w", nodeID, ctx.Err())
			case <-time.After(time.Second):
			}
			continue
		}
		select {
		case res := <-ch:
			r.noteRoutes(c, cmd.GetRoutes(), res)
			// The agent restarts a second after this answer, unless it already runs that
			// version (then only its builder was replaced). One that does not close its stream
			// first is told from a drop by this note (takeRestart).
			if u := cmd.GetUpdateAgent(); u != nil && res.GetOk() && u.GetVersion() != c.version {
				r.mu.Lock()
				r.restarting[nodeID] = r.now()
				r.mu.Unlock()
			}
			return res, nil
		case <-ctx.Done():
			if cmd.GetDatabaseQuery() != nil || cmd.GetRunImport() != nil {
				go func() {
					_ = c.send(&agentpb.PanelMessage{RequestId: NewRequestID(), Cmd: &agentpb.PanelMessage_StopStream{StopStream: &agentpb.StopStream{StreamId: cmd.RequestId}}})
				}()
			}
			return nil, fmt.Errorf("waiting for node %s: %w", nodeID, ctx.Err())
		case <-c.done:
			if cmd.GetDatabaseQuery() != nil {
				return nil, errors.New("database query disconnected; outcome unknown")
			}
			if cmd.GetInvokeHttp() != nil {
				return nil, errors.New("HTTP invocation disconnected; outcome unknown")
			}
			// The transfer is single-use and the agent stops the import with the session: a
			// retry could only fail, and the first attempt may have applied the dump.
			if cmd.GetRunImport() != nil {
				return nil, fmt.Errorf("the node disconnected during the database import: %w", ErrOutcomeUnknown)
			}
			r.log.Info("node disconnected while a command was in flight; waiting for it to reconnect",
				"node", nodeID, "request_id", cmd.RequestId)
		}
	}
}

// noteRoutes keeps what RoutesConfirmed answers. res is nil when msg is about to be sent.
func (r *Registry) noteRoutes(c *conn, msg *agentpb.ApplyRoutes, res *agentpb.CommandResult) {
	if msg == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if res == nil {
		c.routesSent = msg.GetVersion()
	} else if rr := res.GetRoutes(); res.GetOk() && (rr == nil || rr.GetConfirmed() && rr.GetVersion() == msg.GetVersion()) {
		c.routesConfirmed = msg.GetVersion()
	}
}

// RoutesConfirmed returns the version of the routes the node confirmed on its connection, and
// whether it is the last one it was sent.
func (r *Registry) RoutesConfirmed(nodeID string) (version string, current bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil {
		return "", false
	}
	return c.routesConfirmed, c.routesConfirmed != "" && c.routesConfirmed == c.routesSent
}

// waitConn returns the node's connection, waiting up to the grace period for one.
func (r *Registry) waitConn(ctx context.Context, nodeID string) (*conn, error) {
	r.mu.Lock()
	if c, ok := r.conns[nodeID]; ok {
		r.mu.Unlock()
		return c, nil
	}
	if r.grace <= 0 {
		r.mu.Unlock()
		return nil, fmt.Errorf("node %s: %w", nodeID, ErrNodeOffline)
	}
	w := make(chan struct{})
	r.waiters[nodeID] = append(r.waiters[nodeID], w)
	r.mu.Unlock()
	t := time.NewTimer(r.grace)
	defer t.Stop()
	select {
	case <-w:
		return r.waitConnNow(nodeID)
	case <-t.C:
		r.dropWaiter(nodeID, w)
		return nil, fmt.Errorf("node %s: %w", nodeID, ErrNodeOffline)
	case <-ctx.Done():
		r.dropWaiter(nodeID, w)
		return nil, fmt.Errorf("node %s: %w", nodeID, ctx.Err())
	}
}

// dropWaiter forgets a waiter that gave up: only register clears the rest, and a node that
// never comes back would collect one per Send.
func (r *Registry) dropWaiter(nodeID string, w chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ws := slices.DeleteFunc(r.waiters[nodeID], func(x chan struct{}) bool { return x == w })
	if len(ws) == 0 {
		delete(r.waiters, nodeID)
		return
	}
	r.waiters[nodeID] = ws
}

func (r *Registry) waitConnNow(nodeID string) (*conn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.conns[nodeID]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("node %s: %w", nodeID, ErrNodeOffline)
}

func (r *Registry) allConns() []*conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*conn, 0, len(r.conns))
	for _, c := range r.conns {
		out = append(out, c)
	}
	return out
}

// endpointConns are the connections of agents that accept SetPanelEndpoints.
func (r *Registry) endpointConns() []*conn {
	return slices.DeleteFunc(r.allConns(), func(c *conn) bool { return !c.epSupported })
}

// Disconnect ends the node's stream, if any.
func (r *Registry) Disconnect(nodeID string) {
	r.mu.Lock()
	c := r.conns[nodeID]
	r.mu.Unlock()
	if c != nil {
		c.cancel()
	}
}

// takeRestart reports whether the node's stream ending now is the restart an UpdateAgent
// command asked for: the node answered that command less than restartGrace ago. The note is
// used up, so a drop after the restart is a drop.
func (r *Registry) takeRestart(nodeID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.restarting[nodeID]
	delete(r.restarting, nodeID)
	return ok && r.now().Sub(at) < restartGrace
}

func (r *Registry) register(c *conn) {
	r.mu.Lock()
	r.connSeq++
	c.connID = r.connSeq
	old := r.conns[c.nodeID]
	r.conns[c.nodeID] = c
	delete(r.restarting, c.nodeID) // it is back: whatever ends this stream is not that restart
	ws := r.waiters[c.nodeID]
	delete(r.waiters, c.nodeID)
	r.mu.Unlock()
	if old != nil {
		old.cancel()
	}
	for _, w := range ws {
		close(w)
	}
}

// unregister removes c if it is still the node's current connection and reports whether it was.
func (r *Registry) unregister(c *conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conns[c.nodeID] == c {
		delete(r.conns, c.nodeID)
		return true
	}
	return false
}

func (r *Registry) deliverResult(res *agentpb.CommandResult) {
	r.mu.Lock()
	ch := r.pending[res.GetRequestId()]
	r.mu.Unlock()
	if ch == nil {
		return // late duplicate or the caller gave up
	}
	select {
	case ch <- res:
	default:
	}
}

func (r *Registry) deliverLog(nodeID string, l *agentpb.LogChunk) {
	r.mu.Lock()
	subs := make([]*subscriber, 0, len(r.streams[l.GetStreamId()]))
	for s := range r.streams[l.GetStreamId()] {
		subs = append(subs, s)
	}
	r.mu.Unlock()
	for _, s := range subs {
		select {
		case s.ch <- l:
		default:
			r.log.Warn("log subscriber is too slow; dropping a chunk", "node", nodeID, "stream", l.GetStreamId())
		}
	}
}

// recordHeartbeat stores a heartbeat received on c. A late one from a replaced stream still
// counts as the node's last known, but never as the state of the connection that replaced it.
func (r *Registry) recordHeartbeat(c *conn, hb *agentpb.Heartbeat) {
	nodeID := c.nodeID
	now := r.now()
	var sbxStats map[string]core.SandboxLiveUsage
	if rawStats := hb.GetSandboxStats(); len(rawStats) > 0 {
		// Build and cap outside r.mu.Lock() and stamp with panel time to avoid clock skew.
		n := min(len(rawStats), maxHeartbeatSandboxStats)
		sampledAt := now.UTC()
		m := make(map[string]core.SandboxLiveUsage, n)
		for _, st := range rawStats[:n] {
			if id := st.GetSandboxId(); id != "" {
				m[id] = core.SandboxLiveUsage{
					CPUMilli:   int(st.GetCpuMilli()),
					MemoryMB:   int(st.GetMemoryMb()),
					NetRxBytes: st.GetNetRxBytes(),
					NetTxBytes: st.GetNetTxBytes(),
					SampledAt:  sampledAt,
				}
			}
		}
		if len(m) > 0 {
			sbxStats = m
		}
	}
	r.mu.Lock()
	r.heartbeat[nodeID] = hb
	if r.conns[nodeID] == c {
		c.hb, c.hbAt = hb, now
		c.isolation, c.isolationErr = hb.GetIsolation(), hb.GetIsolationError()
		// A heartbeat whose agent could not list its containers says nothing about them.
		c.legacy, c.legacySeen = hb.GetLegacyResolvers(), !hb.GetLegacyResolversUnknown()
		if dp := hb.GetDataplane(); dp != nil {
			c.dataplane = dp
		}
		if c.caps.DBIngress {
			// An agent that can serve ingress and reports nothing has no listener.
			c.ingress, c.ingressAt = hb.GetDbIngress(), now
		}
		var dataPortChanged bool
		if c.caps.Sandboxes {
			c.caps.SandboxEgressIsolation = hb.GetSandboxEgressIsolation()
			c.sandboxStats = sbxStats
			if newPort := int(hb.GetSandboxDataPort()); newPort != c.caps.SandboxDataPort {
				c.caps.SandboxDataPort = newPort
				dataPortChanged = true
			}
		}
		hooks := r.hooks
		r.mu.Unlock()
		if dataPortChanged && hooks.OnSandboxDataPortChanged != nil {
			go hooks.OnSandboxDataPortChanged(nodeID)
		}
		if deltas := hb.GetSandboxUsageDeltas(); len(deltas) > 0 && hooks.OnSandboxUsageDeltas != nil {
			go hooks.OnSandboxUsageDeltas(nodeID, deltas)
		}
	} else {
		r.mu.Unlock()
	}
	at := time.Unix(hb.GetAtUnix(), 0)
	if hb.GetAtUnix() == 0 {
		at = r.now()
	}
	r.metrics.addAt(nodeID, at, r.now(), hb.GetContainers())
	r.metrics.addNode(nodeID, at, hb)
	r.metrics.addHTTP(nodeID, r.now(), hb)
	r.metrics.addEdgeLatency(nodeID, r.now(), hb.GetEdge())
	r.metrics.addEdgeTraffic(nodeID, r.now(), hb.GetEdge())
	r.metrics.addEdgeCheck(nodeID, r.now(), hb.GetEdge())
}

// ---------- metrics: heartbeats every 10 s become 1-minute points ----------

type aggKey struct {
	instance string
	minute   int64
	node     string // the reporting node: stats of one node never mix with another's
}

type agg struct {
	node     string
	cpu, mem int64
	n        int64
	rx, tx   int64
}

// SetTelemetryStore routes flushed container, node, HTTP, and edge traffic metrics
// into the physically isolated <DataDir>/telemetry/ sharded SQLite store instead of berth.db.
func (r *Registry) SetTelemetryStore(ts *telemetry.Store) {
	if r == nil || r.metrics == nil {
		return
	}
	r.metrics.mu.Lock()
	r.metrics.telemetry = ts
	r.metrics.mu.Unlock()
}

type metricsAgg struct {
	st        store.Store
	telemetry *telemetry.Store
	log       *slog.Logger
	// isControl picks the node the panel's own memory is recorded on (nil: none); panelMB
	// samples that memory at flush.
	isControl func(core.Node) bool
	panelMB   func() int

	ctlMu     sync.Mutex // guards the cached control node
	controlID string
	controlAt time.Time

	slugMu   sync.Mutex
	orgSlugs map[string]string

	mu               sync.Mutex
	aggs             map[aggKey]*agg
	nodes            map[nodeKey]*nodeAgg
	httpPrev         map[string]httpBaseline
	httpBuckets      map[httpKey]*store.HTTPMetric
	httpClosedBefore int64
	httpRates        map[string]domainRate
	edgeLatency      map[string]nodeEdgeLatency
	edgeTraffic      map[edgeTrafficAggKey]core.EdgeTrafficBucket
	edgeCheck        map[edgeCheckAggKey]map[string]int64
	usage            map[string][]usageSample
}

func newMetricsAgg(st store.Store, log *slog.Logger) *metricsAgg {
	return &metricsAgg{st: st, log: log, aggs: map[aggKey]*agg{}, nodes: map[nodeKey]*nodeAgg{}, panelMB: selfMemoryMB}
}

func (m *metricsAgg) add(nodeID string, at time.Time, cs []*agentpb.ContainerStats) {
	m.addAt(nodeID, at, at, cs)
}

// addAt is add with the panel's receive time. Minute buckets follow the agent's clock (at),
// as before; the recent-usage window follows the panel's (received), so a node whose clock is
// off neither loses its samples nor expires another node's.
func (m *metricsAgg) addAt(nodeID string, at, received time.Time, cs []*agentpb.ContainerStats) {
	minute := at.Unix() / 60
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneUsage(received)
	for _, c := range cs {
		if c.GetInstanceId() == "" {
			continue
		}
		m.addUsage(nodeID, received, c)
		k := aggKey{c.GetInstanceId(), minute, nodeID}
		a := m.aggs[k]
		if a == nil {
			a = &agg{node: nodeID}
			m.aggs[k] = a
		}
		a.cpu += int64(c.GetCpuMilli())
		a.mem += int64(c.GetMemoryMb())
		a.n++
		// Network counters are cumulative; keep the latest.
		a.rx = max(a.rx, c.GetNetRxBytes())
		a.tx = max(a.tx, c.GetNetTxBytes())
	}
}

// flush writes every bucket older than the current minute. Instances that are not live any more
// (or never were) are dropped: a metric point needs the org it belongs to.
func (m *metricsAgg) telemetryStore() *telemetry.Store {
	m.mu.Lock()
	ts := m.telemetry
	m.mu.Unlock()
	return ts
}

func (m *metricsAgg) orgSlug(ctx context.Context, orgID string) (string, error) {
	if orgID == "" {
		return "", core.ErrNotFound
	}
	m.slugMu.Lock()
	if s, ok := m.orgSlugs[orgID]; ok {
		m.slugMu.Unlock()
		return s, nil
	}
	m.slugMu.Unlock()

	o, err := m.st.Org(orgID).Get(ctx)
	if err != nil {
		return "", err
	}
	if o == nil || telemetry.ValidateOrgSlug(o.Slug) != nil {
		return "", core.ErrNotFound
	}
	m.slugMu.Lock()
	if m.orgSlugs == nil {
		m.orgSlugs = map[string]string{}
	}
	m.orgSlugs[orgID] = o.Slug
	m.slugMu.Unlock()
	return o.Slug, nil
}

func (m *metricsAgg) flush(ctx context.Context, now time.Time, all bool) error {
	cur := now.Unix() / 60
	m.mu.Lock()
	ready := map[aggKey]*agg{}
	for k, a := range m.aggs {
		if all || k.minute < cur {
			ready[k] = a
			delete(m.aggs, k)
		}
	}
	readyNodes := map[nodeKey]*nodeAgg{}
	for k, a := range m.nodes {
		if all || k.minute < cur {
			readyNodes[k] = a
			delete(m.nodes, k)
		}
	}
	m.mu.Unlock()
	nodeErr := errors.Join(m.flushNodes(ctx, now, readyNodes), m.flushHTTP(ctx, now, all), m.flushEdgeTraffic(ctx), m.flushEdgeCheck(ctx))
	if len(ready) == 0 {
		return nodeErr
	}
	insts, err := m.st.System().AllLiveInstances(ctx)
	if err != nil {
		return fmt.Errorf("metrics: load instances: %w", err)
	}
	byID := map[string]core.Instance{}
	for _, i := range insts {
		byID[i.ID] = i
	}
	ts := m.telemetryStore()
	if ts != nil {
		byOrg := map[string][]telemetry.ServiceMetricSample{}
		for k, a := range ready {
			i, ok := byID[k.instance]
			if !ok || i.NodeID != a.node {
				continue
			}
			byOrg[i.OrgID] = append(byOrg[i.OrgID], telemetry.ServiceMetricSample{
				InstanceID: k.instance, ServiceID: i.ServiceID, EnvironmentID: i.EnvironmentID,
				NodeID: a.node, At: time.Unix(k.minute*60, 0).UTC(),
				CPUMilli: int(a.cpu / a.n), MemoryMB: int(a.mem / a.n), NetRxBytes: a.rx, NetTxBytes: a.tx,
			})
		}
		var errs []error
		if nodeErr != nil {
			errs = append(errs, nodeErr)
		}
		for orgID, samples := range byOrg {
			slug, oerr := m.orgSlug(ctx, orgID)
			if oerr != nil {
				if !errors.Is(oerr, core.ErrNotFound) {
					errs = append(errs, oerr)
				}
				continue
			}
			if err := ts.PutServiceMetrics(ctx, orgID, slug, samples); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	var pts []store.MetricPoint
	for k, a := range ready {
		i, ok := byID[k.instance]
		// A node reports only its own containers; stats for an instance placed elsewhere are
		// dropped, so one node cannot write another tenant's metrics.
		if !ok || i.NodeID != a.node {
			continue
		}
		o := i.OrgID
		pts = append(pts, store.MetricPoint{
			OrgID: o, InstanceID: k.instance, NodeID: a.node, At: time.Unix(k.minute*60, 0).UTC(),
			CPUMilli: int(a.cpu / a.n), MemoryMB: int(a.mem / a.n), NetRxBytes: a.rx, NetTxBytes: a.tx,
		})
	}
	if len(pts) == 0 {
		return nodeErr
	}
	return errors.Join(nodeErr, m.st.System().PutMetrics(ctx, pts))
}

// GeoStatus cannot inherit a ready report from a previous process or connection.
func (r *Registry) GeoStatus(nodeID string) ([]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.conns[nodeID]
	if c == nil || !c.caps.GeoRouting || len(c.geoStatus) == 0 {
		return nil, false
	}
	return append([]byte(nil), c.geoStatus...), true
}
func (r *Registry) recordGeoStatus(c *conn, hb *agentpb.Heartbeat) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conns[c.nodeID] != c {
		return
	}
	c.geoStatus = nil
	if hb.GetEdge().GetRunning() && len(hb.GetGeoStatusJson()) < 4096 {
		c.geoStatus = append([]byte(nil), hb.GetGeoStatusJson()...)
	}
}

// PanelHeadscale reports whether the node's agent can manage the mesh's Headscale (meshadmin).
func (r *Registry) PanelHeadscale(nodeID string) bool {
	for _, c := range r.allConns() {
		if c.nodeID == nodeID {
			return c.headscale
		}
	}
	return false
}

// PanelMoveIn reports whether the node's agent can take the panel (panelmove).
func (r *Registry) PanelMoveIn(nodeID string) bool {
	for _, c := range r.allConns() {
		if c.nodeID == nodeID {
			return c.moveIn
		}
	}
	return false
}

func hasUDPExternalPort(ports []*agentpb.ExternalPort) bool {
	for _, p := range ports {
		if strings.EqualFold(p.GetProtocol(), "udp") {
			return true
		}
	}
	return false
}

// SupportsWAFAPIRoutes reports whether the node understands API routes, exact exclusion paths and
// gateway keys.
func (r *Registry) SupportsWAFAPIRoutes(nodeID string) bool {
	return r.Capabilities(nodeID).WAFAPIRoutes
}

// SupportsWAFScanGroups reports whether the node counts the clients other nodes saw.
func (r *Registry) SupportsWAFScanGroups(nodeID string) bool {
	return r.Capabilities(nodeID).WAFScanGroups
}
