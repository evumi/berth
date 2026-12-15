package edge

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// The toolbar bundle is built from web/toolbar (`pnpm build:toolbar`) into assets/.
//
//go:embed assets/toolbar.js assets/toolbar.css
var assets embed.FS

var assetTypes = map[string]string{
	"toolbar.js":  "text/javascript; charset=utf-8",
	"toolbar.css": "text/css; charset=utf-8",
}

type embeddedAsset struct {
	contentType string
	data        []byte
	etag        string
}

var embeddedAssets map[string]embeddedAsset

func init() {
	embeddedAssets = make(map[string]embeddedAsset, len(assetTypes))
	for name, ct := range assetTypes {
		b, err := assets.ReadFile("assets/" + name)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		embeddedAssets[name] = embeddedAsset{
			contentType: ct,
			data:        b,
			etag:        `"` + hex.EncodeToString(sum[:8]) + `"`,
		}
	}
}

var assetStart = time.Now()

func (s *Server) asset(w http.ResponseWriter, r *http.Request, name string) {
	ct, ok := assetTypes[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	var b []byte
	var etag string
	if s.cfg.AssetsDir != "" {
		var err error
		b, err = os.ReadFile(filepath.Join(s.cfg.AssetsDir, name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256(b)
		etag = `"` + hex.EncodeToString(sum[:8]) + `"`
	} else {
		ea, exists := embeddedAssets[name]
		if !exists {
			http.NotFound(w, r)
			return
		}
		b, etag = ea.data, ea.etag
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("ETag", etag)
	// Same-origin only: the toolbar never needs to load cross-origin.
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	http.ServeContent(w, r, name, assetStart, bytes.NewReader(b))
}

// page writes a small bilingual HTML page (no external resources, no script).
func page(w http.ResponseWriter, status int, titleEN, titleZH, bodyEN, bodyZH, link string) {
	a := ""
	if link != "" {
		a = fmt.Sprintf(`<p><a href="%s">继续 · Continue</a></p>`, html.EscapeString(link))
	}
	writePage(w, status, titleEN, titleZH, bodyEN, bodyZH, a, "'none'")
}

// logoutConfirm is GET /_berth/logout: signing out is a POST (a cross-site link or image must
// not sign anyone out), so the page holds the button.
func logoutConfirm(w http.ResponseWriter) {
	writePage(w, http.StatusOK, "Sign out of this preview?", "退出此预览的登录？",
		"Your Berth login is unchanged.", "Berth 账号的登录不受影响。",
		`<form method="post" action="/_berth/logout"><p><button type="submit">退出 · Sign out</button></p></form>`, "'self'")
}

func writePage(w http.ResponseWriter, status int, titleEN, titleZH, bodyEN, bodyZH, extra, formAction string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action "+formAction+"; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="robots" content="noindex"><title>%s · Berth</title>
<style>body{font:16px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;margin:0;min-height:100vh;display:grid;place-items:center;background:#fafafa;color:#171717}main{max-width:28rem;padding:2rem 1rem}h1{font-size:1.25rem;margin:0 0 .5rem}p{margin:.25rem 0;color:#525252}a{color:#171717}button{font:inherit;padding:.4rem 1rem;margin-top:.75rem}@media (prefers-color-scheme:dark){body{background:#0a0a0a;color:#ededed}p{color:#a3a3a3}a{color:#ededed}}</style></head>
<body><main><h1>%s · %s</h1><p>%s</p><p>%s</p>%s</main></body></html>`,
		html.EscapeString(titleEN), html.EscapeString(titleZH), html.EscapeString(titleEN),
		html.EscapeString(bodyZH), html.EscapeString(bodyEN), extra)
}
