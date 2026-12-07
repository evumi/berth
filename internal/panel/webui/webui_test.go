package webui

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

func TestHandler(t *testing.T) {
	built := fstest.MapFS{
		"_shell.html":           {Data: []byte("<html>shell</html>")},
		"assets/index-abc12.js": {Data: []byte("console.log(1)")},
		"assets/styles-x9.css":  {Data: []byte("body{}")},
		"favicon.svg":           {Data: []byte("<svg/>")},
		"llms.txt":              {Data: []byte("# Berth")},
		"docs/cli/install.md":   {Data: []byte("# Install")},
		"docs/commands.json":    {Data: []byte("{}")},
	}
	indexOnly := fstest.MapFS{"index.html": {Data: []byte("<html>index</html>")}}
	empty := fstest.MapFS{".keep": {Data: nil}}

	tests := []struct {
		name       string
		fsys       fstest.MapFS
		method     string
		path       string
		wantStatus int
		wantBody   string
		wantType   string
		wantCache  string
	}{
		{"root serves shell", built, "GET", "/", 200, "shell", "text/html", "no-cache"},
		{"client route serves shell", built, "GET", "/o/org_1/services/svc_1/logs", 200, "shell", "text/html", "no-cache"},
		{"hashed asset is immutable", built, "GET", "/assets/index-abc12.js", 200, "console.log", "javascript", "immutable"},
		{"css content type", built, "GET", "/assets/styles-x9.css", 200, "body{}", "text/css", "immutable"},
		{"root file not immutable", built, "GET", "/favicon.svg", 200, "<svg/>", "image/svg+xml", "no-cache"},
		{"missing asset is 404", built, "GET", "/assets/nope.js", 404, "", "", ""},
		{"missing file with extension is 404", built, "GET", "/robots.txt", 404, "", "", ""},
		{"docs guide route serves shell", built, "GET", "/docs/cli/install", 200, "shell", "text/html", "no-cache"},
		{"docs root serves shell", built, "GET", "/docs", 200, "shell", "text/html", "no-cache"},
		{"docs command route serves shell", built, "GET", "/docs/commands/deployment-create", 200, "shell", "text/html", "no-cache"},
		{"docs markdown twin", built, "GET", "/docs/cli/install.md", 200, "# Install", "text/markdown; charset=utf-8", "no-cache"},
		{"missing docs twin is 404", built, "GET", "/docs/cli/nope.md", 404, "", "", ""},
		{"llms.txt is plain text", built, "GET", "/llms.txt", 200, "# Berth", "text/plain; charset=utf-8", "no-cache"},
		{"docs data is json", built, "GET", "/docs/commands.json", 200, "{}", "application/json", "no-cache"},
		{"api is never the shell", built, "GET", "/api/v1/whatever", 404, "", "", ""},
		{"api root", built, "GET", "/api", 404, "", "", ""},
		{"traversal stays inside the fs", built, "GET", "/../../etc/passwd", 200, "shell", "text/html", "no-cache"},
		{"traversal to asset path", built, "GET", "/assets/../../_shell.html", 200, "shell", "text/html", "no-cache"},
		{"post rejected", built, "POST", "/", 405, "", "", ""},
		{"shell file name by path still shell", built, "GET", "/_shell.html", 200, "shell", "text/html", "no-cache"},
		{"index.html fallback", indexOnly, "GET", "/projects", 200, "index", "text/html", "no-cache"},
		{"not built", empty, "GET", "/", 503, "not built", "text/html", "no-cache"},
		{"not built client route", empty, "GET", "/login", 503, "not built", "text/html", "no-cache"},
		{"head shell", built, "HEAD", "/login", 200, "", "text/html", "no-cache"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, "http://x"+tc.path, nil)
			New(tc.fsys).ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantBody != "" && !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Errorf("body = %q, want it to contain %q", rec.Body.String(), tc.wantBody)
			}
			if tc.wantType != "" && !strings.Contains(rec.Header().Get("Content-Type"), tc.wantType) {
				t.Errorf("Content-Type = %q, want %q", rec.Header().Get("Content-Type"), tc.wantType)
			}
			if tc.wantCache != "" && !strings.Contains(rec.Header().Get("Cache-Control"), tc.wantCache) {
				t.Errorf("Cache-Control = %q, want %q", rec.Header().Get("Cache-Control"), tc.wantCache)
			}
		})
	}
}

