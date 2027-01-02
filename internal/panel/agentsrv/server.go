package agentsrv

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/tcpstat"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Config configures the agent gRPC server.
type Config struct {
	// DataDir is the panel data dir; the CA lives in <DataDir>/ca.
	DataDir string
	// Epoch is this panel's epoch (0: none, as before epochs). OnSuperseded is called once, when
	// a node proves it follows a panel with a higher one: this panel was replaced (epoch.go).
	Epoch        uint64
	OnSuperseded func(newer uint64)
	// ServerNames are the SANs (DNS names or IPs) of the gRPC listener certificate. They must
	// include the host part of AdvertiseAddr.
	ServerNames []string
	// PanelURL is the panel's public base URL, used in the install command (serves /install.sh).
	PanelURL string
	// PanelURLFunc, when set, is read instead of PanelURL for every install command
	// (panelurl.Provider.URL), so join commands follow a switch to the panel domain. A value
	// that is not shell-safe or not http(s) falls back to PanelURL.
	PanelURLFunc func() string
	// AdvertiseAddr is host:port agents dial (the gRPC listener as seen from nodes).
	AdvertiseAddr string
	// HeartbeatTimeout marks a node offline when nothing arrives for this long (default 30 s).
	HeartbeatTimeout time.Duration
	// ReconnectGrace is how long an in-flight command waits for a dropped agent to come back
	// (default 15 s).
	ReconnectGrace time.Duration
	// JoinTokenTTL is the lifetime of join tokens (default 24 h).
	JoinTokenTTL time.Duration
	// IsControlNode reports whether a node runs on the panel host; the panel's own memory is
	// recorded on that node. Nil: the panel's memory is not recorded.
	IsControlNode func(core.Node) bool
	Logger        *slog.Logger
}

// Server implements EnrollService, AgentService and core.NodeAdmin.
type Server struct {
	agentpb.UnimplementedEnrollServiceServer
	agentpb.UnimplementedAgentServiceServer

	cfg  Config
	tcp  *tcpstat.Tracker // kernel view of the agents' TCP connections, for drop diagnostics
	st   store.Store
	ca   *CA
	reg  *Registry
	log  *slog.Logger
	cert atomic.Pointer[tls.Certificate] // replaced when the endpoint list adds hosts
	sans []string                        // from the config; endpoint hosts are added to them
	// ingressHosts are the endpoint hosts served through the ingress (IngressHosts), set with cert.
	ingressHosts atomic.Pointer[[]string]
	now          func() time.Time

	epMu sync.Mutex // serializes SetAgentEndpoints and the mesh control refresh
	// The control plane's own mesh address (docs/CONTROL-PLANE-OVER-MESH.md): meshSrc reads
	// it from the mesh manager (nil: no mesh), meshAddr is the stored one the certificate covers.
	meshSrc  func() string
	meshAddr string

	removedMu sync.Mutex
	removed   map[string]bool

	// gone: node id -> its last disconnect, for the "node connected" record that ends an
	// outage (how long it was away and why it left). Lost on restart.
	goneMu sync.Mutex
	gone   map[string]goneRecord

	// lifeMus (node id -> *sync.Mutex) orders a stream's registration against the teardown of
	// the same node's previous one; other nodes connect and disconnect in parallel.
	lifeMus sync.Map

	// epoch is this panel's signed epoch (nil: none configured). superseded is set once a node
	// proved a newer panel exists: this one adopts no node from then on (epoch.go).
	epoch      *agentpb.PanelEpoch
	superseded atomic.Bool
	// stopping: Serve's context ended; the streams that end after it are closed by this panel.
	stopping atomic.Bool

	volumeMu             sync.Mutex
	volumes              map[string]*volumeTransfer
	volumeReauth         time.Duration // volumeReauthInterval; 0 re-verifies every chunk (tests)
	volumeStall          time.Duration // 0: volumeStallLimit (tests shorten it)
	importMu             sync.Mutex
	imports              map[string]*importOffer // database dumps offered to FetchImport
	staticMu             sync.Mutex
	staticUploads        map[string]*staticUploadOffer
	staticFetches        map[string]*staticFetchOffer
	staticBundleResolver StaticBundleResolver
	artifactKV           ArtifactKV
	rawIngestMu          sync.Mutex
	rawIngester          RawParquetIngester
	edgeIngestCfgFn      func(context.Context) *agentpb.SetEdgeIngestConfig
	onNodeEnrolled       func(ctx context.Context, machineID, nodeID string)
}

// SetOnNodeEnrolled registers a callback fired when a cloud-provisioned node enrolls.
func (s *Server) SetOnNodeEnrolled(fn func(ctx context.Context, machineID, nodeID string)) {
	s.onNodeEnrolled = fn
}

// PanelURL returns the effective public HTTPS panel URL (machines.PanelEndpoints).
func (s *Server) PanelURL() string {
	if s.cfg.PanelURLFunc != nil {
		if u := strings.TrimRight(s.cfg.PanelURLFunc(), "/"); validInstallURL(u) {
			return u
		}
	}
	return strings.TrimRight(s.cfg.PanelURL, "/")
}

// GRPCAddr returns the advertised gRPC endpoint (machines.PanelEndpoints).
func (s *Server) GRPCAddr() string { return s.cfg.AdvertiseAddr }

// CAFingerprint returns the panel CA SHA-256 fingerprint (machines.PanelEndpoints).
func (s *Server) CAFingerprint() string { return s.Fingerprint() }

var _ core.NodeAdmin = (*Server)(nil)

// shellSafe guards values pasted into the install command shown to admins.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9._:/\[\]-]+$`)

