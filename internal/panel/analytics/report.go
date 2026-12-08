package analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"

	"github.com/evumi/berth/internal/core"
)

// reportCardPattern is the Report API v1 card allowlist. A dimension starts with a letter or
// digit, so "." and ".." can never form a path segment.
var reportCardPattern = regexp.MustCompile(`^(overview|metrics|current-visitors|goals|properties|property-values|breakdown/[a-z0-9][a-z0-9_.:-]{0,63}|details/(pages|events))$`)

// siteFields are dropped from a report body: the site comes from the binding, never the client.
var siteFields = []string{"siteId", "siteID", "site", "siteDomain", "domain"}

type ReportRequest struct {
	OrgID         string
	UserID        string
	ServiceID     string
	EnvironmentID string
	Card          string
	Body          []byte
	// DataDomain is the service's default domain; AllowedDomains lists every eligible production
	// domain of the service so the bound site is re-checked against all active production domains.
	DataDomain     string
	AllowedDomains []string
}

type ReportResponse struct {
	Status int
	Body   []byte
}

// Report proxies one Report API v1 card for the site bound to the service's production
// environment. Responses are never cached by Berth.
func (s *Service) Report(ctx context.Context, req ReportRequest) (ReportResponse, error) {
	if !reportCardPattern.MatchString(req.Card) {
		return ReportResponse{}, ErrUnknownCard
	}
	body, err := reportBody(req.Body)
	if err != nil {
		return ReportResponse{}, err
	}
	return s.proxy(ctx, req.OrgID, req.UserID, req.ServiceID, req.EnvironmentID, effectiveDomains(req.DataDomain, req.AllowedDomains), http.MethodPost, "/reports/"+req.Card, body)
}

// Site proxies Report API v1 GET /sites/{bound} for the service's production environment.
func (s *Service) Site(ctx context.Context, orgID, userID, serviceID, environmentID, dataDomain string, allowedDomains ...string) (ReportResponse, error) {
	return s.proxy(ctx, orgID, userID, serviceID, environmentID, effectiveDomains(dataDomain, allowedDomains), http.MethodGet, "", nil)
}

// proxy runs one Report API call against the bound site, inside the per-organization gate.
func (s *Service) proxy(ctx context.Context, orgID, userID, serviceID, environmentID string, domains []string, method, suffix string, body []byte) (ReportResponse, error) {
	release, err := s.reports.admit(orgID, userID)
	if err != nil {
		return ReportResponse{}, err
	}
	defer release()
	org := s.cfg.Store.Org(orgID)
	b, err := tracked(ctx, org, serviceID, environmentID)
	if err != nil {
		return ReportResponse{}, err
	}
	if b.ConnectionID == "" || b.SiteID == "" {
		return ReportResponse{}, ErrNotBound
	}
	conn, err := org.AnalyticsConnection(ctx, b.ConnectionID)
	if err != nil {
		return ReportResponse{}, err
	}
	sites, err := parseSites(conn.SiteCacheJSON)
	if err != nil {
		return ReportResponse{}, err
	}
	if !bindingMatchesDomains(sites, b, domains) {
		return ReportResponse{}, fmt.Errorf("bound site %s does not match active production domains: %w", b.SiteID, ErrSiteDomain)
	}
	prov, err := org.AnalyticsProvider(ctx, conn.ProviderID)
	if err != nil {
		return ReportResponse{}, err
	}
	meta, err := providerMetaOf(prov)
	if err != nil {
		return ReportResponse{}, err
	}
	u := meta.SDKBase + "/sites/" + url.PathEscape(b.SiteID) + suffix
	return s.call(ctx, orgID, conn, prov, method, u, body)
}

