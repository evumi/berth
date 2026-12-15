package scaletozero

import (
	"context"
	"encoding/json"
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
)

const (
	hostCacheTTL   = 5 * time.Second
	wakeCooldown   = 5 * time.Second
	maxSyncWaiters = 64
)

type hostEntry struct {
	orgID       string
	envID       string
	serviceID   string
	serviceName string
	sleeping    bool
	wakeTimeout time.Duration
}

type hostCache struct {
	mu    sync.Mutex
	at    time.Time
	hosts map[string]hostEntry
}

func (c *hostCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

func (m *Manager) serviceHost(ctx context.Context, host string) (hostEntry, bool) {
	c := &m.hosts
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.now().Sub(c.at) > hostCacheTTL || c.hosts == nil {
		if m.cfg.Store == nil {
			return hostEntry{}, false
		}
		all, err := m.cfg.Store.System().AllDomains(ctx)
		if err != nil {
			m.log.Warn("scale-to-zero wake: load domains", "err", err)
			return hostEntry{}, false
		}
		hosts := map[string]hostEntry{}
		svcs := map[string]*core.Service{}
		envs := map[string]*core.Environment{}
		for _, d := range all {
			if d.StorageEndpoint || d.StorageBucket != "" {
				continue
			}
			e, ok := envs[d.EnvironmentID]
			if !ok {
				e, _ = m.cfg.Store.Org(d.OrgID).Environment(ctx, d.EnvironmentID)
				envs[d.EnvironmentID] = e
			}
			if e == nil || e.Kind != core.EnvProduction || e.Status != core.EnvActive {
				continue
			}
			s, ok := svcs[d.ServiceID]
			if !ok {
				s, _ = m.cfg.Store.Org(d.OrgID).Service(ctx, d.ServiceID)
				svcs[d.ServiceID] = s
			}
			if s == nil || s.Deleting || s.Paused || !s.ScaleToZeroActive() {
				continue
			}
			wt := time.Duration(core.ScaleToZeroDefaultWakeTimeout) * time.Second
			if s.ScaleToZero != nil && s.ScaleToZero.WakeTimeoutSecs > 0 {
				wt = time.Duration(s.ScaleToZero.WakeTimeoutSecs) * time.Second
			}
			hosts[strings.ToLower(d.Hostname)] = hostEntry{
				orgID:       d.OrgID,
				envID:       d.EnvironmentID,
				serviceID:   s.ID,
				serviceName: s.Name,
				sleeping:    s.Sleeping,
				wakeTimeout: wt,
			}
		}
		c.hosts, c.at = hosts, m.now()
	}
	h, ok := c.hosts[host]
	return h, ok
}

func (m *Manager) triggerWakeAsync(orgID, serviceID string) {
	if m.cfg.Controller == nil {
		return
	}
	now := m.now()
	m.mu.Lock()
	if last, ok := m.lastWake[serviceID]; ok && now.Sub(last) < wakeCooldown {
		m.mu.Unlock()
		return
	}
	m.lastWake[serviceID] = now
	m.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, _, err := m.cfg.Controller.WakeService(ctx, orgID, serviceID, "auto-wake"); err != nil {
			m.log.Warn("scale-to-zero auto-wake failed", "org", orgID, "service", serviceID, "err", err)
		} else {
			m.hosts.invalidate()
		}
	}()
}

// WakeHandler intercepts requests routed to the panel for sleeping or waking Scale-to-Zero
// production hostnames, triggers a coalesced zero-rebuild wake deployment, and:
//   - for browsers (GET/HEAD accepting text/html): returns an auto-refreshing wake page immediately
//   - for non-browser API / webhook callers: holds the connection up to wake_timeout_seconds and
//     transparently reverse-proxies to the woken instance once healthy (falling back to 503
//     Retry-After: 2 on timeout, waiter saturation, or when X-Berth-No-Wait: 1 is set).
func (m *Manager) WakeHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
			next.ServeHTTP(w, r)
			return
		}
		e, ok := m.serviceHost(r.Context(), host)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		m.triggerWakeAsync(e.orgID, e.serviceID)
		if !wantsHTML(r) && r.Header.Get("X-Berth-No-Wait") != "1" {
			if m.holdAndProxy(w, r, e) {
				return
			}
		}
		writeAutoWakeResponse(w, r, e.serviceName)
	})
}

func (m *Manager) acquireWaiter(serviceID string) (func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.waiters[serviceID] >= maxSyncWaiters {
		return nil, false
	}
	m.waiters[serviceID]++
	return func() {
		m.mu.Lock()
		if m.waiters[serviceID] > 1 {
			m.waiters[serviceID]--
		} else {
			delete(m.waiters, serviceID)
		}
		m.mu.Unlock()
	}, true
}