// NewServer loads or creates the CA and the listener certificate.
func NewServer(cfg Config, st store.Store) (*Server, error) {
	if cfg.HeartbeatTimeout == 0 {
		cfg.HeartbeatTimeout = 30 * time.Second
	}
	if cfg.ReconnectGrace == 0 {
		cfg.ReconnectGrace = 15 * time.Second
	}
	if cfg.JoinTokenTTL == 0 {
		cfg.JoinTokenTTL = 24 * time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.DataDir == "" {
		return nil, errors.New("agentsrv: DataDir is required")
	}
	for _, v := range []string{cfg.PanelURL, cfg.AdvertiseAddr} {
		if v != "" && !shellSafe.MatchString(v) {
			return nil, fmt.Errorf("agentsrv: %q contains characters not allowed in the install command", v)
		}
	}
	if cfg.PanelURL != "" {
		if u, err := url.Parse(cfg.PanelURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("agentsrv: PanelURL %q must be an http(s) URL", cfg.PanelURL)
		}
	}
	sans := slices.Clone(cfg.ServerNames)
	if host, _, err := net.SplitHostPort(cfg.AdvertiseAddr); err == nil && host != "" {
		sans = append(sans, host)
	}
	if len(sans) == 0 {
		sans = []string{"127.0.0.1", "localhost"}
	}
	ca, err := LoadOrCreateCA(filepath.Join(cfg.DataDir, "ca"))
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, st: st, ca: ca, log: cfg.Logger, tcp: tcpstat.NewTracker(cfg.Logger, tcpstat.Options{}), sans: sans, now: time.Now, removed: map[string]bool{}, volumeReauth: volumeReauthInterval}
	if cfg.Epoch > 0 {
		if s.epoch, err = ca.SignEpoch(cfg.Epoch); err != nil {
			return nil, fmt.Errorf("sign the panel epoch: %w", err)
		}
	}
	eps, err := s.AgentEndpoints(context.Background())
	if err != nil {
		return nil, err
	}
	if s.meshAddr, err = s.storedMeshControl(context.Background()); err != nil {
		return nil, err
	}
	if err := s.reissueCert(eps); err != nil {
		return nil, err
	}
	s.reg = newRegistry(st, cfg.Logger, cfg.ReconnectGrace)
	s.reg.metrics.isControl = cfg.IsControlNode
	return s, nil
}

// CA returns the panel CA.
func (s *Server) CA() *CA { return s.ca }

// Fingerprint is the CA fingerprint agents pin (--ca-sha256).
func (s *Server) Fingerprint() string { return s.ca.Fingerprint() }

// Registry returns the connection registry (command sending, log streams, node usage).
func (s *Server) Registry() *Registry { return s.reg }

// SetHooks installs orchestrator callbacks. Call before Serve.
func (s *Server) SetHooks(h Hooks) { s.reg.setHooks(h) }

// SetMeshControlAddr installs the source of the control plane's mesh address (host:port of
// this gRPC listener on the panel host's own tailnet IP; "" until the mesh manager knows it).
// Nil: no mesh, a stored address is cleared. Call before Serve.
func (s *Server) SetMeshControlAddr(f func() string) {
	s.epMu.Lock()
	s.meshSrc = f
	s.epMu.Unlock()
}

// Excluded reports whether a node is being removed (for the scheduler).
func (s *Server) Excluded(nodeID string) bool {
	s.removedMu.Lock()
	defer s.removedMu.Unlock()
	return s.removed[nodeID]
}

// TLSConfig is the listener config: client certificates are optional at the TLS layer (Enroll
// has none) and enforced per RPC on AgentService.
func (s *Server) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: s.getCertificate,
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      s.ca.Pool(),
	}
}

// GRPCServer returns a gRPC server with TLS credentials and both services registered.
func (s *Server) GRPCServer(opts ...grpc.ServerOption) *grpc.Server {
	opts = append([]grpc.ServerOption{
		// Keyed by the remote address, which is what peerAddr reports for the stream.
		grpc.Creds(s.tcp.Credentials(credentials.NewTLS(s.TLSConfig()), func(c net.Conn) string { return c.RemoteAddr().String() })),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
		grpc.MaxRecvMsgSize(16 << 20),
	}, opts...)
	g := grpc.NewServer(opts...)
	agentpb.RegisterEnrollServiceServer(g, s)
	agentpb.RegisterAgentServiceServer(g, s)
	return g
}

// Serve runs the gRPC server on lis and the metrics flusher until ctx ends.
func (s *Server) Serve(ctx context.Context, lis net.Listener) error {
	s.MarkAllOffline(ctx)
	g := s.GRPCServer()
	go s.Run(ctx)
	go s.tcp.Run(ctx)
	go func() {
		<-ctx.Done()
		s.stopping.Store(true) // the streams that end from here on end because the panel does
		stopped := make(chan struct{})
		go func() { g.GracefulStop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			g.Stop()
		}
	}()
	err := g.Serve(lis)
	if errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return err
}

// MarkAllOffline resets nodes a previous panel process left "online": no agent is connected to
// this process yet. Serve calls it before accepting connections.
func (s *Server) MarkAllOffline(ctx context.Context) {
	nodes, err := s.st.System().ListNodes(ctx)
	if err != nil {
		s.log.Warn("reset node status", "err", err)
		return
	}
	for _, n := range nodes {
		if n.Status == core.NodeOnline && !s.reg.Connected(n.ID) {
			_ = s.st.System().SetNodeStatus(ctx, n.ID, core.NodeOffline, n.LastSeen)
		}
	}
}

// Run flushes 1-minute metric points until ctx ends. Serve starts it; call it yourself only when
// you run the grpc.Server from GRPCServer on your own.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	// Pruning has its own goroutine so that a long backlog does not delay the flushes.
	pruned := make(chan struct{})
	go func() {
		defer close(pruned)
		s.pruneLoop(ctx, pruneDelay, pruneEvery)
	}()
	defer func() { <-pruned }()
	s.RefreshMeshControl(ctx)
	for {
		select {
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.reg.metrics.flush(fctx, s.now(), true)
			cancel()
			return
		case <-t.C:
			if err := s.reg.metrics.flush(ctx, s.now(), false); err != nil {
				s.log.Warn("flush metrics", "err", err)
			}
			s.RefreshMeshControl(ctx)
		}
	}
}