// call sends one request with the connection's access token. A 401 is retried once with a fresh
// token; a second 401 marks the connection for reauthorization.
func (s *Service) call(ctx context.Context, orgID string, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider, method, u string, body []byte) (ReportResponse, error) {
	token, err := s.token(ctx, orgID, conn.ID, false)
	if err != nil {
		return ReportResponse{}, err
	}
	resp, err := s.reportCall(ctx, prov, method, u, body, token)
	if err != nil || resp.Status != http.StatusUnauthorized {
		return resp, err
	}
	token, err = s.token(ctx, orgID, conn.ID, true)
	if err != nil {
		return ReportResponse{}, err
	}
	resp, err = s.reportCall(ctx, prov, method, u, body, token)
	if err != nil {
		return ReportResponse{}, err
	}
	if resp.Status == http.StatusUnauthorized {
		if err := s.markReauth(ctx, orgID, conn.ID, problemUnauthorized); err != nil {
			return ReportResponse{}, err
		}
		return ReportResponse{}, ErrReauthRequired
	}
	return resp, nil
}

func (s *Service) reportCall(ctx context.Context, prov *core.AnalyticsProvider, method, u string, body []byte, token string) (ReportResponse, error) {
	client, err := s.clientFor(prov)
	if err != nil {
		return ReportResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	hdr := http.Header{
		"Authorization": {"Bearer " + token},
		"Accept":        {"application/json"},
	}
	var in io.Reader
	if body != nil {
		hdr["Content-Type"] = []string{"application/json"}
		in = bytes.NewReader(body)
	}
	status, b, err := do(ctx, client, method, u, hdr, in, reportRespLimit)
	if err != nil {
		return ReportResponse{}, fmt.Errorf("evumi report: %w (%v)", ErrProviderUnavailable, err)
	}
	return ReportResponse{Status: status, Body: b}, nil
}

// reportBody checks the size, drops site fields and returns a JSON object.
func reportBody(in []byte) ([]byte, error) {
	if int64(len(in)) > reportBodyLimit {
		return nil, fmt.Errorf("report body is too large: %w", core.ErrInvalid)
	}
	if len(bytes.TrimSpace(in)) == 0 {
		return []byte("{}"), nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(in, &m); err != nil {
		return nil, fmt.Errorf("report body must be a JSON object: %w", core.ErrInvalid)
	}
	for _, k := range siteFields {
		delete(m, k)
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("report body: %w", err)
	}
	return out, nil
}

// matchedBindingDomain re-applies the binding rule against the service's active production
// domains: a domain may have been deleted since binding, so its reports must stop until rebound.
// Prefers an exact match on b.SiteDomain when still active, then checks every domain in order.
func matchedBindingDomain(sites []grantSite, b *core.AnalyticsBinding, domains []string) (string, bool) {
	if b == nil || b.SiteID == "" || len(domains) == 0 {
		return "", false
	}
	if len(sites) == 0 {
		sites = []grantSite{{ID: b.SiteID, Domain: b.SiteDomain}}
	}
	if boundDom := normalizeDomainName(b.SiteDomain); boundDom != "" {
		for _, d := range domains {
			if d == boundDom {
				if site, ok := pickSite(sites, d); ok && site.ID == b.SiteID {
					return d, true
				}
			}
		}
	}
	for _, d := range domains {
		if site, ok := pickSite(sites, d); ok && site.ID == b.SiteID {
			return d, true
		}
	}
	return "", false
}

func bindingMatchesDomains(sites []grantSite, b *core.AnalyticsBinding, domains []string) bool {
	_, ok := matchedBindingDomain(sites, b, domains)
	return ok
}

// MatchBindingDomain reports which domain in allowed matches the binding's site, using the
// connection's cached grant sites (including aliases and www.-stripped names) when available.
func MatchBindingDomain(siteCacheJSON string, b *core.AnalyticsBinding, allowed []string) (string, bool) {
	var sites []grantSite
	if siteCacheJSON != "" {
		sites, _ = parseSites(siteCacheJSON)
	}
	return matchedBindingDomain(sites, b, effectiveDomains("", allowed))
}
