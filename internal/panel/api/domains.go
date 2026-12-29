package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/dnscheck"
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
	if !svc.Public || (svc.Port == 0 && svc.Kind != core.ServiceKindStatic) {
		return false, nil
	}
	if has, err := hasGenerated(ctx, os, svc.ID, env.ID); err != nil || has {
		return false, err
	}
	host, err := s.generatedHostname(ctx, os, svc, env)
	if err != nil {
		return false, err
	}
	for attempt := range 3 {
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
	views, err := s.domainViewsFor(ctx, ds, svc.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.addGeneratedRouting(ctx, os, svc, views); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(views))
}

// domainViewsFor adds certificate metadata, the freshest DNS state, the ACME retry time and
// the combined state to domains of one project.
func (s *server) domainViewsFor(ctx context.Context, ds []core.Domain, project string) ([]domainView, error) {
	certs, err := s.d.Store.System().CertificatesMeta(ctx)
	if err != nil {
		return nil, err
	}
	dm, hasDNS := s.dnsManager()
	if hasDNS {
		for i := range ds {
			if !ds[i].UsesPlatformCertificate() {
				ds[i].DNS = dm.DomainDNSState(ds[i])
			}
		}
	}
	views := domainViews(ds, certs, project, s.now())
	m, hasRetry := s.d.Certs.(interface{ DomainRetryAt(core.Domain) time.Time })
	for i := range views {
		if hasRetry && (views[i].CertStatus == "failed" || views[i].CertStatus == "pending" || views[i].CertStatus == "waiting_dns") {
			if at := m.DomainRetryAt(views[i].Domain); !at.IsZero() {
				views[i].RetryAt = &at
			}
		}
	}
	return views, nil
}

// domainState folds DNS verification and certificate status into the one state the UI shows
// (docs/API.md "Domains").
func domainState(d core.Domain) string {
	switch d.CertStatus {
	case "issued":
		return "certificate_active"
	case "failed":
		return "error"
	}
	if d.UsesPlatformCertificate() {
		return "issuing_certificate"
	}
	// "verifying" means not checked yet, like nil: without a DNS gate (no verifier) the order
	// runs while the stored state never leaves it.
	if d.DNS == nil || d.DNS.Status == core.DomainDNSVerifying {
		if d.CertStatus == "waiting_dns" {
			return "verifying"
		}
		return "issuing_certificate"
	}
	switch d.DNS.Status {
	case core.DomainDNSValid, core.DomainDNSProxied, core.DomainDNSExempt:
		return "issuing_certificate"
	case core.DomainDNSNotFound:
		return "pending_dns"
	case core.DomainDNSInvalid, core.DomainDNSProxyBlocked:
		return "invalid_configuration"
	case core.DomainDNSError:
		return "error"
	default:
		return "verifying"
	}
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
	if svc.Kind == core.ServiceBackground {
		s.writeError(w, r, errBackgroundDomain())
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
	if !generated {
		exists, err := s.d.Store.System().StatusPageCustomDomainExists(ctx, host)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if exists {
			s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeConflict, Message: "this hostname is already in use", Field: "hostname"})
			return
		}
	}
	d := &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: host, Generated: generated}
	if m, ok := s.dnsManager(); ok && !generated {
		// Show the records to create at once; the verifier's first check follows within seconds.
		// Without DNS verification (no ACME, test issuers) the domain starts "pending" as before.
		if expected, apex, err := m.DomainDNSExpected(ctx, host); err == nil {
			d.CertStatus = "waiting_dns"
			d.DNS = &core.DomainDNS{Status: core.DomainDNSVerifying, Expected: expected, Apex: apex, Found: []core.DomainDNSRecord{},
				Message: "Checking DNS. Create the records below if you have not yet."}
		}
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
	view := domainView{Domain: *d}
	view.State = domainState(*d)
	writeJSON(w, http.StatusCreated, view)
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
	// The names agents dial on 443 (agent endpoints, set at runtime) are routed to the panel's
	// gRPC listener ahead of any HTTP route.
	if ih, ok := s.d.PanelEndpoints.(interface{ IngressHosts() []string }); ok && slices.Contains(ih.IngressHosts(), host) {
		return true
	}
	return s.ownHost(host)
}

