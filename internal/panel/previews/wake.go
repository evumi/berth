package previews

import (
	"context"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
)

// Routing sends the hostnames of sleeping or starting previews to the panel (see
// routing.Input.Sleeping). WakeHandler recognizes them by Host, shows a small page that
// refreshes while starting. Resource allocation requires an authenticated panel action.
// Requests for any other host go to next.

type hostEntry struct {
	org, env, project string
	status            core.EnvStatus
}

type hostSnapshot struct {
	hosts map[string]hostEntry
	at    time.Time
	ver   uint64
}

type hostCache struct {
	snap       atomic.Pointer[hostSnapshot]
	version    atomic.Uint64
	refreshing atomic.Bool
	coldMu     sync.Mutex
}

func (c *hostCache) invalidate() {
	c.version.Add(1)
}

const (
	hostCacheTTL      = 5 * time.Second
	hostCacheMaxStale = 10 * time.Second
)

func (m *Manager) hostNow() time.Time {
	if m.cfg.Now != nil {
		return m.cfg.Now()
	}
	return time.Now()
}

func (m *Manager) loadHostSnapshot(ctx context.Context, ver uint64) (*hostSnapshot, error) {
	envs, err := m.d.Store.System().PreviewEnvironments(ctx)
	if err != nil {
		return nil, err
	}
	if len(envs) == 0 {
		return &hostSnapshot{at: m.hostNow(), ver: ver}, nil
	}
	byEnv := make(map[string]core.Environment, len(envs))
	for _, e := range envs {
		if e.Kind == core.EnvPreview && e.Status != core.EnvDeleted {
			byEnv[e.ID] = e
		}
	}
	if len(byEnv) == 0 {
		return &hostSnapshot{at: m.hostNow(), ver: ver}, nil
	}
	all, err := m.d.Store.System().AllDomains(ctx)
	if err != nil {
		return nil, err
	}
	hosts := make(map[string]hostEntry, len(byEnv))
	for _, d := range all {
		e, ok := byEnv[d.EnvironmentID]
		if !ok || e.OrgID != d.OrgID {
			continue
		}
		hosts[strings.ToLower(d.Hostname)] = hostEntry{org: d.OrgID, env: e.ID, project: e.ProjectID, status: e.Status}
	}
	return &hostSnapshot{hosts: hosts, at: m.hostNow(), ver: ver}, nil
}

// previewHost returns the preview environment a hostname belongs to.
func (m *Manager) previewHost(ctx context.Context, host string) (hostEntry, bool) {
	c := &m.hosts
	ver := c.version.Load()
	now := m.hostNow()
	snap := c.snap.Load()
	if snap == nil || snap.ver != ver || now.Sub(snap.at) > hostCacheMaxStale {
		// Synchronous serialized reload on cold start, explicit invalidation, or past hard max-stale.
		c.coldMu.Lock()
		ver = c.version.Load()
		now = m.hostNow()
		snap = c.snap.Load()
		if snap == nil || snap.ver != ver || now.Sub(snap.at) > hostCacheMaxStale {
			next, err := m.loadHostSnapshot(ctx, ver)
			if err != nil {
				c.coldMu.Unlock()
				m.log.Warn("wake page: load domains", "err", err)
				return hostEntry{}, false
			}
			c.snap.Store(next)
			snap = next
		}
		c.coldMu.Unlock()
	} else if now.Sub(snap.at) > hostCacheTTL {
		// Stale-while-revalidate inside (TTL, MaxStale]: keep readers lock-free while one goroutine refreshes.
		if c.refreshing.CompareAndSwap(false, true) {
			go func() {
				defer c.refreshing.Store(false)
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				c.coldMu.Lock()
				defer c.coldMu.Unlock()
				ver := c.version.Load()
				if cur := c.snap.Load(); cur != nil && cur.ver == ver && m.hostNow().Sub(cur.at) <= hostCacheTTL {
					return
				}
				next, err := m.loadHostSnapshot(rctx, ver)
				if err != nil {
					return
				}
				c.snap.Store(next)
			}()
		}
	}
	h, ok := snap.hosts[host]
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
		panelURL := ""
		if m.cfg.PanelURL != nil {
			if u, err := url.Parse(m.cfg.PanelURL()); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil {
				u.Path = "/o/" + url.PathEscape(e.org) + "/projects/" + url.PathEscape(e.project)
				u.RawQuery = url.Values{"env": {e.env}}.Encode()
				u.Fragment = ""
				panelURL = u.String()
			}
		}
		writeWakePage(w, e.status, panelURL)
	})
}

const wakeHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
{{refresh}}
<meta name="robots" content="noindex,nofollow">
<title>{{title}}</title>
<style>
:root { color-scheme: light dark; --bg: #f7f7f8; --fg: #1d1d1f; --muted: #6e6e73; --accent: #3b82f6; }
@media (prefers-color-scheme: dark) { :root { --bg: #111113; --fg: #f2f2f2; --muted: #a1a1a6; } }
body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: var(--bg); color: var(--fg);
  font: 16px/1.5 system-ui, -apple-system, "PingFang SC", "Microsoft YaHei", sans-serif; }
main { max-width: 32rem; padding: 2rem 1rem; text-align: center; }
h1 { font-size: 1.4rem; margin: 1rem 0 .5rem; }
a { display: inline-block; padding: .75rem 1rem; color: var(--accent); }
p { color: var(--muted); margin: .25rem 0; }
.spin { width: 2.5rem; height: 2.5rem; margin: 0 auto; border-radius: 50%; border: 3px solid color-mix(in srgb, var(--accent) 25%, transparent);
  border-top-color: var(--accent); animation: s 1s linear infinite; }
@keyframes s { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .spin { animation: none; } }
</style>
</head>
<body><main>
{{spinner}}
<h1>{{title}}</h1>
<p>{{line1}}</p>
<p>{{line2}}</p>
{{action}}
</main></body>
</html>
`

func writeWakePage(w http.ResponseWriter, st core.EnvStatus, panelURL string) {
	title, l1, l2 := "预览环境已暂停", "请登录 Berth，点击唤醒以启动容器。", "This preview is paused. Sign in to Berth to wake it."
	refresh, spinner := "", ""
	switch st {
	case core.EnvActive:
		title, l1, l2 = "正在启动预览环境…", "新版本正在部署，完成后此页面会自动刷新。", "This preview is starting. This page refreshes automatically."
		refresh, spinner = `<meta http-equiv="refresh" content="5">`, `<div class="spin" aria-hidden="true"></div>`
	case core.EnvPending:
		title, l1, l2 = "预览环境等待批准", "这个拉取请求来自 fork，需要项目成员在 Berth 中批准后才会部署。", "A project member must approve this fork preview in Berth."
	case core.EnvArchiving:
		title, l1, l2 = "正在回收预览环境", "正在清理容器和数据；所有节点清理完成后可以恢复。", "Containers and data are being removed. Resume is available after cleanup finishes."
	case core.EnvArchived:
		title, l1, l2 = "预览环境已回收", "长期无访问，容器和数据已删除。登录 Berth 后可按保留的配置重新创建，旧数据无法恢复。", "Containers and data were deleted after inactivity. Sign in to recreate this preview with fresh data."
	}
	action := ""
	if panelURL != "" {
		action = `<a href="` + html.EscapeString(panelURL) + `" rel="nofollow">打开 Berth / Open Berth</a>`
	}
	page := strings.NewReplacer("{{title}}", title, "{{line1}}", l1, "{{line2}}", l2, "{{refresh}}", refresh, "{{spinner}}", spinner, "{{action}}", action).Replace(wakeHTML)
	h := w.Header()
	errorpage.SetCode(h, errorpage.PreviewSleeping)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Retry-After", "5")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(page))
}
