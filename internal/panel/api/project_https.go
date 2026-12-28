package api

// HTTPS certificates: the org-scoped routes (/orgs/{org}/https/...) are the current API
// (docs/DNS-PROVIDERS-AND-DB-TLS.md §3, §5); the legacy /orgs/{org}/projects/{project}/https...
// routes are a deprecated alias that reads and writes the same org-scoped configuration,
// filtered to one project, and the platform routes (/platform/https/...) reuse every handler
// here with org == "" (platformHTTPS(r) == true). getHTTPSView renders all three shapes.

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/store"
)

// projectHTTPSManager is what the panel needs from internal/panel/certs for the HTTPS API
// (*certs.Manager satisfies it). The name predates the org-scoped routes; it now backs every
// scope (platform, org, and the deprecated project alias).
type projectHTTPSManager interface {
	SaveDNSProvider(context.Context, string, string, string, certs.DNSCredentials) (string, error)
	TestDNSProvider(context.Context, string, string) error
	RequestCertificatesWithProject(context.Context, string, string, string, []string) error
	RetryCertificate(context.Context, string, string) error
}

// sharedProviderManager exposes the platform providers shared into an org (docs §3.2).
// A Certs dependency that does not implement it (a fake in a test, or an older build) simply
// shows no shared providers; it is not a 503, since the org's own providers still work.
type sharedProviderManager interface {
	SharedProviders(context.Context, string) ([]store.DNSProvider, error)
}

// httpsProviderChanger moves certificates between DNS providers and deletes providers. It is
// separate from projectHTTPSManager so a Certs dependency without it answers 503 on these
// routes only.
type httpsProviderChanger interface {
	SetCertificateProvider(ctx context.Context, org, id, provider string) error
	DeleteDNSProvider(ctx context.Context, org, id, replacement string) (int, error)
	SwitchPlatformDNSProvider(ctx context.Context, id string, rebind bool) (int, error)
}

func (s *server) httpsProject(w http.ResponseWriter, r *http.Request) (*store.HTTPSConfig, bool, string) {
	var c *store.HTTPSConfig
	var err error
	var org string
	if platformHTTPS(r) {
		c, err = s.d.Store.System().PlatformHTTPS(r.Context())
		org = ""
	} else {
		org = chi.URLParam(r, "org")
		// The legacy project route reads and writes the org's configuration; the project
		// must still exist in this org, so another org's project id stays "not found".
		if project := chi.URLParam(r, "project"); project != "" {
			if _, err = s.org(r).Project(r.Context(), project); err != nil {
				s.writeError(w, r, err)
				return nil, false, ""
			}
		}
		c, err = s.org(r).OrgHTTPS(r.Context())
	}
	if err != nil {
		s.writeError(w, r, err)
		return nil, false, ""
	}
	return c, true, org
}
func (s *server) httpsManager(w http.ResponseWriter, r *http.Request) (projectHTTPSManager, bool) {
	m, ok := s.d.Certs.(projectHTTPSManager)
	if !ok {
		s.writeError(w, r, unavailable("project certificates"))
	}
	return m, ok
}

// ownsHTTPSProvider reports whether id is one of c's own providers (never a platform provider
// shared into an org): a shared provider is visible but not editable or testable from the org
// that receives it (docs §3.2).
func ownsHTTPSProvider(c *store.HTTPSConfig, id string) bool {
	for _, p := range c.Providers {
		if p.ID == id {
			return true
		}
	}
	return false
}

// ownsHTTPSRequest reports whether id is one of c's own certificate requests. Checked before
// retrying one: a certificate id from another scope must be "not found" (AGENTS.md rule 2),
// not a 503 from a Certs dependency that happens to be unavailable.
func ownsHTTPSRequest(c *store.HTTPSConfig, id string) bool {
	for _, req := range c.Requests {
		if req.ID == id {
			return true
		}
	}
	return false
}

