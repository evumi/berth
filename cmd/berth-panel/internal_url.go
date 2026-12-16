package main

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/evumi/berth/internal/panel/panelurl"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

// internalURLHandler changes only redirect policy for an operator-configured origin.
// The Config and CF handlers still require their scoped Bearer tokens. Neither client IP
// nor forwarded host headers confer trust; a matching Host is routing data, not credentials.
func internalURLHandler(internal string, public *panelurl.Provider, next http.Handler) http.Handler {
	u, _ := url.Parse(internal) // validated before panel startup
	match := func(r *http.Request) bool {
		return internal != "" && u != nil && strings.EqualFold(r.Host, u.Host)
	}
	machine := func(r *http.Request) bool {
		p := r.URL.Path
		return p == "/v1/config" || strings.HasPrefix(p, "/v1/config/") ||
			p == "/v1/flags" || strings.HasPrefix(p, "/v1/flags/") ||
			p == cfcompat.Prefix || strings.HasPrefix(p, cfcompat.Prefix+"/")
	}
	h := public.Middleware(next, func(r *http.Request) bool {
		return panelRedirectExempt(r) || (match(r) && machine(r))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A new internal hostname is otherwise mistaken for a tenant/wake hostname by
		// the public middleware. Keep the existing browser domain restriction for it.
		if domain, only := public.HTTPSOnly(); only && match(r) && !machine(r) && !strings.EqualFold(r.Host, domain) {
			http.Redirect(w, r, "https://"+domain+r.URL.RequestURI(), http.StatusPermanentRedirect)
			return
		}
		h.ServeHTTP(w, r)
	})
}
