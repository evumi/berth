// Package panelrelay is the ingress node's loopback reverse proxy in front of the panel. Traefik
// routes the panel hostnames here, so a request that arrives while the panel is being moved waits
// for a healthy backend instead of failing with 502.
package panelrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agent/handover"
	"github.com/evumi/berth/internal/agentpb"
)

const (
	maxBackends       = 9 // node-local primary plus eight standby origins
	defaultHealthPath = "/api/v1/healthz"
	dialTimeout       = 2 * time.Second
	// dialFailureThreshold is how many consecutive failures to reach a backend (request dials
	// and probe transport errors count together) take it out of rotation. One refused or
	// timed-out dial is network noise; moving on it would hand the request, a write perhaps,
	// to the next panel, and two panels taking writes are two SQLite databases. An explicit
	// non-200 readiness answer still takes effect at once: the panel itself said it is not
	// ready.
	dialFailureThreshold = 3
)

var (
	errUnavailable = errors.New("panel unavailable")
	errNoBackend   = fmt.Errorf("%w: no panel is configured", errUnavailable)
	errOverloaded  = fmt.Errorf("%w: too many requests are waiting", errUnavailable)
	errWaitTimeout = fmt.Errorf("%w: no panel became healthy in time", errUnavailable)
	errNotHealthy  = fmt.Errorf("%w: no panel is healthy", errUnavailable)
)

// Config configures the relay. Zero values get defaults.
type Config struct {
	// Addr is the loopback listen address (default 127.0.0.1:18091).
	Addr string
	// StateFile keeps the backend list across restarts (JSON, 0600). Empty: not persisted.
	StateFile     string
	Log           *slog.Logger
	MaxWaiting    int           // requests that may wait for a panel at once (1024)
	MaxWait       time.Duration // longest a request waits for a panel (60 s)
	ProbeInterval time.Duration // health check period (1 s)
	ProbeTimeout  time.Duration // one health check's deadline (2 s)
}

// Relay is the panel relay. Create it with New; it is safe for concurrent use.
type Relay struct {
	cfg            Config
	log            *slog.Logger
	proxy          *httputil.ReverseProxy
	proxyTransport *http.Transport
	probeClient    *http.Client

	applyMu sync.Mutex // serializes Apply, persistence included

	mu              sync.Mutex
	backends        []*backend
	healthPath      string
	changed         chan struct{} // closed and replaced when the health or the list changes
	runCtx          context.Context
	stopProbes      context.CancelFunc
	waiting         atomic.Int64
	activeOrigin    atomic.Pointer[string] // first healthy backend origin; nil when none healthy
	hasDialFailures atomic.Bool            // true when any backend has dialFailures > 0
}

type backend struct {
	origin       string // scheme://host:port
	healthy      bool   // guarded by Relay.mu; only a successful readiness probe sets it true
	dialFailures int    // consecutive failures to reach it while healthy; guarded by Relay.mu

	// The streak that takes a backend out, for the log: when and why the first failure of
	// the current streak happened, and (once it is out) when it went down. Guarded by Relay.mu.
	firstFail   time.Time
	firstReason string
	downSince   time.Time
}

// BackendStatus is one backend and whether requests may go to it now.
type BackendStatus struct {
	Origin  string
	Healthy bool
}

// New returns a relay with the backend list from cfg.StateFile, if it has one.
func New(cfg Config) *Relay {
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:18091"
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.MaxWaiting <= 0 {
		cfg.MaxWaiting = 1024
	}
	if cfg.MaxWait <= 0 {
		cfg.MaxWait = 60 * time.Second
	}
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = time.Second
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 2 * time.Second
	}
	pt := newTransport()
	nka := newNoKeepAliveTransport()
	r := &Relay{
		cfg:            cfg,
		log:            cfg.Log,
		changed:        make(chan struct{}),
		proxyTransport: pt,
		probeClient:    &http.Client{Timeout: cfg.ProbeTimeout, Transport: newProbeTransport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	r.proxy = &httputil.ReverseProxy{
		Rewrite:       rewrite,
		Transport:     &relayTransport{r: r, base: pt, noKeepAlive: nka},
		FlushInterval: -1,
		ErrorHandler:  r.handleError,
		ErrorLog:      slog.NewLogLogger(cfg.Log.Handler(), slog.LevelWarn),
	}
	r.loadState()
	return r
}

// newTransport keeps a bounded idle pool for proxied requests; idle connections are flushed
// whenever the active origin switches or a transport error occurs.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		DisableKeepAlives:     false,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       30 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// newNoKeepAliveTransport dials fresh per request for non-idempotent or body-bearing requests
// so a newly-dead primary fails at dial time (allowing clean failover) instead of hitting EOF/reset
// on a stale pooled socket and returning 502.
func newNoKeepAliveTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		DisableKeepAlives:     true,
		ExpectContinueTimeout: time.Second,
	}
}

