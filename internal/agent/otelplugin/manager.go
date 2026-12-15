package otelplugin

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/evumi/berth/internal/agent/handover"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/selfupdate"
)

const (
	// DefaultEdgeListenAddr is the fixed loopback address Traefik v3 pushes edge traces to,
	// avoiding forced berth-traefik container recreations on agent restarts.
	DefaultEdgeListenAddr = "127.0.0.1:17318"

	maxBinary          = 64 << 20
	maxBridgeBodyBytes = 2 << 20 // 2 MiB max compressed ingest request
	maxGRPCDecompBytes = 1 << 20 // 1 MiB anti-gzip-bomb on gRPC bridge
	drainEveryTicks    = 5       // drain every 5s when running
	pluginStateFile    = "otel-plugin.json"
)

var sha256HexRE = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Config configures a Manager.
type Config struct {
	DataDir        string
	Version        string
	NodeID         string
	GRPCPort       int
	EdgeListenAddr string // default DefaultEdgeListenAddr (127.0.0.1:17318); tests may set 127.0.0.1:0
	HTTP           *http.Client
	DialDeny       func() ([]netguard.Rule, error)
	Send           func(context.Context, *agentpb.AgentMessage) bool
	OnEdgeTracing  func(endpoint string)
}

// Manager supervises the isolated berth-otel binary, authenticates bridge requests,
// relays outbound egress with in-RAM secrets, and ships compacted telemetry batches
// to berth-panel.
type Manager struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc

	tokens *TokenStore
	egress *EgressRelay
	uplink *Uplink

	mu          sync.Mutex
	configMu    sync.Mutex
	configDirty bool
	configGen   uint64
	desired     *agentpb.SetOtelPlugin
	active      *agentpb.SetOtelPlugin
	rawConfig   *agentpb.SetOtelConfig
	cmd         *exec.Cmd
	wait        chan error
	listener    net.Listener
	pluginHTTP  atomic.Pointer[http.Client] // talks over otel.sock (lock-free read on OTLP hot path)
	status      core.OTelPluginStatus
	engineStats core.OTelPluginStatus
	configured  bool

	edgeMu  sync.Mutex
	edgeLn  net.Listener
	edgeSrv *http.Server
	edgeURL string

	wake       chan struct{}
	done       chan struct{}
	configWake chan struct{}
	configDone chan struct{}
}

// New creates a Manager, restores persisted plugin/key/uplink state, and starts the
// supervisor loop (which sleeps on a nil ticker when disabled).
func New(ctx context.Context, c Config) *Manager {
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 10 * time.Minute}
	}
	tokens, err := NewTokenStore(c.DataDir)
	if err != nil {
		// Fall back to ephemeral in-memory key if DataDir is unwritable; never crash agent.
		tokens, _ = NewTokenStore("")
	}
	ctx, cancel := context.WithCancel(ctx)
	m := &Manager{
		cfg:        c,
		ctx:        ctx,
		cancel:     cancel,
		tokens:     tokens,
		egress:     NewEgressRelay(c.DialDeny),
		uplink:     NewUplink(c.DataDir, c.NodeID, c.Send),
		status:     core.OTelPluginStatus{State: "disabled"},
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
		configWake: make(chan struct{}, 1),
		configDone: make(chan struct{}),
	}
	if c.DataDir != "" {
		if b, err := os.ReadFile(filepath.Join(c.DataDir, pluginStateFile)); err == nil {
			var d agentpb.SetOtelPlugin
			if protojson.Unmarshal(b, &d) == nil && d.GetEnabled() && d.GetVersion() == c.Version {
				m.desired = &d
				m.configured = true
			}
		}
	}
	go m.configSyncLoop()
	go m.run()
	m.kick()
	return m
}

// SetSender installs or updates the panel stream send callback (called after agent struct init).
func (m *Manager) SetSender(fn func(context.Context, *agentpb.AgentMessage) bool) {
	m.uplink.mu.Lock()
	m.uplink.send = fn
	m.uplink.mu.Unlock()
}

// SetOnEdgeTracing installs or updates the callback notified when the Traefik v3
// OTLP loopback listener starts or stops.
func (m *Manager) SetOnEdgeTracing(fn func(endpoint string)) {
	m.edgeMu.Lock()
	m.cfg.OnEdgeTracing = fn
	cur := m.edgeURL
	m.edgeMu.Unlock()
	if fn != nil && cur != "" {
		fn(cur + "/v1/traces")
	}
}

// Close stops the supervised process, egress relay, edge listener and persists uplink state.
func (m *Manager) Close() {
	m.cancel()
	<-m.done
	<-m.configDone
	m.stopEdgeListener()
	m.egress.Close()
	m.uplink.SaveState()
}

func (m *Manager) kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) wakeConfig() {
	select {
	case m.configWake <- struct{}{}:
	default:
	}
}

