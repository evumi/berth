package agent

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	defaultSandboxProxyMaxPerSandbox = 32
	defaultSandboxProxyMaxTotal      = 256
	defaultSandboxProxyIdleTimeout   = 2 * time.Minute
)

var azureWireServerIP = netip.MustParseAddr("168.63.129.16")

const sandboxProxyPlaceholderPrefix = "berth-proxy-"

var (
	egressUpstreamNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	egressHeaderNameRE   = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

// egressUpstream holds one host-side secret injection target in RAM only (NEVER persisted to disk).
type egressUpstream struct {
	name          string
	targetBaseURL *url.URL
	headerName    string
	headerPrefix  string
	secretValue   string
	redactor      *redact.Redactor // compiled once in parseEgressUpstreams
}

var (
	sandboxUpstreamBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 16<<10)
			return &b
		},
	}
	sandboxTunnelBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 32<<10)
			return &b
		},
	}
)

type allowlistEntry struct {
	token     string
	domains   []string
	bridge    string
	gw        netip.Addr
	upstreams map[string]egressUpstream // memory-only, cleared on unregister/shutdown
	ctx       context.Context
	cancel    context.CancelFunc
}

type proxyListener struct {
	bridge string
	gw     netip.Addr
	port   int
	addr   string
	ln     net.Listener
	srv    *http.Server
}

type tunnelPair struct {
	client net.Conn
	up     net.Conn
}

type persistedProxyListener struct {
	Bridge string `json:"bridge"`
	GW     string `json:"gw"`
	Port   int    `json:"port"`
}

type persistedProxyEntry struct {
	SandboxID string   `json:"sandbox_id"`
	Token     string   `json:"token"`
	Domains   []string `json:"domains"`
	Bridge    string   `json:"bridge"`
	GW        string   `json:"gw"`
}

type persistedProxyState struct {
	Listeners []persistedProxyListener `json:"listeners"`
	Entries   []persistedProxyEntry    `json:"entries"`
}

// sandboxEgressProxy is the node-local P1b HTTP/HTTPS CONNECT allowlist proxy for sandboxes
// running in network_mode=allowlist. It starts lazily on the first allowlist sandbox (one
// listener per unique sandbox bridge gateway: shared bsx-egress on Docker, per-sandbox
// bsx-<short8> on Podman) and stops completely when the last one is destroyed so idle nodes
// pay zero RAM/goroutine overhead.
type sandboxEgressProxy struct {
	log        *slog.Logger
	policy     netguard.Policy
	listenPort int // 0 lets the OS pick an ephemeral port on each sandbox bridge gateway
	stateFile  string
	onState    func(ctx context.Context, port int, gw netip.Addr) error
	onProxies  func(ctx context.Context, proxies []eastwest.BridgePort) error

	maxPerSandbox int
	maxTotal      int
	idleTimeout   time.Duration

	// opMu serializes Register, Unregister, Restore, and Close (including firewall updates
	// and state file writes) so concurrent calls cannot race or emit stale port-0 updates (H7).
	opMu sync.Mutex

	mu           sync.Mutex
	entries      map[string]allowlistEntry           // sandboxID -> token + normalized domain patterns
	listeners    map[netip.Addr]*proxyListener       // gw -> active HTTP proxy listener
	tunnels      map[string]map[*tunnelPair]struct{} // sandboxID -> active CONNECT tunnels
	reserved     map[string]int                      // sandboxID -> reserved + active tunnel count
	totalTunnels int
	tr           *http.Transport
}

func newSandboxEgressProxy(log *slog.Logger, policy netguard.Policy, onState func(ctx context.Context, port int, gw netip.Addr) error) *sandboxEgressProxy {
	if log == nil {
		log = slog.Default()
	}
	// Never allow private/LAN/mesh/host/metadata dials from the sandbox egress proxy.
	policy.AllowPrivate = false
	return &sandboxEgressProxy{
		log:           log,
		policy:        policy,
		onState:       onState,
		maxPerSandbox: defaultSandboxProxyMaxPerSandbox,
		maxTotal:      defaultSandboxProxyMaxTotal,
		idleTimeout:   defaultSandboxProxyIdleTimeout,
		entries:       map[string]allowlistEntry{},
		listeners:     map[netip.Addr]*proxyListener{},
		tunnels:       map[string]map[*tunnelPair]struct{}{},
		reserved:      map[string]int{},
	}
}

func validateEgressDomainPattern(pat string) error {
	if pat == "" || len(pat) > 253 {
		return fmt.Errorf("invalid allowlist domain %q", pat)
	}
	host := pat
	if strings.HasPrefix(pat, "*.") {
		host = pat[2:]
		if host == "" || !strings.Contains(host, ".") {
			return fmt.Errorf("wildcard allowlist domain %q must name a specific suffix", pat)
		}
	}
	if strings.Contains(host, "*") {
		return fmt.Errorf("invalid wildcard in allowlist domain %q", pat)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return fmt.Errorf("allowlist domain %q must be a DNS name, not an IP address", pat)
	}
	labels := strings.Split(host, ".")
	for _, lbl := range labels {
		if len(lbl) == 0 || len(lbl) > 63 || lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return fmt.Errorf("invalid allowlist domain %q", pat)
		}
		for i := range len(lbl) {
			c := lbl[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return fmt.Errorf("invalid allowlist domain %q", pat)
			}
		}
	}
	return nil
}

