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
	// DataDomain is the service's current domain the panel decided; the bound site must still be
	// the one binding would pick for it.
	DataDomain string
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
	return s.proxy(ctx, req.OrgID, req.UserID, req.ServiceID, req.EnvironmentID, req.DataDomain, http.MethodPost, "/reports/"+req.Card, body)
}

// Site proxies Report API v1 GET /sites/{bound} for the service's production environment.
func (s *Service) Site(ctx context.Context, orgID, userID, serviceID, environmentID, dataDomain string) (ReportResponse, error) {
	return s.proxy(ctx, orgID, userID, serviceID, environmentID, dataDomain, http.MethodGet, "", nil)
}

// proxy runs one Report API call against the bound site, inside the per-organization gate.
func (s *Service) proxy(ctx context.Context, orgID, userID, serviceID, environmentID, dataDomain, method, suffix string, body []byte) (ReportResponse, error) {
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
	if !bindingMatches(sites, b, dataDomain) {
		return ReportResponse{}, fmt.Errorf("bound site %s is not %s: %w", b.SiteID, dataDomain, ErrSiteDomain)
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

// bindingMatches re-applies the binding rule to the service's current domain: the domain may
// have changed since the site was bound, and its reports would then belong to something else.
// The connection's cached grant sites are used; without a cache, the bound site alone. A service
// with no domain matches no site, since there is nothing to check its reports against.
func bindingMatches(sites []grantSite, b *core.AnalyticsBinding, dataDomain string) bool {
	if dataDomain == "" {
		return false
	}
	if len(sites) == 0 {
		sites = []grantSite{{ID: b.SiteID, Domain: b.SiteDomain}}
	}
	site, ok := pickSite(sites, dataDomain)
	return ok && site.ID == b.SiteID
}