func TestSecurityHeaders(t *testing.T) {
	boot := "(function(){document.documentElement.dataset.theme='light'})()"
	shell := `<!doctype html><html><head><script>` + boot + `</script><style>.skel{}</style>` +
		`<script type="module" async src="/assets/index-1.js"></script></head>` +
		`<body><script data-tsr-stream-part="">self.$R=1</script></body></html>`
	fsys := fstest.MapFS{"_shell.html": {Data: []byte(shell)}, "assets/index-1.js": {Data: []byte("1")}}
	hash := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	get := func(fsys fstest.MapFS, path string, mod func(*http.Request)) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "http://x"+path, nil)
		if mod != nil {
			mod(req)
		}
		New(fsys).ServeHTTP(rec, req)
		return rec
	}

	csp := get(fsys, "/", nil).Header().Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'self'", "connect-src 'self'", "img-src 'self' data:", "style-src 'self'",
		"frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'", hash(boot), hash("self.$R=1"), hash(".skel{}"),
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	// The terminal's exceptions (see policy) and nothing else.
	rest := strings.Replace(strings.Replace(csp, " 'wasm-unsafe-eval'", "", 1), "; style-src-attr 'unsafe-inline'", "", 1)
	if !strings.Contains(csp, "'wasm-unsafe-eval'") || strings.Contains(rest, "unsafe-") {
		t.Errorf("CSP allows unsafe sources: %q", csp)
	}
	if n := strings.Count(csp, "'sha256-"); n != 3 {
		t.Errorf("CSP has %d hashes, want 3 (two scripts and a style; the module script with src is not hashed): %q", n, csp)
	}
	if got := get(fsys, "/assets/index-1.js", nil).Header().Get("Content-Security-Policy"); got != csp {
		t.Errorf("asset CSP = %q, want the same policy", got)
	}

	// HSTS only over HTTPS.
	if v := get(fsys, "/", nil).Header().Get("Strict-Transport-Security"); v != "" {
		t.Errorf("HSTS over plain HTTP: %q", v)
	}
	proxied := func(r *http.Request) { r.RemoteAddr = "127.0.0.1:40000"; r.Header.Set("X-Forwarded-Proto", "https") }
	if v := get(fsys, "/", proxied).Header().Get("Strict-Transport-Security"); !strings.Contains(v, "max-age=") {
		t.Errorf("HSTS behind a TLS proxy = %q", v)
	}
	// A remote client cannot ask for HSTS by sending the header itself.
	spoofed := func(r *http.Request) { r.RemoteAddr = "203.0.113.9:40000"; r.Header.Set("X-Forwarded-Proto", "https") }
	if v := get(fsys, "/", spoofed).Header().Get("Strict-Transport-Security"); v != "" {
		t.Errorf("HSTS from a spoofed X-Forwarded-Proto: %q", v)
	}
	direct := func(r *http.Request) { r.TLS = &tls.ConnectionState{} }
	if v := get(fsys, "/", direct).Header().Get("Strict-Transport-Security"); !strings.Contains(v, "max-age=") {
		t.Errorf("HSTS over TLS = %q", v)
	}

	// The "not built" page styles itself inline and gets its own strict policy.
	empty := fstest.MapFS{".keep": {Data: nil}}
	if v := get(empty, "/", nil).Header().Get("Content-Security-Policy"); v != notBuiltCSP {
		t.Errorf("not-built CSP = %q", v)
	}
}