// newProbeTransport dials each readiness probe fresh so health checks never reuse a stale socket.
func newProbeTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: dialTimeout}).DialContext,
		DisableKeepAlives:     true,
		ExpectContinueTimeout: time.Second,
	}
}

// URL is what Traefik dials.
func (r *Relay) URL() string { return "http://" + r.cfg.Addr }

// Listen binds cfg.Addr, which must be loopback. The socket survives a self-update restart.
func (r *Relay) Listen() (net.Listener, error) {
	ap, err := netip.ParseAddrPort(r.cfg.Addr)
	if err != nil || !ap.Addr().IsLoopback() {
		return nil, fmt.Errorf("panel relay: listen address must be a loopback ip:port, got %q", r.cfg.Addr)
	}
	return handover.Listen("panel-relay", r.cfg.Addr)
}

// Serve proxies requests on ln and probes the backends until ctx ends.
func (r *Relay) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.mu.Lock()
	r.runCtx = ctx
	r.restartProbesLocked()
	r.mu.Unlock()
	hs := &http.Server{Handler: r.proxy, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := hs.Shutdown(sc); err != nil {
			_ = hs.Close()
		}
	}()
	err := hs.Serve(ln)
	cancel()
	<-stopped
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Apply replaces the backend list and health path, restarts the probes and saves them for the
// next start. A bad backend refuses the whole list: the panel's list is the one that routes
// requests.
func (r *Relay) Apply(pr *agentpb.PanelRelay) error {
	origins, err := parseBackends(pr.GetBackends())
	if err != nil {
		return err
	}
	healthPath, err := parseHealthPath(pr.GetHealthPath())
	if err != nil {
		return err
	}
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	r.mu.Lock()
	originChanged := r.setBackendsLocked(origins, healthPath)
	r.mu.Unlock()
	if originChanged {
		r.closeIdle()
	}
	// The list serves from memory; a state file that cannot be written only costs the next
	// restart its head start. The Routes command this belongs to must not fail on it.
	if err := r.save(origins, healthPath); err != nil {
		r.log.Warn("panel relay: backends applied but not persisted", "err", err)
	}
	return nil
}

// Status reports the backends and their health, for logging.
func (r *Relay) Status() []BackendStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]BackendStatus, 0, len(r.backends))
	for _, b := range r.backends {
		out = append(out, BackendStatus{Origin: b.origin, Healthy: b.healthy})
	}
	return out
}

func parseBackends(list []string) ([]string, error) {
	if len(list) > maxBackends {
		return nil, fmt.Errorf("panel relay: %d backends, at most %d", len(list), maxBackends)
	}
	origins := make([]string, 0, len(list))
	for _, raw := range list {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, fmt.Errorf("panel relay: invalid backend %q: want an http(s) origin", raw)
		}
		if u.Scheme == "http" && !plainHTTPAllowed(u.Hostname()) {
			// The panel validates this too; the relay refuses on its own so no pushed list can
			// send session cookies in clear over a public path.
			return nil, fmt.Errorf("panel relay: invalid backend %q: plain http is only accepted toward loopback, private, link-local or tailnet addresses", raw)
		}
		origins = append(origins, u.Scheme+"://"+u.Host)
	}
	return origins, nil
}

// cgnatPrefix is the tailnet IPv4 range (100.64.0.0/10), which netip's IsPrivate leaves out.
var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// plainHTTPAllowed mirrors routing.PlainHTTPAllowed: a literal operator-network address.
func plainHTTPAllowed(host string) bool {
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnatPrefix.Contains(ip)
}

func parseHealthPath(p string) (string, error) {
	if p == "" {
		return defaultHealthPath, nil
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "?#") {
		return "", fmt.Errorf("panel relay: invalid health path %q", p)
	}
	return p, nil
}

// setBackendsLocked keeps the health of backends that stay in the list, so a re-push does not
// send requests to a draining panel while the probes catch up.
func (r *Relay) setBackendsLocked(origins []string, healthPath string) bool {
	known := map[string]bool{}
	if healthPath == r.healthPath {
		for _, b := range r.backends {
			known[b.origin] = b.healthy
		}
	}
	list := make([]*backend, 0, len(origins))
	for _, o := range origins {
		list = append(list, &backend{origin: o, healthy: known[o]})
	}
	r.backends = list
	r.healthPath = healthPath
	originChanged := r.syncActiveLocked()
	r.restartProbesLocked()
	r.notifyLocked()
	return originChanged
}