func (m *Manager) markConfigDirty() bool {
	m.mu.Lock()
	m.configGen++
	m.configDirty = true
	m.mu.Unlock()
	return m.pluginHTTP.Load() != nil
}

func (m *Manager) isConfigDirty() bool {
	if m.pluginHTTP.Load() == nil {
		return false
	}
	m.mu.Lock()
	dirty := m.configDirty
	m.mu.Unlock()
	return dirty
}

func (m *Manager) configSyncLoop() {
	defer close(m.configDone)
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.configWake:
			if !m.isConfigDirty() {
				continue
			}
			ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
			_ = m.pushConfig(ctx)
			cancel()
		}
	}
}

// Enabled reports whether the OTel plugin is currently desired enabled.
func (m *Manager) Enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.desired != nil && m.desired.GetEnabled()
}

// ShouldReport reports whether Heartbeat should include otel_status_json.
func (m *Manager) ShouldReport() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configured || (m.desired != nil && m.desired.GetEnabled()) || m.status.State != "disabled"
}

// Tokens exposes the token store (tests & agent startup recovery).
func (m *Manager) Tokens() *TokenStore { return m.tokens }

// HasInstance reports whether instanceID is currently registered for OTLP ingestion.
func (m *Manager) HasInstance(instanceID string) bool { return m.tokens.HasInstance(instanceID) }

// RegisterInstance registers a container for bridge OTLP ingestion and synchronously
// pushes its redactor to berth-otel (when running) before returning so the redactor is
// active before the container starts.
func (m *Manager) RegisterInstance(id InstanceIdentity) string {
	tok := m.tokens.RegisterInstance(id)
	if m.markConfigDirty() {
		ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
		_ = m.pushConfig(ctx)
		cancel()
	}
	return tok
}

// UnregisterInstance removes a container's token and redactor.
func (m *Manager) UnregisterInstance(instanceID string) {
	m.tokens.UnregisterInstance(instanceID)
	if m.markConfigDirty() {
		m.wakeConfig()
	}
}

// RebuildFromContainers recovers OTel-enabled containers across agent restarts.
func (m *Manager) RebuildFromContainers(containers []ContainerSnapshot) int {
	n := m.tokens.RebuildFromContainers(containers)
	if n > 0 {
		if m.markConfigDirty() {
			ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
			_ = m.pushConfig(ctx)
			cancel()
		}
	}
	return n
}

func otelPluginMaterialEqual(a, b *agentpb.SetOtelPlugin) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.GetEnabled() == b.GetEnabled() &&
		a.GetVersion() == b.GetVersion() &&
		a.GetSha256() == b.GetSha256() &&
		a.GetCpuLimit() == b.GetCpuLimit() &&
		a.GetMemoryLimitMb() == b.GetMemoryLimitMb() &&
		a.GetGrpcPort() == b.GetGrpcPort()
}

// SetPlugin applies a Panel SetOtelPlugin command, persisting state and starting/stopping berth-otel.
func (m *Manager) SetPlugin(ctx context.Context, d *agentpb.SetOtelPlugin) error {
	if d == nil {
		return errors.New("missing OTel plugin command")
	}
	if d.GetEnabled() {
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return errors.New("OTel isolation requires a Linux root agent")
		}
		if !selfupdate.IsRelease(d.GetVersion()) || d.GetVersion() != m.cfg.Version {
			return errors.New("OTel plugin version must match agent")
		}
		if !sha256HexRE.MatchString(d.GetSha256()) || d.GetCpuLimit() < 1 || d.GetCpuLimit() > 64 || d.GetMemoryLimitMb() < 64 || d.GetMemoryLimitMb() > 4096 {
			return errors.New("invalid OTel plugin limits or checksum")
		}
		u, err := url.Parse(d.GetUrl())
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
			return errors.New("invalid OTel plugin URL")
		}
	}

	b, err := protojson.Marshal(d)
	if err != nil {
		return err
	}
	if m.cfg.DataDir != "" {
		path := filepath.Join(m.cfg.DataDir, pluginStateFile)
		tmp, err := selfupdate.WriteFileSync(m.cfg.DataDir, ".otel-plugin-*", bytes.NewReader(b), 0o600, 1<<20, "")
		if err != nil {
			return err
		}
		if err = os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	var cp agentpb.SetOtelPlugin
	_ = protojson.Unmarshal(b, &cp)
	m.mu.Lock()
	m.desired = &cp
	m.configured = true
	m.mu.Unlock()
	if !cp.GetEnabled() {
		m.stopEdgeListener()
	}
	// Always wake the supervisor so crash-looped processes recover on a retry;
	// run() skips restarting an already-running process matching desired.
	m.kick()
	return nil
}