func matchEgressDomain(host string, patterns []string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return false
	}
	for _, pat := range patterns {
		if strings.HasPrefix(pat, "*.") {
			suffix := pat[1:] // ".example.com"
			if len(h) > len(suffix) && strings.HasSuffix(h, suffix) {
				return true
			}
		} else if h == pat {
			return true
		}
	}
	return false
}

// Register adds sandboxID's allowlist on the default Docker sandbox bridge (bsx-egress),
// lazily starting the proxy on gw if not already listening.
func (p *sandboxEgressProxy) Register(ctx context.Context, sandboxID string, rawDomains []string, gw netip.Addr) (*docker.SandboxProxyConfig, error) {
	return p.RegisterOnBridge(ctx, sandboxID, rawDomains, docker.SandboxBridgeName, gw)
}

// RegisterOnBridge adds sandboxID's allowlist on the specified sandbox bridge (bsx-egress on
// Docker, bsx-<short8> on Podman), lazily starting a listener on gw if needed.
// On an idempotent retry for the same sandboxID, bridge, and gateway, the existing proxy token
// is preserved so a running container's HTTP_PROXY credentials are never rotated out from under it.
func (p *sandboxEgressProxy) RegisterOnBridge(ctx context.Context, sandboxID string, rawDomains []string, bridge string, gw netip.Addr) (*docker.SandboxProxyConfig, error) {
	cfg, _, err := p.registerOnBridge(ctx, sandboxID, rawDomains, bridge, gw)
	return cfg, err
}

func (p *sandboxEgressProxy) registerOnBridge(ctx context.Context, sandboxID string, rawDomains []string, bridge string, gw netip.Addr) (*docker.SandboxProxyConfig, bool, error) {
	return p.registerOnBridgeWithSecrets(ctx, sandboxID, rawDomains, nil, bridge, gw)
}

func (p *sandboxEgressProxy) parseEgressUpstreams(secrets []*agentpb.SandboxEgressSecret) (map[string]egressUpstream, []string, error) {
	if len(secrets) == 0 {
		return nil, nil, nil
	}
	if len(secrets) > core.MaxSandboxEgressSecrets {
		return nil, nil, fmt.Errorf("at most %d egress secrets are allowed", core.MaxSandboxEgressSecrets)
	}
	ups := make(map[string]egressUpstream, len(secrets))
	extraDomains := make([]string, 0, len(secrets))
	for _, s := range secrets {
		name := strings.ToLower(strings.TrimSpace(s.GetName()))
		if !egressUpstreamNameRE.MatchString(name) {
			return nil, nil, fmt.Errorf("invalid egress secret name %q", s.GetName())
		}
		if _, dup := ups[name]; dup {
			return nil, nil, fmt.Errorf("duplicate egress secret name %q", name)
		}
		rawURL := strings.TrimSpace(s.GetTargetBaseUrl())
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
			return nil, nil, fmt.Errorf("invalid egress secret target_base_url for %q", name)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "https" && !(p.policy.AllowLocal && scheme == "http") {
			return nil, nil, fmt.Errorf("egress secret %q target_base_url must use https", name)
		}
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if !p.policy.AllowLocal {
			if strings.Contains(host, "*") {
				return nil, nil, fmt.Errorf("egress secret %q target host must not use wildcards", name)
			}
			if err := validateEgressDomainPattern(host); err != nil {
				return nil, nil, fmt.Errorf("egress secret %q target host: %w", name, err)
			}
		}
		hdr := strings.TrimSpace(s.GetHeaderName())
		if !egressHeaderNameRE.MatchString(hdr) || strings.EqualFold(hdr, "host") || strings.EqualFold(hdr, "connection") ||
			strings.EqualFold(hdr, "content-length") || strings.EqualFold(hdr, "transfer-encoding") {
			return nil, nil, fmt.Errorf("invalid egress secret header_name %q for %q", hdr, name)
		}
		val := s.GetSecretValue()
		if val == "" || strings.ContainsAny(val, "\r\n\x00") {
			return nil, nil, fmt.Errorf("invalid egress secret value for %q", name)
		}
		prefix := s.GetHeaderPrefix()
		if strings.ContainsAny(prefix, "\r\n\x00") {
			return nil, nil, fmt.Errorf("invalid egress secret header_prefix for %q", name)
		}
		u.Path = strings.TrimRight(u.Path, "/")
		ups[name] = egressUpstream{
			name:          name,
			targetBaseURL: u,
			headerName:    http.CanonicalHeaderKey(hdr),
			headerPrefix:  prefix,
			secretValue:   val,
			redactor:      redact.New([]string{val}),
		}
		if !p.policy.AllowLocal {
			extraDomains = append(extraDomains, host)
		}
	}
	return ups, extraDomains, nil
}

