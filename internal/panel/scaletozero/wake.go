package scaletozero

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/panel/routing"
)

const (
	hostCacheTTL         = 5 * time.Second
	wakeBaseCooldown     = 5 * time.Second
	wakeMaxBackoff       = 60 * time.Second
	maxSyncWaiters       = 64
	maxGlobalSyncWaiters = 256
)

type hostEntry struct {
	orgID           string
	envID           string
	serviceID       string
	serviceName     string
	sleeping        bool
	waking          bool
	hasEdgeSecurity bool // true if preview-gate, WAF, Attack Mode, scripts, or redirects apply
	wakeTimeout     time.Duration
}

type hostCache struct {
	mu         sync.RWMutex
	rebuilding sync.Mutex
	at         time.Time
	hosts      map[string]hostEntry
}

func (c *hostCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

func (m *Manager) serviceHost(host string) (hostEntry, bool) {
	if host == "" {
		return hostEntry{}, false
	}
	if m.cfg.PanelHosts != nil {
		for _, ph := range m.cfg.PanelHosts() {
			if normalizeHost(ph) == host {
				return hostEntry{}, false
			}
		}
	}
	c := &m.hosts
	c.mu.RLock()
	if c.hosts != nil && m.now().Sub(c.at) <= hostCacheTTL {
		h, ok := c.hosts[host]
		c.mu.RUnlock()
		return h, ok
	}
	c.mu.RUnlock()

	c.rebuilding.Lock()
	defer c.rebuilding.Unlock()
	c.mu.RLock()
	if c.hosts != nil && m.now().Sub(c.at) <= hostCacheTTL {
		h, ok := c.hosts[host]
		c.mu.RUnlock()
		return h, ok
	}
	c.mu.RUnlock()

	if m.cfg.Store == nil {
		return hostEntry{}, false
	}
	// Detached bounded context so an individual client cancellation never poisons the shared host cache.
	rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hosts, err := m.buildHostTable(rctx)
	if err != nil {
		m.log.Warn("scale-to-zero wake: rebuild host table failed", "err", err)
		c.mu.RLock()
		h, ok := c.hosts[host]
		c.mu.RUnlock()
		return h, ok
	}

	c.mu.Lock()
	c.hosts, c.at = hosts, m.now()
	h, ok := c.hosts[host]
	c.mu.Unlock()
	return h, ok
}

func (m *Manager) buildHostTable(ctx context.Context) (map[string]hostEntry, error) {
	all, err := m.cfg.Store.System().AllDomains(ctx)
	if err != nil {
		return nil, err
	}
	var platformWAF core.WAFPlatform
	if raw, werr := m.cfg.Store.System().SystemSetting(ctx, "waf"); werr == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &platformWAF)
	}

	hosts := map[string]hostEntry{}
	svcs := map[string]*core.Service{}
	envs := map[string]*core.Environment{}
	projs := map[string]*core.Project{}
	projWAF := map[string]*core.WAFSettings{}
	projScripts := map[string]bool{}
	svcRedirects := map[string]bool{}
	svcWaking := map[string]bool{}

	for _, d := range all {
		if d.StorageEndpoint || d.StorageBucket != "" {
			continue
		}
		os := m.cfg.Store.Org(d.OrgID)
		e, ok := envs[d.EnvironmentID]
		if !ok {
			var eerr error
			e, eerr = os.Environment(ctx, d.EnvironmentID)
			if errors.Is(eerr, core.ErrNotFound) {
				e = nil
			} else if eerr != nil {
				return nil, eerr
			}
			envs[d.EnvironmentID] = e
		}
		if e == nil || e.Kind != core.EnvProduction || e.Status != core.EnvActive {
			continue
		}
		s, ok := svcs[d.ServiceID]
		if !ok {
			var serr error
			s, serr = os.Service(ctx, d.ServiceID)
			if errors.Is(serr, core.ErrNotFound) {
				s = nil
			} else if serr != nil {
				return nil, serr
			}
			svcs[d.ServiceID] = s
		}
		if s == nil || s.Deleting || s.Paused || !s.Public || !s.ScaleToZeroActive() {
			continue
		}
		// Only track sleeping services or services with an active wake deployment so live services
		// are never intercepted by WakeHandler (preventing direct-to-panel proxy bypasses).
		waking := false
		if !s.Sleeping {
			var seen bool
			waking, seen = svcWaking[s.ID]
			if !seen {
				deps, derr := os.Deployments(ctx, s.ID, e.ID, 5)
				if derr != nil {
					return nil, derr
				}
				for i := range deps {
					if deps[i].Trigger == core.TriggerWake && deps[i].InProgress() {
						waking = true
						break
					}
				}
				svcWaking[s.ID] = waking
			}
			if !waking {
				continue
			}
		}

		// Determine if any edge security or routing policy applies to this host (fail-closed:
		// never proxy directly from the panel when Edge must enforce protection, WAF, PoW, scripts, or redirects).
		hasEdgeSec := false
		p, ok := projs[s.ProjectID]
		if !ok {
			var perr error
			p, perr = os.Project(ctx, s.ProjectID)
			if errors.Is(perr, core.ErrNotFound) {
				p = nil
			} else if perr != nil {
				return nil, perr
			}
			projs[s.ProjectID] = p
		}
		if p != nil && p.Protection.Production {
			hasEdgeSec = true
		}
		if !hasEdgeSec {
			ws, ok := projWAF[s.ProjectID]
			if !ok {
				var werr error
				ws, werr = os.WAFSettings(ctx, s.ProjectID)
				if errors.Is(werr, core.ErrNotFound) {
					ws = nil
				} else if werr != nil {
					return nil, werr
				}
				projWAF[s.ProjectID] = ws
			}
			if ws != nil {
				if (platformWAF.Enabled && ws.Production.Enabled) ||
					// The edge grades nobody on a sleeping host, so the check by visitor does not count.
					routing.AttackModeEnforces(core.EffectiveAttackMode(*ws, core.EnvProduction)) {
					hasEdgeSec = true
				}
			}
		}
		if !hasEdgeSec {
			hasScr, ok := projScripts[s.ProjectID]
			if !ok {
				bindings, serr := os.ScriptBindings(ctx, s.ProjectID)
				if serr != nil && !errors.Is(serr, core.ErrNotFound) {
					return nil, serr
				}
				for _, b := range bindings {
					if b.Kind == "request" && b.VersionID != "" {
						hasScr = true
						break
					}
				}
				projScripts[s.ProjectID] = hasScr
			}
			if hasScr {
				hasEdgeSec = true
			}
		}
		if !hasEdgeSec {
			hasRed, ok := svcRedirects[s.ID]
			if !ok {
				reds, rerr := os.EdgeRedirects(ctx, s.ID)
				if rerr != nil && !errors.Is(rerr, core.ErrNotFound) {
					return nil, rerr
				}
				hasRed = len(reds) > 0
				svcRedirects[s.ID] = hasRed
			}
			if hasRed {
				hasEdgeSec = true
			}
		}

		wt := time.Duration(core.ScaleToZeroDefaultWakeTimeout) * time.Second
		if s.ScaleToZero != nil && s.ScaleToZero.WakeTimeoutSecs > 0 {
			wt = time.Duration(s.ScaleToZero.WakeTimeoutSecs) * time.Second
		}
		hosts[normalizeHost(d.Hostname)] = hostEntry{
			orgID:           d.OrgID,
			envID:           d.EnvironmentID,
			serviceID:       s.ID,
			serviceName:     s.Name,
			sleeping:        s.Sleeping,
			waking:          waking,
			hasEdgeSecurity: hasEdgeSec,
			wakeTimeout:     wt,
		}
	}
	return hosts, nil
}

