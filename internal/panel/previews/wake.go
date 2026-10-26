package previews

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Routing sends the hostnames of sleeping or starting previews to the panel (see
// routing.Input.Sleeping). WakeHandler recognizes them by Host, shows a small page that
// refreshes itself, and wakes a sleeping environment. Requests for any other host go to next.

type hostEntry struct {
	org, env string
	status   core.EnvStatus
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

const hostCacheTTL = 5 * time.Second

// previewHost returns the preview environment a hostname belongs to.
func (m *Manager) previewHost(ctx context.Context, host string) (hostEntry, bool) {
	c := &m.hosts
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) > hostCacheTTL || c.hosts == nil {
		all, err := m.d.Store.System().AllDomains(ctx)
		if err != nil {
			m.log.Warn("wake page: load domains", "err", err)
			return hostEntry{}, false
		}
		hosts := map[string]hostEntry{}
		envs := map[string]*core.Environment{}
		for _, d := range all {
			e, ok := envs[d.EnvironmentID]
			if !ok {
				e, _ = m.d.Store.Org(d.OrgID).Environment(ctx, d.EnvironmentID)
				envs[d.EnvironmentID] = e
			}
			if e == nil || e.Kind != core.EnvPreview || e.Status == core.EnvDeleted {
				continue
			}
			hosts[strings.ToLower(d.Hostname)] = hostEntry{org: d.OrgID, env: e.ID, status: e.Status}
		}
		c.hosts, c.at = hosts, time.Now()
	}
	h, ok := c.hosts[host]
	return h, ok
}

// WakeHandler serves the wake page for preview hostnames and passes everything else to next.
func (m *Manager) WakeHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		e, ok := m.previewHost(r.Context(), host)
		if !ok || strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
			next.ServeHTTP(w, r)
			return
		}
		if e.status == core.EnvSleeping {
			m.wakeAsync(e)
		}
		writeWakePage(w, e.status)
	})
}

// wakeAsync wakes an environment at most once per WakeCooldown, off the request path.
func (m *Manager) wakeAsync(e hostEntry) {
	m.mu.Lock()
	if last, ok := m.wakes[e.env]; ok && m.now().Sub(last) < m.cfg.WakeCooldown {
		m.mu.Unlock()
		return
	}
	m.wakes[e.env] = m.now()
	m.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, err := m.Wake(ctx, e.org, e.env); err != nil {
			m.log.Warn("wake preview from the wake page", "environment", e.env, "err", err)
		}
	}()
}

const wakeHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="5">
<title>{{title}}</title>
<style>
:root { color-scheme: light dark; --bg: #f7f7f8; --fg: #1d1d1f; --muted: #6e6e73; --accent: #3b82f6; }
@media (prefers-color-scheme: dark) { :root { --bg: #111113; --fg: #f2f2f2; --muted: #a1a1a6; } }
body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: var(--bg); color: var(--fg);
  font: 16px/1.5 system-ui, -apple-system, "PingFang SC", "Microsoft YaHei", sans-serif; }
main { max-width: 32rem; padding: 2rem 1rem; text-align: center; }
h1 { font-size: 1.4rem; margin: 1rem 0 .5rem; }
p { color: var(--muted); margin: .25rem 0; }
.spin { width: 2.5rem; height: 2.5rem; margin: 0 auto; border-radius: 50%; border: 3px solid color-mix(in srgb, var(--accent) 25%, transparent);
  border-top-color: var(--accent); animation: s 1s linear infinite; }
@keyframes s { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .spin { animation: none; } }
</style>
</head>
<body><main>
<div class="spin" aria-hidden="true"></div>
<h1>{{title}}</h1>
<p>{{line1}}</p>
<p>{{line2}}</p>
</main></body>
</html>
`

func writeWakePage(w http.ResponseWriter, st core.EnvStatus) {
	title, l1, l2 := "正在唤醒预览环境…", "这个预览环境因一段时间没有访问而进入休眠，正在重新启动。", "Waking up this preview. The page reloads by itself when it is ready."
	switch st {
	case core.EnvActive:
		title, l1, l2 = "正在启动预览环境…", "新版本正在部署，完成后此页面会自动刷新。", "This preview is starting. The page reloads by itself when it is ready."
	case core.EnvPending:
		title, l1, l2 = "预览环境等待批准", "这个拉取请求来自 fork，需要项目成员在 Berth 中批准后才会部署。", "This preview is waiting for a project member to approve it in Berth."
	}
	page := strings.NewReplacer("{{title}}", title, "{{line1}}", l1, "{{line2}}", l2).Replace(wakeHTML)
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Retry-After", "5")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(page))
}
