package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/paneldomain"
)

// PanelDomain is the platform panel domain setting (*paneldomain.Service; ARCHITECTURE §6
// "Panel domain"). Nil: those routes answer 503.
type PanelDomain interface {
	Get(ctx context.Context) (*paneldomain.View, error)
	Put(ctx context.Context, req paneldomain.PutRequest) (*paneldomain.View, error)
	Switch(ctx context.Context) (*paneldomain.View, error)
	Delete(ctx context.Context) error
	CheckDNS(ctx context.Context, domain string) (*paneldomain.DNSResult, error)
}

func (s *server) panelDomain(w http.ResponseWriter, r *http.Request) bool {
	if s.d.PanelDomain == nil {
		s.writeError(w, r, unavailable("panel domain"))
		return false
	}
	return true
}

func (s *server) getPanelDomain(w http.ResponseWriter, r *http.Request) {
	if !s.panelDomain(w, r) {
		return
	}
	v, err := s.d.PanelDomain.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) putPanelDomain(w http.ResponseWriter, r *http.Request) {
	if !s.panelDomain(w, r) {
		return
	}
	var req paneldomain.PutRequest
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.PanelDomain.Put(r.Context(), req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.panel_domain.set", map[string]any{"domain": v.Domain, "https_only": v.HTTPSOnly, "skip_dns_check": req.SkipDNSCheck})
	writeJSON(w, http.StatusOK, v)
}

func (s *server) switchPanelDomain(w http.ResponseWriter, r *http.Request) {
	if !s.panelDomain(w, r) {
		return
	}
	v, err := s.d.PanelDomain.Switch(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.panel_domain.switch", map[string]any{"domain": v.Active, "panel_url": v.PanelURL})
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deletePanelDomain(w http.ResponseWriter, r *http.Request) {
	if !s.panelDomain(w, r) {
		return
	}
	if err := s.d.PanelDomain.Delete(r.Context()); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.panel_domain.delete", nil)
	noContent(w)
}

func (s *server) checkPanelDomainDNS(w http.ResponseWriter, r *http.Request) {
	if !s.panelDomain(w, r) {
		return
	}
	var req struct {
		Domain string `json:"domain"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.PanelDomain.CheckDNS(r.Context(), req.Domain)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// auditPlatform records a platform action in the platform org's log (its owners are the admins).
func (s *server) auditPlatform(r *http.Request, action string, meta map[string]any) {
	s.auditTarget(r, action, "platform", meta)
}

func (s *server) auditTarget(r *http.Request, action, target string, meta map[string]any) {
	ctx := r.Context()
	orgID, err := s.d.Store.System().FirstOrgID(ctx)
	if err != nil || orgID == "" {
		return
	}
	if err := audit.Record(ctx, s.d.Store.Org(orgID), s.user(r).ID, action, target, meta); err != nil {
		s.log.ErrorContext(ctx, "audit", "action", action, "err", err)
	}
}

// secure reports whether cookies set in answer to r get the Secure flag: the request reached
// the panel over TLS under a panel hostname (panelurl.Provider.SecureHost). Without a provider,
// Deps.Secure decides. Plain-http access by IP:port (the recovery path) never gets Secure
// cookies, which a browser would drop there.
func (s *server) secure(r *http.Request) bool {
	if s.d.PanelURL != nil {
		return s.d.PanelURL.SecureHost(r.Host)
	}
	return s.d.Secure
}

// panelOrigins are the origins accepted as the panel's own besides the request's host.
func (s *server) panelOrigins() []string {
	var out []string
	if s.d.PanelOrigin != "" {
		out = append(out, strings.TrimSuffix(s.d.PanelOrigin, "/"))
	}
	if s.d.PanelURL != nil {
		out = append(out, s.d.PanelURL.Origins()...)
	}
	return out
}