const (
	// The first prune runs soon after start: waiting a whole period means a panel that is
	// restarted more often than that never prunes.
	pruneDelay = time.Minute
	pruneEvery = time.Hour
)

// pruneLoop deletes expired metrics after first and then every period, until ctx ends.
func (s *Server) pruneLoop(ctx context.Context, first, period time.Duration) {
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.st.System().PruneMetrics(ctx, s.now().Add(-7*24*time.Hour)); err != nil && ctx.Err() == nil {
			s.log.Warn("prune metrics", "err", err)
		}
		if err := s.st.System().PruneEdgeTraffic(ctx, s.now().Add(-core.EdgeTrafficRetention)); err != nil && ctx.Err() == nil {
			s.log.Warn("prune edge traffic", "err", err)
		}
		if err := s.st.System().PruneBrowserCheckCounts(ctx, s.now().Add(-store.BrowserCheckRetention)); err != nil && ctx.Err() == nil {
			s.log.Warn("prune browser check counts", "err", err)
		}
		t.Reset(period)
	}
}

// ---------- EnrollService ----------

// HashToken is how join tokens are stored.
func HashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

func (s *Server) Enroll(ctx context.Context, req *agentpb.EnrollRequest) (*agentpb.EnrollResponse, error) {
	if req.GetJoinToken() == "" || len(req.GetCsrDer()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "join token and CSR are required")
	}
	// Validate the CSR before burning the token.
	if csr, err := x509.ParseCertificateRequest(req.GetCsrDer()); err != nil || csr.CheckSignature() != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid CSR")
	}
	tok, err := s.st.System().UseJoinToken(ctx, HashToken(req.GetJoinToken()), s.now())
	if err != nil {
		s.log.Warn("enrollment rejected", "reason", err)
		return nil, status.Error(codes.PermissionDenied, "join token is invalid, expired or already used")
	}
	id := NewID("node_")
	cert, err := s.ca.SignNode(req.GetCsrDer(), id)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	name := strings.TrimSpace(req.GetHostname())
	if name == "" || len(name) > 128 {
		name = id
	}
	now := s.now()
	worker := true
	if tok.Worker != nil {
		worker = *tok.Worker
	}
	if tok.DedicatedCI {
		worker = false
	}
	n := &core.Node{
		ID: id, Name: name, Status: core.NodePending,
		Ingress: tok.Ingress && !tok.DedicatedCI, Worker: worker, Builder: tok.Builder,
		Runner: tok.Runner, DedicatedCI: tok.DedicatedCI, Ephemeral: tok.Ephemeral,
		MachineID: tok.MachineID, CostTier: tok.CostTier,
		CertSerial: SerialString(cert), LastSeen: now, CreatedAt: now,
	}
	if err := s.st.System().UpsertNode(ctx, n); err != nil {
		return nil, status.Error(codes.Internal, "could not save node")
	}
	if tok.Region != "" {
		_ = s.st.System().SetNodeRegion(ctx, id, tok.Region)
	}
	if tok.MachineID != "" && s.onNodeEnrolled != nil {
		s.onNodeEnrolled(ctx, tok.MachineID, id)
	}
	s.log.Info("node enrolled", "node", id, "name", name, "ingress", n.Ingress, "ephemeral", n.Ephemeral, "machine", n.MachineID)
	return &agentpb.EnrollResponse{NodeId: id, CertDer: cert.Raw, CaDer: s.ca.Cert().Raw, Ingress: n.Ingress}, nil
}

// ---------- AgentService ----------

// authNode checks the mTLS client certificate: it must chain to the panel CA (done by TLS),
// carry CN=node:<id> of a known node and be one of the node's current serials.
func (s *Server) authNode(ctx context.Context) (*core.Node, *x509.Certificate, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, nil, status.Error(codes.Unauthenticated, "no peer")
	}
	ti, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(ti.State.VerifiedChains) == 0 || len(ti.State.VerifiedChains[0]) == 0 {
		return nil, nil, status.Error(codes.Unauthenticated, "client certificate required")
	}
	leaf := ti.State.VerifiedChains[0][0]
	cn := leaf.Subject.CommonName
	if !strings.HasPrefix(cn, nodeCNPrefix) {
		return nil, nil, status.Error(codes.PermissionDenied, "certificate is not a node certificate")
	}
	id := strings.TrimPrefix(cn, nodeCNPrefix)
	if s.Excluded(id) {
		return nil, nil, status.Error(codes.PermissionDenied, "node was removed")
	}
	n, err := s.st.System().Node(ctx, id)
	if err != nil {
		return nil, nil, status.Error(codes.PermissionDenied, "unknown node")
	}
	if !slices.Contains(serials(n.CertSerial), SerialString(leaf)) {
		return nil, nil, status.Error(codes.PermissionDenied, "certificate was revoked")
	}
	return n, leaf, nil
}

// peerAddr is the stream's remote address as the transport saw it ("" without a peer).
func peerAddr(ctx context.Context) string {
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		return p.Addr.String()
	}
	return ""
}

// CertSerial holds the current serial and, after a renewal, the previous one, so an agent that
// lost the Renew response can still connect with its old certificate until it expires.
func serials(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

func (s *Server) Renew(ctx context.Context, req *agentpb.RenewRequest) (*agentpb.RenewResponse, error) {
	n, leaf, err := s.authNode(ctx)
	if err != nil {
		return nil, err
	}
	cert, err := s.ca.SignNode(req.GetCsrDer(), n.ID)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	prev := n.CertSerial
	n.CertSerial = SerialString(cert) + "," + SerialString(leaf)
	// CAS on the serial: a node removed (row deleted, serial revoked) while this call was in
	// flight must not come back with a fresh certificate.
	if err := s.st.System().UpdateNodeIfSerial(ctx, n, prev); err != nil {
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrConflict) {
			return nil, status.Error(codes.PermissionDenied, "node was removed or its certificate changed")
		}
		return nil, status.Error(codes.Internal, "could not save node")
	}
	return &agentpb.RenewResponse{CertDer: cert.Raw}, nil
}