func (r *Relay) syncActiveLocked() bool {
	var next *string
	anyFail := false
	for _, b := range r.backends {
		if b.healthy && next == nil {
			o := b.origin
			next = &o
		}
		if b.dialFailures > 0 {
			anyFail = true
		}
	}
	r.hasDialFailures.Store(anyFail)
	prev := r.activeOrigin.Swap(next)
	if prev == nil && next == nil {
		return false
	}
	if prev != nil && next != nil && *prev == *next {
		return false
	}
	return true
}

func (r *Relay) closeIdle() {
	if r.proxyTransport != nil {
		r.proxyTransport.CloseIdleConnections()
	}
}

// restartProbesLocked stops the probes of the previous list and starts one per backend.
func (r *Relay) restartProbesLocked() {
	if r.stopProbes != nil {
		r.stopProbes()
		r.stopProbes = nil
	}
	if r.runCtx == nil {
		return
	}
	ctx, cancel := context.WithCancel(r.runCtx)
	r.stopProbes = cancel
	for _, b := range r.backends {
		go r.probe(ctx, b, r.healthPath)
	}
}

func (r *Relay) notifyLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *Relay) probe(ctx context.Context, b *backend, healthPath string) {
	t := time.NewTicker(r.cfg.ProbeInterval)
	defer t.Stop()
	for {
		switch ok, answered, reason, took := r.checkHealth(ctx, b.origin+healthPath); {
		case ok:
			r.setHealth(ctx, b, true)
		case answered:
			r.setHealth(ctx, b, false)
		default:
			r.noteUnreachable(ctx, b, reason, took)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Probe failure reasons, from how far the probe got.
const (
	reasonConnect  = "connect"  // no TCP connection: timeout, no route or unreachable
	reasonRefused  = "refused"  // the host answered the SYN with a reset
	reasonResponse = "response" // connected, but no answer in time
	reasonReset    = "reset"    // the connection was reset
	reasonError    = "error"    // anything else
	reasonDial     = "dial"     // a proxied request's dial failed (no probe detail)
)

// classifyProbeError names why a probe got no answer. connected is whether a TCP connection
// was established before the failure.
func classifyProbeError(err error, connected bool) string {
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return reasonRefused
	case errors.Is(err, syscall.ECONNRESET):
		return reasonReset
	case !connected:
		return reasonConnect
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		return reasonResponse
	default:
		return reasonError
	}
}

// checkHealth reports whether the panel answered 200 (ready) and whether it answered at all:
// 503 means it is draining or a standby, no answer means it could not be reached. For no
// answer, reason says how far the probe got and took how long it ran.
func (r *Relay) checkHealth(ctx context.Context, target string) (ok, answered bool, reason string, took time.Duration) {
	start := time.Now()
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false, false, reasonError, time.Since(start)
	}
	resp, err := r.probeClient.Do(req)
	if err != nil {
		return false, false, classifyProbeError(err, connected.Load()), time.Since(start)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK, true, "", time.Since(start)
}

// setHealth applies an explicit readiness answer. A ready answer also forgets the backend's
// dial failures.
func (r *Relay) setHealth(ctx context.Context, b *backend, ok bool) {
	r.mu.Lock()
	// A probe from a list that was replaced must not change the new list's backends.
	if ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	if ok {
		b.dialFailures = 0
	}
	if b.healthy == ok {
		r.syncActiveLocked()
		r.mu.Unlock()
		return
	}
	b.healthy = ok
	originChanged := r.syncActiveLocked()
	attrs := []any{"backend", b.origin, "healthy", ok}
	if ok && !b.downSince.IsZero() {
		attrs = append(attrs, "down", time.Since(b.downSince).Round(time.Millisecond))
		b.downSince = time.Time{}
	}
	r.log.Info("panel relay: backend health changed", attrs...)
	if ok {
		r.notifyLocked()
	}
	r.mu.Unlock()
	if originChanged {
		r.closeIdle()
	}
}

// noteUnreachable counts a probe that got no answer; see unreachableLocked.
func (r *Relay) noteUnreachable(ctx context.Context, b *backend, reason string, took time.Duration) {
	r.mu.Lock()
	if ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	originChanged := r.unreachableLocked(b, reason, took)
	r.mu.Unlock()
	if originChanged {
		r.closeIdle()
	}
}

// noteDialFailure counts a request whose dial to origin failed; see unreachableLocked.
func (r *Relay) noteDialFailure(origin string) {
	r.mu.Lock()
	originChanged := false
	for _, b := range r.backends {
		if b.origin == origin {
			if r.unreachableLocked(b, reasonDial, 0) {
				originChanged = true
			}
		}
	}
	r.mu.Unlock()
	if originChanged {
		r.closeIdle()
	}
}

// noteDialSuccess forgets origin's dial failures: it answered.
func (r *Relay) noteDialSuccess(origin string) {
	if !r.hasDialFailures.Load() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range r.backends {
		if b.origin == origin {
			b.dialFailures = 0
		}
	}
	r.syncActiveLocked()
}

// unreachableLocked takes a healthy backend out of rotation once dialFailureThreshold
// consecutive attempts failed to reach it; the probes bring it back.
func (r *Relay) unreachableLocked(b *backend, reason string, took time.Duration) bool {
	if !b.healthy {
		b.dialFailures = 0
		return r.syncActiveLocked()
	}
	if b.dialFailures == 0 {
		// When the failed attempt began: the closest this node gets to when the path broke.
		b.firstFail, b.firstReason = time.Now().Add(-took), reason
	}
	b.dialFailures++
	if b.dialFailures < dialFailureThreshold {
		r.syncActiveLocked()
		attrs := []any{"backend", b.origin, "failures", b.dialFailures, "reason", reason}
		if took > 0 {
			attrs = append(attrs, "took", took.Round(time.Millisecond))
		}
		r.log.Info("panel relay: backend did not answer", attrs...)
		return false
	}
	b.healthy = false
	b.dialFailures = 0
	b.downSince = b.firstFail
	originChanged := r.syncActiveLocked()
	r.log.Warn("panel relay: backend unreachable", "backend", b.origin, "reason", reason,
		"first_failure", b.firstFail.UTC().Format(time.RFC3339Nano), "first_reason", b.firstReason)
	return originChanged
}

// pick returns the first healthy backend in list order (the running panel, then the standbys),
// waiting while none is: at most MaxWait, at most MaxWaiting requests at once, and never past
// ctx. Never spread: two healthy panels are two SQLite writers, so a standby only takes
// requests while every origin before it is down. Without wait it fails at once instead.
func (r *Relay) pick(ctx context.Context, wait bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if orig := r.activeOrigin.Load(); orig != nil {
		return *orig, nil
	}
	waiting := false
	var timer *time.Timer
	defer func() {
		if waiting {
			r.waiting.Add(-1)
			timer.Stop()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		r.mu.Lock()
		if len(r.backends) == 0 {
			r.mu.Unlock()
			return "", errNoBackend
		}
		for _, b := range r.backends {
			if b.healthy {
				r.mu.Unlock()
				return b.origin, nil
			}
		}
		ch := r.changed
		r.mu.Unlock()
		if !wait {
			return "", errNotHealthy
		}

		if !waiting {
			if r.waiting.Add(1) > int64(r.cfg.MaxWaiting) {
				r.waiting.Add(-1)
				return "", errOverloaded
			}
			waiting = true
			timer = time.NewTimer(r.cfg.MaxWait)
		}
		select {
		case <-ch:
		case <-timer.C:
			return "", errWaitTimeout
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// stateFile is the persisted backend list.
type stateFile struct {
	Backends   []string `json:"backends"`
	HealthPath string   `json:"health_path"`
}

func (r *Relay) loadState() {
	if r.cfg.StateFile == "" {
		return
	}
	b, err := os.ReadFile(r.cfg.StateFile)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		r.log.Warn("panel relay: read state", "err", err)
		return
	}
	var s stateFile
	if err := json.Unmarshal(b, &s); err != nil {
		r.log.Warn("panel relay: state file is corrupt; waiting for the panel to push backends", "err", err)
		return
	}
	origins, err := parseBackends(s.Backends)
	if err != nil {
		r.log.Warn("panel relay: state file has invalid backends; ignored", "err", err)
		return
	}
	healthPath, err := parseHealthPath(s.HealthPath)
	if err != nil {
		healthPath = defaultHealthPath
	}
	r.setBackendsLocked(origins, healthPath)
}

func (r *Relay) save(origins []string, healthPath string) error {
	if r.cfg.StateFile == "" {
		return nil
	}
	b, err := json.Marshal(stateFile{Backends: origins, HealthPath: healthPath})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.cfg.StateFile), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(r.cfg.StateFile, b, 0o600)
}