func (p *sandboxEgressProxy) registerOnBridgeWithSecrets(ctx context.Context, sandboxID string, rawDomains []string, secrets []*agentpb.SandboxEgressSecret, bridge string, gw netip.Addr) (*docker.SandboxProxyConfig, bool, error) {
	if sandboxID == "" {
		return nil, false, errors.New("sandbox_id is required")
	}
	if !gw.IsValid() {
		return nil, false, errors.New("sandbox egress gateway address is unavailable")
	}
	gw = gw.Unmap().WithZone("")
	if bridge == "" {
		bridge = docker.SandboxBridgeName
	}
	upstreams, extraDomains, err := p.parseEgressUpstreams(secrets)
	if err != nil {
		return nil, false, err
	}
	mergedDomains := append(append([]string(nil), rawDomains...), extraDomains...)
	domains := core.NormalizeEgressAllowlist(mergedDomains)
	if len(domains) == 0 && len(upstreams) == 0 {
		return nil, false, errors.New("allowlist network_mode requires at least one allowed domain")
	}
	if len(domains) > core.MaxSandboxEgressDomains {
		return nil, false, fmt.Errorf("allowlist exceeds maximum of %d domains", core.MaxSandboxEgressDomains)
	}
	for _, d := range domains {
		if err := validateEgressDomainPattern(d); err != nil {
			return nil, false, err
		}
	}

	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.mu.Lock()
	prev, hadEntry := p.entries[sandboxID]
	pl, existed := p.listeners[gw]
	p.mu.Unlock()

	var token string
	preserved := false
	if hadEntry && prev.token != "" && prev.bridge == bridge && prev.gw == gw {
		token = prev.token
		preserved = true
	} else {
		var rawTok [24]byte
		if _, err := rand.Read(rawTok[:]); err != nil {
			return nil, false, fmt.Errorf("generate sandbox proxy token: %w", err)
		}
		token = hex.EncodeToString(rawTok[:])
	}

	if !existed {
		var err error
		pl, err = p.startListenerLocked(bridge, gw, p.listenPort)
		if err != nil {
			return nil, false, err
		}
		p.mu.Lock()
		p.listeners[gw] = pl
		p.mu.Unlock()
		if err := p.notifyFirewallLocked(ctx); err != nil {
			p.mu.Lock()
			delete(p.listeners, gw)
			var idleTr *http.Transport
			if len(p.listeners) == 0 {
				idleTr, p.tr = p.tr, nil
			}
			p.mu.Unlock()
			_ = pl.srv.Close()
			if idleTr != nil {
				idleTr.CloseIdleConnections()
			}
			return nil, false, fmt.Errorf("open sandbox egress proxy firewall port: %w", err)
		}
	}

	p.mu.Lock()
	var entryCtx context.Context
	var entryCancel context.CancelFunc
	if hadEntry && prev.ctx != nil && prev.cancel != nil && prev.ctx.Err() == nil {
		entryCtx, entryCancel = prev.ctx, prev.cancel
	} else {
		entryCtx, entryCancel = context.WithCancel(context.Background())
	}
	p.entries[sandboxID] = allowlistEntry{
		token:     token,
		domains:   domains,
		bridge:    bridge,
		gw:        gw,
		upstreams: upstreams,
		ctx:       entryCtx,
		cancel:    entryCancel,
	}
	addr := pl.addr
	p.mu.Unlock()

	if err := p.saveStateLocked(); err != nil {
		p.log.Warn("persist sandbox egress proxy state failed", "err", err)
	}

	var upEnv map[string]string
	if len(secrets) > 0 {
		upEnv = make(map[string]string, len(secrets)*2)
		placeholder := sandboxProxyPlaceholderPrefix + token
		for _, s := range secrets {
			name := strings.ToLower(strings.TrimSpace(s.GetName()))
			if k := strings.TrimSpace(s.GetEnvBaseUrl()); k != "" {
				upEnv[k] = fmt.Sprintf("http://%s/upstreams/%s/%s", addr, sandboxID, name)
			}
			if k := strings.TrimSpace(s.GetEnvPlaceholder()); k != "" {
				upEnv[k] = placeholder
			}
		}
	}

	return &docker.SandboxProxyConfig{
		URL:         fmt.Sprintf("http://%s:%s@%s", sandboxID, token, addr),
		Username:    sandboxID,
		Password:    token,
		GatewayHost: gw.String(),
		UpstreamEnv: upEnv,
	}, preserved, nil
}

// Unregister removes sandboxID, forcibly closes all of its active CONNECT tunnels, stops any
// gateway listener with zero remaining sandboxes, updates firewall rules, and persists state.
func (p *sandboxEgressProxy) Unregister(ctx context.Context, sandboxID string) {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.mu.Lock()
	entry, ok := p.entries[sandboxID]
	tunnels := p.detachTunnelsLocked(sandboxID)
	if !ok {
		p.mu.Unlock()
		closeTunnelPairs(tunnels)
		return
	}
	delete(p.entries, sandboxID)
	entryCancel := entry.cancel

	gwInUse := false
	for _, e := range p.entries {
		if e.gw == entry.gw {
			gwInUse = true
			break
		}
	}
	var stopped *proxyListener
	var tr *http.Transport
	if !gwInUse {
		if pl, exists := p.listeners[entry.gw]; exists {
			stopped = pl
			delete(p.listeners, entry.gw)
		}
	}
	if len(p.listeners) == 0 {
		tr, p.tr = p.tr, nil
	}
	p.mu.Unlock()

	// Forcibly terminate every active CONNECT tunnel and in-flight HTTP/upstream request belonging to the destroyed sandbox (H7/B13).
	if entryCancel != nil {
		entryCancel()
	}
	closeTunnelPairs(tunnels)

	if stopped != nil {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		_ = stopped.srv.Shutdown(sctx)
		cancel()
		if tr != nil {
			tr.CloseIdleConnections()
		}
		if err := p.notifyFirewallLocked(context.WithoutCancel(ctx)); err != nil {
			p.log.Warn("update sandbox egress proxy firewall after unregister", "err", err)
		}
	}
	if err := p.saveStateLocked(); err != nil {
		p.log.Warn("persist sandbox egress proxy state failed", "err", err)
	}
}