// strSlice never serializes as JSON null.
func strSlice(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// providerView renders one provider for a GET response. shared marks a platform provider
// shown read-only inside an org's view (docs §3.2); includeShares adds shared_org_ids, shown
// only in the platform's own view of its providers.
func providerView(p store.DNSProvider, shared, includeShares bool) map[string]any {
	v := map[string]any{
		"id": p.ID, "name": p.Name, "kind": p.Kind, "configured": len(p.Cipher) > 0,
		"updated_at": p.UpdatedAt, "zones": strSlice(p.Zones),
	}
	if !p.ZonesAt.IsZero() {
		v["zones_at"] = p.ZonesAt
	}
	if shared {
		v["source"] = "platform"
		v["shared"] = true
	}
	if includeShares {
		v["shared_org_ids"] = strSlice(p.SharedOrgIDs)
	}
	return v
}

// sharedHTTPSProviders is the platform providers shared into org, or an empty list when Certs
// does not implement SharedProviders (platform scope, or a test fake).
func (s *server) sharedHTTPSProviders(ctx context.Context, org string) ([]store.DNSProvider, error) {
	if org == "" {
		return nil, nil
	}
	m, ok := s.d.Certs.(sharedProviderManager)
	if !ok {
		return nil, nil
	}
	return m.SharedProviders(ctx, org)
}

// getHTTPSView renders the three shapes of GET .../https: platform, the current org view, and
// the deprecated per-project alias (docs §5). The project alias filters certificates down to
// the project (or unscoped ones) and marks the response deprecated; it is otherwise identical
// to the org view, including the providers shared in from the platform.
func (s *server) getHTTPSView(w http.ResponseWriter, r *http.Request) {
	c, ok, org := s.httpsProject(w, r)
	if !ok {
		return
	}
	isPlatform := platformHTTPS(r)
	project := chi.URLParam(r, "project")

	providers := []map[string]any{}
	for _, p := range c.Providers {
		providers = append(providers, providerView(p, false, isPlatform))
	}
	if !isPlatform {
		shared, err := s.sharedHTTPSProviders(r.Context(), org)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, p := range shared {
			providers = append(providers, providerView(p, true, false))
		}
	}

	certRecords, err := s.d.Store.System().CertificatesMeta(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	requests := []map[string]any{}
	for _, req := range c.Requests {
		if project != "" && req.ProjectID != "" && req.ProjectID != project {
			continue
		}
		v := map[string]any{
			"id": req.ID, "provider_id": req.ProviderID, "name": req.Name, "status": req.Status,
			"error": req.Error, "attempts": req.Attempts, "retry_at": req.RetryAt, "updated_at": req.UpdatedAt,
			"project_id": req.ProjectID,
		}
		for _, crt := range certRecords {
			if crt.ID == req.ID && crt.OrgID == c.OrgID {
				v["not_after"] = crt.NotAfter
				v["renew_after"] = crt.RenewAfter
				break
			}
		}
		requests = append(requests, v)
	}

	scope := "org"
	if isPlatform {
		scope = "platform"
	}
	resp := map[string]any{
		"providers": providers, "certificates": requests, "scope": scope,
		"base_domain": s.d.BaseDomain, "default_provider_id": c.DefaultProviderID,
	}
	if project != "" {
		resp["deprecated"] = true
	}
	if isPlatform {
		resp["db_certificate"] = s.dbCertificateView(r.Context())
	}
	writeJSON(w, http.StatusOK, resp)
}
func (s *server) putDNSProvider(w http.ResponseWriter, r *http.Request) {
	_, ok, org := s.httpsProject(w, r)
	if !ok {
		return
	}
	m, ok := s.httpsManager(w, r)
	if !ok {
		return
	}
	var body struct {
		ID           string    `json:"id"`
		Name         string    `json:"name"`
		SharedOrgIDs *[]string `json:"shared_org_ids"`
		certs.DNSCredentials
	}
	if err := decode(w, r, &body, 32<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	// shared_org_ids is only meaningful on the platform's own providers (docs §3.2); an org
	// cannot grant itself (or anyone else) access to its own provider this way.
	sharing := body.SharedOrgIDs != nil && platformHTTPS(r)
	if sharing {
		for _, oid := range *body.SharedOrgIDs {
			if _, err := s.d.Store.Org(oid).Get(r.Context()); err != nil {
				s.writeError(w, r, invalid("shared_org_ids", "organization "+oid+" does not exist"))
				return
			}
		}
	}
	id, err := m.SaveDNSProvider(r.Context(), org, body.ID, body.Name, body.DNSCredentials)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if sharing {
		sm, ok := s.d.Certs.(interface {
			SetProviderShares(context.Context, string, []string) error
		})
		if !ok {
			s.writeError(w, r, unavailable("provider sharing"))
			return
		}
		if err := sm.SetProviderShares(r.Context(), id, *body.SharedOrgIDs); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if err = s.auditHTTPS(r, "dns_provider.saved", "dns_provider:"+id, map[string]any{}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getHTTPSView(w, r)
}
func (s *server) testDNSProvider(w http.ResponseWriter, r *http.Request) {
	c, ok, org := s.httpsProject(w, r)
	if !ok {
		return
	}
	providerID := chi.URLParam(r, "provider")
	// A platform provider shared into this org is visible but not testable from here (docs
	// §3.2): only the platform itself tests it.
	if !platformHTTPS(r) && !ownsHTTPSProvider(c, providerID) {
		s.writeError(w, r, notFound("provider"))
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
	if err := m.TestDNSProvider(r.Context(), org, providerID); err != nil {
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
	_, ok, org := s.httpsProject(w, r)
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
		// ProjectID tags the request for display on the org's new route (docs §5); the
		// legacy project route takes the project from the URL instead and ignores this field.
		ProjectID string `json:"project_id"`
	}
	if err := decode(w, r, &body, 32<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	project := chi.URLParam(r, "project")
	if project == "" && !platformHTTPS(r) {
		project = body.ProjectID
		if project != "" {
			if _, err := s.org(r).Project(r.Context(), project); err != nil {
				s.writeError(w, r, err)
				return
			}
		}
	}
	if err := m.RequestCertificatesWithProject(r.Context(), org, project, body.ProviderID, body.Names); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.auditHTTPS(r, "certificate.requested", "", map[string]any{"count": len(body.Names)}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getHTTPSView(w, r)
}
func (s *server) retryProjectCertificate(w http.ResponseWriter, r *http.Request) {
	c, ok, org := s.httpsProject(w, r)
	if !ok {
		return
	}
	if !ownsHTTPSRequest(c, chi.URLParam(r, "certificate")) {
		s.writeError(w, r, notFound("certificate"))
		return
	}
	m, ok := s.httpsManager(w, r)
	if !ok {
		return
	}
	if err := m.RetryCertificate(r.Context(), org, chi.URLParam(r, "certificate")); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.auditHTTPS(r, "certificate.retried", "certificate:"+chi.URLParam(r, "certificate"), map[string]any{}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getHTTPSView(w, r)
}

// setCertificateProvider changes which DNS provider renews one certificate request. The
// certificate id and the provider are both resolved in the caller's scope.
func (s *server) setCertificateProvider(w http.ResponseWriter, r *http.Request) {
	c, ok, org := s.httpsProject(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "certificate")
	if !ownsHTTPSRequest(c, id) {
		s.writeError(w, r, notFound("certificate"))
		return
	}
	var body struct {
		ProviderID string `json:"provider_id"`
	}
	if err := decode(w, r, &body, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if body.ProviderID == "" {
		s.writeError(w, r, invalid("provider_id", "required"))
		return
	}
	m, ok := s.d.Certs.(httpsProviderChanger)
	if !ok {
		s.writeError(w, r, unavailable("certificate providers"))
		return
	}
	if err := m.SetCertificateProvider(r.Context(), org, id, body.ProviderID); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.auditHTTPS(r, "certificate.provider_changed", "certificate:"+id, map[string]any{"provider_id": body.ProviderID}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getHTTPSView(w, r)
}

// deleteDNSProvider removes one of the scope's own providers. A platform provider shared into
// an organization is not the organization's to delete, so it is "not found" there.
func (s *server) deleteDNSProvider(w http.ResponseWriter, r *http.Request) {
	c, ok, org := s.httpsProject(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "provider")
	if !ownsHTTPSProvider(c, id) {
		s.writeError(w, r, notFound("provider"))
		return
	}
	m, ok := s.d.Certs.(httpsProviderChanger)
	if !ok {
		s.writeError(w, r, unavailable("certificate providers"))
		return
	}
	replacement := r.URL.Query().Get("replace_with")
	moved, err := m.DeleteDNSProvider(r.Context(), org, id, replacement)
	if err != nil {
		// The only invalid input this call takes is the replacement.
		if errors.Is(err, core.ErrInvalid) {
			err = invalid("replace_with", "not another DNS provider available here")
		}
		s.writeError(w, r, err)
		return
	}
	meta := map[string]any{"certificates": moved}
	if replacement != "" {
		meta["replaced_by"] = replacement
	}
	if err := s.auditHTTPS(r, "dns_provider.deleted", "dns_provider:"+id, meta); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.getHTTPSView(w, r)
}