func (s *Server) Connect(stream agentpb.AgentService_ConnectServer) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	n, _, err := s.authNode(ctx)
	if err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "the first message must be Hello")
	}
	if hello.GetNodeId() != "" && hello.GetNodeId() != n.ID {
		return status.Error(codes.PermissionDenied, "Hello node id does not match the certificate")
	}
	// Before anything of the node is saved or sent to it: a node that followed a newer panel
	// proves this one was replaced. Adopting it would give two panels the same nodes.
	if seen := hello.GetPanelEpoch(); s.epoch != nil && seen.GetEpoch() > s.epoch.GetEpoch() && VerifyEpoch(s.ca.Cert(), seen) {
		if s.superseded.CompareAndSwap(false, true) {
			s.log.Error("a node follows a newer panel: this panel was replaced and stops adopting nodes", "node", n.ID, "epoch", s.epoch.GetEpoch(), "newer", seen.GetEpoch())
			if s.cfg.OnSuperseded != nil {
				go s.cfg.OnSuperseded(seen.GetEpoch())
			}
		}
	}
	if s.superseded.Load() {
		return status.Error(codes.FailedPrecondition, "this panel was replaced by a newer one and no longer accepts nodes")
	}
	now := s.now()
	n.Status = core.NodeOnline
	n.LastSeen = now
	n.Version = hello.GetVersion()
	n.ShortEnvironmentDNS = hello.GetShortEnvironmentDns()
	n.ShortServiceDNS = hello.GetShortServiceDns()
	n.Runsc = hello.GetRunsc()
	n.BackendIP = hello.GetBackendIp()
	n.PublicIP = hello.GetPublicIp()
	if a := hello.GetArch(); a != "" {
		n.Arch = a
	}
	n.ContainerEngine, n.EngineVersion = helloEngine(hello)
	n.TailscaleVersion = tailscaleVersion(hello.GetTailscaleVersion())
	// Keep the last successful hardware report if Docker info is temporarily unavailable.
	// Heartbeats update LastSeen, never this hardware timestamp.
	if hello.GetCpuMilli() > 0 && hello.GetMemoryMb() > 0 {
		n.CPUMilli = int(hello.GetCpuMilli())
		n.MemoryMB = int(hello.GetMemoryMb())
		n.CapacityReportedAt = now
	}
	n.MeshRelayed = hello.GetMeshRelayed()
	n.ExternalAllowlist, n.ExternalAllowlistError, n.ExternalPorts = hello.GetExternalAllowlist(), hello.GetExternalAllowlistError(), int(hello.GetExternalPorts())
	n.EdgeProxy, n.EdgePort = hello.GetEdge().GetRunning(), int(hello.GetEdge().GetPort())
	n.Warnings = append(NodeWarnings(n.MeshRelayed, n.Runsc, hello.GetIsolation(), hello.GetIsolationError()),
		ExternalWarnings(n.ExternalAllowlist, n.ExternalAllowlistError, n.ExternalPorts)...)
	n.Warnings = append(n.Warnings, EdgeWarnings(n.Ingress, hello.GetEdge())...)
	n.Warnings = append(n.Warnings, DataplaneWarnings(hello.GetDataplane())...)
	n.Warnings = append(n.Warnings, EngineWarnings(n.ContainerEngine, n.EngineVersion)...)
	// The node's lifeMu: the previous stream's teardown either finished (offline row,
	// OnDisconnect) before this stream's row and registration, or finds itself replaced and does
	// neither.
	life := s.lifeMu(n.ID)
	life.Lock()
	if err := s.st.System().UpdateNodeIfSerial(ctx, n, n.CertSerial); err != nil {
		life.Unlock()
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrConflict) {
			return status.Error(codes.PermissionDenied, "node was removed or its certificate changed")
		}
		return status.Error(codes.Internal, "could not save node")
	}

	c := &conn{nodeID: n.ID, version: hello.GetVersion(), stream: stream, done: make(chan struct{}), cancel: cancel,
		epSupported: hello.GetPanelEndpointsSupported(), endpoints: hello.GetPanelEndpoints(), retired: hello.GetPanelEndpointsRetired(), epochSupported: hello.GetPanelEpochSupported(), moveIn: hello.GetPanelMoveIn(), headscale: hello.GetPanelHeadscale(),
		meshSupported: hello.GetMeshControlSupported(), meshControl: hello.GetMeshControlAddr(),
		remoteAddr: peerAddr(ctx), dialAddr: hello.GetControlDialAddr(), switchErr: hello.GetControlSwitchError(),
		previewBuildIsolation: hello.GetPreviewBuildIsolation(),
		isolation:             hello.GetIsolation(),
		isolationErr:          hello.GetIsolationError(),
		caps: Capabilities{IngressUpgrade: hello.GetIngressUpgrade(), EdgeLogHistory: hello.GetEdgeLogHistory(), EdgeLogs: hello.GetEdgeLogs(), GeoRouting: hello.GetGeoRouting(), GeoCity: hello.GetGeoCity(), Moe: hello.GetMoe(), WAF: hello.GetWaf(), WAFRules: hello.GetWafRules(), WAFRateLimit: hello.GetWafRateLimit(), OTel: hello.GetOtel(), EdgeStorage: hello.GetEdgeStorage(), EdgePow: hello.GetEdgePow(), EdgeCheckV2: hello.GetEdgeCheckV2(), AttackDetection: hello.GetAttackDetection(), WAFIPBlocks: hello.GetWafIpBlocks(), WAFScanGroups: hello.GetWafScanGroups(), WAFAPIRoutes: hello.GetWafApiRoutes(), FeatureFlags: hello.GetFeatureFlags(), StaticEdge: hello.GetStaticEdge(), StaticWaiting: hello.GetStaticWaiting(), StaticBuild: hello.GetStaticBuild(), S3Gateway: hello.GetS3Gateway(), S3Keys: hello.GetS3Keys(), PanelRelay: hello.GetPanelRelay(), ListenerHandover: hello.GetListenerHandover(),
			VolumeTransfer: hello.GetVolumeTransfer(), ContainerFiles: hello.GetContainerFiles(), ExtraPorts: hello.GetExtraPorts(),
			ContainerHealthcheck:  hello.GetContainerHealthcheck(),
			ServiceConfig:         hello.GetServiceConfig(),
			JobServiceConfig:      hello.GetJobServiceConfig(),
			SharedVolumes:         hello.GetSharedVolumes(),
			InstanceDiagnostics:   hello.GetInstanceDiagnostics(),
			RuntimeHealthRecovery: hello.GetRuntimeHealthRecovery(), ContainerRecovery: hello.GetContainerRecovery(),
			InstanceProxies: hello.GetInstanceProxies(), DuckDBWriterCheck: hello.GetDuckdbWriterCheck(),
			DBForwarder: hello.GetDbForwarder(), DBForwarderExternalTLS: hello.GetDbForwarderExternalTls(),
			DBForwarderOffReason: hello.GetDbForwarderOffReason(), DatabaseImport: hello.GetDatabaseImport(), DBIngress: hello.GetDbIngress(),
			DatabasePitr: hello.GetDatabasePitr(), DBReadRoutes: hello.GetDbReadRoutes(), DBWriteRoute: hello.GetDbWriteRoute(), DBSelect: hello.GetDbSelect(), RegionalCells: hello.GetRegionalCells(),
			PublicUDP: hello.GetPublicUdp(), PublicTCPForwarder: hello.GetPublicTcpForwarder(), PublicTCPProxyProtocol: hello.GetPublicTcpProxyProtocol(),
			Sandboxes: hello.GetSandboxes(), SandboxEgressIsolation: hello.GetSandboxEgressIsolation(), Runsc: hello.GetRunsc(),
			SandboxCheckpoint: hello.GetSandboxCheckpoint(), SandboxStartup: hello.GetSandboxStartup(), CPUSignature: hello.GetCpuSignature(), SandboxDataPort: int(hello.GetSandboxDataPort()),
			EphemeralRunner: hello.GetEphemeralRunner(), DedicatedCIRunner: hello.GetDedicatedCiRunner()},
		dataplane: hello.GetDataplane(),
		otelSem:   make(chan struct{}, 4)}
	s.reg.register(c)
	life.Unlock()
	// The adoption signal an agent's takeover waits for. It carries a request id so an older
	// agent answers "unknown command" (dropped here) instead of logging a warning.
	go func() {
		_ = c.send(&agentpb.PanelMessage{RequestId: NewRequestID(), Cmd: &agentpb.PanelMessage_HelloAck{HelloAck: &agentpb.HelloAck{
			RemoteAddr: c.remoteAddr, Path: ControlPathOf(c.remoteAddr), PanelEpoch: s.epoch}}})
	}()
	go s.pushEndpoints(c)
	if n.Ingress {
		go s.pushEdgeIngestConfig(c)
	}
	connAttrs := []any{"node", n.ID, "version", n.Version, "ingress", n.Ingress,
		"remote", c.remoteAddr, "path", ControlPathOf(c.remoteAddr), "dialed", c.dialAddr}
	s.recordReturn(ctx, n.ID, now)
	if g, ok := s.takeGone(n.ID); ok {
		connAttrs = append(connAttrs, "away", now.Sub(g.at).Round(time.Second), "left_because", g.reason, "left_via", g.path)
		if hello.GetControlSwitchError() != "" {
			connAttrs = append(connAttrs, "agent_switch_error", hello.GetControlSwitchError())
		}
	}
	s.log.Info("node connected", connAttrs...)
	hooks := s.reg.getHooks()
	if hooks.OnHello != nil {
		node := *n
		go hooks.OnHello(ctx, node, hello)
	}

	var lastMu sync.Mutex
	last := now
	ms := &meshSeen{ip: n.BackendIP, relayed: n.MeshRelayed, iso: hello.GetIsolation(), isoErr: hello.GetIsolationError(), pub: n.PublicIP,
		ext: n.ExternalAllowlist, extErr: n.ExternalAllowlistError, extPorts: n.ExternalPorts,
		edge: hello.GetEdge(), dpDown: hello.GetDataplane() != nil && !hello.GetDataplane().GetUp(), dpErr: hello.GetDataplane().GetError(),
		tailscale: n.TailscaleVersion}
	recvErr := make(chan error, 1)
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			lastMu.Lock()
			last = s.now()
			lastMu.Unlock()
			if hb := m.GetHeartbeat(); hb != nil {
				s.reg.recordGeoStatus(c, hb)
				s.reg.recordControl(c, hb)
			}
			s.handle(ctx, c, m, hooks, ms)
		}
	}()

	tick := time.NewTicker(min(5*time.Second, s.cfg.HeartbeatTimeout/3))
	defer tick.Stop()
	var result error
	clean := false