// Restore reloads persisted proxy entries and attempts to rebind their saved gateway ports for
// surviving allowlist sandboxes after an agent restart (C3). If the state file is missing/corrupt
// or a port cannot be rebound, surviving containers remain blocked fail-closed in BERTH-SBX-FWD.
func (p *sandboxEgressProxy) Restore(ctx context.Context, surviving map[string]bool) error {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	if p.stateFile == "" {
		return nil
	}
	raw, err := os.ReadFile(p.stateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read sandbox egress proxy state: %w", err)
	}
	var st persistedProxyState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("parse sandbox egress proxy state: %w", err)
	}
	portByGW := map[netip.Addr]persistedProxyListener{}
	for _, l := range st.Listeners {
		gw, perr := netip.ParseAddr(l.GW)
		if perr != nil || !gw.IsValid() || l.Port <= 0 || l.Port >= 65536 {
			continue
		}
		portByGW[gw.Unmap().WithZone("")] = l
	}

	// Group valid surviving entries by gateway.
	byGW := map[netip.Addr][]persistedProxyEntry{}
	for _, e := range st.Entries {
		if !surviving[e.SandboxID] || e.Token == "" {
			continue
		}
		gw, perr := netip.ParseAddr(e.GW)
		if perr != nil || !gw.IsValid() {
			continue
		}
		gw = gw.Unmap().WithZone("")
		domains := core.NormalizeEgressAllowlist(e.Domains)
		if len(domains) == 0 || len(domains) > core.MaxSandboxEgressDomains {
			continue
		}
		valid := true
		for _, d := range domains {
			if validateEgressDomainPattern(d) != nil {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		e.Domains = domains
		byGW[gw] = append(byGW[gw], e)
	}

	var restoredListeners []*proxyListener
	for gw, entries := range byGW {
		saved, ok := portByGW[gw]
		if !ok || saved.Port <= 0 {
			p.log.Warn("sandbox egress proxy restore skipped: missing persisted port; containers stay blocked fail-closed", "gw", gw)
			continue
		}
		br := saved.Bridge
		if br == "" {
			br = docker.SandboxBridgeName
		}
		pl, lerr := p.startListenerLocked(br, gw, saved.Port)
		if lerr != nil {
			p.log.Warn("sandbox egress proxy rebind failed; surviving allowlist sandboxes stay blocked fail-closed",
				"gw", gw, "port", saved.Port, "err", lerr)
			continue
		}
		restoredListeners = append(restoredListeners, pl)
		p.mu.Lock()
		p.listeners[gw] = pl
		for _, e := range entries {
			ebr := e.Bridge
			if ebr == "" {
				ebr = br
			}
			ectx, ecancel := context.WithCancel(context.Background())
			p.entries[e.SandboxID] = allowlistEntry{
				token:   e.Token,
				domains: e.Domains,
				bridge:  ebr,
				gw:      gw,
				ctx:     ectx,
				cancel:  ecancel,
			}
		}
		p.mu.Unlock()
	}

	if len(restoredListeners) > 0 {
		if err := p.notifyFirewallLocked(ctx); err != nil {
			// Fail-closed: close all restored listeners if firewall could not be updated.
			p.mu.Lock()
			for _, pl := range restoredListeners {
				delete(p.listeners, pl.gw)
			}
			clear(p.entries)
			tr := p.tr
			p.tr = nil
			p.mu.Unlock()
			for _, pl := range restoredListeners {
				_ = pl.srv.Close()
			}
			if tr != nil {
				tr.CloseIdleConnections()
			}
			return fmt.Errorf("restore sandbox egress proxy firewall rules: %w", err)
		}
	}

	if err := p.saveStateLocked(); err != nil {
		p.log.Warn("prune restored sandbox egress proxy state failed", "err", err)
	}
	return nil
}

// Close shuts down every proxy listener and active CONNECT tunnel immediately on agent shutdown.
// It intentionally preserves the on-disk state file so an agent restart can restore surviving
// allowlist sandboxes cleanly (C3).
func (p *sandboxEgressProxy) Close() {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.mu.Lock()
	listeners := make([]*proxyListener, 0, len(p.listeners))
	for _, pl := range p.listeners {
		listeners = append(listeners, pl)
	}
	var entryCancels []context.CancelFunc
	for _, e := range p.entries {
		if e.cancel != nil {
			entryCancels = append(entryCancels, e.cancel)
		}
	}
	clear(p.listeners)
	clear(p.entries)
	tr := p.tr
	p.tr = nil
	tunnels := p.detachAllTunnelsLocked()
	p.mu.Unlock()

	for _, fn := range entryCancels {
		fn()
	}
	closeTunnelPairs(tunnels)
	for _, pl := range listeners {
		_ = pl.srv.Close()
	}
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

// Running reports whether at least one lazy proxy listener is currently active.
func (p *sandboxEgressProxy) Running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.listeners) > 0
}

