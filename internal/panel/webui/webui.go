// Package webui serves the embedded single-page app built from web/ (`make web` copies
// web/dist/client into dist/ here). Only the precompressed pack is embedded.
package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
)

//go:embed all:dist/packed
var embedded embed.FS

// Shell file names, in preference order. TanStack Start's SPA mode writes _shell.html; a plain
// Vite build writes index.html.
var shellNames = []string{"_shell.html", "index.html"}

const notBuiltPage = `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Berth</title>
<meta name="viewport" content="width=device-width, initial-scale=1"></head>
<body style="font-family:system-ui,sans-serif;max-width:32rem;margin:15vh auto;padding:0 1rem;color:#333">
<h1 style="font-size:1.25rem">Berth web UI not built</h1>
<p>The panel binary was built without the web UI. Run <code>make web</code> and rebuild, or use the API under <code>/api/v1</code>.</p>
</body></html>`

// notBuiltCSP covers notBuiltPage only: static text styled inline, nothing else allowed.
const notBuiltCSP = "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// noncePlaceholder is the content of the shell's <meta name="berth-csp-nonce"> (see
// web/src/lib/csp.ts). Each shell response replaces it with a fresh nonce that the policy allows
// for <style> elements: Radix dialogs inject one to lock page scrolling, with that nonce.
var noncePlaceholder = []byte("__BERTH_CSP_NONCE__")

// originPlaceholder prefixes Open Graph / Twitter image paths in the shell HTML so social
// crawlers receive an absolute URL (https://<host>/og-image.png) on every deployed panel.
var originPlaceholder = []byte("__BERTH_ORIGIN__")

// Handler serves the embedded build.
func Handler() http.Handler {
	return HandlerWithOrigin(nil)
}

// HandlerWithOrigin serves the embedded build and uses origin (when non-nil and returning a valid
// scheme://host) as the canonical origin prefix for Open Graph / Twitter image URLs.
func HandlerWithOrigin(origin func(*http.Request) string) http.Handler {
	sub, err := fs.Sub(embedded, "dist/packed")
	if err != nil {
		// Unreachable: the embed directive guarantees dist exists.
		panic(err)
	}
	h := NewWithOrigin(sub, origin).(*handler)
	h.immutableAssets = true
	return h
}

// New serves an SPA from fsys: real files as static assets, every other non-API path as the
// SPA shell so client-side routes survive a reload.
func New(fsys fs.FS) http.Handler {
	return NewWithOrigin(fsys, nil)
}

// NewWithOrigin is like New, with an optional canonical origin resolver for Open Graph / Twitter
// image metadata in the SPA shell.
func NewWithOrigin(fsys fs.FS, origin func(*http.Request) string) http.Handler {
	var shell []byte
	for _, name := range shellNames {
		if b, err := readIdentity(fsys, name); err == nil {
			shell = b
			break
		}
	}
	return &handler{
		fsys:         fsys,
		shell:        shell,
		scriptSrc:    scriptSources(shell),
		styleSrc:     strings.Join(inlineHashes(shell, styleElem), " "),
		preloadLinks: shellPreloadLinks(shell),
		hasNonce:     bytes.Contains(shell, noncePlaceholder),
		hasOrigin:    bytes.Contains(shell, originPlaceholder),
		origin:       origin,
		formatter:    newFormatterAssets(),
	}
}

type handler struct {
	immutableAssets bool
	assets          sync.Map
	fsys            fs.FS
	shell           []byte
	scriptSrc       string
	styleSrc        string
	preloadLinks    []string
	hasNonce        bool // the shell carries noncePlaceholder
	hasOrigin       bool // the shell carries originPlaceholder
	origin          func(*http.Request) string
	formatter       *formatterAssets
}

var (
	// An inline <script> element: attributes, then the body (raw text, hashed as is).
	scriptElem = regexp.MustCompile(`(?is)<script\b([^>]*)>(.*?)</script\s*>`)
	// An inline <style> element, as skullet's SSR output emits it (no nonce on the server).
	styleElem        = regexp.MustCompile(`(?is)<style\b([^>]*)>(.*?)</style\s*>`)
	srcAttr          = regexp.MustCompile(`(?i)(^|\s)src\s*=`)
	styleHrefRe      = regexp.MustCompile(`(?i)<link\b[^>]*rel=["']stylesheet["'][^>]*href=["'](/assets/[^"']+\.css)["']`)
	moduleScriptRe   = regexp.MustCompile(`(?i)<script\b[^>]*type=["']module["'][^>]*src=["'](/assets/[^"']+\.js)["']`)
	shellGzipPool    = sync.Pool{New: func() any { w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed); return w }}
)

func shellPreloadLinks(shell []byte) []string {
	if len(shell) == 0 {
		return nil
	}
	var links []string
	seen := map[string]bool{}
	for _, m := range styleHrefRe.FindAllSubmatch(shell, 4) {
		href := string(m[1])
		if !seen[href] {
			seen[href] = true
			links = append(links, "<"+href+">; rel=preload; as=style")
		}
	}
	for _, m := range moduleScriptRe.FindAllSubmatch(shell, 4) {
		src := string(m[1])
		if !seen[src] {
			seen[src] = true
			links = append(links, "<"+src+">; rel=modulepreload")
		}
	}
	return links
}

// scriptSources allows the app's own files and, by hash, exactly the inline scripts the shell
// carries (theme boot, scroll restoration, router bootstrap). The hashes come from the built
// shell when the handler is created, so a rebuild never needs a policy edit.
func scriptSources(shell []byte) string {
	return strings.Join(append([]string{"'self'"}, inlineHashes(shell, scriptElem)...), " ")
}

