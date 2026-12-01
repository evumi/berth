package statuspage

import (
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// HostHandler resolves custom_domain requests to the bound public status page and refuses
// every non-status path on that domain so the control plane is never exposed there.
func (m *Manager) HostHandler(next, apiHandler, webUI http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m == nil || m.cfg.Store == nil {
			next.ServeHTTP(w, r)
			return
		}
		// Always pass ACME HTTP-01 challenges through.
		if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
			next.ServeHTTP(w, r)
			return
		}
		host := cleanHost(r.Host)
		if host == "" || m.isReservedHost(host) {
			next.ServeHTTP(w, r)
			return
		}
		p, err := m.cfg.Store.System().StatusPageByCustomDomain(r.Context(), host)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		// Custom status domains are strictly read-only.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		pubPrefix := "/api/v1/public/status/" + p.Slug
		switch {
		case r.URL.Path == "/" || r.URL.Path == "":
			http.Redirect(w, r, "/status/"+p.Slug, http.StatusFound)
		case r.URL.Path == "/feed.atom":
			r2 := r.Clone(r.Context())
			r2.URL.Path = pubPrefix + "/feed.atom"
			r2.URL.RawPath = ""
			apiHandler.ServeHTTP(w, r2)
		case r.URL.Path == pubPrefix || r.URL.Path == pubPrefix+"/feed.atom":
			apiHandler.ServeHTTP(w, r)
		case r.URL.Path == "/status/"+p.Slug || strings.HasPrefix(r.URL.Path, "/assets/") || r.URL.Path == "/favicon.ico":
			webUI.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func cleanHost(host string) string {
	if strings.Contains(host, ":") {
		h, _, err := net.SplitHostPort(host)
		if err != nil {
			return ""
		}
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}