func (m *Manager) triggerWakeAsync(orgID, serviceID string) {
	if m.cfg.Controller == nil {
		return
	}
	now := m.now()
	m.mu.Lock()
	st := m.wakeStates[serviceID]
	if st == nil {
		st = &wakeState{backoff: wakeBaseCooldown}
		m.wakeStates[serviceID] = st
	}
	if !st.lastAt.IsZero() && now.Sub(st.lastAt) < st.backoff {
		m.mu.Unlock()
		return
	}
	st.lastAt = now
	m.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			_, _, err = m.cfg.Controller.WakeService(ctx, orgID, serviceID, "auto-wake")
			if err == nil {
				m.mu.Lock()
				if cur := m.wakeStates[serviceID]; cur != nil {
					cur.failures = 0
					cur.backoff = wakeBaseCooldown
				}
				m.mu.Unlock()
				m.hosts.invalidate()
				return
			}
			// Retry briefly if SleepService is still finishing stopAll (errPauseBusy / conflict).
			if errors.Is(err, core.ErrConflict) && attempt < 2 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(500 * time.Millisecond):
					continue
				}
			}
			break
		}
		m.mu.Lock()
		if cur := m.wakeStates[serviceID]; cur != nil {
			cur.failures++
			next := wakeBaseCooldown << min(cur.failures, 4)
			if next > wakeMaxBackoff {
				next = wakeMaxBackoff
			}
			cur.backoff = next
		}
		m.mu.Unlock()
		m.log.Warn("scale-to-zero auto-wake failed", "org", orgID, "service", serviceID, "err", err)
	}()
}

