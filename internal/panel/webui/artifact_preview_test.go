package webui

import (
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestArtifactPreview(t *testing.T) {
	h := New(fstest.MapFS{})
	for _, dest := range []string{"iframe", "document", ""} {
		req := httptest.NewRequest("GET", "https://panel.test/_berth/artifact-preview?draft=INJECTED", nil)
		req.Header.Set("Sec-Fetch-Dest", dest)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if dest == "document" {
			if w.Code != 403 || w.Body.Len() != 0 {
				t.Fatal("unexpected top-level preview")
			}
			continue
		}
		csp := w.Header().Get("Content-Security-Policy")
		if w.Code != 200 || w.Body.String() != artifactPreview || strings.Contains(w.Body.String(), "INJECTED") || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" || strings.Contains(csp, "allow-same-origin") {
			t.Fatal("unsafe preview response")
		}
		for _, s := range []string{"sandbox allow-scripts;", "frame-ancestors 'self'", "default-src 'none'", "connect-src 'none'", "form-action 'none'", "base-uri 'none'"} {
			if !strings.Contains(csp, s) {
				t.Errorf("missing preview restriction %q", s)
			}
		}
	}
}
