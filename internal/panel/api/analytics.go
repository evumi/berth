package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/analytics"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

// Analytics is the Evumi service-analytics flow (internal/panel/analytics). Nil: 503.
type Analytics interface {
	State(context.Context, analytics.StateRequest) (*analytics.HostState, error)
	Connect(context.Context, analytics.ConnectRequest) (string, error)
	Callback(context.Context, analytics.CallbackRequest) (string, error)
	Bind(context.Context, analytics.BindRequest) error
	Unbind(ctx context.Context, orgID, userID, serviceID, environmentID string, routes analytics.Router) error
	Report(context.Context, analytics.ReportRequest) (analytics.ReportResponse, error)
	Site(ctx context.Context, orgID, userID, serviceID, environmentID, dataDomain string, allowedDomains ...string) (analytics.ReportResponse, error)
	DeleteConnection(ctx context.Context, orgID, userID, connectionID string, routes analytics.Router) (bool, error)
	Enroll(ctx context.Context, token string, req analytics.EnrollRequest) (analytics.EnrollResponse, error)
	RemoveProvider(ctx context.Context, orgID, userID, providerID string, routes analytics.Router) error
	SetCollection(ctx context.Context, req analytics.CollectionRequest, routes analytics.Router) error
	Tracked(ctx context.Context, orgID, projectID string) ([]analytics.TrackedService, error)
	Candidates(ctx context.Context, orgID, projectID string) ([]core.Service, error)
	Track(ctx context.Context, orgID, userID, serviceID, environmentID string) error
	Untrack(ctx context.Context, orgID, userID, serviceID, environmentID string, routes analytics.Router) error
}

// IntegrationKeys publishes the public half of Berth's integration signing keys
// (secrets.IntegrationSigner). Nil: the JWKS route answers 503.
type IntegrationKeys interface {
	JWKS(ctx context.Context) ([]byte, error)
}

const analyticsReportLimit = 32 << 10

const (
	codeAnalyticsNotBound         = "analytics_not_bound"
	codeAnalyticsReauth           = "analytics_reauth_required"
	codeAnalyticsUnavailable      = "analytics_provider_unavailable"
	codeAnalyticsUnsupported      = "analytics_unsupported_version"
	codeAnalyticsAlready          = "analytics_already_collecting"
	codeAnalyticsScope            = "analytics_scope_required"
	codeAnalyticsSiteConflict     = "analytics_site_conflict"
	codeAnalyticsSiteDomain       = "analytics_site_domain"
	codeAnalyticsProviderConflict = "analytics_provider_conflict"
)

// analyticsRoutes mounts the service and organization analytics routes under /orgs/{org}. Reads
// and reports need only membership (viewers included); connecting, binding and unbinding need
// member, and provider or connection removal needs owner.
func (s *server) analyticsRoutes(r chi.Router, orgWide, member, owner func(http.Handler) http.Handler) {
	r = r.With(noStore)
	r.With(orgWide).Get("/analytics/providers", s.listAnalyticsProviders)
	r.With(owner).Delete("/analytics/providers/{provider}", s.deleteAnalyticsProvider)
	r.With(orgWide).Get("/analytics/connections", s.listAnalyticsConnections)
	r.With(owner).Delete("/analytics/connections/{connection}", s.deleteAnalyticsConnection)
	r.Route("/projects/{project}/analytics", func(r chi.Router) {
		r.Get("/services", s.listTrackedAnalytics)
		r.Get("/candidates", s.listAnalyticsCandidates)
		r.With(member).Post("/services", s.trackAnalytics)
		r.With(member).Delete("/services/{service}", s.untrackAnalytics)
	})
	r.Route("/services/{service}/analytics", func(r chi.Router) {
		r.Get("/", s.getAnalyticsState)
		r.Get("/site", s.getAnalyticsSite)
		r.With(member).Post("/connect", s.connectAnalytics)
		r.With(member).Post("/bind", s.bindAnalytics)
		r.With(member).Delete("/", s.unbindAnalytics)
		r.With(member).Post("/collection", s.setAnalyticsCollection)
		r.Post("/reports/*", s.reportAnalytics)
	})
}