// Each shell response gets its own style nonce, in the policy and in the meta tag the SPA reads.
func TestStyleNonce(t *testing.T) {
	shell := `<html><head><meta name="berth-csp-nonce" content="__BERTH_CSP_NONCE__"/></head><body></body></html>`
	h := New(fstest.MapFS{"_shell.html": {Data: []byte(shell)}, "favicon.svg": {Data: []byte("<svg/>")}})
	nonceRe := regexp.MustCompile(`style-src 'self' 'nonce-([A-Za-z0-9+/=_-]+)'`)
	seen := map[string]bool{}
	for range 2 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/o/org_1", nil))
		m := nonceRe.FindStringSubmatch(rec.Header().Get("Content-Security-Policy"))
		if m == nil {
			t.Fatalf("no style nonce in %q", rec.Header().Get("Content-Security-Policy"))
		}
		if !strings.Contains(rec.Body.String(), `content="`+m[1]+`"`) || strings.Contains(rec.Body.String(), "__BERTH_CSP_NONCE__") {
			t.Fatalf("body does not carry the nonce: %q", rec.Body.String())
		}
		if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
			t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
		seen[m[1]] = true
	}
	if len(seen) != 2 {
		t.Fatalf("nonce reused across responses: %v", seen)
	}
	// Static files have nothing to nonce.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/favicon.svg", nil))
	if csp := rec.Header().Get("Content-Security-Policy"); strings.Contains(csp, "nonce-") || !strings.Contains(csp, "style-src 'self';") {
		t.Errorf("asset CSP = %q", csp)
	}
}

// The embedded dist holds only .keep in a fresh checkout; Handler must still work.
func TestEmbeddedHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestOriginMetaReplacementAndOGImage(t *testing.T) {
	shell := `<!doctype html><html><head><meta property="og:image" content="__BERTH_ORIGIN__/og-image.png"><meta name="twitter:image" content="__BERTH_ORIGIN__/og-image.png"></head><body></body></html>`
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake")
	h := New(fstest.MapFS{
		"_shell.html":  {Data: []byte(shell)},
		"og-image.png": {Data: pngBytes},
	})

	// 1. Loopback Traefik HTTPS request emits absolute https:// origin.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "http://berth.example.com/", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	req.Header.Set("X-Forwarded-Proto", "https")
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `content="https://berth.example.com/og-image.png"`) ||
		strings.Contains(rec.Body.String(), "__BERTH_ORIGIN__") {
		t.Fatalf("HTTPS forwarded origin not applied: %q", rec.Body.String())
	}

	// 2. Direct TLS request emits https:// origin.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "https://berth.example.com:8443/", nil)
	req.TLS = &tls.ConnectionState{}
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `content="https://berth.example.com:8443/og-image.png"`) {
		t.Fatalf("TLS origin not applied: %q", rec.Body.String())
	}

	// 3. Untrusted non-loopback X-Forwarded-Proto is ignored (stays http://).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "http://berth.example.com/", nil)
	req.RemoteAddr = "203.0.113.9:12345"
	req.Header.Set("X-Forwarded-Proto", "https")
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `content="http://berth.example.com/og-image.png"`) {
		t.Fatalf("untrusted X-Forwarded-Proto was trusted: %q", rec.Body.String())
	}

	// 4. Malformed Host header falls back cleanly to relative /og-image.png (zero injection).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "http://berth.example.com/", nil)
	req.Host = `evil.com"><script>alert(1)</script>`
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `content="/og-image.png"`) || strings.Contains(rec.Body.String(), "evil.com") {
		t.Fatalf("malformed host was reflected: %q", rec.Body.String())
	}

	// 5. /og-image.png is served as image/png.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://berth.example.com/og-image.png", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "image/png") {
		t.Fatalf("og-image status=%d type=%q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// 6. Configured canonical origin overrides bridge proxy RemoteAddr and spoofed Host headers.
	canonical := NewWithOrigin(fstest.MapFS{
		"_shell.html": {Data: []byte(shell)},
	}, func(*http.Request) string { return "https://panel.example.com/" })
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "http://spoofed.invalid/", nil)
	req.RemoteAddr = "172.18.0.2:41234"
	canonical.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `content="https://panel.example.com/og-image.png"`) ||
		strings.Contains(rec.Body.String(), "spoofed.invalid") {
		t.Fatalf("canonical origin not applied: %q", rec.Body.String())
	}

	// 7. Malformed origin resolver result falls back cleanly to validated request origin.
	badOrigin := NewWithOrigin(fstest.MapFS{
		"_shell.html": {Data: []byte(shell)},
	}, func(*http.Request) string { return "javascript:alert(1)" })
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "http://berth.example.com/", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	req.Header.Set("X-Forwarded-Proto", "https")
	badOrigin.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `content="https://berth.example.com/og-image.png"`) ||
		strings.Contains(rec.Body.String(), "javascript:") {
		t.Fatalf("invalid resolver origin was not rejected: %q", rec.Body.String())
	}
}
