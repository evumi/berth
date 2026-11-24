// Package errorpage renders the platform's own error responses: the ones Berth answers instead
// of the application (unknown host, no healthy instance, protected preview without a sign-in).
// Every such response carries X-Berth-Error with its code, so an application cannot pass off
// its own 502 or 504 as one.
package errorpage

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"html"
	"net/http"
	"strconv"
	"strings"
)

// Prefix is the panel path that renders the pages. Traefik and the edge rewrite to it.
const Prefix = "/_berth/error/"

// ServerName is the Server header of every response Berth answers or forwards.
const ServerName = "Berth"

// Kind is one platform error. Path is its page under Prefix.
type Kind struct {
	Path    string
	Code    string
	Status  int
	Title   string
	Message string
	// The Chinese lines shown under the English ones on the HTML page.
	TitleZH   string
	MessageZH string
}

var (
	RequestRulesUnavailable = Kind{"request-rules-unavailable", "REQUEST_RULES_UNAVAILABLE", http.StatusServiceUnavailable, "Request rules unavailable", "The request rules required by this application are temporarily unavailable.", "请求规则暂不可用", "此应用要求的请求规则暂不可用。"}
	WAFBlocked              = Kind{"waf-blocked", "WAF_BLOCKED", http.StatusForbidden, "Request blocked", "This request was blocked by the application firewall.", "请求已拦截", "请求被 Web 应用防火墙拦截。"}
	WAFRateLimited          = Kind{"rate-limited", "WAF_RATE_LIMITED", http.StatusTooManyRequests, "Too many requests", "Too many requests from your address. Try again later.", "请求过于频繁", "你的地址请求过于频繁，请稍后再试。"}
	WAFUnavailable          = Kind{"waf-unavailable", "WAF_UNAVAILABLE", http.StatusServiceUnavailable, "Firewall unavailable", "This application requires a firewall check that is temporarily unavailable.", "防火墙暂不可用", "此应用要求的防火墙检查暂不可用。"}
	NotFound                = Kind{"404", "NOT_FOUND", http.StatusNotFound, "Not found", "No application is served at this address.", "未找到", "此地址没有对应的应用。"}
	DeploymentNotReady      = Kind{"not-ready", "DEPLOYMENT_NOT_READY", http.StatusServiceUnavailable, "Not ready", "This application has no healthy instance yet. Try again in a moment.", "暂未就绪", "此应用还没有健康的实例，请稍后再试。"}
	ServicePaused           = Kind{"paused", "SERVICE_PAUSED", http.StatusServiceUnavailable, "Service paused", "This application was paused by its owner. It serves again once it is resumed in Berth.", "服务已暂停", "此应用已被所有者暂停，在 Berth 中恢复后即可访问。"}
	PreviewSleeping         = Kind{"sleeping", "PREVIEW_SLEEPING", http.StatusServiceUnavailable, "Preview paused", "This preview is paused or starting. Sign in to Berth to wake it.", "预览已暂停", "此预览已暂停或正在启动，登录 Berth 后可唤醒。"}
	PreviewProtected        = Kind{"protected", "PREVIEW_PROTECTED", http.StatusUnauthorized, "Sign-in required", "Open this URL in a browser and sign in to Berth, or use a share link.", "需要登录", "请在浏览器中打开此地址并登录 Berth，或使用分享链接。"}
	EdgeUnavailable         = Kind{"edge-unavailable", "EDGE_UNAVAILABLE", http.StatusServiceUnavailable, "Unavailable", "This protected application cannot be checked by this ingress node yet. Try again later.", "暂不可用", "此入口节点暂时无法校验这个受保护的应用，请稍后再试。"}
	UpstreamError           = Kind{"502", "UPSTREAM_ERROR", http.StatusBadGateway, "Bad gateway", "The application did not answer.", "网关错误", "应用没有响应。"}
	UpstreamTimeout         = Kind{"504", "UPSTREAM_TIMEOUT", http.StatusGatewayTimeout, "Gateway timeout", "The application took too long to answer.", "网关超时", "应用响应超时。"}
)

var kinds = []Kind{RequestRulesUnavailable, WAFBlocked, WAFRateLimited, WAFUnavailable, NotFound, DeploymentNotReady, ServicePaused, PreviewSleeping, PreviewProtected, EdgeUnavailable, UpstreamError, UpstreamTimeout}

// Page is one error response. RequestID is shown on the page; empty means a new one.
type Page struct {
	Kind      Kind
	RequestID string
}

// SetCode sets the headers that mark a response as a platform error of kind k.
func SetCode(h http.Header, k Kind) {
	h.Set("Server", ServerName)
	h.Set("X-Berth-Error", k.Code)
}

// Write answers with the page for p.Kind: JSON when the client prefers it, otherwise one
// self-contained HTML document.
func Write(w http.ResponseWriter, r *http.Request, p Page) {
	id := p.RequestID
	if id == "" {
		id = randomID()
	}
	h := w.Header()
	SetCode(h, p.Kind)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	// Headers set after WriteHeader are dropped, so the type goes first.
	if wantsJSON(r) {
		h.Set("Content-Type", "application/json")
		w.WriteHeader(p.Kind.Status)
		body := struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				ID      string `json:"id"`
			} `json:"error"`
		}{}
		body.Error.Code, body.Error.Message, body.Error.ID = p.Kind.Code, p.Kind.Message, id
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(p.Kind.Status)
	_, _ = w.Write([]byte(renderHTML(p.Kind, id)))
}

// NodeTag names an ingress node in X-Berth-Id without showing its id or address: the first
// eight hex characters of SHA-256 of the node id.
func NodeTag(nodeID string) string {
	sum := sha256.Sum256([]byte(nodeID))
	return hex.EncodeToString(sum[:])[:8]
}