// Addr returns an active listener's host:port when listening (deterministic lowest gw), or "" when idle.
func (p *sandboxEgressProxy) Addr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.listeners) == 0 {
		return ""
	}
	var bestGW netip.Addr
	var bestAddr string
	for gw, pl := range p.listeners {
		if !bestGW.IsValid() || gw.Less(bestGW) {
			bestGW = gw
			bestAddr = pl.addr
		}
	}
	return bestAddr
}

func (p *sandboxEgressProxy) activeBridgePortsLocked() []eastwest.BridgePort {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]eastwest.BridgePort, 0, len(p.listeners))
	for _, pl := range p.listeners {
		if pl.port > 0 && pl.gw.IsValid() {
			out = append(out, eastwest.BridgePort{
				Bridge: pl.bridge,
				Addr:   pl.gw,
				Port:   pl.port,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bridge != out[j].Bridge {
			return out[i].Bridge < out[j].Bridge
		}
		if out[i].Addr != out[j].Addr {
			return out[i].Addr.Less(out[j].Addr)
		}
		return out[i].Port < out[j].Port
	})
	return out
}

func (p *sandboxEgressProxy) notifyFirewallLocked(ctx context.Context) error {
	ports := p.activeBridgePortsLocked()
	if p.onProxies != nil {
		return p.onProxies(ctx, ports)
	}
	if p.onState != nil {
		if len(ports) == 0 {
			return p.onState(ctx, 0, netip.Addr{})
		}
		return p.onState(ctx, ports[0].Port, ports[0].Addr)
	}
	return nil
}

func (p *sandboxEgressProxy) startListenerLocked(bridge string, gw netip.Addr, port int) (*proxyListener, error) {
	bindAddr := net.JoinHostPort(gw.String(), strconv.Itoa(port))
	ln, err := listenSandboxProxy(gw, port)
	if err != nil {
		return nil, fmt.Errorf("listen sandbox egress proxy on %s: %w", bindAddr, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return nil, fmt.Errorf("sandbox egress proxy listener bound invalid port on %s", bindAddr)
	}

	p.mu.Lock()
	if p.tr == nil {
		p.tr = &http.Transport{
			DialContext:           p.dialContext,
			Proxy:                 nil,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}
	}
	p.mu.Unlock()

	srv := &http.Server{
		Handler:           http.HandlerFunc(p.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
	}
	pl := &proxyListener{
		bridge: bridge,
		gw:     gw,
		port:   tcpAddr.Port,
		addr:   ln.Addr().String(),
		ln:     ln,
		srv:    srv,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.log.Warn("sandbox egress proxy stopped", "addr", pl.addr, "err", err)
		}
	}()
	return pl, nil
}

func (p *sandboxEgressProxy) saveStateLocked() error {
	if p.stateFile == "" {
		return nil
	}
	p.mu.Lock()
	if len(p.entries) == 0 {
		p.mu.Unlock()
		if err := os.Remove(p.stateFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	st := persistedProxyState{
		Listeners: make([]persistedProxyListener, 0, len(p.listeners)),
		Entries:   make([]persistedProxyEntry, 0, len(p.entries)),
	}
	for _, pl := range p.listeners {
		st.Listeners = append(st.Listeners, persistedProxyListener{
			Bridge: pl.bridge,
			GW:     pl.gw.String(),
			Port:   pl.port,
		})
	}
	for id, e := range p.entries {
		st.Entries = append(st.Entries, persistedProxyEntry{
			SandboxID: id,
			Token:     e.token,
			Domains:   append([]string(nil), e.domains...),
			Bridge:    e.bridge,
			GW:        e.gw.String(),
		})
	}
	p.mu.Unlock()

	sort.Slice(st.Listeners, func(i, j int) bool { return st.Listeners[i].GW < st.Listeners[j].GW })
	sort.Slice(st.Entries, func(i, j int) bool { return st.Entries[i].SandboxID < st.Entries[j].SandboxID })

	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.stateFile), 0o700); err != nil {
		return err
	}
	tmp := p.stateFile + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, p.stateFile)
}

func (p *sandboxEgressProxy) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d := &net.Dialer{
		Timeout:        15 * time.Second,
		KeepAlive:      30 * time.Second,
		ControlContext: p.control,
	}
	return d.DialContext(ctx, network, address)
}

func (p *sandboxEgressProxy) control(ctx context.Context, network, address string, c syscall.RawConn) error {
	if !p.policy.AllowLocal {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return netguard.ErrNotAllowed
		}
		// Reject Azure WireServer, loopback, link-local, RFC1918, CGNAT, ULA, and all IPv6
		// transition encodings (::ffff:0:0/96, ::/96, 64:ff9b::/96, 64:ff9b:1::/48, 2002::/16) (H7).
		if isDeniedSandboxAddr(ap.Addr()) {
			return netguard.ErrNotAllowed
		}
	}
	return p.policy.Control(ctx, network, address, c)
}

