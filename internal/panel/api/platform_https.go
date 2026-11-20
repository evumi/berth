package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store"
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
		// RebindCertificates also moves the requests on the previous default provider.
		RebindCertificates bool `json:"rebind_certificates"`
	}
	if err := decode(w, r, &body, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	meta := map[string]any{"provider_id": body.ProviderID}
	if body.RebindCertificates {
		m, ok := s.d.Certs.(httpsProviderChanger)
		if !ok {
			s.writeError(w, r, unavailable("platform certificates"))
			return
		}
		moved, err := m.SwitchPlatformDNSProvider(r.Context(), body.ProviderID, true)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		meta["certificates"] = moved
	} else {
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
	}
	if err := s.auditHTTPS(r, "dns_provider.default", "platform", meta); err != nil {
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

// dbCertState is the derived state of the platform's *.db.<base domain> certificate.
// Status is off, pending, failed or issued; Reason says why it is not issued (a fixed code,
// safe for tenants). Error is the request's last error and is only shown to platform admins.
type dbCertState struct {
	Enabled bool   `json:"enabled"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Error   string `json:"error,omitempty"`
}

const (
	dbCertReasonNoBaseDomain = "no_base_domain"
	dbCertReasonNoProvider   = "no_default_provider"
	dbCertReasonNotEnabled   = "not_enabled"
	dbCertReasonIssuing      = "issuing"
	dbCertReasonFailed       = "failed"
)

// platformDBCertState is derived, never stored, from the certificate itself and (failing that)
// the matching request's state. A request created by DBCertificateNeeded without the toggle
// still counts, so its progress is visible.
func (s *server) platformDBCertState(ctx context.Context) dbCertState {
	cfg, err := s.d.Store.System().PlatformHTTPS(ctx)
	if err != nil || cfg == nil {
		cfg = &store.HTTPSConfig{}
	}
	st := dbCertState{Enabled: cfg.DBCertificate, Status: "off"}
	if m, ok := s.d.Certs.(dbCertificateManager); ok {
		if c, _, err := m.DBCertificate(ctx); err == nil && c != nil {
			st.Status = "issued"
			return st
		}
	}
	if s.d.BaseDomain == "" {
		st.Reason = dbCertReasonNoBaseDomain
		return st
	}
	want := "*.db." + s.d.BaseDomain
	for _, req := range cfg.Requests {
		if req.Name != want {
			continue
		}
		if req.Status == "failed" {
			st.Status, st.Reason, st.Error = "failed", dbCertReasonFailed, req.Error
		} else {
			st.Status, st.Reason = "pending", dbCertReasonIssuing
		}
		return st
	}
	switch {
	case cfg.DefaultProviderID == "":
		st.Reason = dbCertReasonNoProvider
	case !cfg.DBCertificate:
		st.Reason = dbCertReasonNotEnabled
	default:
		// Enabled with a provider: the next certificate sync creates the request.
		st.Status, st.Reason = "pending", dbCertReasonIssuing
	}
	return st
}

// dbCertificateView is the "db_certificate" object on GET /platform/https/ (admins only).
func (s *server) dbCertificateView(ctx context.Context) dbCertState {
	return s.platformDBCertState(ctx)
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
