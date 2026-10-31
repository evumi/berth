package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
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
	s.getHTTPSView(w, r)
}

// dbCertificateManager is the automatic *.db.<base domain> certificate the platform issues for
// database external access (docs/DNS-PROVIDERS-AND-DB-TLS.md §4.2).
type dbCertificateManager interface {
	DBCertificate(context.Context) (*core.Certificate, []byte, error)
	SetDBCertificate(context.Context, bool) error
}

// dbCertificateView is the "db_certificate" object on GET /platform/https/: enabled mirrors the
// platform HTTPS config's switch; status is derived, never stored, from the certificate itself
// and (failing that) the matching request's state.
func (s *server) dbCertificateView(ctx context.Context) map[string]any {
	cfg, cfgErr := s.d.Store.System().PlatformHTTPS(ctx)
	enabled := cfgErr == nil && cfg != nil && cfg.DBCertificate
	status := "off"
	if enabled {
		status = "pending"
		if m, ok := s.d.Certs.(dbCertificateManager); ok {
			if c, _, err := m.DBCertificate(ctx); err == nil && c != nil {
				status = "issued"
			} else if cfg != nil && s.d.BaseDomain != "" {
				want := "*.db." + s.d.BaseDomain
				for _, req := range cfg.Requests {
					if req.Name == want && req.Status == "failed" {
						status = "failed"
						break
					}
				}
			}
		}
	}
	return map[string]any{"enabled": enabled, "status": status}
}

// putDBCertificate turns the automatic *.db.<base domain> database certificate on or off
// (docs §4.2, §5). Turning it on does not itself require any external access to be using it
// yet; ensurePlatformRequests (certs) picks it up either way.
func (s *server) putDBCertificate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decode(w, r, &body, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if body.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
		return
	}
	m, ok := s.d.Certs.(dbCertificateManager)
	if !ok {
		s.writeError(w, r, unavailable("database certificates"))
		return
	}
	if err := m.SetDBCertificate(r.Context(), *body.Enabled); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.auditHTTPS(r, "db_certificate.set", "platform", map[string]any{"enabled": *body.Enabled}); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.dbCertificateView(r.Context()))
}