// WakeHandler intercepts requests routed to the panel for sleeping or waking Scale-to-Zero
// production hostnames, triggers a coalesced zero-rebuild wake deployment, and:
//   - for browsers (GET/HEAD accepting text/html): returns an auto-refreshing wake page immediately
//   - for unprotected non-browser API / webhook callers: holds the connection up to
//     wake_timeout_seconds and transparently reverse-proxies to the woken instance once healthy
//     (falling back to 503 Retry-After: 2 on timeout, waiter saturation, WebSocket upgrade,
//     edge-protected/WAF/AttackMode hosts, or when X-Berth-No-Wait: 1 is set).
func (m *Manager) WakeHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") ||
			strings.HasPrefix(r.URL.Path, errorpage.Prefix) {
			next.ServeHTTP(w, r)
			return
		}
		host := normalizeHost(r.Host)
		e, ok := m.serviceHost(host)
		if !ok || (!e.sleeping && !e.waking) {
			next.ServeHTTP(w, r)
			return
		}
		m.triggerWakeAsync(e.orgID, e.serviceID)
		if !wantsHTML(r) && !e.hasEdgeSecurity && r.Header.Get("X-Berth-No-Wait") != "1" && !isUpgradeRequest(r) {
			if m.holdAndProxy(w, r, e) {
				return
			}
		}
		writeAutoWakeResponse(w, r, e.serviceName)
	})
}

func isUpgradeRequest(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("Upgrade")) != ""
}