// SetConfig updates egress credentials (in RAM only), pushes sanitized config to berth-otel,
// and manages the optional Traefik v3 loopback trace listener.
func (m *Manager) SetConfig(ctx context.Context, cfg *agentpb.SetOtelConfig) error {
	if cfg == nil {
		cfg = &agentpb.SetOtelConfig{}
	}
	m.egress.SetConfig(cfg)

	m.mu.Lock()
	m.rawConfig = cfg
	m.configured = true
	m.configGen++
	m.configDirty = true
	enabled := m.desired != nil && m.desired.GetEnabled()
	m.mu.Unlock()

	if enabled && len(cfg.GetEdgeRoutes()) > 0 {
		if err := m.ensureEdgeListener(); err != nil {
			return err
		}
	} else {
		m.stopEdgeListener()
	}

	return m.pushConfig(ctx)
}

func (m *Manager) buildPluginConfig() otelwire.PluginConfig {
	m.mu.Lock()
	raw := m.rawConfig
	m.mu.Unlock()

	pc := otelwire.PluginConfig{
		NodeID:       m.cfg.NodeID,
		RedactByInst: m.tokens.RedactMap(),
	}
	if raw == nil {
		return pc
	}
	for _, org := range raw.GetOrgs() {
		oc := otelwire.OrgConfig{
			OrgID:   org.GetOrgId(),
			OrgSlug: org.GetOrgSlug(),
		}
		for _, d := range org.GetDestinations() {
			// NEVER pass destination Endpoint or secret Headers to berth-otel.
			oc.Destinations = append(oc.Destinations, otelwire.DestConfig{
				ID:              d.GetId(),
				Protocol:        d.GetProtocol(),
				Signals:         append([]string(nil), d.GetSignals()...),
				ProjectIDs:      append([]string(nil), d.GetProjectIds()...),
				IncludePreviews: d.GetIncludePreviews(),
				Enabled:         d.GetEnabled(),
			})
		}
		for _, sp := range org.GetServices() {
			oc.Services = append(oc.Services, otelwire.ServicePolicy{
				ServiceID:          sp.GetServiceId(),
				EnvironmentID:      sp.GetEnvironmentId(),
				ServiceName:        sp.GetServiceName(),
				TracesSamplerRatio: sp.GetTracesSamplerRatio(),
				SlowThresholdMS:    int(sp.GetSlowThresholdMs()),
				StoreNormalRatio:   sp.GetStoreNormalRatio(),
				Signals:            append([]string(nil), sp.GetSignals()...),
				Enabled:            sp.GetEnabled(),
			})
		}
		pc.Orgs = append(pc.Orgs, oc)
	}
	for _, er := range raw.GetEdgeRoutes() {
		pc.EdgeRoutes = append(pc.EdgeRoutes, otelwire.EdgeRoute{
			Router:          er.GetRouter(),
			OrgID:           er.GetOrgId(),
			ProjectID:       er.GetProjectId(),
			ProjectSlug:     er.GetProjectSlug(),
			EnvironmentID:   er.GetEnvironmentId(),
			EnvironmentName: er.GetEnvironmentName(),
			EnvironmentKind: er.GetEnvironmentKind(),
			ServiceID:       er.GetServiceId(),
			ServiceName:     er.GetServiceName(),
		})
	}
	return pc
}

func (m *Manager) pushConfig(ctx context.Context) error {
	m.configMu.Lock()
	defer m.configMu.Unlock()
	cli := m.pluginHTTP.Load()
	if cli == nil {
		return nil
	}
	return m.pushConfigWithClientLocked(ctx, cli)
}

func (m *Manager) pushConfigWithClientLocked(ctx context.Context, cli *http.Client) error {
	m.mu.Lock()
	gen := m.configGen
	m.mu.Unlock()

	payload, err := json.Marshal(m.buildPluginConfig())
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodPost, "http://otel/config", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("otel /config returned HTTP %d", resp.StatusCode)
	}
	m.mu.Lock()
	stale := m.configGen != gen
	if !stale {
		m.configDirty = false
	}
	m.mu.Unlock()
	if stale {
		m.wakeConfig()
	}
	return nil
}

// HandleAck processes Panel's OtelBatchAck and immediately flushes the next queued batch if allowed.
func (m *Manager) HandleAck(ack *agentpb.OtelBatchAck) {
	m.uplink.HandleAck(ack)
	go func() {
		fctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
		defer cancel()
		m.uplink.FlushOne(fctx)
	}()
}