func (p *sandboxEgressProxy) authenticate(r *http.Request) (string, []string, bool) {
	hdr := r.Header.Get("Proxy-Authorization")
	const prefix = "Basic "
	if !strings.HasPrefix(hdr, prefix) {
		return "", nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(hdr[len(prefix):]))
	if err != nil {
		return "", nil, false
	}
	user, pass, ok := strings.Cut(string(raw), ":")
	if !ok || user == "" || pass == "" {
		return "", nil, false
	}
	p.mu.Lock()
	entry, exists := p.entries[user]
	p.mu.Unlock()
	if !exists || subtle.ConstantTimeCompare([]byte(pass), []byte(entry.token)) != 1 {
		return "", nil, false
	}
	return user, entry.domains, true
}

func (p *sandboxEgressProxy) reserveTunnel(sandboxID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.entries[sandboxID]; !exists {
		return false
	}
	maxPer := p.maxPerSandbox
	if maxPer <= 0 {
		maxPer = defaultSandboxProxyMaxPerSandbox
	}
	maxTot := p.maxTotal
	if maxTot <= 0 {
		maxTot = defaultSandboxProxyMaxTotal
	}
	if p.reserved[sandboxID] >= maxPer || p.totalTunnels >= maxTot {
		return false
	}
	p.reserved[sandboxID]++
	p.totalTunnels++
	return true
}

func (p *sandboxEgressProxy) attachTunnel(sandboxID string, pair *tunnelPair) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.entries[sandboxID]; !exists {
		return false
	}
	if p.tunnels[sandboxID] == nil {
		p.tunnels[sandboxID] = map[*tunnelPair]struct{}{}
	}
	p.tunnels[sandboxID][pair] = struct{}{}
	return true
}

func (p *sandboxEgressProxy) releaseTunnel(sandboxID string, pair *tunnelPair) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pair != nil {
		if set := p.tunnels[sandboxID]; set != nil {
			delete(set, pair)
			if len(set) == 0 {
				delete(p.tunnels, sandboxID)
			}
		}
	}
	if p.reserved[sandboxID] > 0 {
		p.reserved[sandboxID]--
		if p.reserved[sandboxID] == 0 {
			delete(p.reserved, sandboxID)
		}
		if p.totalTunnels > 0 {
			p.totalTunnels--
		}
	}
}

func (p *sandboxEgressProxy) detachTunnelsLocked(sandboxID string) []*tunnelPair {
	set := p.tunnels[sandboxID]
	if len(set) == 0 {
		return nil
	}
	out := make([]*tunnelPair, 0, len(set))
	for pair := range set {
		out = append(out, pair)
	}
	delete(p.tunnels, sandboxID)
	return out
}

func (p *sandboxEgressProxy) detachAllTunnelsLocked() []*tunnelPair {
	var out []*tunnelPair
	for sbxID, set := range p.tunnels {
		for pair := range set {
			out = append(out, pair)
		}
		delete(p.tunnels, sbxID)
	}
	return out
}

func closeTunnelPairs(pairs []*tunnelPair) {
	for _, pair := range pairs {
		if pair.client != nil {
			_ = pair.client.Close()
		}
		if pair.up != nil {
			_ = pair.up.Close()
		}
	}
}

func (p *sandboxEgressProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect && r.URL != nil && r.URL.Scheme == "" && strings.HasPrefix(r.URL.Path, "/upstreams/") {
		p.handleUpstreamInject(w, r)
		return
	}
	sandboxID, domains, ok := p.authenticate(r)
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="berth-sandbox"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r, sandboxID, domains)
		return
	}
	p.handlePlainHTTP(w, r, sandboxID, domains)
}

func combineSandboxCtx(reqCtx, entryCtx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	base := reqCtx
	var cancel context.CancelFunc
	if timeout > 0 {
		base, cancel = context.WithTimeout(reqCtx, timeout)
	} else {
		base, cancel = context.WithCancel(reqCtx)
	}
	if entryCtx == nil {
		return base, cancel
	}
	stop := context.AfterFunc(entryCtx, cancel)
	return base, func() {
		stop()
		cancel()
	}
}

