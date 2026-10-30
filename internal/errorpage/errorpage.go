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
	NotFound           = Kind{"404", "NOT_FOUND", http.StatusNotFound, "Not found", "No application is served at this address.", "未找到", "此地址没有对应的应用。"}
	DeploymentNotReady = Kind{"not-ready", "DEPLOYMENT_NOT_READY", http.StatusServiceUnavailable, "Not ready", "This application has no healthy instance yet. Try again in a moment.", "暂未就绪", "此应用还没有健康的实例，请稍后再试。"}
	PreviewSleeping    = Kind{"sleeping", "PREVIEW_SLEEPING", http.StatusServiceUnavailable, "Preview paused", "This preview is paused or starting. Sign in to Berth to wake it.", "预览已暂停", "此预览已暂停或正在启动，登录 Berth 后可唤醒。"}
	PreviewProtected   = Kind{"protected", "PREVIEW_PROTECTED", http.StatusUnauthorized, "Sign-in required", "Open this URL in a browser and sign in to Berth, or use a share link.", "需要登录", "请在浏览器中打开此地址并登录 Berth，或使用分享链接。"}
	EdgeUnavailable    = Kind{"edge-unavailable", "EDGE_UNAVAILABLE", http.StatusServiceUnavailable, "Unavailable", "This protected application cannot be checked by this ingress node yet. Try again later.", "暂不可用", "此入口节点暂时无法校验这个受保护的应用，请稍后再试。"}
	UpstreamError      = Kind{"502", "UPSTREAM_ERROR", http.StatusBadGateway, "Bad gateway", "The application did not answer.", "网关错误", "应用没有响应。"}
	UpstreamTimeout    = Kind{"504", "UPSTREAM_TIMEOUT", http.StatusGatewayTimeout, "Gateway timeout", "The application took too long to answer.", "网关超时", "应用响应超时。"}
)

var kinds = []Kind{NotFound, DeploymentNotReady, PreviewSleeping, PreviewProtected, EdgeUnavailable, UpstreamError, UpstreamTimeout}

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
<title>{{status}} · {{title}} · Berth</title>
<style>
:root { color-scheme: light dark; --bg: #fbfaf9; --bg-medium: #f6f0ec; --surface: #ffffff; --border: #60200010; --title: #161616; --body: #1d1d1c; --desc: #7a6f6b; --helper: #9f928e; --shadow: 0 1px 2px rgb(60 34 20 / .04), 0 8px 24px -12px rgb(74 44 28 / .08); }
@media (prefers-color-scheme: dark) { :root { --bg: #1d1d1c; --bg-medium: #161616; --surface: #242321; --border: #ffdcc61f; --title: #e5dcd9; --body: #dcd2ce; --desc: #ab9e9a; --helper: #877a76; --shadow: 0 1px 2px rgb(0 0 0 / .16), 0 12px 32px -16px rgb(0 0 0 / .4); } }
* { box-sizing: border-box; }
body { margin: 0; min-height: 100vh; display: grid; place-items: center; padding: 24px; color: var(--body); background: radial-gradient(60% 70% at 50% 0%, var(--bg-medium), transparent 75%), var(--bg);
  font: 14px/20px system-ui, -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans CJK SC", sans-serif; -webkit-font-smoothing: antialiased; }
.card { width: 100%; max-width: 440px; background: var(--surface); border: 1px solid var(--border); border-radius: 16px; box-shadow: var(--shadow); padding: 36px; }
.logo { display: flex; align-items: center; gap: 8px; color: var(--title); font-size: 18px; font-weight: 500; letter-spacing: -.01em; }
.logo svg { width: 24px; height: 24px; flex: none; }
.status { margin: 32px 0 0; font-size: 48px; line-height: 48px; font-weight: 500; letter-spacing: -.02em; color: var(--title); font-variant-numeric: tabular-nums; }
h1 { margin: 8px 0 0; font-size: 24px; line-height: 32px; font-weight: 500; color: var(--title); }
.msg { margin: 4px 0 0; font-size: 15px; line-height: 22px; color: var(--desc); }
.zh { margin: 12px 0 0; font-size: 14px; line-height: 22px; color: var(--desc); }
.mono { margin: 24px 0 0; padding-top: 16px; border-top: 1px solid var(--border); font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 12px; line-height: 16px; color: var(--helper); overflow-wrap: anywhere; }
</style>
</head>
<body>
<main class="card">
<div class="logo"><svg viewBox="0 0 24 24" fill="none" aria-hidden="true"><rect width="24" height="24" rx="6.5" fill="currentColor" style="color: var(--title)"/><path d="M8.6 11.2V8.4a.9.9 0 0 1 .9-.9h3.2l2.6 3.7" style="stroke: var(--bg)" stroke-width="1.7" stroke-linejoin="round"/><path d="M4.9 11.2h14.2l-1.75 3.9a1.6 1.6 0 0 1-1.46.95H8.11a1.6 1.6 0 0 1-1.46-.95Z" style="fill: var(--bg)"/><path d="M4.6 18.9c1.23.85 2.47.85 3.7 0s2.47-.85 3.7 0 2.47-.85 3.7 0 2.47-.85 3.7 0" style="stroke: var(--bg)" stroke-width="1.6" stroke-linecap="round"/></svg>Berth</div>
<p class="status">{{status}}</p>
<h1>{{title}}</h1>
<p class="msg">{{message}}</p>
<p class="zh">{{titleZH}} · {{messageZH}}</p>
<p class="mono">{{code}} · {{id}}</p>
</main>
</body>
</html>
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
	).Replace(pageHTML)
}