loop:
	for {
		select {
		case <-ctx.Done():
			result, clean = s.streamEnd(c, stream.Context(), recvErr)
			break loop
		case err := <-recvErr:
			result, clean = s.recvEnd(n.ID, err)
			break loop
		case <-tick.C:
			lastMu.Lock()
			idle := s.now().Sub(last)
			lastMu.Unlock()
			if idle > s.cfg.HeartbeatTimeout {
				s.log.Warn("node missed heartbeats; disconnecting", "node", n.ID, "idle", idle.Round(time.Second))
				result = status.Error(codes.DeadlineExceeded, "missed heartbeats")
				break loop
			}
		}
	}
	cancel()
	// Under the node's lifeMu, and OnDisconnect before it is released: a stream of the same node
	// that registers next must not have its online row overwritten, or its OnHello undone, by
	// this teardown landing late (the node would stay "gone" to the hooks while it is connected).
	life.Lock()
	current := s.reg.unregister(c)
	close(c.done)
	if current {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := s.st.System().SetNodeStatus(sctx, n.ID, core.NodeOffline, s.now()); err != nil {
			s.log.Warn("mark node offline", "node", n.ID, "err", err)
		}
		scancel()
		if hooks.OnDisconnect != nil {
			hooks.OnDisconnect(n.ID)
		}
		lastMu.Lock()
		quiet := s.now().Sub(last)
		lastMu.Unlock()
		reason := disconnectReason(result)
		s.putGone(n.ID, goneRecord{at: s.now(), reason: reason, path: ControlPathOf(c.remoteAddr)})
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.recordDisconnect(rctx, n.ID, reason, ControlPathOf(c.remoteAddr), clean)
		rcancel()
		// The fields say whether the stream died quietly (the network: last message long ago, a
		// transport error) or was closed (the agent restarting, the panel stopping).
		attrs := append([]any{"node", n.ID, "reason", reason, "lasted", s.now().Sub(now).Round(time.Second),
			"last_message", quiet.Round(time.Second), "remote", c.remoteAddr, "path", ControlPathOf(c.remoteAddr), "dialed", s.reg.dialed(c)},
			s.tcp.Attrs(c.remoteAddr)...)
		s.log.Log(ctx, disconnectLevel(clean), "node disconnected", attrs...)
	} else {
		s.log.Info("node stream replaced", "node", n.ID, "remote", c.remoteAddr, "path", ControlPathOf(c.remoteAddr), "reason", disconnectReason(result))
	}
	life.Unlock()
	// An agent that closed its side gets an orderly end back: it is waiting for it.
	if errors.Is(result, io.EOF) || errors.Is(result, context.Canceled) {
		return nil
	}
	return result
}