func containsTraversalOrBackslash(raw string) bool {
	if strings.Contains(raw, `\`) {
		return true
	}
	low := strings.ToLower(raw)
	if strings.Contains(low, "%2e") || strings.Contains(low, "%5c") {
		return true
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// handleUpstreamInject proxies requests from /upstreams/<sandbox_id>/<name>[/<suffix>] to the
// pinned HTTPS target_base_url, injecting the real secret header strictly on the host side so
// upstream API keys never enter container env or memory checkpoints.
func (p *sandboxEgressProxy) handleUpstreamInject(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/upstreams/")
	sbxID, rest, ok := strings.Cut(trimmed, "/")
	if !ok || sbxID == "" || rest == "" {
		http.Error(w, "unauthorized upstream request", http.StatusUnauthorized)
		return
	}
	name, suffix, hasSuffix := strings.Cut(rest, "/")
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		http.Error(w, "unauthorized upstream request", http.StatusUnauthorized)
		return
	}

	p.mu.Lock()
	entry, exists := p.entries[sbxID]
	var up egressUpstream
	var hasUp bool
	if exists {
		up, hasUp = entry.upstreams[name]
	}
	tr := p.tr
	p.mu.Unlock()
	if !exists || !hasUp || tr == nil {
		// Uniform 401 prevents probing sandbox/upstream existence (B13).
		http.Error(w, "unauthorized upstream request", http.StatusUnauthorized)
		return
	}

	wantPlaceholder := sandboxProxyPlaceholderPrefix + entry.token
	if !matchPlaceholderCredential(r, up.headerName, up.headerPrefix, wantPlaceholder) {
		http.Error(w, "unauthorized upstream request", http.StatusUnauthorized)
		return
	}

	if !p.reserveTunnel(sbxID) {
		http.Error(w, "too many active proxy requests", http.StatusTooManyRequests)
		return
	}
	defer p.releaseTunnel(sbxID, nil)

	target := *up.targetBaseURL
	target.RawPath = ""
	if hasSuffix && suffix != "" {
		rawEscaped := r.URL.EscapedPath()
		if containsTraversalOrBackslash(suffix) || containsTraversalOrBackslash(rawEscaped) {
			http.Error(w, "invalid upstream path", http.StatusBadRequest)
			return
		}
		cleaned := path.Clean("/" + suffix)
		if strings.HasPrefix(cleaned, "/..") {
			http.Error(w, "invalid upstream path", http.StatusBadRequest)
			return
		}
		target.Path = strings.TrimRight(target.Path, "/") + cleaned
	}
	target.RawQuery = r.URL.RawQuery

	timeout := p.idleTimeout
	if timeout <= 0 {
		timeout = defaultSandboxProxyIdleTimeout
	}
	reqCtx, cancelReq := combineSandboxCtx(r.Context(), entry.ctx, timeout)
	defer cancelReq()

	outReq := r.Clone(reqCtx)
	outReq.RequestURI = ""
	outReq.URL = &target
	outReq.Host = target.Host
	outReq.Header.Del("Host")
	outReq.Header.Del("X-Berth-Proxy-Token")
	outReq.Header.Del(up.headerName)
	// Strip ANY header value across all slices containing the proxy placeholder or raw token (B13).
	for k, vals := range outReq.Header {
		kept := vals[:0]
		for _, v := range vals {
			if strings.Contains(v, wantPlaceholder) || (entry.token != "" && strings.Contains(v, entry.token)) {
				continue
			}
			kept = append(kept, v)
		}
		if len(kept) == 0 {
			delete(outReq.Header, k)
		} else {
			outReq.Header[k] = kept
		}
	}
	for _, h := range proxyHopHeaders {
		outReq.Header.Del(h)
	}
	outReq.Header.Set(up.headerName, up.headerPrefix+up.secretValue)

	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, netguard.ErrNotAllowed) {
			http.Error(w, "egress destination address not allowed", http.StatusForbidden)
			return
		}
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Never echo the injected host-side secret back to the sandbox container (B13).
	red := up.redactor
	if red == nil {
		red = redact.New([]string{up.secretValue})
	}
	for _, h := range proxyHopHeaders {
		resp.Header.Del(h)
	}
	// Redacting the response body can change byte length if the upstream echoes the secret.
	resp.Header.Del("Content-Length")
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, red.String(v))
		}
	}
	w.WriteHeader(resp.StatusCode)
	fl, canFlush := w.(http.Flusher)
	redStream := redact.NewStream(red)
	bufPtr := sandboxUpstreamBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer sandboxUpstreamBufPool.Put(bufPtr)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			out := redStream.Write(buf[:n])
			if len(out) > 0 {
				if _, werr := w.Write(out); werr != nil {
					return
				}
				if canFlush {
					fl.Flush()
				}
			}
		}
		if rerr != nil {
			if tail := redStream.Flush(); len(tail) > 0 {
				_, _ = w.Write(tail)
				if canFlush {
					fl.Flush()
				}
			}
			return
		}
	}
}

func matchPlaceholderCredential(r *http.Request, headerName, headerPrefix, want string) bool {
	check := func(raw string) bool {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return false
		}
		if subtle.ConstantTimeCompare([]byte(raw), []byte(want)) == 1 {
			return true
		}
		if headerPrefix != "" && strings.HasPrefix(raw, headerPrefix) {
			stripped := strings.TrimSpace(strings.TrimPrefix(raw, headerPrefix))
			if subtle.ConstantTimeCompare([]byte(stripped), []byte(want)) == 1 {
				return true
			}
		}
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			stripped := strings.TrimSpace(raw[7:])
			if subtle.ConstantTimeCompare([]byte(stripped), []byte(want)) == 1 {
				return true
			}
		}
		return false
	}
	if check(r.Header.Get(headerName)) {
		return true
	}
	if check(r.Header.Get("X-Berth-Proxy-Token")) {
		return true
	}
	return check(r.Header.Get("Authorization"))
}

func (p *sandboxEgressProxy) handleConnect(w http.ResponseWriter, r *http.Request, sandboxID string, domains []string) {
	host, portStr, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, portStr = r.Host, "443"
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		http.Error(w, "invalid target port", http.StatusBadRequest)
		return
	}
	if !matchEgressDomain(host, domains) {
		http.Error(w, "egress domain not in allowlist", http.StatusForbidden)
		return
	}
	if !p.reserveTunnel(sandboxID) {
		http.Error(w, "too many active proxy tunnels", http.StatusTooManyRequests)
		return
	}
	var pair *tunnelPair
	defer func() { p.releaseTunnel(sandboxID, pair) }()

	up, err := p.dialContext(r.Context(), "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		if errors.Is(err, netguard.ErrNotAllowed) {
			http.Error(w, "egress destination address not allowed", http.StatusForbidden)
			return
		}
		http.Error(w, "upstream connection failed", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = up.Close()
		http.Error(w, "tunneling unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, bufRW, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	pair = &tunnelPair{client: clientConn, up: up}
	if !p.attachTunnel(sandboxID, pair) {
		// Sandbox was unregistered while dialing upstream.
		_ = clientConn.Close()
		_ = up.Close()
		return
	}
	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = clientConn.Close()
		_ = up.Close()
		return
	}
	timeout := p.idleTimeout
	if timeout <= 0 {
		timeout = defaultSandboxProxyIdleTimeout
	}
	bridgeTCPIdle(clientConn, bufRW, up, timeout)
}

var proxyHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Keep-Alive",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func requestHostOnly(hostport string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return strings.TrimSuffix(strings.ToLower(h), ".")
	}
	return strings.TrimSuffix(strings.ToLower(strings.Trim(hostport, "[]")), ".")
}

func (p *sandboxEgressProxy) handlePlainHTTP(w http.ResponseWriter, r *http.Request, sandboxID string, domains []string) {
	if r.URL == nil || strings.ToLower(r.URL.Scheme) != "http" || r.URL.Hostname() == "" {
		http.Error(w, "only http:// requests or CONNECT tunnels are supported", http.StatusBadRequest)
		return
	}
	targetHost := strings.TrimSuffix(strings.ToLower(r.URL.Hostname()), ".")
	if portStr := r.URL.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			http.Error(w, "invalid target port", http.StatusBadRequest)
			return
		}
	}
	if !matchEgressDomain(targetHost, domains) {
		http.Error(w, "egress domain not in allowlist", http.StatusForbidden)
		return
	}
	// Stop Domain Fronting: Host header must match the validated allowlisted URL host (H7).
	if hdrHost := requestHostOnly(r.Host); hdrHost != "" && hdrHost != targetHost {
		http.Error(w, "Host header must match request URL host", http.StatusForbidden)
		return
	}
	if !p.reserveTunnel(sandboxID) {
		http.Error(w, "too many active proxy requests", http.StatusTooManyRequests)
		return
	}
	defer p.releaseTunnel(sandboxID, nil)

	p.mu.Lock()
	tr := p.tr
	entry := p.entries[sandboxID]
	p.mu.Unlock()
	if tr == nil {
		http.Error(w, "proxy shutting down", http.StatusServiceUnavailable)
		return
	}
	timeout := p.idleTimeout
	if timeout <= 0 {
		timeout = defaultSandboxProxyIdleTimeout
	}
	reqCtx, cancelReq := combineSandboxCtx(r.Context(), entry.ctx, timeout)
	defer cancelReq()

	outReq := r.Clone(reqCtx)
	outReq.RequestURI = ""
	outReq.URL.User = nil
	outReq.Host = r.URL.Host
	outReq.Header.Del("Host")
	for _, h := range proxyHopHeaders {
		outReq.Header.Del(h)
	}
	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, netguard.ErrNotAllowed) {
			http.Error(w, "egress destination address not allowed", http.StatusForbidden)
			return
		}
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// bridgeTCPIdle copies traffic bidirectionally with idle read/write deadlines so abandoned
// CONNECT tunnels and preview connections cannot hold sockets and goroutines indefinitely.
func bridgeTCPIdle(clientConn net.Conn, clientReader io.Reader, upConn net.Conn, idleTimeout time.Duration) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		idleCopy(upConn, clientReader, clientConn, idleTimeout)
		if cw, ok := upConn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		idleCopy(clientConn, upConn, upConn, idleTimeout)
		if cw, ok := clientConn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	wg.Wait()
	_ = clientConn.Close()
	_ = upConn.Close()
}

func idleCopy(dst net.Conn, src io.Reader, srcConn net.Conn, timeout time.Duration) {
	bufPtr := sandboxTunnelBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer sandboxTunnelBufPool.Put(bufPtr)

	refreshEvery := timeout / 4
	var lastRefresh time.Time
	refreshDeadlines := func(now time.Time) {
		if timeout <= 0 {
			return
		}
		if !lastRefresh.IsZero() && now.Sub(lastRefresh) < refreshEvery {
			return
		}
		dl := now.Add(timeout)
		if srcConn != nil {
			_ = srcConn.SetReadDeadline(dl)
		}
		_ = dst.SetWriteDeadline(dl)
		lastRefresh = now
	}

	for {
		if timeout > 0 {
			refreshDeadlines(time.Now())
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			if timeout > 0 {
				refreshDeadlines(time.Now())
			}
			nw, werr := dst.Write(buf[:nr])
			if werr != nil || nw != nr {
				return
			}
		}
		if rerr != nil {
			return
		}
	}
}