// analyticsProviderView and analyticsConnectionView are the list shapes the web client reads
// (web/src/lib/types.ts). They leave out client credentials and internal IDs.
type analyticsProviderView struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Name       string     `json:"name"`
	AppURL     string     `json:"app_url"`
	Status     string     `json:"status"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
}

type analyticsConnectionView struct {
	ID           string    `json:"id"`
	ProviderID   string    `json:"provider_id"`
	ProviderName string    `json:"provider_name"`
	TeamName     string    `json:"team_name"`
	SiteCount    int       `json:"site_count"`
	Status       string    `json:"status"`
	GrantedBy    string    `json:"granted_by"`
	CreatedAt    time.Time `json:"created_at"`
}

func (s *server) analyticsReady(w http.ResponseWriter, r *http.Request) bool {
	if s.d.Analytics == nil {
		s.writeError(w, r, unavailable("service analytics"))
		return false
	}
	return true
}

// analyticsTarget loads the service and its production environment, the only environment
// analytics binds to. Both are looked up through the org-scoped store before the feature's
// availability is checked, so a foreign ID is "not found" whether or not analytics is set up.
func (s *server) analyticsTarget(r *http.Request) (store.OrgStore, *core.Service, *core.Environment, error) {
	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		return nil, nil, nil, err
	}
	env, err := productionEnv(r.Context(), os, svc.ProjectID)
	if err != nil {
		return nil, nil, nil, err
	}
	if s.d.Analytics == nil {
		return nil, nil, nil, unavailable("service analytics")
	}
	return os, svc, env, nil
}

// analyticsDomains returns the eligible production hostnames Evumi may bind to for this
// service: every issued custom domain (creation order), else its generated platform hostname.
// Returns the default domain (first entry) alongside the full allowlist.
func (s *server) analyticsDomains(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (string, []string, error) {
	ds, err := os.Domains(ctx, svc.ID, env.ID)
	if err != nil {
		return "", nil, err
	}
	var allowed []string
	seen := map[string]bool{}
	for _, d := range ds {
		if d.Generated || d.CertStatus != "issued" || isStorageDomain(d) {
			continue
		}
		h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d.Hostname)), ".")
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		allowed = append(allowed, h)
	}
	if len(allowed) > 0 {
		return allowed[0], allowed, nil
	}
	gen, err := s.generatedHostname(ctx, os, svc, env)
	if err != nil {
		return "", nil, err
	}
	gen = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(gen)), ".")
	if gen == "" {
		return "", nil, nil
	}
	return gen, []string{gen}, nil
}

func bindingSiteCache(ctx context.Context, os store.OrgStore, connectionID string) string {
	if connectionID == "" {
		return ""
	}
	conns, err := os.AnalyticsConnections(ctx)
	if err != nil {
		return ""
	}
	for _, c := range conns {
		if c.ID == connectionID {
			return c.SiteCacheJSON
		}
	}
	return ""
}

// unbindDeletedAnalyticsDomain clears a service's Evumi binding when the production domain it
// was bound to (including alias, www.-stripped, or pending-collection matches) is deleted and
// no remaining production domain matches. Route refresh is left to deleteDomain.
func (s *server) unbindDeletedAnalyticsDomain(ctx context.Context, r *http.Request, os store.OrgStore, dom core.Domain) {
	if s.d.Analytics == nil {
		return
	}
	env, err := os.Environment(ctx, dom.EnvironmentID)
	if err != nil || env.Kind != core.EnvProduction {
		return
	}
	b, err := os.AnalyticsBinding(ctx, dom.ServiceID, dom.EnvironmentID)
	if err != nil || b == nil || (b.SiteID == "" && b.SiteDomain == "") {
		return
	}
	matchBinding := b
	siteCache := ""
	if b.SiteID != "" {
		siteCache = bindingSiteCache(ctx, os, b.ConnectionID)
	} else {
		// Pending site creation (SiteID == "", SiteDomain != ""): match directly by domain.
		matchBinding = &core.AnalyticsBinding{SiteID: "_", SiteDomain: b.SiteDomain}
	}
	if _, deletedMatched := analytics.MatchBindingDomain(siteCache, matchBinding, []string{dom.Hostname}); !deletedMatched {
		return
	}
	svc, err := os.Service(ctx, dom.ServiceID)
	if err != nil {
		return
	}
	_, remaining, err := s.analyticsDomains(ctx, os, svc, env)
	if err != nil {
		return
	}
	if _, stillMatches := analytics.MatchBindingDomain(siteCache, matchBinding, remaining); stillMatches {
		return
	}
	m := auth.MembershipFrom(ctx)
	u := s.user(r)
	if m == nil || u == nil {
		return
	}
	// Pass nil router: deleteDomain calls s.routesChanged(ctx) immediately afterward.
	if err := s.d.Analytics.Unbind(ctx, m.OrgID, u.ID, dom.ServiceID, dom.EnvironmentID, nil); err != nil && !errors.Is(err, core.ErrNotFound) {
		s.log.Warn("unbind analytics after domain delete", "service", dom.ServiceID, "domain", dom.ID, "err", err)
	}
}

func (s *server) analyticsRequest(r *http.Request, env *core.Environment, svcID string) analytics.StateRequest {
	return analytics.StateRequest{
		OrgID:         auth.MembershipFrom(r.Context()).OrgID,
		ServiceID:     svcID,
		EnvironmentID: env.ID,
		Manage:        core.CanEditArchitecture(s.effectiveRole(r, env.ProjectID)),
	}
}

func (s *server) writeAnalyticsState(w http.ResponseWriter, r *http.Request, os store.OrgStore, svc *core.Service, env *core.Environment) {
	dataDomain, allowed, err := s.analyticsDomains(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	req := s.analyticsRequest(r, env, svc.ID)
	req.DataDomain = dataDomain
	req.AllowedDomains = allowed
	st, err := s.d.Analytics.State(r.Context(), req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) getAnalyticsState(w http.ResponseWriter, r *http.Request) {
	os, svc, env, err := s.analyticsTarget(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeAnalyticsState(w, r, os, svc, env)
}

type connectAnalyticsReq struct {
	ProviderID string   `json:"providerId"`
	URL        string   `json:"url"`
	Scopes     []string `json:"scopes"`
	ReturnTo   string   `json:"returnTo"`
	Timezone   string   `json:"timezone"`
	DataDomain string   `json:"dataDomain"`
}

// analyticsReturnTo accepts only this service's analytics page, so the callback cannot send the
// browser anywhere else.
func analyticsReturnTo(raw, orgID, serviceID string) error {
	prefix := "/o/" + orgID + "/services/" + serviceID + "/analytics"
	rest, ok := strings.CutPrefix(raw, prefix)
	if !ok || (rest != "" && rest[0] != '?' && rest[0] != '#' && rest[0] != '/') {
		return invalid("returnTo", "returnTo must point to this service's analytics page")
	}
	return nil
}

func (s *server) connectAnalytics(w http.ResponseWriter, r *http.Request) {
	var in connectAnalyticsReq
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	orgID := auth.MembershipFrom(r.Context()).OrgID
	os, svc, env, err := s.analyticsTarget(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := analyticsReturnTo(in.ReturnTo, orgID, svc.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	tz, err := analytics.ValidTimezone(in.Timezone)
	if err != nil {
		s.writeError(w, r, invalid("timezone", "timezone must be an IANA zone name"))
		return
	}
	o, err := os.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	dataDomain, allowed, err := s.analyticsDomains(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if raw := strings.TrimSpace(in.DataDomain); raw != "" {
		reqDomain := strings.TrimSuffix(strings.ToLower(raw), ".")
		if reqDomain == "" || !slices.Contains(allowed, reqDomain) {
			s.writeError(w, r, invalid("dataDomain", "dataDomain must be an active production domain of this service"))
			return
		}
		dataDomain = reqDomain
	} else if b, berr := os.AnalyticsBinding(r.Context(), svc.ID, env.ID); berr == nil && b != nil && b.SiteID != "" {
		siteCache := bindingSiteCache(r.Context(), os, b.ConnectionID)
		if matched, ok := analytics.MatchBindingDomain(siteCache, b, allowed); ok {
			dataDomain = matched
		}
	}
	authorizeURL, err := s.d.Analytics.Connect(r.Context(), analytics.ConnectRequest{
		OrgID:         orgID,
		OrgName:       o.Name,
		UserID:        s.user(r).ID,
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		ProviderID:    in.ProviderID,
		URL:           in.URL,
		Scopes:        in.Scopes,
		ReturnTo:      in.ReturnTo,
		DataDomain:    dataDomain,
		Timezone:      tz,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"authorizeUrl": authorizeURL})
}

type bindAnalyticsReq struct {
	SiteID string `json:"siteId"`
}

func (s *server) bindAnalytics(w http.ResponseWriter, r *http.Request) {
	var in bindAnalyticsReq
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	orgID := auth.MembershipFrom(r.Context()).OrgID
	os, svc, env, err := s.analyticsTarget(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.SiteID == "" {
		s.writeError(w, r, invalid("siteId", "siteId is required"))
		return
	}
	dataDomain, allowed, err := s.analyticsDomains(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Analytics.Bind(r.Context(), analytics.BindRequest{
		OrgID:          orgID,
		UserID:         s.user(r).ID,
		ServiceID:      svc.ID,
		EnvironmentID:  env.ID,
		SiteID:         in.SiteID,
		DataDomain:     dataDomain,
		AllowedDomains: allowed,
	}); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeAnalyticsState(w, r, os, svc, env)
}

func (s *server) unbindAnalytics(w http.ResponseWriter, r *http.Request) {
	orgID := auth.MembershipFrom(r.Context()).OrgID
	os, svc, env, err := s.analyticsTarget(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Analytics.Unbind(r.Context(), orgID, s.user(r).ID, svc.ID, env.ID, s.d.Routes); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeAnalyticsState(w, r, os, svc, env)
}

type collectionAnalyticsReq struct {
	Enabled  *bool  `json:"enabled"`
	Timezone string `json:"timezone"`
}

func (s *server) setAnalyticsCollection(w http.ResponseWriter, r *http.Request) {
	orgID := auth.MembershipFrom(r.Context()).OrgID
	os, svc, env, err := s.analyticsTarget(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var in collectionAnalyticsReq
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
		return
	}
	tz, err := analytics.ValidTimezone(in.Timezone)
	if err != nil {
		s.writeError(w, r, invalid("timezone", "timezone must be an IANA zone name"))
		return
	}
	dataDomain, allowed, err := s.analyticsDomains(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Analytics.SetCollection(r.Context(), analytics.CollectionRequest{
		OrgID:          orgID,
		UserID:         s.user(r).ID,
		ServiceID:      svc.ID,
		EnvironmentID:  env.ID,
		DataDomain:     dataDomain,
		AllowedDomains: allowed,
		Timezone:       tz,
		Enabled:        *in.Enabled,
	}, s.d.Routes); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeAnalyticsState(w, r, os, svc, env)
}

func (s *server) reportAnalytics(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, analyticsReportLimit))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	orgID := auth.MembershipFrom(r.Context()).OrgID
	os, svc, env, err := s.analyticsTarget(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	dataDomain, allowed, err := s.analyticsDomains(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	resp, err := s.d.Analytics.Report(r.Context(), analytics.ReportRequest{
		OrgID:          orgID,
		UserID:         s.user(r).ID,
		ServiceID:      svc.ID,
		EnvironmentID:  env.ID,
		Card:           chi.URLParam(r, "*"),
		Body:           body,
		DataDomain:     dataDomain,
		AllowedDomains: allowed,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeAnalyticsRaw(w, resp)
}

func (s *server) getAnalyticsSite(w http.ResponseWriter, r *http.Request) {
	orgID := auth.MembershipFrom(r.Context()).OrgID
	os, svc, env, err := s.analyticsTarget(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	dataDomain, allowed, err := s.analyticsDomains(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	resp, err := s.d.Analytics.Site(r.Context(), orgID, s.user(r).ID, svc.ID, env.ID, dataDomain, allowed...)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeAnalyticsRaw(w, resp)
}

// writeAnalyticsRaw passes Evumi's answer through unchanged, status included.
func writeAnalyticsRaw(w http.ResponseWriter, resp analytics.ReportResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

func (s *server) listAnalyticsProviders(w http.ResponseWriter, r *http.Request) {
	provs, err := s.org(r).AnalyticsProviders(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]analyticsProviderView, 0, len(provs))
	for _, p := range provs {
		v := analyticsProviderView{ID: p.ID, Kind: p.Kind, Name: p.Name, AppURL: p.AppURL, Status: p.Status}
		if !p.LastSeenAt.IsZero() {
			seen := p.LastSeenAt
			v.LastSeenAt = &seen
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, items(out))
}

type analyticsTrackedView struct {
	ServiceID        string `json:"service_id"`
	ServiceName      string `json:"service_name"`
	DataDomain       string `json:"data_domain"`
	SiteID           string `json:"site_id"`
	SiteDomain       string `json:"site_domain"`
	ConnectionStatus string `json:"connection_status"`
	DataStatus       string `json:"data_status"`
}

type analyticsCandidateView struct {
	ServiceID   string `json:"service_id"`
	ServiceName string `json:"service_name"`
}

type trackAnalyticsReq struct {
	ServiceID string `json:"service_id"`
}

// analyticsProjectService loads the project and one of its services through the org-scoped store.
// A service of another project is not found, even when it exists in this organization.
func (s *server) analyticsProjectService(r *http.Request, serviceID string) (store.OrgStore, *core.Project, *core.Service, *core.Environment, error) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		return nil, nil, nil, nil, err
	}
	svc, err := os.Service(r.Context(), serviceID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if svc.ProjectID != p.ID {
		return nil, nil, nil, nil, notFound("service")
	}
	env, err := productionEnv(r.Context(), os, p.ID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return os, p, svc, env, nil
}

func (s *server) listTrackedAnalytics(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.analyticsReady(w, r) {
		return
	}
	rows, err := s.d.Analytics.Tracked(r.Context(), auth.MembershipFrom(r.Context()).OrgID, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := productionEnv(r.Context(), os, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	connCache := map[string]string{}
	if conns, cerr := os.AnalyticsConnections(r.Context()); cerr == nil {
		for _, c := range conns {
			connCache[c.ID] = c.SiteCacheJSON
		}
	}
	bindingsBySvc := map[string]core.AnalyticsBinding{}
	if bindings, berr := os.AnalyticsBindings(r.Context()); berr == nil {
		for _, b := range bindings {
			if b.EnvironmentID == env.ID {
				bindingsBySvc[b.ServiceID] = b
			}
		}
	}
	out := make([]analyticsTrackedView, 0, len(rows))
	for _, row := range rows {
		svc, err := os.Service(r.Context(), row.ServiceID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		dataDomain, allowed, err := s.analyticsDomains(r.Context(), os, svc, env)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if b, ok := bindingsBySvc[row.ServiceID]; ok && b.SiteID != "" {
			if matched, mok := analytics.MatchBindingDomain(connCache[b.ConnectionID], &b, allowed); mok {
				dataDomain = matched
			}
		} else if row.SiteDomain != "" {
			siteID := row.SiteID
			if siteID == "" {
				siteID = "_"
			}
			if matched, mok := analytics.MatchBindingDomain("", &core.AnalyticsBinding{SiteID: siteID, SiteDomain: row.SiteDomain}, allowed); mok {
				dataDomain = matched
			}
		}
		out = append(out, analyticsTrackedView{
			ServiceID:        row.ServiceID,
			ServiceName:      row.ServiceName,
			DataDomain:       dataDomain,
			SiteID:           row.SiteID,
			SiteDomain:       row.SiteDomain,
			ConnectionStatus: row.ConnectionStatus,
			DataStatus:       row.DataStatus,
		})
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) listAnalyticsCandidates(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.analyticsReady(w, r) {
		return
	}
	svcs, err := s.d.Analytics.Candidates(r.Context(), auth.MembershipFrom(r.Context()).OrgID, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]analyticsCandidateView, 0, len(svcs))
	for _, svc := range svcs {
		out = append(out, analyticsCandidateView{ServiceID: svc.ID, ServiceName: svc.Name})
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) trackAnalytics(w http.ResponseWriter, r *http.Request) {
	var in trackAnalyticsReq
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.ServiceID == "" {
		s.writeError(w, r, invalid("service_id", "service_id is required"))
		return
	}
	_, _, svc, env, err := s.analyticsProjectService(r, in.ServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.analyticsReady(w, r) {
		return
	}
	if err := s.d.Analytics.Track(r.Context(), auth.MembershipFrom(r.Context()).OrgID, s.user(r).ID, svc.ID, env.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) untrackAnalytics(w http.ResponseWriter, r *http.Request) {
	_, _, svc, env, err := s.analyticsProjectService(r, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.analyticsReady(w, r) {
		return
	}
	if err := s.d.Analytics.Untrack(r.Context(), auth.MembershipFrom(r.Context()).OrgID, s.user(r).ID, svc.ID, env.ID, s.d.Routes); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) deleteAnalyticsProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "provider")
	if _, err := s.org(r).AnalyticsProvider(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.analyticsReady(w, r) {
		return
	}
	if err := s.d.Analytics.RemoveProvider(r.Context(), auth.MembershipFrom(r.Context()).OrgID, s.user(r).ID, id, s.d.Routes); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) listAnalyticsConnections(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	conns, err := os.AnalyticsConnections(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	provs, err := os.AnalyticsProviders(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	names := make(map[string]string, len(provs))
	for _, p := range provs {
		names[p.ID] = p.Name
	}
	out := make([]analyticsConnectionView, 0, len(conns))
	for _, c := range conns {
		out = append(out, analyticsConnectionView{
			ID: c.ID, ProviderID: c.ProviderID, ProviderName: names[c.ProviderID], TeamName: c.TeamName,
			SiteCount: analytics.SiteCount(c.SiteCacheJSON), Status: c.Status, GrantedBy: c.GrantedBy, CreatedAt: c.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) deleteAnalyticsConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "connection")
	if _, err := s.org(r).AnalyticsConnection(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.analyticsReady(w, r) {
		return
	}
	revoked, err := s.d.Analytics.DeleteConnection(r.Context(), auth.MembershipFrom(r.Context()).OrgID, s.user(r).ID, id, s.d.Routes)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"revoked": revoked})
}

// analyticsCallback finishes the browser flow. Every outcome is a redirect back into the panel;
// the target comes from the stored authorization, and an unknown one goes to the dashboard.
func (s *server) analyticsCallback(w http.ResponseWriter, r *http.Request) {
	target := "/"
	if s.d.Analytics != nil {
		q := r.URL.Query()
		next, err := s.d.Analytics.Callback(r.Context(), analytics.CallbackRequest{
			AfterConnect: func(org, service, user string) {
				s.queueStaticAnalytics(&staticAnalyticsJob{org: org, service: service, user: user, afterConnect: true})
			},
			UserID: s.user(r).ID,
			State:  q.Get("state"),
			Code:   q.Get("code"),
			Iss:    q.Get("iss"),
			Error:  q.Get("error"),
		})
		switch {
		case errors.Is(err, analytics.ErrStateInvalid):
		case err != nil:
			s.writeError(w, r, err)
			return
		default:
			target = next
		}
	}
	if !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.Contains(target, `\`) {
		target = "/"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *server) integrationJWKS(w http.ResponseWriter, r *http.Request) {
	if s.d.Integrations == nil {
		s.writeError(w, r, unavailable("integration keys"))
		return
	}
	b, err := s.d.Integrations.JWKS(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(b)
}