// meshSeen is the node's mesh and isolation state as last stored, per connection (P1).
type meshSeen struct {
	ip      string
	relayed bool
	iso     bool
	isoErr  string
	// database external access allowlists
	ext      bool
	extErr   string
	extPorts int
	// public IP (empty heartbeats, e.g. older agents, never clear it)
	pub string
	// edge proxy (ingress nodes); nil: never reported (older agent)
	edge *agentpb.EdgeStatus
	// the forwarder's dataplane: whether it is down and why (nil heartbeats keep the last)
	dpDown bool
	dpErr  string
	// Tailscale version; an older agent sends none in Hello and heartbeats alike
	tailscale string
}

// Node warnings, shown with the node (GET /nodes). Each names the fix.
const (
	WarnRelayed     = "Mesh traffic is relayed through DERP (direct UDP between nodes is blocked): it works, with extra latency through the control node. Open UDP 41641 between nodes."
	WarnNoRunsc     = "gVisor (runsc) is not installed: user containers run with the default runc runtime."
	WarnNoIsolation = "Container network isolation is not enforced: containers on this node can reach mesh and host addresses."
	WarnNoExternal  = "Database external access IP allowlists are not enforced: the databases published on this node accept connections from every address."
)

// ExternalWarnings is the external-access warning of a node, only when it publishes external
// ports (a node without any has nothing to filter).
func ExternalWarnings(enforced bool, why string, ports int) []string {
	if enforced || ports == 0 {
		return nil
	}
	msg := WarnNoExternal
	if why != "" {
		msg += " Reason: " + why
	}
	return []string{msg}
}

// WarnNoEdge: an ingress node whose edge proxy is not listening.
const WarnNoEdge = "The edge proxy (preview protection and toolbar) is not running on this ingress node: protected hostnames answer 503 here and toolbars are not injected. Start the agent with a free --edge address (not --edge off)."

// EdgeWarnings is the warning of an ingress node without a running edge proxy.
func EdgeWarnings(ingress bool, st *agentpb.EdgeStatus) []string {
	if !ingress || st.GetRunning() {
		return nil
	}
	msg := WarnNoEdge
	if why := st.GetError(); why != "" {
		msg += " Reason: " + why
	} else if st == nil {
		msg += " The agent did not report it (older agent?)."
	}
	return []string{msg}
}

// NodeWarnings lists what is wrong with a node, from its latest Hello or Heartbeat.
func NodeWarnings(relayed, runsc, isolation bool, isolationErr string) []string {
	w := []string{}
	if !isolation {
		msg := WarnNoIsolation
		if isolationErr != "" {
			msg += " Reason: " + isolationErr
		} else {
			msg += " The agent did not report it (older agent?)."
		}
		w = append(w, msg)
	}
	if relayed {
		w = append(w, WarnRelayed)
	}
	if !runsc {
		w = append(w, WarnNoRunsc)
	}
	return w
}

// WarnDataplaneDown is the node warning while the forwarder's dataplane does not answer.
const WarnDataplaneDown = "The forwarder's dataplane process is not answering: connections it already carries stay open, but route changes, new virtual IPs and external TLS ports do not reach it until it is back (systemd restarts it within seconds; see journalctl -u berth-dataplane)."

// DataplaneWarnings lists the node warnings of a dataplane status (none while it is up).
func DataplaneWarnings(dp *agentpb.DataplaneStatus) []string {
	if dp == nil || dp.GetUp() {
		return nil
	}
	msg := WarnDataplaneDown
	if e := dp.GetError(); e != "" {
		msg += " Reason: " + e
	}
	return []string{msg}
}