// Status returns the merged core.OTelPluginStatus for Heartbeat reporting.
func (m *Manager) Status() core.OTelPluginStatus {
	m.mu.Lock()
	st := m.status
	eng := m.engineStats
	m.mu.Unlock()

	if m.cfg.GRPCPort > 0 && st.State == "running" {
		st.GRPCPort = m.cfg.GRPCPort
	}
	st.EdgeTracing = m.EdgeLoopbackURL() != ""

	sent, failed, upDropped, _ := m.uplink.Stats()
	st.SpansIn = eng.SpansIn
	st.MetricsIn = eng.MetricsIn
	st.LogsIn = eng.LogsIn
	st.Dropped = eng.Dropped + upDropped
	st.RateLimited = m.tokens.RateLimitedCount()
	st.BatchesSent = sent
	st.BatchesFailed = failed
	if len(eng.Destinations) > 0 {
		st.Destinations = make(map[string]core.OTelDestNodeStats, len(eng.Destinations))
		for k, v := range eng.Destinations {
			st.Destinations[k] = v
		}
	}
	svcs := make(map[string]core.OTelSvcNodeStats, len(eng.Services))
	for k, v := range eng.Services {
		svcs[k] = v
	}
	for k, rl := range m.tokens.ServiceRateLimits() {
		v := svcs[k]
		v.RateLimited = rl
		svcs[k] = v
	}
	if len(svcs) > 0 {
		st.Services = svcs
	}
	return st
}

// EdgeLoopbackURL returns the active 127.0.0.1 loopback base URL for Traefik v3 OTLP traces, or "".
func (m *Manager) EdgeLoopbackURL() string {
	m.edgeMu.Lock()
	defer m.edgeMu.Unlock()
	return m.edgeURL
}