// ID is the X-Berth-Id value: node tag, deployment id (empty when unknown), and, for edge
// responses, the request id.
func ID(nodeTag, deployment, request string) string {
	id := nodeTag + "::" + deployment
	if request != "" {
		id += "::" + request
	}
	return id
}

// Handler serves the pages under Prefix. The pages are the same for every host.
func Handler() http.Handler {
	byPath := map[string]Kind{}
	for _, k := range kinds {
		byPath[k.Path] = k
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k, ok := byPath[strings.TrimPrefix(r.URL.Path, Prefix)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		Write(w, r, Page{Kind: k})
	})
}

// Path is the page of kind k as a URL path (what Traefik rewrites to).
func Path(k Kind) string { return Prefix + k.Path }

func wantsJSON(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	return strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html")
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

const pageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{status}}: {{code}} · Berth</title>
<style>
:root { color-scheme: light dark; --bg: #fafafa; --fg: #171717; --muted: #666; --faint: #8f8f8f; --line: #eaeaea; --chip: #fff; --accent: #0070f3; }
@media (prefers-color-scheme: dark) { :root { --bg: #0a0a0a; --fg: #ededed; --muted: #a1a1a1; --faint: #7d7d7d; --line: #2e2e2e; --chip: #111; --accent: #52a8ff; } }
* { box-sizing: border-box; }
html, body { height: 100%; }
body { margin: 0; display: flex; flex-direction: column; color: var(--fg); background: var(--bg);
  font: 14px/1.6 ui-sans-serif, system-ui, -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans CJK SC", sans-serif; -webkit-font-smoothing: antialiased; }
main { flex: 1; display: flex; align-items: center; justify-content: center; padding: 48px 24px; }
.wrap { width: 100%; max-width: 560px; }
.head { display: flex; align-items: center; gap: 20px; }
.status { margin: 0; padding-right: 20px; border-right: 1px solid var(--line); font-size: 32px; line-height: 48px; font-weight: 600; letter-spacing: -.03em; font-variant-numeric: tabular-nums; }
h1 { margin: 0; font-size: 16px; line-height: 24px; font-weight: 500; }
h1 span { display: block; color: var(--muted); font-weight: 400; font-size: 14px; }
.msg { margin: 28px 0 0; color: var(--muted); }
.msg span { display: block; }
.meta { margin: 24px 0 0; border: 1px solid var(--line); border-radius: 8px; background: var(--chip); overflow: hidden;
  font: 12px/18px ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, monospace; }
.meta div { display: flex; gap: 16px; padding: 10px 14px; }
.meta div + div { border-top: 1px solid var(--line); }
.meta dt { width: 40px; flex: none; color: var(--faint); }
.meta dd { margin: 0; overflow-wrap: anywhere; user-select: all; }
.retry { display: inline-block; margin: 24px 0 0; color: var(--accent); text-decoration: none; font-weight: 500; }
.retry:hover { text-decoration: underline; }
footer { display: flex; justify-content: center; align-items: center; gap: 6px; padding: 24px; color: var(--faint); font-size: 12px; }
footer svg { width: 14px; height: 14px; }
@media (max-width: 480px) { .head { flex-direction: column; align-items: flex-start; gap: 8px; } .status { padding: 0; border: 0; } }
</style>
</head>
<body>
<main>
<div class="wrap">
<div class="head">
<p class="status">{{status}}</p>
<h1>{{title}}<span lang="zh-CN">{{titleZH}}</span></h1>
</div>
<p class="msg"><span>{{message}}</span><span lang="zh-CN">{{messageZH}}</span></p>
<dl class="meta"><div><dt>Code</dt><dd>{{code}}</dd></div><div><dt>ID</dt><dd>{{id}}</dd></div></dl>
{{retry}}</div>
</main>
<footer><svg viewBox="0 0 24 24" fill="none" aria-hidden="true"><rect width="24" height="24" rx="6.5" fill="currentColor"/><path d="M8.6 11.2V8.4a.9.9 0 0 1 .9-.9h3.2l2.6 3.7" stroke="var(--bg)" stroke-width="1.7" stroke-linejoin="round"/><path d="M4.9 11.2h14.2l-1.75 3.9a1.6 1.6 0 0 1-1.46.95H8.11a1.6 1.6 0 0 1-1.46-.95Z" fill="var(--bg)"/><path d="M4.6 18.9c1.23.85 2.47.85 3.7 0s2.47-.85 3.7 0 2.47-.85 3.7 0 2.47-.85 3.7 0" stroke="var(--bg)" stroke-width="1.6" stroke-linecap="round"/></svg>Berth</footer>
</body>
</html>
`

// retryHTML reloads the original URL (Traefik rewrites the path only upstream). Shown for
// errors that a later attempt can clear.
const retryHTML = `<a class="retry" href="">Try again · 重试 →</a>
`

func renderHTML(k Kind, id string) string {
	return strings.NewReplacer(
		"{{status}}", strconv.Itoa(k.Status),
		"{{titleZH}}", html.EscapeString(k.TitleZH),
		"{{messageZH}}", html.EscapeString(k.MessageZH),
		"{{title}}", html.EscapeString(k.Title),
		"{{message}}", html.EscapeString(k.Message),
		"{{code}}", html.EscapeString(k.Code),
		"{{id}}", html.EscapeString(id),
		"{{retry}}", retry(k),
	).Replace(pageHTML)
}

func retry(k Kind) string {
	// A paused service stays paused until a member resumes it: trying again changes nothing.
	if k.Status >= 500 && k.Code != ServicePaused.Code {
		return retryHTML
	}
	return ""
}