// recordMesh stores a heartbeat's mesh IP as the node's backend IP and its DERP-only flag, the
// isolation state and the Tailscale version, when they changed. A relayed node works but adds latency through the
// control node; it is flagged (Node.MeshRelayed, Node.Warnings) and logged.
func (s *Server) recordMesh(ctx context.Context, nodeID string, hb *agentpb.Heartbeat, hooks Hooks, ms *meshSeen) {
	ip := hb.GetMeshIp()
	meshChanged := ip != "" && (ip != ms.ip || hb.GetMeshRelayed() != ms.relayed)
	isoChanged := hb.GetIsolation() != ms.iso || hb.GetIsolationError() != ms.isoErr
	extChanged := hb.GetExternalAllowlist() != ms.ext || hb.GetExternalAllowlistError() != ms.extErr || int(hb.GetExternalPorts()) != ms.extPorts
	pub := hb.GetPublicIp()
	pubChanged := pub != "" && pub != ms.pub
	// Heartbeats without the field (older agents) never change the Hello's edge state.
	edgeChanged := hb.GetEdge() != nil && !proto.Equal(hb.GetEdge(), ms.edge)
	dp := hb.GetDataplane()
	dpChanged := dp != nil && (!dp.GetUp() != ms.dpDown || (!dp.GetUp() && dp.GetError() != ms.dpErr))
	tailscale := tailscaleVersion(hb.GetTailscaleVersion())
	if !meshChanged && !isoChanged && !extChanged && !pubChanged && !edgeChanged && !dpChanged && tailscale == ms.tailscale {
		return
	}
	n, err := s.st.System().Node(ctx, nodeID)
	if err != nil {
		return
	}
	if meshChanged {
		n.BackendIP, n.MeshRelayed = ip, hb.GetMeshRelayed()
	}
	if pubChanged {
		n.PublicIP = pub
	}
	n.TailscaleVersion = tailscale
	n.ExternalAllowlist, n.ExternalAllowlistError, n.ExternalPorts = hb.GetExternalAllowlist(), hb.GetExternalAllowlistError(), int(hb.GetExternalPorts())
	edgeSt := ms.edge
	if hb.GetEdge() != nil {
		edgeSt = hb.GetEdge()
	}
	n.EdgeProxy, n.EdgePort = edgeSt.GetRunning(), int(edgeSt.GetPort())
	// The degraded-ingress warning is the route refresher's, not the agent's: keep it. (A
	// Hello drops it: a reconnect restarts the refresher's degraded accounting.)
	degraded := slices.Contains(n.Warnings, routing.WarnRoutesUnconfirmed)
	n.Warnings = append(NodeWarnings(n.MeshRelayed, n.Runsc, hb.GetIsolation(), hb.GetIsolationError()),
		ExternalWarnings(n.ExternalAllowlist, n.ExternalAllowlistError, n.ExternalPorts)...)
	n.Warnings = append(n.Warnings, EdgeWarnings(n.Ingress, edgeSt)...)
	n.Warnings = append(n.Warnings, EngineWarnings(n.ContainerEngine, n.EngineVersion)...)
	if dp != nil {
		ms.dpDown, ms.dpErr = !dp.GetUp(), dp.GetError()
	}
	if ms.dpDown {
		n.Warnings = append(n.Warnings, DataplaneWarnings(&agentpb.DataplaneStatus{Error: ms.dpErr})...)
	}
	if dpChanged {
		if ms.dpDown {
			s.log.Warn("node's dataplane is not answering; its forwarded connections get no route changes until it is back", "node", nodeID, "reason", ms.dpErr)
		} else {
			s.log.Info("node's dataplane is back", "node", nodeID)
		}
	}
	if degraded {
		n.Warnings = append(n.Warnings, routing.WarnRoutesUnconfirmed)
	}
	if err := s.st.System().UpdateNodeIfSerial(ctx, n, n.CertSerial); err != nil {
		s.log.Warn("update node mesh state", "node", nodeID, "err", err)
		return
	}
	ms.tailscale = tailscale
	if edgeChanged {
		if !edgeSt.GetRunning() {
			s.log.Warn("ingress node's edge proxy is not running; its protected hostnames fail closed", "node", nodeID, "reason", edgeSt.GetError())
		}
		ms.edge = edgeSt
		if hooks.OnEdgeChanged != nil {
			go hooks.OnEdgeChanged(nodeID)
		}
	}
	if extChanged && !n.ExternalAllowlist && n.ExternalPorts > 0 {
		s.log.Warn("node does not enforce database external access allowlists", "node", nodeID, "reason", n.ExternalAllowlistError)
	}
	ms.ext, ms.extErr, ms.extPorts = n.ExternalAllowlist, n.ExternalAllowlistError, n.ExternalPorts
	if pubChanged {
		s.log.Info("node public IP changed", "node", nodeID, "public_ip", pub)
		ms.pub = pub
	}
	if isoChanged && !hb.GetIsolation() {
		s.log.Warn("node does not enforce container network isolation", "node", nodeID, "reason", hb.GetIsolationError())
	}
	ms.iso, ms.isoErr = hb.GetIsolation(), hb.GetIsolationError()
	if !meshChanged {
		return
	}
	if n.MeshRelayed && !ms.relayed {
		s.log.Warn("node reaches the mesh only through DERP (UDP blocked?); traffic is relayed by the control node", "node", nodeID)
	}
	ms.ip, ms.relayed = ip, n.MeshRelayed
	if hooks.OnNodeChanged != nil {
		go hooks.OnNodeChanged(nodeID)
	}
}