// inlineHashes returns a CSP hash for each inline element the shell carries, matched by elem.
func inlineHashes(shell []byte, elem *regexp.Regexp) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range elem.FindAllSubmatch(shell, -1) {
		if srcAttr.Match(m[1]) {
			continue
		}
		sum := sha256.Sum256(m[2])
		h := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

// policy is the Content-Security-Policy. Styles are files, plus <style> elements that are either
// hashed (the inline ones the shell carries) or carry this response's nonce. React applies style props through the CSSOM, which CSP
// does not restrict, so 'unsafe-inline' is never needed for elements.
//
// Two exceptions exist for the terminal's emulator (wterm, ARCHITECTURE §13): its core is
// WebAssembly, which needs 'wasm-unsafe-eval' (WebAssembly compilation only; JavaScript eval
// stays blocked), and it renders coloured cells as style attributes, which needs
// style-src-attr 'unsafe-inline' (attributes only: <style> elements still need the nonce, and
// CSS cannot run script).
func (h *handler) policy(nonce string) string {
	style := "style-src 'self'"
	if h.styleSrc != "" {
		style += " " + h.styleSrc
	}
	if nonce != "" {
		style += " 'nonce-" + nonce + "'"
	}
	return strings.Join([]string{
		"default-src 'self'",
		"script-src " + h.scriptSrc + " 'wasm-unsafe-eval'",
		style,
		"style-src-attr 'unsafe-inline'",
		"img-src 'self' data:",
		"font-src 'self'",
		"connect-src 'self'",
		"object-src 'none'",
		"frame-ancestors 'none'",
		"base-uri 'none'",
		"form-action 'self'",
	}, "; ")
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/_berth/artifact-preview" {
		h.serveArtifactPreview(w, r)
		return
	}
	if h.serveFormatter(w, r) {
		return
	}
	p := path.Clean("/" + r.URL.Path)
	if p == "/api" || strings.HasPrefix(p, "/api/") {
		// API routes are mounted elsewhere; never answer them with HTML.
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(p, "/")

	if name != "" && !isShell(name) {
		// Sidecars and build metadata are not public paths. In particular the compressed shell
		// must never bypass nonce replacement by being requested directly.
		if strings.HasSuffix(name, ".gz") || strings.HasSuffix(name, ".br") || strings.HasPrefix(name, ".") {
			http.NotFound(w, r)
			return
		}
		if h.serveAsset(w, r, name) {
			return
		}
		// A missing file that looks like an asset is a real 404, not a client route.
		if strings.HasPrefix(name, "assets/") || path.Ext(name) != "" {
			http.NotFound(w, r)
			return
		}
	}

	if h.shell == nil {
		h.setSecurityHeaders(w, r, "")
		w.Header().Set("Content-Security-Policy", notBuiltCSP)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(notBuiltPage))
		}
		return
	}
	body, nonce := h.shell, ""
	if h.hasNonce {
		nonce = rand.Text()
		body = bytes.ReplaceAll(body, noncePlaceholder, []byte(nonce))
	}
	if h.hasOrigin {
		origin := ""
		if h.origin != nil {
			origin = sanitizeOrigin(h.origin(r))
		}
		if origin == "" {
			origin = requestOrigin(r)
		}
		body = bytes.ReplaceAll(body, originPlaceholder, []byte(origin))
	}
	h.setSecurityHeaders(w, r, nonce)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Add("Vary", "Accept-Encoding")
	for _, link := range h.preloadLinks {
		w.Header().Add("Link", link)
	}
	// no-store, not just no-cache: the body carries this response's nonce.
	w.Header().Set("Cache-Control", "no-cache, no-store")
	if r.Method == http.MethodHead {
		return
	}
	if len(body) >= 1024 {
		enc, ok := contentEncoding(strings.Join(r.Header.Values("Accept-Encoding"), ","), false, true)
		if ok && enc == "gzip" {
			w.Header().Set("Content-Encoding", "gzip")
			gz := shellGzipPool.Get().(*gzip.Writer)
			gz.Reset(w)
			_, _ = gz.Write(body)
			_ = gz.Close()
			gz.Reset(io.Discard)
			shellGzipPool.Put(gz)
			return
		}
	}
	_, _ = w.Write(body)
}

func isShell(name string) bool {
	return slices.Contains(shellNames, name)
}

func (h *handler) setSecurityHeaders(w http.ResponseWriter, r *http.Request, nonce string) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", h.policy(nonce))
	// Browsers ignore HSTS over plain HTTP, and a plain-HTTP panel cannot keep that promise, so it
	// goes out only over HTTPS: direct TLS, or a TLS-terminating proxy (Traefik) that says so in
	// X-Forwarded-Proto (believed only from a loopback peer). No includeSubDomains: user services live under the base domain and may
	// not have a certificate yet.
	if r.TLS != nil || (fromLoopback(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
	}
}

// fromLoopback reports whether the request came straight from this host (Traefik runs on the
// host network), so its forwarding headers can be believed.
func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

var safeOriginHostRE = regexp.MustCompile(`^[A-Za-z0-9.\-:\[\]]{1,255}$`)

// sanitizeOrigin validates an absolute http(s)://host[:port] origin without path, query, or userinfo.
func sanitizeOrigin(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	if !safeOriginHostRE.MatchString(u.Host) || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// requestOrigin builds an absolute scheme://host prefix for Open Graph / Twitter metadata.
// Returns empty string (falling back to relative /og-image.png) if Host is missing or malformed
// so untrusted Host headers can never inject attributes or markup into the shell HTML.
func requestOrigin(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if !safeOriginHostRE.MatchString(host) {
		return ""
	}
	scheme := "http"
	if r.TLS != nil || (fromLoopback(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		scheme = "https"
	}
	return sanitizeOrigin(scheme + "://" + host)
}