func (m *Manager) ensureEdgeListener() error {
	m.edgeMu.Lock()
	if m.edgeLn != nil {
		m.edgeMu.Unlock()
		return nil
	}
	addr := m.cfg.EdgeListenAddr
	if addr == "" {
		addr = DefaultEdgeListenAddr
	}
	var (
		ln  net.Listener
		err error
	)
	if strings.HasSuffix(addr, ":0") {
		ln, err = net.Listen("tcp", addr)
	} else {
		ln, err = handover.Listen("otel-edge", addr)
	}
	if err != nil {
		m.edgeMu.Unlock()
		return fmt.Errorf("listen otel edge loopback: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/traces", m.serveEdgeLoopback)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	u := "http://" + ln.Addr().String()
	m.edgeLn = ln
	m.edgeSrv = srv
	m.edgeURL = u
	cb := m.cfg.OnEdgeTracing
	m.edgeMu.Unlock()

	go func() { _ = srv.Serve(ln) }()
	if cb != nil {
		cb(u + "/v1/traces")
	}
	return nil
}

func (m *Manager) stopEdgeListener() {
	m.edgeMu.Lock()
	srv, ln, had := m.edgeSrv, m.edgeLn, m.edgeURL != ""
	m.edgeSrv, m.edgeLn, m.edgeURL = nil, nil, ""
	cb := m.cfg.OnEdgeTracing
	m.edgeMu.Unlock()

	if srv != nil {
		_ = srv.Close()
	}
	if ln != nil {
		_ = ln.Close()
	}
	if had && cb != nil {
		cb("")
	}
}

func (m *Manager) serveEdgeLoopback(w http.ResponseWriter, r *http.Request) {
	cli := m.pluginHTTP.Load()
	if cli == nil {
		http.Error(w, "otel plugin unavailable", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBridgeBodyBytes+1))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if len(body) > maxBridgeBodyBytes {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://otel/edge/v1/traces", bytes.NewReader(body))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if ce := r.Header.Get("Content-Encoding"); ce != "" {
		req.Header.Set("Content-Encoding", ce)
	}
	resp, err := cli.Do(req)
	if err != nil {
		http.Error(w, "otel plugin error", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 256<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
}

// ---------- Bridge OTLP/HTTP & OTLP/gRPC handlers (called by configsrv) ----------

// ServeHTTP handles container OTLP/HTTP requests arriving on /v1/otel/... on an env bridge.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request, network string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	targetPath := mapBridgeHTTPPath(r.URL.Path)
	if targetPath == "" {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBridgeBodyBytes+1))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if len(body) > maxBridgeBodyBytes {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	id, statusCode, err := m.tokens.Authenticate(network, r.Header.Get("Authorization"), len(body))
	if err != nil {
		if statusCode == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		http.Error(w, err.Error(), statusCode)
		return
	}
	cli := m.pluginHTTP.Load()
	if cli == nil {
		http.Error(w, "otel plugin unavailable", http.StatusServiceUnavailable)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://otel"+targetPath, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if ce := r.Header.Get("Content-Encoding"); ce != "" {
		req.Header.Set("Content-Encoding", ce)
	}
	setVerifiedHeaders(req.Header, id, m.cfg.NodeID)

	resp, err := cli.Do(req)
	if err != nil {
		http.Error(w, "otel plugin error", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 256<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
}

// IngestRUM forwards a browser-originated OTLP/HTTP trace payload verified by berth-edge
// over the isolated --listen-fd 3 Unix socket to berth-otel with panel-verified tenant headers.
func (m *Manager) IngestRUM(ctx context.Context, p *core.OTelRUMProfile, contentType, contentEncoding string, body []byte) (int, string, []byte, error) {
	if p == nil || p.OrgID == "" || p.ServiceID == "" || p.EnvironmentID == "" {
		return http.StatusNotFound, "text/plain; charset=utf-8", []byte("not configured"), nil
	}
	cli := m.pluginHTTP.Load()
	if cli == nil {
		return http.StatusServiceUnavailable, "text/plain; charset=utf-8", []byte("otel plugin unavailable"), nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://otel/v1/traces", bytes.NewReader(body))
	if err != nil {
		return http.StatusInternalServerError, "text/plain; charset=utf-8", []byte("internal error"), err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
	}
	setVerifiedHeaders(req.Header, &InstanceIdentity{
		OrgID:        p.OrgID,
		OrgSlug:      p.OrgSlug,
		ProjectID:    p.ProjectID,
		ProjectSlug:  p.ProjectSlug,
		EnvID:        p.EnvironmentID,
		EnvName:      p.Environment,
		EnvKind:      p.EnvironmentKind,
		ServiceID:    p.ServiceID,
		ServiceSlug:  p.ServiceSlug,
		ServiceName:  p.ServiceName,
		DeploymentID: p.DeploymentID,
		InstanceID:   "browser-rum",
		Version:      "browser",
	}, m.cfg.NodeID)
	resp, err := cli.Do(req)
	if err != nil {
		return http.StatusServiceUnavailable, "text/plain; charset=utf-8", []byte("otel plugin error"), err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, resp.Header.Get("Content-Type"), out, nil
}

// IngestEdgeSpan forwards a Berth Edge root trace span (with verified X-Berth-Request-Id and
// X-Berth-Id correlation headers) into berth-otel over otel.sock.
func (m *Manager) IngestEdgeSpan(ctx context.Context, p *core.OTelRUMProfile, rid, berthID string, body []byte) error {
	if p == nil || p.OrgID == "" || p.ServiceID == "" || p.EnvironmentID == "" || len(body) == 0 {
		return nil
	}
	cli := m.pluginHTTP.Load()
	if cli == nil {
		return errors.New("otel plugin unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://otel/v1/traces", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	setVerifiedHeaders(req.Header, &InstanceIdentity{
		OrgID:        p.OrgID,
		OrgSlug:      p.OrgSlug,
		ProjectID:    p.ProjectID,
		ProjectSlug:  p.ProjectSlug,
		EnvID:        p.EnvironmentID,
		EnvName:      p.Environment,
		EnvKind:      p.EnvironmentKind,
		ServiceID:    p.ServiceID,
		ServiceSlug:  p.ServiceSlug,
		ServiceName:  p.ServiceName,
		DeploymentID: p.DeploymentID,
		InstanceID:   "berth-edge",
		Version:      "edge",
	}, m.cfg.NodeID)
	if rid != "" {
		req.Header.Set(otelwire.HeaderRequestID, rid)
	}
	if berthID != "" {
		req.Header.Set(otelwire.HeaderBerthID, berthID)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

// ServeGRPC handles container OTLP/gRPC (h2c) requests arriving on OtelGRPCPort (:7303)
// without importing any go.opentelemetry.io/proto/otlp packages.
func (m *Manager) ServeGRPC(w http.ResponseWriter, r *http.Request, network string) {
	if r.Method != http.MethodPost {
		writeGRPCError(w, 12, "method not allowed")
		return
	}
	targetPath := mapBridgeGRPCPath(r.URL.Path)
	if targetPath == "" {
		writeGRPCError(w, 12, "unimplemented OTLP gRPC method")
		return
	}
	rawFrame, err := io.ReadAll(io.LimitReader(r.Body, maxBridgeBodyBytes+6))
	if err != nil {
		writeGRPCError(w, 3, "read body failed")
		return
	}
	if len(rawFrame) > maxBridgeBodyBytes+5 {
		writeGRPCError(w, 8, "payload too large")
		return
	}
	id, statusCode, err := m.tokens.Authenticate(network, r.Header.Get("Authorization"), len(rawFrame))
	if err != nil {
		if statusCode == http.StatusTooManyRequests {
			writeGRPCError(w, 8, "rate limit exceeded")
		} else {
			writeGRPCError(w, 16, "unauthenticated")
		}
		return
	}
	msgBytes, err := unframeGRPC(rawFrame, r.Header.Get("Grpc-Encoding"))
	if err != nil {
		if errors.Is(err, errGRPCTooLarge) {
			writeGRPCError(w, 8, "decompressed message too large")
		} else {
			writeGRPCError(w, 3, "invalid gRPC frame")
		}
		return
	}

	cli := m.pluginHTTP.Load()
	if cli == nil {
		writeGRPCError(w, 14, "otel plugin unavailable")
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://otel"+targetPath, bytes.NewReader(msgBytes))
	if err != nil {
		writeGRPCError(w, 13, "internal error")
		return
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	setVerifiedHeaders(req.Header, id, m.cfg.NodeID)

	resp, err := cli.Do(req)
	if err != nil {
		writeGRPCError(w, 14, "otel plugin error")
		return
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		writeGRPCError(w, 14, "otel plugin read error")
		return
	}
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusBadRequest:
			writeGRPCError(w, 3, "invalid OTLP payload")
		case http.StatusForbidden:
			writeGRPCError(w, 7, "otel disabled for service")
		case http.StatusRequestEntityTooLarge:
			writeGRPCError(w, 8, "payload too large")
		default:
			writeGRPCError(w, 14, "otel plugin error")
		}
		return
	}

	// Frame protobuf Export*ServiceResponse as an uncompressed gRPC response message.
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
	w.WriteHeader(http.StatusOK)
	var hdr [5]byte
	hdr[0] = 0
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(respBody)))
	_, _ = w.Write(hdr[:])
	_, _ = w.Write(respBody)
	w.Header().Set("Grpc-Status", "0")
	w.Header().Set("Grpc-Message", "")
}

var errGRPCTooLarge = errors.New("gRPC message too large")

func unframeGRPC(frame []byte, encoding string) ([]byte, error) {
	if len(frame) < 5 {
		return nil, errors.New("short gRPC frame")
	}
	compressed := frame[0]
	msgLen := binary.BigEndian.Uint32(frame[1:5])
	if int(msgLen) > len(frame)-5 {
		return nil, errors.New("truncated gRPC frame")
	}
	payload := frame[5 : 5+msgLen]
	switch compressed {
	case 0:
		if len(payload) > maxGRPCDecompBytes {
			return nil, errGRPCTooLarge
		}
		return payload, nil
	case 1:
		if strings.ToLower(strings.TrimSpace(encoding)) != "gzip" {
			return nil, errors.New("unsupported gRPC compression")
		}
		gz, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		out, err := io.ReadAll(io.LimitReader(gz, maxGRPCDecompBytes+1))
		if err != nil {
			return nil, err
		}
		if len(out) > maxGRPCDecompBytes {
			return nil, errGRPCTooLarge
		}
		return out, nil
	default:
		return nil, errors.New("invalid gRPC compression flag")
	}
}

func writeGRPCError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Grpc-Status", strconv.Itoa(code))
	w.Header().Set("Grpc-Message", msg)
	w.WriteHeader(http.StatusOK)
}

func mapBridgeHTTPPath(p string) string {
	switch p {
	case "/v1/otel/v1/traces":
		return "/v1/traces"
	case "/v1/otel/v1/metrics":
		return "/v1/metrics"
	case "/v1/otel/v1/logs":
		return "/v1/logs"
	default:
		return ""
	}
}

func mapBridgeGRPCPath(p string) string {
	switch p {
	case "/opentelemetry.proto.collector.trace.v1.TraceService/Export":
		return "/grpc/traces"
	case "/opentelemetry.proto.collector.metrics.v1.MetricsService/Export":
		return "/grpc/metrics"
	case "/opentelemetry.proto.collector.logs.v1.LogsService/Export":
		return "/grpc/logs"
	default:
		return ""
	}
}

func setVerifiedHeaders(h http.Header, id *InstanceIdentity, nodeID string) {
	set := func(k, v string) {
		if v != "" {
			h.Set(k, v)
		}
	}
	set(otelwire.HeaderOrgID, id.OrgID)
	set(otelwire.HeaderOrgSlug, id.OrgSlug)
	set(otelwire.HeaderProjectID, id.ProjectID)
	set(otelwire.HeaderProjectSlug, id.ProjectSlug)
	set(otelwire.HeaderEnvID, id.EnvID)
	set(otelwire.HeaderEnvName, id.EnvName)
	set(otelwire.HeaderEnvKind, id.EnvKind)
	set(otelwire.HeaderServiceID, id.ServiceID)
	set(otelwire.HeaderServiceSlug, id.ServiceSlug)
	set(otelwire.HeaderServiceName, id.ServiceName)
	set(otelwire.HeaderDeploymentID, id.DeploymentID)
	set(otelwire.HeaderInstanceID, id.InstanceID)
	set(otelwire.HeaderVersion, id.Version)
	set(otelwire.HeaderNodeID, nodeID)
}

// ---------- Supervisor lifecycle loop (zero polling when disabled) ----------

func (m *Manager) statusError(s string) {
	m.mu.Lock()
	m.status.State = "failed"
	m.status.Error = s
	m.mu.Unlock()
}

func (m *Manager) run() {
	defer close(m.done)
	defer m.stop()

	// While disabled the ticker is stopped and nil (zero idle timer wakeups),
	// and the runtime directory is cleaned up once, matching moeplugin/wafplugin.
	var tick *time.Ticker
	var ticks <-chan time.Time
	stopTicker := func() {
		if tick != nil {
			tick.Stop()
			tick = nil
		}
		ticks = nil
	}
	defer stopTicker()

	cleaned := false
	crashes := 0
	retry := time.Time{}
	startedAt := time.Time{}
	secCount := 0

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
			crashes = 0
			retry = time.Time{}
			m.mu.Lock()
			needStop := m.cmd != nil && !otelPluginMaterialEqual(m.desired, m.active)
			m.mu.Unlock()
			if needStop {
				m.stop()
				startedAt = time.Time{}
			}
		case <-ticks:
			secCount++
		}

		m.mu.Lock()
		d := m.desired
		cmd := m.cmd
		m.mu.Unlock()

		if d == nil || !d.GetEnabled() {
			if cmd != nil {
				m.stop()
				startedAt = time.Time{}
			}
			m.stopEdgeListener()
			m.egress.Close()
			m.mu.Lock()
			m.status = core.OTelPluginStatus{State: "disabled"}
			m.engineStats = core.OTelPluginStatus{}
			m.mu.Unlock()
			if !cleaned && m.cfg.DataDir != "" {
				_ = os.RemoveAll(filepath.Join(m.cfg.DataDir, "otel-runtime"))
				cleaned = true
			}
			stopTicker()
			continue
		}

		if tick == nil {
			tick = time.NewTicker(time.Second)
			ticks = tick.C
		}
		cleaned = false
		if cmd != nil {
			select {
			case <-m.wait:
				m.stop()
				startedAt = time.Time{}
				crashes++
				retry = time.Now().Add(time.Second * time.Duration(1<<min(crashes, 6)))
				m.statusError("OTel process exited")
			default:
				if crashes > 0 && !startedAt.IsZero() && time.Since(startedAt) >= time.Minute {
					crashes = 0
				}
				if m.isConfigDirty() {
					m.wakeConfig()
				}
				rss := processRSS(cmd.Process.Pid)
				m.mu.Lock()
				m.status.RSSBytes = rss
				m.mu.Unlock()
				if rss > uint64(d.GetMemoryLimitMb())<<20 {
					m.stop()
					startedAt = time.Time{}
					crashes++
					retry = time.Now().Add(time.Minute)
					m.statusError("OTel exceeded resident-memory budget")
				} else if secCount%drainEveryTicks == 0 {
					m.pollEngineAndUplink()
				}
			}
			continue
		}

		if crashes >= 5 || time.Now().Before(retry) {
			continue
		}
		if err := m.start(d); err != nil {
			crashes++
			retry = time.Now().Add(time.Second * time.Duration(1<<min(crashes, 6)))
			m.statusError(err.Error())
		} else {
			startedAt = time.Now()
		}
	}
}

func (m *Manager) pollEngineAndUplink() {
	cli := m.pluginHTTP.Load()
	if cli == nil {
		return
	}
	// Refresh engine status counters.
	sctx, scancel := context.WithTimeout(m.ctx, 2*time.Second)
	if req, err := http.NewRequestWithContext(sctx, http.MethodGet, "http://otel/status", nil); err == nil {
		if resp, err := cli.Do(req); err == nil {
			var st core.OTelPluginStatus
			if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&st) == nil {
				m.mu.Lock()
				m.engineStats = st
				m.mu.Unlock()
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
		}
	}
	scancel()

	// Drain aggregated RED buckets & retained traces into uplink queue.
	dctx, dcancel := context.WithTimeout(m.ctx, 3*time.Second)
	if req, err := http.NewRequestWithContext(dctx, http.MethodPost, "http://otel/drain-batch", nil); err == nil {
		if resp, err := cli.Do(req); err == nil {
			var batch otelwire.UplinkBatch
			if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&batch) == nil {
				m.uplink.EnqueueBatch(batch)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
		}
	}
	dcancel()

	fctx, fcancel := context.WithTimeout(m.ctx, 2*time.Second)
	m.uplink.FlushOne(fctx)
	fcancel()
	m.uplink.SaveState()
}

func (m *Manager) start(d *agentpb.SetOtelPlugin) error {
	if d.GetVersion() != m.cfg.Version {
		return errors.New("OTel version mismatch")
	}
	root := filepath.Join(m.cfg.DataDir, "otel-runtime")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return errors.New("create OTel runtime directory")
	}
	binary := filepath.Join(root, "berth-otel")
	ok := false
	if f, err := os.Open(binary); err == nil {
		h := sha256.New()
		_, err = io.Copy(h, io.LimitReader(f, maxBinary+1))
		_ = f.Close()
		ok = err == nil && hex.EncodeToString(h.Sum(nil)) == d.GetSha256()
	}
	if !ok {
		m.mu.Lock()
		m.status = core.OTelPluginStatus{State: "installing", Version: d.GetVersion()}
		m.mu.Unlock()
		ctx, cancel := context.WithTimeout(m.ctx, 10*time.Minute)
		defer cancel()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, d.GetUrl(), nil)
		if err != nil {
			return errors.New("invalid OTel download")
		}
		c := *m.cfg.HTTP
		c.Jar = nil
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := c.Do(r)
		if err != nil {
			return errors.New("OTel download failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return errors.New("OTel download unavailable")
		}
		tmp, err := selfupdate.WriteFileSync(root, ".otel-*", resp.Body, 0o555, maxBinary, d.GetSha256())
		if err != nil {
			return errors.New("OTel download checksum or size failed")
		}
		if err = os.Rename(tmp, binary); err != nil {
			_ = os.Remove(tmp)
			return errors.New("install OTel executable")
		}
	}

	egressSock := filepath.Join(m.cfg.DataDir, "otel-egress.sock")
	if err := m.egress.Start(egressSock); err != nil {
		return errors.New("create OTel egress listener")
	}
	egressFile, err := m.egress.DialFile()
	if err != nil {
		return errors.New("connect OTel egress socket")
	}

	socket := filepath.Join(m.cfg.DataDir, "otel.sock")
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		_ = egressFile.Close()
		return errors.New("create OTel listener")
	}
	_ = os.Chmod(socket, 0o600)
	listenFile, err := ln.(*net.UnixListener).File()
	if err != nil {
		_ = egressFile.Close()
		_ = ln.Close()
		return err
	}

	cmd, cgroupCleanup, err := isolatedCommand(root, listenFile, egressFile, d)
	if err != nil {
		cgroupCleanup()
		_ = listenFile.Close()
		_ = egressFile.Close()
		_ = ln.Close()
		return err
	}
	err = cmd.Start()
	cgroupCleanup()
	_ = listenFile.Close()
	_ = egressFile.Close()
	if err != nil {
		_ = ln.Close()
		return errors.New("OTel isolation unavailable on this node")
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait(); close(wait) }()

	cli := newUnixHTTPClient(socket)
	startedOK := false
	defer func() {
		if !startedOK {
			cli.CloseIdleConnections()
		}
	}()
	m.mu.Lock()
	m.cmd = cmd
	m.wait = wait
	m.listener = ln
	m.active = d
	m.mu.Unlock()

	hctx, cancel := context.WithTimeout(m.ctx, 20*time.Second)
	defer cancel()
	var healthResp struct {
		Version string `json:"version"`
	}
	for {
		req, _ := http.NewRequestWithContext(hctx, http.MethodGet, "http://otel/health", nil)
		if resp, err := cli.Do(req); err == nil {
			decErr := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&healthResp)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decErr == nil {
				break
			}
		}
		select {
		case <-wait:
			m.stop()
			return errors.New("OTel process exited during startup")
		case <-hctx.Done():
			m.stop()
			return errors.New("OTel handshake timed out")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if healthResp.Version != d.GetVersion() {
		m.stop()
		return errors.New("OTel version mismatch")
	}

	// Push initial config (including all known container redactors) before marking running.
	m.configMu.Lock()
	m.mu.Lock()
	m.configDirty = true
	m.mu.Unlock()
	pushErr := m.pushConfigWithClientLocked(m.ctx, cli)
	m.mu.Lock()
	m.pluginHTTP.Store(cli)
	startedOK = true
	m.status = core.OTelPluginStatus{State: "running", Version: d.GetVersion(), Isolated: true}
	hasEdge := m.rawConfig != nil && len(m.rawConfig.GetEdgeRoutes()) > 0
	if pushErr != nil {
		m.configDirty = true
	}
	m.mu.Unlock()
	m.configMu.Unlock()

	if hasEdge {
		_ = m.ensureEdgeListener()
	}
	return nil
}

func (m *Manager) stop() {
	cli := m.pluginHTTP.Swap(nil)
	m.mu.Lock()
	cmd, ln, wait := m.cmd, m.listener, m.wait
	m.cmd = nil
	m.listener = nil
	m.wait = nil
	m.active = nil
	m.mu.Unlock()

	if cli != nil {
		cli.CloseIdleConnections()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if ln != nil {
		_ = ln.Close()
	}
	if wait != nil {
		select {
		case <-wait:
		case <-time.After(5 * time.Second):
		}
	}
}

func newUnixHTTPClient(socket string) *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
			},
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     60 * time.Second,
		},
	}
}

func processRSS(pid int) uint64 {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "statm"))
	if err != nil {
		return 0
	}
	var size, rss uint64
	_, _ = fmt.Sscanf(string(b), "%d %d", &size, &rss)
	return rss * uint64(os.Getpagesize())
}
