package api

import (
	"context"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/go-chi/chi/v5"
	"net/http"
)

// These handlers are registered either under requireAdmin on /platform/https or
// under the authenticated org/project routes; callers cannot choose the scope in a body.
func platformHTTPS(r *http.Request) bool {
	return chi.URLParam(r, "org") == "" && chi.URLParam(r, "project") == ""
}
func (s *server) auditHTTPS(r *http.Request, action, resource string, meta map[string]any) error {
	org := chi.URLParam(r, "org")
	if platformHTTPS(r) {
		var err error
		org, err = s.d.Store.System().FirstOrgID(r.Context())
		if err != nil {
			return err
		}
		action = "platform." + action
	}
	return audit.Record(r.Context(), s.d.Store.Org(org), s.user(r).ID, action, resource, meta)
}
func (s *server) setPlatformDNSProvider(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProviderID string `json:"provider_id"`
	}
	if err := decode(w, r, &body, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	m, ok := s.d.Certs.(interface {
		SetPlatformDNSProvider(context.Context, string) error
	})
	if !ok {
		s.writeError(w, r, unavailable("platform certificates"))
		return
	}
	if err := m.SetPlatformDNSProvider(r.Context(), body.ProviderID); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.auditHTTPS(r, "dns_provider.default", "platform", map[string]any{"provider_id": body.ProviderID}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getProjectHTTPS(w, r)
}