// ownHost reports the panel's own hostnames and the mesh hostnames.
func (s *server) ownHost(host string) bool {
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

func isStorageDomain(d core.Domain) bool {
	return d.StorageEndpoint || d.StorageBucket != "" || d.StorageCustom
}

func (s *server) deleteDomain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	id := chi.URLParam(r, "domain")
	ds, err := os.Domains(ctx, "", "")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var dom *core.Domain
	for i := range ds {
		if ds[i].ID == id {
			dom = &ds[i]
			break
		}
	}
	if dom == nil || isStorageDomain(*dom) {
		s.writeError(w, r, notFound("domain"))
		return
	}
	if dom.Generated {
		s.writeError(w, r, invalid("domain", "generated domains cannot be deleted"))
		return
	}
	if err := os.DeleteDomain(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.unbindDeletedAnalyticsDomain(ctx, r, os, *dom)
	s.routesChanged(ctx)
	s.audit(r, os, "domain.delete", "domain:"+id, map[string]any{
		"hostname":       dom.Hostname,
		"service_id":     dom.ServiceID,
		"environment_id": dom.EnvironmentID,
	})
	noContent(w)
}

// domainDNSManager is what the domain handlers need from the certificate manager.
type domainDNSManager interface {
	RefreshDomainDNS(context.Context, core.Domain) (*core.DomainDNS, error)
	DomainDNSState(core.Domain) *core.DomainDNS
	DomainDNSExpected(context.Context, string) ([]core.DomainDNSRecord, bool, error)
	DomainDNSTargets(context.Context) ([]core.DomainDNSRecord, error)
}

func (s *server) dnsManager() (domainDNSManager, bool) {
	m, ok := s.d.Certs.(domainDNSManager)
	return m, ok
}

func (s *server) serviceDomainDNSTargets(w http.ResponseWriter, r *http.Request) {
	svc, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var targets []core.DomainDNSRecord
	if m, ok := s.dnsManager(); ok {
		targets, err = m.DomainDNSTargets(r.Context())
	}
	if targets == nil && (err == nil || errors.Is(err, certs.ErrDNSUnavailable)) {
		// No certificate manager: still show where DNS should point.
		targets, err = (certs.DomainDNSChecker{Nodes: s.d.Store.System(), Resolver: certs.SystemResolver{}}).Targets(r.Context())
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if targets, err = s.nearestTargets(r, svc, targets); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, items(targets))
}

// nearestTargets marks each ingress address with how its node relates to where the service
// runs in the environment (?environment=, default production) and puts the nearest first:
// every ingress reaches the service over the mesh, but one in another region adds a region
// crossing to every request. Without a running service the order and the records are as
// they came.
func (s *server) nearestTargets(r *http.Request, svc *core.Service, targets []core.DomainDNSRecord) ([]core.DomainDNSRecord, error) {
	ctx := r.Context()
	os := s.org(r)
	envID := r.URL.Query().Get("environment")
	if envID == "" {
		envs, err := os.Environments(ctx, svc.ProjectID)
		if err != nil {
			return nil, err
		}
		for _, e := range envs {
			if e.Kind == core.EnvProduction && e.Status != core.EnvDeleted {
				envID = e.ID
			}
		}
	} else if env, err := os.Environment(ctx, envID); err != nil || env.ProjectID != svc.ProjectID {
		return nil, notFound("environment")
	}
	if envID == "" {
		return targets, nil
	}
	nodes, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	instances, err := os.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	where := dnscheck.PlacementOf(instances, nodes)
	ingresses := dnscheck.Ingresses(nodes)
	byName := map[string]dnscheck.Ingress{}
	for _, ing := range ingresses {
		byName[ing.Name] = ing
	}
	rank := map[string]int{dnscheck.RelationLocal: 0, dnscheck.RelationRegion: 1, "": 2, dnscheck.RelationRemote: 3}
	for i := range targets {
		if ing, ok := byName[targets[i].Node]; ok && targets[i].Node != "" {
			targets[i].Region, targets[i].Placement = ing.Region, dnscheck.Advice(ing, ingresses, where)
		}
	}
	sort.SliceStable(targets, func(a, b int) bool {
		// The CNAME target stays first; addresses are ordered nearest first.
		if (targets[a].Type == "CNAME") != (targets[b].Type == "CNAME") {
			return targets[a].Type == "CNAME"
		}
		return rank[targets[a].Placement] < rank[targets[b].Placement]
	})
	return targets, nil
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
	if domain.UsesPlatformCertificate() {
		s.writeError(w, r, invalid("domain", "platform hostnames need no DNS verification"))
		return
	}
	m, ok := s.dnsManager()
	if !ok {
		s.writeError(w, r, unavailable("certificate DNS verification"))
		return
	}
	// Each check queries public resolvers and probes the hostname from the panel: per user,
	// like the storage DNS check, so one member cannot keep the shared verifier busy.
	if ok, wait := s.reveals.allow("domain-dns:"+s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many DNS checks; wait before retrying"})
		return
	}
	// The check outlives a client that gives up: its result is stored for the next list.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	result, err := m.RefreshDomainDNS(checkCtx, *domain)
	switch {
	case errors.Is(err, certs.ErrDNSUnavailable):
		s.writeError(w, r, unavailable("certificate DNS verification"))
		return
	case errors.Is(err, certs.ErrDNSNotApplicable):
		s.writeError(w, r, invalid("domain", "platform hostnames need no DNS verification"))
		return
	case err != nil:
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "domain.dns_check", "domain:"+domain.ID, map[string]any{"hostname": domain.Hostname, "status": result.Status, "reason": result.Reason})
	domain.DNS = result
	views, err := s.domainViewsFor(ctx, []core.Domain{*domain}, svc.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, views[0])
}

// customDNSManager writes custom domains' DNS records through the organization's own DNS
// provider (certs.Manager; docs/API.md "Automatic DNS records").
type customDNSManager interface {
	SetDomainDNSAuto(ctx context.Context, d core.Domain, enabled bool) (*core.DomainDNSAuto, error)
}

// setDomainDNSAuto is POST .../domains/{domain}/dns-auto (member): turn automatic records on
// (which also runs them now: the "Retry") or off (Berth's records at the name are deleted).
func (s *server) setDomainDNSAuto(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decode(w, r, &req, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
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
	if domain.Generated || domain.UsesPlatformCertificate() {
		s.writeError(w, r, invalid("domain", "platform hostnames get their DNS from the platform"))
		return
	}
	m, ok := s.d.Certs.(customDNSManager)
	if !ok {
		s.writeError(w, r, unavailable("automatic DNS records"))
		return
	}
	// The provider calls outlive a client that gives up: the outcome is stored for the next list.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()
	st, err := m.SetDomainDNSAuto(callCtx, *domain, *req.Enabled)
	switch {
	case errors.Is(err, certs.ErrDNSUnavailable):
		s.writeError(w, r, unavailable("automatic DNS records"))
		return
	case errors.Is(err, certs.ErrDNSNotApplicable):
		s.writeError(w, r, invalid("domain", "platform hostnames get their DNS from the platform"))
		return
	case errors.Is(err, certs.ErrCustomDNSBusy):
		s.writeError(w, r, conflict("automatic DNS records are being updated for this domain; try again in a moment"))
		return
	case err != nil:
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "domain.dns_auto", "domain:"+domain.ID, map[string]any{"hostname": domain.Hostname, "enabled": *req.Enabled, "status": st.Status})
	domain.DNSAuto = st
	views, err := s.domainViewsFor(ctx, []core.Domain{*domain}, svc.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, views[0])
}
