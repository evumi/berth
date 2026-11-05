package api

import (
	"context"
	"errors"
	"io"
	"net/http"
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
	Site(ctx context.Context, orgID, userID, serviceID, environmentID, dataDomain string) (analytics.ReportResponse, error)
	DeleteConnection(ctx context.Context, orgID, userID, connectionID string, routes analytics.Router) (bool, error)
	Enroll(ctx context.Context, token string, req analytics.EnrollRequest) (analytics.EnrollResponse, error)
	RemoveProvider(ctx context.Context, orgID, userID, providerID string, routes analytics.Router) error
	SetCollection(ctx context.Context, req analytics.CollectionRequest, routes analytics.Router) error
	Discover(ctx context.Context, req analytics.DiscoverRequest) error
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
func (s *server) analyticsRoutes(r chi.Router, member, owner func(http.Handler) http.Handler) {
	r = r.With(noStore)
	r.Get("/analytics/providers", s.listAnalyticsProviders)
	r.With(owner).Delete("/analytics/providers/{provider}", s.deleteAnalyticsProvider)
	r.Get("/analytics/connections", s.listAnalyticsConnections)
	r.With(owner).Delete("/analytics/connections/{connection}", s.deleteAnalyticsConnection)
	r.Route("/services/{service}/analytics", func(r chi.Router) {
		r.Get("/", s.getAnalyticsState)
		r.Get("/site", s.getAnalyticsSite)
		r.With(member).Post("/connect", s.connectAnalytics)
		r.With(member).Post("/bind", s.bindAnalytics)
		r.With(member).Delete("/", s.unbindAnalytics)
		r.With(member).Post("/discover", s.discoverAnalytics)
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

// analyticsDataDomain is the site domain Evumi receives: the production environment's first
// issued custom domain, else its platform name. The client never supplies it.
func (s *server) analyticsDataDomain(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (string, error) {
	ds, err := os.Domains(ctx, svc.ID, env.ID)
	if err != nil {
		return "", err
	}
	for _, d := range ds {
		if !d.Generated && d.CertStatus == "issued" {
			return d.Hostname, nil
		}
	}
	return s.generatedHostname(ctx, os, svc, env)
}

func (s *server) analyticsRequest(r *http.Request, env *core.Environment, svcID string) analytics.StateRequest {
	return analytics.StateRequest{
		OrgID:         auth.MembershipFrom(r.Context()).OrgID,
		ServiceID:     svcID,
		EnvironmentID: env.ID,
		Manage:        auth.Require(r.Context(), core.RoleMember) == nil,
	}
}

func (s *server) writeAnalyticsState(w http.ResponseWriter, r *http.Request, os store.OrgStore, svc *core.Service, env *core.Environment) {
	dataDomain, err := s.analyticsDataDomain(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	req := s.analyticsRequest(r, env, svc.ID)
	req.DataDomain = dataDomain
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
	o, err := os.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	dataDomain, err := s.analyticsDataDomain(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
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
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"authorizeUrl": authorizeURL})
}

type bindAnalyticsReq struct {
	SiteID       string `json:"siteId"`
	ConnectionID string `json:"connectionId"`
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
	dataDomain, err := s.analyticsDataDomain(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Analytics.Bind(r.Context(), analytics.BindRequest{
		OrgID:         orgID,
		UserID:        s.user(r).ID,
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		ConnectionID:  in.ConnectionID,
		SiteID:        in.SiteID,
		DataDomain:    dataDomain,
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
	Enabled *bool `json:"enabled"`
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
	dataDomain, err := s.analyticsDataDomain(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Analytics.SetCollection(r.Context(), analytics.CollectionRequest{
		OrgID:         orgID,
		UserID:        s.user(r).ID,
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		DataDomain:    dataDomain,
		Enabled:       *in.Enabled,
	}, s.d.Routes); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeAnalyticsState(w, r, os, svc, env)
}

func (s *server) discoverAnalytics(w http.ResponseWriter, r *http.Request) {
	orgID := auth.MembershipFrom(r.Context()).OrgID
	os, svc, env, err := s.analyticsTarget(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	dataDomain, err := s.analyticsDataDomain(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Analytics.Discover(r.Context(), analytics.DiscoverRequest{
		OrgID:         orgID,
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		DataDomain:    dataDomain,
	}); err != nil {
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
	dataDomain, err := s.analyticsDataDomain(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	resp, err := s.d.Analytics.Report(r.Context(), analytics.ReportRequest{
		OrgID:         orgID,
		UserID:        s.user(r).ID,
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		Card:          chi.URLParam(r, "*"),
		Body:          body,
		DataDomain:    dataDomain,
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
	dataDomain, err := s.analyticsDataDomain(r.Context(), os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	resp, err := s.d.Analytics.Site(r.Context(), orgID, s.user(r).ID, svc.ID, env.ID, dataDomain)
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
