package api

import (
	"context"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
	"net/http"
)

type projectHTTPSManager interface {
	SaveDNSProvider(context.Context, string, string, string, string, certs.DNSCredentials) (string, error)
	TestDNSProvider(context.Context, string, string, string) error
	RequestCertificates(context.Context, string, string, string, []string) error
	RetryCertificate(context.Context, string, string, string) error
}

func (s *server) httpsProject(w http.ResponseWriter, r *http.Request) (*store.HTTPSConfig, bool) {
	var c *store.HTTPSConfig
	var err error
	if platformHTTPS(r) {
		c, err = s.d.Store.System().PlatformHTTPS(r.Context())
	} else {
		c, err = s.org(r).ProjectHTTPS(r.Context(), chi.URLParam(r, "project"))
	}
	if err != nil {
		s.writeError(w, r, err)
		return nil, false
	}
	return c, true
}
func (s *server) httpsManager(w http.ResponseWriter, r *http.Request) (projectHTTPSManager, bool) {
	m, ok := s.d.Certs.(projectHTTPSManager)
	if !ok {
		s.writeError(w, r, unavailable("project certificates"))
	}
	return m, ok
}
func (s *server) getProjectHTTPS(w http.ResponseWriter, r *http.Request) {
	c, ok := s.httpsProject(w, r)
	if !ok {
		return
	}
	providers := []map[string]any{}
	requests := []map[string]any{}
	certs, err := s.d.Store.System().Certificates(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for _, p := range c.Providers {
		providers = append(providers, map[string]any{"id": p.ID, "name": p.Name, "kind": p.Kind, "configured": len(p.Cipher) > 0, "updated_at": p.UpdatedAt})
	}
	for _, req := range c.Requests {
		v := map[string]any{"id": req.ID, "provider_id": req.ProviderID, "name": req.Name, "status": req.Status, "error": req.Error, "attempts": req.Attempts, "retry_at": req.RetryAt, "updated_at": req.UpdatedAt}
		for _, crt := range certs {
			if crt.ID == req.ID && crt.OrgID == c.OrgID && crt.ProjectID == c.ProjectID {
				v["not_after"] = crt.NotAfter
				v["renew_after"] = crt.RenewAfter
				break
			}
		}
		requests = append(requests, v)
	}
	scope := "project"
	if platformHTTPS(r) {
		scope = "platform"
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": providers, "certificates": requests, "scope": scope, "base_domain": s.d.BaseDomain, "default_provider_id": c.DefaultProviderID})
}
func (s *server) putDNSProvider(w http.ResponseWriter, r *http.Request) {
	c, ok := s.httpsProject(w, r)
	if !ok {
		return
	}
	m, ok := s.httpsManager(w, r)
	if !ok {
		return
	}
	var body struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		certs.DNSCredentials
	}
	if err := decode(w, r, &body, 32<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	id, err := m.SaveDNSProvider(r.Context(), c.OrgID, c.ProjectID, body.ID, body.Name, body.DNSCredentials)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err = s.auditHTTPS(r, "dns_provider.saved", "dns_provider:"+id, map[string]any{"project_id": c.ProjectID}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getProjectHTTPS(w, r)
}
func (s *server) testDNSProvider(w http.ResponseWriter, r *http.Request) {
	c, ok := s.httpsProject(w, r)
	if !ok {
		return
	}
	m, ok := s.httpsManager(w, r)
	if !ok {
		return
	}
	if ok, _ := s.reveals.allow("dns:"+s.user(r).ID, s.now()); !ok {
		s.writeError(w, r, &Error{Status: 429, Code: codeRateLimited, Message: "too many provider checks"})
		return
	}
	if err := m.TestDNSProvider(r.Context(), c.OrgID, c.ProjectID, chi.URLParam(r, "provider")); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			s.writeError(w, r, err)
		} else {
			s.writeError(w, r, invalid("provider", "Provider check failed; check token validity, DNS zone read permissions and network access"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
func (s *server) requestCertificates(w http.ResponseWriter, r *http.Request) {
	c, ok := s.httpsProject(w, r)
	if !ok {
		return
	}
	m, ok := s.httpsManager(w, r)
	if !ok {
		return
	}
	var body struct {
		ProviderID string   `json:"provider_id"`
		Names      []string `json:"names"`
	}
	if err := decode(w, r, &body, 32<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := m.RequestCertificates(r.Context(), c.OrgID, c.ProjectID, body.ProviderID, body.Names); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.auditHTTPS(r, "certificate.requested", "project:"+c.ProjectID, map[string]any{"count": len(body.Names)}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getProjectHTTPS(w, r)
}
func (s *server) retryProjectCertificate(w http.ResponseWriter, r *http.Request) {
	c, ok := s.httpsProject(w, r)
	if !ok {
		return
	}
	m, ok := s.httpsManager(w, r)
	if !ok {
		return
	}
	if err := m.RetryCertificate(r.Context(), c.OrgID, c.ProjectID, chi.URLParam(r, "certificate")); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.auditHTTPS(r, "certificate.retried", "certificate:"+chi.URLParam(r, "certificate"), map[string]any{"project_id": c.ProjectID}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getProjectHTTPS(w, r)
}