// holdAndProxy blocks up to e.wakeTimeout until a healthy routable production instance appears,
// then proxies r directly to that backend. Returns false if the caller should receive 503.
func (m *Manager) holdAndProxy(w http.ResponseWriter, r *http.Request, e hostEntry) bool {
	if m.cfg.Store == nil || e.envID == "" {
		return false
	}
	release, ok := m.acquireWaiter(e.serviceID)
	if !ok {
		return false
	}
	defer release()

	timeout := e.wakeTimeout
	if timeout <= 0 {
		timeout = time.Duration(core.ScaleToZeroDefaultWakeTimeout) * time.Second
	}
	if m.cfg.WakeHoldTimeout > 0 && m.cfg.WakeHoldTimeout < timeout {
		timeout = m.cfg.WakeHoldTimeout
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	backend := m.waitForHealthyBackend(ctx, e.orgID, e.serviceID, e.envID)
	if backend == "" {
		return false
	}

	target := &url.URL{Scheme: "http", Host: backend}
	tr := m.cfg.ProxyTransport
	if tr == nil {
		tr = defaultWakeTransport
	}
	proxyFailed := false
	rp := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			for k := range pr.Out.Header {
				n := strings.ReplaceAll(strings.ToLower(k), "_", "-")
				if strings.HasPrefix(n, "x-berth-") {
					delete(pr.Out.Header, k)
				}
			}
			pr.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Set("X-Berth-Woke", "1")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			proxyFailed = true
			m.log.Warn("scale-to-zero wake proxy failed", "service", e.serviceID, "backend", backend, "err", err)
		},
	}
	rp.ServeHTTP(w, r)
	if proxyFailed {
		return false
	}
	_ = m.cfg.Store.Org(e.orgID).UpdateServiceLastActive(context.Background(), e.serviceID, m.now())
	return true
}

var defaultWakeTransport = &http.Transport{
	Proxy:                 nil,
	DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	MaxIdleConns:          128,
	IdleConnTimeout:       60 * time.Second,
	ResponseHeaderTimeout: 30 * time.Second,
}

func (m *Manager) waitForHealthyBackend(ctx context.Context, orgID, serviceID, envID string) string {
	os := m.cfg.Store.Org(orgID)
	check := func() (addr string, abort bool) {
		insts, err := os.ServiceInstances(ctx, serviceID, envID)
		if err != nil {
			return "", false
		}
		for _, i := range insts {
			if i.State != core.InstanceHealthy || i.Weight <= 0 || i.BackendAddr == "" {
				continue
			}
			ap, err := netip.ParseAddrPort(i.BackendAddr)
			if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() || ap.Addr().IsLinkLocalUnicast() {
				continue
			}
			return ap.String(), false
		}
		svc, err := os.Service(ctx, serviceID)
		if err != nil || svc.Deleting || svc.Paused {
			return "", true
		}
		return "", false
	}
	if addr, abort := check(); addr != "" || abort {
		return addr
	}
	ticker := time.NewTicker(m.cfg.WakePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ""
		case <-ticker.C:
			if addr, abort := check(); addr != "" || abort {
				return addr
			}
		}
	}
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
	name := html.EscapeString(strings.TrimSpace(serviceName))
	if name == "" {
		name = "Service"
	}
	page := strings.ReplaceAll(autoWakeHTML, "{{name}}", name)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusServiceUnavailable)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(page))
	}
}

const autoWakeHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="2">
<meta name="robots" content="noindex,nofollow">
<title>Waking {{name}}…</title>
<style>
:root { color-scheme: light dark; --bg: #f7f7f8; --fg: #1d1d1f; --muted: #6e6e73; --accent: #3b82f6; }
@media (prefers-color-scheme: dark) { :root { --bg: #111113; --fg: #f2f2f2; --muted: #a1a1a6; } }
body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: var(--bg); color: var(--fg);
  font: 16px/1.5 system-ui, -apple-system, "PingFang SC", "Microsoft YaHei", sans-serif; }
main { max-width: 30rem; padding: 2rem 1rem; text-align: center; }
h1 { font-size: 1.35rem; margin: 1rem 0 .5rem; }
p { color: var(--muted); margin: .25rem 0; }
.spin { width: 2.25rem; height: 2.25rem; margin: 0 auto; border-radius: 50%; border: 3px solid color-mix(in srgb, var(--accent) 25%, transparent);
  border-top-color: var(--accent); animation: s 1s linear infinite; }
@keyframes s { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .spin { animation: none; } }
</style>
</head>
<body><main>
<div class="spin" aria-hidden="true"></div>
<h1>正在唤醒 {{name}}…</h1>
<p>服务已按需自动启动，就绪后页面将自动刷新。</p>
<p>Waking from idle sleep. This page refreshes automatically once ready.</p>
</main></body>
</html>
`