func normalizeHost(raw string) string {
	h := strings.TrimSpace(raw)
	if strings.Contains(h, ":") {
		if split, _, err := net.SplitHostPort(h); err == nil {
			h = split
		}
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
}

func (m *Manager) acquireWaiter(serviceID string) (func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.globalWaiters >= maxGlobalSyncWaiters || m.waiters[serviceID] >= maxSyncWaiters {
		return nil, false
	}
	m.waiters[serviceID]++
	m.globalWaiters++
	released := false
	return func() {
		m.mu.Lock()
		if !released {
			released = true
			if m.globalWaiters > 0 {
				m.globalWaiters--
			}
			if m.waiters[serviceID] > 1 {
				m.waiters[serviceID]--
			} else {
				delete(m.waiters, serviceID)
			}
		}
		m.mu.Unlock()
	}, true
}

// wakeWatcher coalesces readiness polling across all concurrent waiters for one serviceID.
type wakeWatcher struct {
	done    chan struct{}
	backend string
	aborted bool
}

func (m *Manager) waitForHealthyBackend(ctx context.Context, orgID, serviceID, envID string, maxWait time.Duration) string {
	// Fast check without spawning a watcher.
	if addr, abort := m.probeHealthyBackend(ctx, orgID, serviceID, envID); addr != "" || abort {
		return addr
	}

	m.mu.Lock()
	w := m.watchers[serviceID]
	if w == nil {
		w = &wakeWatcher{done: make(chan struct{})}
		m.watchers[serviceID] = w
		watchCap := maxWait
		if watchCap < 30*time.Second {
			watchCap = 30 * time.Second
		}
		if watchCap > time.Duration(core.ScaleToZeroMaxWakeTimeout)*time.Second {
			watchCap = time.Duration(core.ScaleToZeroMaxWakeTimeout) * time.Second
		}
		go m.runWatcher(w, orgID, serviceID, envID, watchCap)
	}
	m.mu.Unlock()

	select {
	case <-w.done:
		return w.backend
	case <-ctx.Done():
		return ""
	}
}

func (m *Manager) runWatcher(w *wakeWatcher, orgID, serviceID, envID string, maxWait time.Duration) {
	defer func() {
		m.mu.Lock()
		if m.watchers[serviceID] == w {
			delete(m.watchers, serviceID)
		}
		m.mu.Unlock()
		close(w.done)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), maxWait)
	defer cancel()

	ticker := time.NewTicker(m.cfg.WakePollInterval)
	defer ticker.Stop()
	for {
		if addr, abort := m.probeHealthyBackend(ctx, orgID, serviceID, envID); addr != "" || abort {
			w.backend = addr
			w.aborted = abort
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// holdAndProxy blocks up to e.wakeTimeout until a healthy routable production instance appears,
// then proxies r directly to that backend. Returns false if the caller should receive 503 waking.
func (m *Manager) holdAndProxy(w http.ResponseWriter, r *http.Request, e hostEntry) bool {
	if m.cfg.Store == nil || e.envID == "" {
		return false
	}
	release, ok := m.acquireWaiter(e.serviceID)
	if !ok {
		return false
	}

	timeout := e.wakeTimeout
	if timeout <= 0 {
		timeout = time.Duration(core.ScaleToZeroDefaultWakeTimeout) * time.Second
	}
	if m.cfg.WakeHoldTimeout > 0 && m.cfg.WakeHoldTimeout < timeout {
		timeout = m.cfg.WakeHoldTimeout
	}

	waitCtx, cancel := context.WithTimeout(r.Context(), timeout)
	backend := m.waitForHealthyBackend(waitCtx, e.orgID, e.serviceID, e.envID, timeout)
	cancel()
	// Release the wake-waiter slot before streaming the proxied request/response so slow
	// responses cannot pin waiter capacity for other incoming requests.
	release()
	if backend == "" {
		return false
	}

	target := &url.URL{Scheme: "http", Host: backend}
	tr := m.cfg.ProxyTransport
	if tr == nil {
		tr = defaultWakeTransport
	}
	rp := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			// Preserve trusted ingress forwarding headers rather than letting SetXForwarded
			// downgrade X-Forwarded-Proto to http on TLS-terminated Traefik hops.
			if xfProto := pr.In.Header.Get("X-Forwarded-Proto"); xfProto != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", xfProto)
			} else if pr.In.TLS != nil {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			}
			if xfHost := pr.In.Header.Get("X-Forwarded-Host"); xfHost != "" {
				pr.Out.Header.Set("X-Forwarded-Host", xfHost)
			} else if pr.In.Host != "" {
				pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			}
			if xfFor := pr.In.Header.Get("X-Forwarded-For"); xfFor != "" {
				pr.Out.Header.Set("X-Forwarded-For", xfFor)
			}
			for k := range pr.Out.Header {
				n := strings.ReplaceAll(strings.ToLower(k), "_", "-")
				if strings.HasPrefix(n, "x-berth-") {
					delete(pr.Out.Header, k)
				}
			}
			stripBerthCookies(pr.Out.Header)
			stripBerthQueryTokens(pr.Out.URL)
		},
		ModifyResponse: func(resp *http.Response) error {
			stripBerthHeaders(resp.Header)
			stripBerthHeaders(resp.Trailer)
			resp.Header.Set("X-Berth-Woke", "1")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			m.log.Warn("scale-to-zero wake proxy failed", "service", e.serviceID, "backend", backend, "err", err)
			w.Header().Set("Cache-Control", "no-store")
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				http.Error(w, "upstream gateway timeout", http.StatusGatewayTimeout)
				return
			}
			http.Error(w, "upstream bad gateway", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
	_ = m.cfg.Store.Org(e.orgID).UpdateServiceLastActive(context.Background(), e.serviceID, m.now())
	m.hosts.invalidate()
	return true
}

func stripBerthHeaders(h http.Header) {
	for k := range h {
		n := strings.ReplaceAll(strings.ToLower(k), "_", "-")
		if strings.HasPrefix(n, "x-berth-") {
			delete(h, k)
		}
	}
}

func stripBerthCookies(h http.Header) {
	vals := h.Values("Cookie")
	if len(vals) == 0 {
		return
	}
	var keep []string
	for _, v := range vals {
		for _, part := range strings.Split(v, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			name, _, _ := strings.Cut(p, "=")
			n := strings.TrimPrefix(strings.TrimSpace(name), "__Host-")
			if strings.HasPrefix(n, "berth_") {
				continue
			}
			keep = append(keep, p)
		}
	}
	h.Del("Cookie")
	if len(keep) > 0 {
		h.Set("Cookie", strings.Join(keep, "; "))
	}
}

func stripBerthQueryTokens(u *url.URL) {
	if u == nil || u.RawQuery == "" {
		return
	}
	q := u.Query()
	changed := false
	for _, k := range []string{"_berth_share", "_berth_sandbox_token"} {
		if q.Has(k) {
			q.Del(k)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
}

var wakeDialer = &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}

var defaultWakeTransport = &http.Transport{
	Proxy: nil,
	DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		ap, err := netip.ParseAddrPort(addr)
		if err != nil || ap.Port() == 0 {
			return nil, errors.New("wake proxy: backend address must be literal IP:port")
		}
		ip := ap.Addr().Unmap()
		if !ip.IsValid() || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
			return nil, errors.New("wake proxy: disallowed backend address")
		}
		return wakeDialer.DialContext(ctx, network, netip.AddrPortFrom(ip, ap.Port()).String())
	},
	MaxIdleConns:          128,
	IdleConnTimeout:       60 * time.Second,
	ResponseHeaderTimeout: 30 * time.Second,
}

func (m *Manager) probeHealthyBackend(ctx context.Context, orgID, serviceID, envID string) (addr string, abort bool) {
	os := m.cfg.Store.Org(orgID)
	insts, err := os.ServiceInstances(ctx, serviceID, envID)
	if err != nil {
		return "", false
	}
	for _, i := range insts {
		if i.OrgID != orgID || i.ServiceID != serviceID || i.EnvironmentID != envID || i.State != core.InstanceHealthy || i.Weight <= 0 || i.BackendAddr == "" {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" {
			continue
		}
		ip := ap.Addr().Unmap()
		if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
			continue
		}
		// Verify the instance's node is online and its BackendIP matches BackendAddr (matching
		// storageproxy/proxy.go so remote worker loopback addresses can never SSRF the control node).
		n, err := m.cfg.Store.System().Node(ctx, i.NodeID)
		if err != nil || n == nil || n.ID != i.NodeID || n.Status != core.NodeOnline {
			continue
		}
		nodeIP, err := netip.ParseAddr(n.BackendIP)
		if err != nil || !nodeIP.IsValid() || nodeIP.Zone() != "" || nodeIP.IsUnspecified() || nodeIP.IsMulticast() || nodeIP.IsLinkLocalUnicast() || nodeIP.Unmap() != ip {
			continue
		}
		return netip.AddrPortFrom(ip, ap.Port()).String(), false
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil || svc.Deleting || svc.Paused {
		return "", true
	}
	return "", false
}

func wantsHTML(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	return strings.Contains(accept, "text/html") || strings.Contains(accept, "application/xhtml+xml")
}

func writeAutoWakeResponse(w http.ResponseWriter, r *http.Request, serviceName string) {
	h := w.Header()
	errorpage.SetCode(h, errorpage.PreviewSleeping)
	h.Set("Cache-Control", "no-store")
	h.Set("Retry-After", "2")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Berth-Waking", "1")
	if !wantsHTML(r) {
		h.Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method != http.MethodHead {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status":  "waking",
				"message": "Service is waking from idle sleep; please retry in a few seconds.",
			})
		}
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; base-uri 'none'; form-action 'none'")
	w.WriteHeader(http.StatusServiceUnavailable)
	if r.Method == http.MethodHead {
		return
	}
	safeName := html.EscapeString(strings.TrimSpace(serviceName))
	if safeName == "" {
		safeName = "Service"
	}
	_, _ = w.Write([]byte(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="robots" content="noindex,nofollow"><meta http-equiv="refresh" content="1"><title>Waking ` + safeName + `</title><style>:root{color-scheme:light dark}*{box-sizing:border-box}body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;font-family:system-ui,-apple-system,sans-serif;background:#fafaf9;color:#1c1917}@media(prefers-color-scheme:dark){body{background:#141312;color:#f5f5f4}.card{background:#1c1917;border-color:#292524}.muted{color:#a8a29e}}.card{max-width:420px;width:calc(100% - 32px);padding:28px;border:1px solid #e7e5e4;border-radius:12px;background:#fff;text-align:center}.spin{width:28px;height:28px;margin:0 auto 16px;border:2.5px solid #d6d3d1;border-top-color:currentColor;border-radius:50%;animation:s .8s linear infinite}@keyframes s{to{transform:rotate(360deg)}}h1{margin:0 0 8px;font-size:18px;font-weight:600}.muted{margin:0;font-size:14px;line-height:1.5;color:#57534e}</style></head><body><div class="card"><div class="spin" aria-hidden="true"></div><h1>Waking ` + safeName + `</h1><p class="muted">This service scaled to zero while idle and is starting up now. This page will refresh automatically in a moment.</p></div><script>setTimeout(function(){window.location.reload()},1000)</script></body></html>`))
}
