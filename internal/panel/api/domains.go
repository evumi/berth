package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// GeneratedHostname is the platform name for a service in an environment (ARCHITECTURE §6):
// <service>-<env>.<org>.<base> with a base domain, else <service>-<env>-<org>.<ip>.sslip.io.
// Labels are cut to 63 characters.
func GeneratedHostname(serviceSlug, envName, orgSlug, baseDomain, publicIP string) string {
	label := func(s string) string { return strings.Trim(trimSlug(s, 63), "-") }
	if baseDomain != "" {
		return label(serviceSlug+"-"+envName) + "." + label(orgSlug) + "." + strings.ToLower(baseDomain)
	}
	return label(serviceSlug+"-"+envName+"-"+orgSlug) + "." + publicIP + ".sslip.io"
}

func (s *server) generatedHostname(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (string, error) {
	o, err := os.Get(ctx)
	if err != nil {
		return "", err
	}
	return GeneratedHostname(svc.Slug, env.Name, o.Slug, s.d.BaseDomain, s.d.PublicIP), nil
}

// ensureGeneratedDomain gives a public service with a port its platform hostname in env. It
// runs on every deployment request, so services made public later and new preview
// environments get one too. Reports whether a domain was created.
func (s *server) ensureGeneratedDomain(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (bool, error) {
	if !svc.Public || svc.Port == 0 {
		return false, nil
	}
	if has, err := hasGenerated(ctx, os, svc.ID, env.ID); err != nil || has {
		return false, err
	}
	host, err := s.generatedHostname(ctx, os, svc, env)
	if err != nil {
		return false, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		h := host
		if attempt > 0 {
			// Another org's slug combination can collide; disambiguate the first label.
			first, rest, _ := strings.Cut(host, ".")
			h = trimSlug(first, 63-5) + "-" + ids.Random(4) + "." + rest
		}
		err = os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: h, Generated: true})
		if errors.Is(err, core.ErrConflict) {
			// The store allows one generated domain per (service, environment): a concurrent
			// deployment request may have just created it.
			if has, herr := hasGenerated(ctx, os, svc.ID, env.ID); herr == nil && has {
				return false, nil
			}
			continue
		}
		return err == nil, err
	}
	return false, err
}

func hasGenerated(ctx context.Context, os store.OrgStore, svcID, envID string) (bool, error) {
	ds, err := os.Domains(ctx, svcID, envID)
	if err != nil {
		return false, err
	}
	for _, d := range ds {
		if d.Generated {
			return true, nil
		}
	}
	return false, nil
}

func (s *server) listDomains(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	envID := r.URL.Query().Get("environment")
	if envID != "" {
		if _, err := s.envForService(ctx, os, svc, envID); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	ds, err := os.Domains(ctx, svc.ID, envID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	certs, err := s.d.Store.System().Certificates(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	views := domainViews(ds, certs, svc.ProjectID, s.now())
	if m, ok := s.d.Certs.(interface{ DomainRetryAt(core.Domain) time.Time }); ok {
		for i := range views {
			if views[i].CertStatus == "failed" || views[i].CertStatus == "pending" {
				if at := m.DomainRetryAt(views[i].Domain); !at.IsZero() {
					views[i].RetryAt = &at
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, items(views))
}

// envForService loads an environment of the org that belongs to the service's project.
func (s *server) envForService(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (*core.Environment, error) {
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if env.ProjectID != svc.ProjectID {
		return nil, notFound("environment")
	}
	return env, nil
}

type createDomainReq struct {
	EnvironmentID string `json:"environment_id"`
	Hostname      string `json:"hostname"`
}

func (s *server) createDomain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req createDomainReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.envForService(ctx, os, svc, req.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(req.Hostname)), ".")
	if !validHostname(host) {
		s.writeError(w, r, invalid("hostname", "hostname must be a fully qualified domain name such as app.example.com"))
		return
	}
	gen, err := s.generatedHostname(ctx, os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	generated := host == gen
	if s.reservedHost(host) {
		s.writeError(w, r, invalid("hostname", "this hostname is used by the platform itself"))
		return
	}
	if !generated && s.platformHost(host) {
		s.writeError(w, r, invalid("hostname", "hostnames under the platform domain are assigned automatically"))
		return
	}
	d := &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: host, Generated: generated}
	if !generated {
		d.CertStatus = "waiting_dns"
	}
	if err := os.CreateDomain(ctx, d); err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = &Error{Status: http.StatusConflict, Code: codeConflict, Message: "this hostname is already in use", Field: "hostname"}
		}
		s.writeError(w, r, err)
		return
	}
	s.routesChanged(ctx)
	s.audit(r, os, "domain.create", "domain:"+d.ID, map[string]any{"hostname": host, "service_id": svc.ID, "environment_id": env.ID})
	writeJSON(w, http.StatusCreated, d)
}

// platformHost reports names only the platform may assign: under the base domain, or any
// sslip.io name when there is no base domain.
func (s *server) platformHost(host string) bool {
	if b := strings.ToLower(s.d.BaseDomain); b != "" && (host == b || strings.HasSuffix(host, "."+b)) {
		return true
	}
	return host == "sslip.io" || strings.HasSuffix(host, ".sslip.io")
}

// reservedHost reports the panel's own hostname and the mesh hostnames (Headscale, DERP): a
// tenant domain with one of them would take over the panel's or the mesh's traffic.
func (s *server) reservedHost(host string) bool {
	all := append([]string{s.d.PanelHost}, s.d.ReservedHosts...)
	if s.d.PanelURL != nil {
		all = append(all, s.d.PanelURL.Hosts()...) // the panel domain, read now: it changes at runtime
	}
	for _, h := range all {
		if h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), "."); h != "" && h == host {
			return true
		}
	}
	return false
}

func (s *server) deleteDomain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	id := chi.URLParam(r, "domain")
	if err := os.DeleteDomain(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.routesChanged(ctx)
	s.audit(r, os, "domain.delete", "domain:"+id, nil)
	noContent(w)
}

func (s *server) serviceDomainDNSTargets(w http.ResponseWriter, r *http.Request) {
	if _, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service")); err != nil {
		s.writeError(w, r, err)
		return
	}
	targets, err := (certs.DomainDNSChecker{Nodes: s.d.Store.System(), Resolver: s.resolver()}).Targets(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, items(targets))
}

func (s *server) recheckServiceDomainDNS(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	domains, err := os.Domains(ctx, svc.ID, "")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var domain *core.Domain
	for i := range domains {
		if domains[i].ID == chi.URLParam(r, "domain") {
			domain = &domains[i]
			break
		}
	}
	if domain == nil {
		s.writeError(w, r, notFound("domain"))
		return
	}
	m, ok := s.d.Certs.(interface {
		RecheckDomainDNS(context.Context, core.Domain) (*certs.DomainDNSResult, error)
	})
	if !ok {
		s.writeError(w, r, unavailable("certificate DNS verification"))
		return
	}
	result, err := m.RecheckDomainDNS(ctx, *domain)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "domain.dns_check", "domain:"+domain.ID, map[string]any{"status": result.Status})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}