func (s *Server) handle(ctx context.Context, c *conn, m *agentpb.AgentMessage, hooks Hooks, ms *meshSeen) {
	nodeID := c.nodeID
	switch x := m.GetMsg().(type) {
	case *agentpb.AgentMessage_WafEventsJson:
		if hooks.OnWAFEvents != nil {
			hooks.OnWAFEvents(nodeID, x.WafEventsJson)
		}
	case *agentpb.AgentMessage_WafDetectionsJson:
		if hooks.OnWAFDetections != nil {
			hooks.OnWAFDetections(nodeID, x.WafDetectionsJson)
		}
	case *agentpb.AgentMessage_OtelBatch:
		if hooks.OnOtelBatch != nil {
			b := x.OtelBatch
			sendAck := func(ack *agentpb.OtelBatchAck) {
				if ack == nil {
					return
				}
				_ = c.send(&agentpb.PanelMessage{
					Cmd: &agentpb.PanelMessage_OtelBatchAck{OtelBatchAck: ack},
				})
			}
			if c.otelSem != nil {
				select {
				case c.otelSem <- struct{}{}:
					go func() {
						defer func() { <-c.otelSem }()
						sendAck(hooks.OnOtelBatch(ctx, nodeID, b))
					}()
				default:
					go sendAck(&agentpb.OtelBatchAck{
						BatchId:    b.GetBatchId(),
						Accepted:   false,
						ThrottleMs: 5000,
					})
				}
			} else {
				go func() {
					sendAck(hooks.OnOtelBatch(ctx, nodeID, b))
				}()
			}
		}
	case *agentpb.AgentMessage_Result:
		s.reg.deliverResult(x.Result)
	case *agentpb.AgentMessage_Log:
		s.reg.deliverLog(nodeID, x.Log)
	case *agentpb.AgentMessage_ExecOutput:
		s.reg.deliverExec(nodeID, x.ExecOutput)
	case *agentpb.AgentMessage_SandboxExecOutput:
		s.reg.deliverSandboxExec(nodeID, x.SandboxExecOutput)
	case *agentpb.AgentMessage_Heartbeat:
		s.reg.recordHeartbeat(c, x.Heartbeat)
		s.recordMesh(ctx, nodeID, x.Heartbeat, hooks, ms)
		if err := s.st.System().SetNodeStatus(ctx, nodeID, core.NodeOnline, s.now()); err != nil && ctx.Err() == nil {
			s.log.Warn("update node status", "node", nodeID, "err", err)
		}
	case *agentpb.AgentMessage_Event:
		if hooks.OnEvent != nil {
			go hooks.OnEvent(nodeID, x.Event)
		}
	case *agentpb.AgentMessage_Hello:
		s.log.Warn("ignoring a second Hello", "node", nodeID)
	}
}

// ---------- core.NodeAdmin ----------

// CreateJoinToken stores a one-time token (hash only) and returns it with the install command.
func (s *Server) CreateJoinToken(ctx context.Context, ingress bool, createdBy string) (string, string, time.Time, error) {
	token := NewID("bjt_") + strings.ToLower(NewID(""))
	exp := s.now().Add(s.cfg.JoinTokenTTL)
	t := &core.JoinToken{ID: NewID("jtk_"), TokenHash: HashToken(token), Ingress: ingress, ExpiresAt: exp, CreatedBy: createdBy}
	if err := s.st.System().CreateJoinToken(ctx, t); err != nil {
		return "", "", time.Time{}, fmt.Errorf("create join token: %w", err)
	}
	return token, s.InstallCommand(token, ingress), exp, nil
}

// CreateMachineJoinToken issues a one-time join token with pre-bound cloud machine roles
// and metadata (satisfies machines.NodeControl).
func (s *Server) CreateMachineJoinToken(ctx context.Context, spec core.JoinToken) (string, error) {
	token := NewID("bjt_") + strings.ToLower(NewID(""))
	spec.ID = NewID("jtk_")
	spec.TokenHash = HashToken(token)
	if spec.ExpiresAt.IsZero() {
		spec.ExpiresAt = s.now().Add(10 * time.Minute)
	}
	if err := s.st.System().CreateJoinToken(ctx, &spec); err != nil {
		return "", fmt.Errorf("create machine join token: %w", err)
	}
	return token, nil
}

// InstallCommand is the one-liner shown to the admin. Every interpolated value is checked
// against shellSafe (config at startup, the token by construction). The install script
// (internal/panel/install) also starts Traefik when --ingress is given.
func (s *Server) InstallCommand(token string, ingress bool) string {
	panelURL := strings.TrimRight(s.cfg.PanelURL, "/")
	if s.cfg.PanelURLFunc != nil {
		if u := strings.TrimRight(s.cfg.PanelURLFunc(), "/"); validInstallURL(u) {
			panelURL = u
		}
	}
	cmd := fmt.Sprintf("curl -fsSL %s/install.sh | sh -s -- --panel %s --token %s --ca-sha256 %s",
		panelURL, s.cfg.AdvertiseAddr, token, s.Fingerprint())
	if ingress {
		cmd += " --ingress"
	}
	return cmd
}

// validInstallURL accepts a shell-safe http(s) URL (it is interpolated into a command).
func validInstallURL(u string) bool {
	if u == "" || !shellSafe.MatchString(u) {
		return false
	}
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "https" || p.Scheme == "http") && p.Host != ""
}

// RemoveNode revokes the node's certificate, ends its stream and hands its instances to the
// orchestrator (OnNodeRemoved). The node row is deleted when the store supports it, otherwise
// it stays as an offline, revoked, non-schedulable record.
func (s *Server) RemoveNode(ctx context.Context, nodeID string) error {
	n, err := s.st.System().Node(ctx, nodeID)
	if err != nil {
		return err
	}
	s.removedMu.Lock()
	s.removed[nodeID] = true
	s.removedMu.Unlock()
	hooks := s.reg.getHooks()
	if hooks.OnNodeRemoved != nil {
		hooks.OnNodeRemoved(ctx, nodeID)
	}
	n.CertSerial = ""
	n.Status = core.NodeOffline
	n.Worker = false
	n.Ingress = false
	if err := s.st.System().UpsertNode(ctx, n); err != nil {
		return fmt.Errorf("revoke node: %w", err)
	}
	s.reg.Disconnect(nodeID)
	if d, ok := s.st.System().(interface {
		DeleteNode(ctx context.Context, id string) error
	}); ok {
		if err := d.DeleteNode(ctx, nodeID); err != nil {
			return fmt.Errorf("delete node: %w", err)
		}
	}
	s.takeGone(nodeID)
	s.log.Info("node removed", "node", nodeID)
	return nil
}

// lifeMu returns the node's registration/teardown lock. One mutex per node id ever seen is
// kept: nodes are few, and dropping one while a stream holds it would break the ordering.
func (s *Server) lifeMu(nodeID string) *sync.Mutex {
	m, _ := s.lifeMus.LoadOrStore(nodeID, &sync.Mutex{})
	return m.(*sync.Mutex)
}
