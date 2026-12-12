package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// CallbackRequest is what Evumi sent back to the panel's callback endpoint.
type CallbackRequest struct {
	// AfterConnect runs only after the grant and binding have been saved.
	AfterConnect func(orgID, serviceID, userID string)
	UserID       string
	State        string
	Code         string
	Iss          string
	Error        string
}

// Outcomes of a callback, as the query value appended to the return address.
const (
	outcomeConnected = "connected"
	outcomeNeedsSite = "needs_site"
	outcomeCancelled = "cancelled"
	outcomeFailed    = "failed"
)

// Callback completes an authorization and returns the return address with the outcome. A state
// that is unknown, used, expired or belongs to another user returns ErrStateInvalid, because
// there is no trusted address to redirect to.
func (s *Service) Callback(ctx context.Context, req CallbackRequest) (string, error) {
	tx, err := s.cfg.Store.System().ConsumeAnalyticsAuthTx(ctx, stateHash(req.State), s.now())
	if errors.Is(err, core.ErrNotFound) {
		return "", ErrStateInvalid
	}
	if err != nil {
		return "", err
	}
	if tx.UserID != req.UserID {
		return "", ErrStateInvalid
	}
	m, err := s.cfg.Store.System().Membership(ctx, tx.OrgID, req.UserID)
	if errors.Is(err, core.ErrNotFound) {
		return "", ErrStateInvalid
	}
	if err != nil {
		return "", err
	}
	// Connect requires member; a demotion during the round trip must not complete it.
	if !m.Role.Can(core.RoleMember) {
		return "", ErrStateInvalid
	}
	if req.Error == "access_denied" {
		return withOutcome(tx.ReturnTo, outcomeCancelled, ""), nil
	}
	outcome, code := s.complete(ctx, tx, req)
	if outcome == outcomeFailed {
		return withOutcome(tx.ReturnTo, outcomeFailed, code), nil
	}
	if req.AfterConnect != nil && outcome == outcomeConnected {
		req.AfterConnect(tx.OrgID, tx.ServiceID, tx.UserID)
	}
	return withOutcome(tx.ReturnTo, outcome, ""), nil
}

// complete runs the steps after the transaction is consumed. It returns the outcome, or failed
// with a fixed error code.
func (s *Service) complete(ctx context.Context, tx *core.AnalyticsAuthTx, req CallbackRequest) (string, string) {
	org := s.cfg.Store.Org(tx.OrgID)
	if _, err := tracked(ctx, org, tx.ServiceID, tx.EnvironmentID); err != nil {
		return outcomeFailed, "not_tracked"
	}
	prov, err := org.AnalyticsProvider(ctx, tx.ProviderID)
	if err != nil {
		return outcomeFailed, "provider_unavailable"
	}
	meta, err := providerMetaOf(prov)
	if err != nil {
		return outcomeFailed, "provider_unavailable"
	}
	if req.Iss == "" || req.Iss != meta.Issuer {
		return outcomeFailed, "issuer_mismatch"
	}
	verifier, err := s.open(ctx, tx.OrgID, purposePKCE, hashID(stateHash(req.State)), tx.PKCECipher, tx.PKCENonce)
	if err != nil {
		return outcomeFailed, "failed"
	}
	out, err := s.exchange(ctx, tx.OrgID, prov, meta, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {req.Code},
		"redirect_uri":  {s.panelURL() + panelCallbackPath},
		"code_verifier": {verifier},
		"resource":      {meta.Resource},
	})
	if err != nil {
		return outcomeFailed, "provider_unavailable"
	}
	if out.Error != "" || out.AccessToken == "" || out.RefreshToken == "" {
		return outcomeFailed, "failed"
	}
	grant, err := s.fetchGrant(ctx, prov, meta, out.AccessToken)
	if err != nil {
		slog.WarnContext(ctx, "analytics grant lookup failed", "provider", prov.ID, "err", err)
		return outcomeFailed, "grant_failed"
	}
	if grant.InstanceID != prov.InstanceID {
		return outcomeFailed, "instance_mismatch"
	}
	conn, err := s.saveConnection(ctx, tx, prov, grant, out)
	if errors.Is(err, errGrantInUse) {
		return outcomeFailed, "grant_in_use"
	}
	if err != nil {
		return outcomeFailed, "failed"
	}
	outcome, err := s.bindAfterConnect(ctx, tx, conn, prov, grant)
	if err != nil {
		return outcomeFailed, "failed"
	}
	if err := audit.Record(ctx, org, req.UserID, "analytics.connect", "analytics_connection:"+conn.ID,
		map[string]any{"provider": prov.ID, "outcome": outcome}); err != nil {
		return outcomeFailed, "failed"
	}
	return outcome, ""
}

type grantSite struct {
	ID       string   `json:"id"`
	Domain   string   `json:"domain"`
	Timezone string   `json:"timezone"`
	Aliases  []string `json:"aliases"`
}

type grantResponse struct {
	GrantID    string `json:"grantId"`
	InstanceID string `json:"instanceId"`
	Team       struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"team"`
	Scopes []string    `json:"scopes"`
	Sites  []grantSite `json:"sites"`
}

func (s *Service) fetchGrant(ctx context.Context, prov *core.AnalyticsProvider, meta providerMeta, access string) (grantResponse, error) {
	var g grantResponse
	client, err := s.clientFor(prov)
	if err != nil {
		return g, err
	}
	status, b, err := do(ctx, client, http.MethodGet, meta.SDKBase+"/grant",
		http.Header{"Authorization": {"Bearer " + access}, "Accept": {"application/json"}}, nil, discoveryLimit)
	if err != nil {
		return g, fmt.Errorf("evumi grant: %w: %w", err, ErrProviderUnavailable)
	}
	if status != http.StatusOK {
		// Evumi's error bodies are fixed messages, never tokens; the cap keeps a misbehaving proxy page short.
		return g, fmt.Errorf("evumi grant: status %d: %q: %w", status, snippet(b), ErrProviderUnavailable)
	}
	if err := json.Unmarshal(b, &g); err != nil || g.GrantID == "" {
		return g, fmt.Errorf("evumi grant response has no grantId: %w", ErrProviderUnavailable)
	}
	return g, nil
}

func snippet(b []byte) string {
	const max = 200
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}

// errGrantInUse is a grant another service is bound to. Each service has its own authorization,
// so the connection row is never shared. Evumi keeps one grant per host domain, so only two
// services naming the same domain meet here; an older Evumi shares one grant per team, and this
// refusal keeps a second service from replacing the first one's site.
var errGrantInUse = errors.New("analytics: the grant is used by another service")

// saveConnection upserts the connection for the grant and seals its tokens. A re-grant keeps the
// existing row ID, which the sealed tokens are bound to, unless another service uses that row.
func (s *Service) saveConnection(ctx context.Context, tx *core.AnalyticsAuthTx, prov *core.AnalyticsProvider, g grantResponse, out tokenResponse) (*core.AnalyticsConnection, error) {
	org := s.cfg.Store.Org(tx.OrgID)
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return nil, err
	}
	bindings, err := org.AnalyticsBindings(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	conn := &core.AnalyticsConnection{
		ID:         ids.New(ids.AnalyticsConnection),
		OrgID:      tx.OrgID,
		ProviderID: prov.ID,
		GrantID:    g.GrantID,
		TeamID:     g.Team.ID,
		TeamName:   g.Team.Name,
		Scopes:     strings.Join(g.Scopes, " "),
		Status:     core.AnalyticsConnectionActive,
		GrantedBy:  tx.UserID,
		CreatedAt:  now,
	}
	for _, c := range conns {
		if c.ProviderID != prov.ID || c.GrantID != g.GrantID {
			continue
		}
		if boundElsewhere(bindings, c.ID, tx.ServiceID, tx.EnvironmentID) {
			return nil, errGrantInUse
		}
		conn.ID, conn.CreatedAt = c.ID, c.CreatedAt
	}
	sites, err := json.Marshal(g.Sites)
	if err != nil {
		return nil, fmt.Errorf("analytics sites: %w", err)
	}
	conn.SiteCacheJSON = string(sites)
	conn.RefreshCipher, conn.RefreshNonce, err = s.seal(ctx, tx.OrgID, purposeRefresh, conn.ID, out.RefreshToken)
	if err != nil {
		return nil, err
	}
	conn.AccessCipher, conn.AccessNonce, err = s.seal(ctx, tx.OrgID, purposeAccess, conn.ID, out.AccessToken)
	if err != nil {
		return nil, err
	}
	conn.AccessExpiresAt = now.Add(expiresIn(out.ExpiresIn))
	conn.RefreshedAt = now
	if err := org.UpsertAnalyticsConnection(ctx, conn); err != nil {
		return nil, err
	}
	return conn, nil
}

// bindAfterConnect links the service's binding to the new connection. It names the site matching
// the data domain (or, without one, the only authorized site); without a match the binding keeps
// the connection and no site, so the service is offered the site choice.
func (s *Service) bindAfterConnect(ctx context.Context, tx *core.AnalyticsAuthTx, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider, g grantResponse) (string, error) {
	org := s.cfg.Store.Org(tx.OrgID)
	site, ok := pickSite(g.Sites, tx.DataDomain)
	if !ok {
		site, ok = s.createDomainSite(ctx, org, tx, conn, prov, g)
	}
	b, err := tracked(ctx, org, tx.ServiceID, tx.EnvironmentID)
	if err != nil {
		return "", err
	}
	b.ConnectionID = conn.ID
	b.SiteID, b.SiteDomain = "", ""
	if ok {
		b.SiteID = site.ID
		b.SiteDomain = site.Domain
	}
	b.UpdatedAt = s.now()
	if err := org.PutAnalyticsBinding(ctx, b); err != nil {
		return "", err
	}
	if !ok {
		return outcomeNeedsSite, nil
	}
	return outcomeConnected, nil
}

// createDomainSite creates the site for the service's domain when Evumi has none and the user
// allowed site creation on the consent page; the grant then covers it. Any failure leaves the
// connection unbound (needs_site) rather than failing the authorization.
func (s *Service) createDomainSite(ctx context.Context, org store.OrgStore, tx *core.AnalyticsAuthTx, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider, g grantResponse) (grantSite, bool) {
	if tx.DataDomain == "" || !hasScope(conn.Scopes, scopeSites) {
		return grantSite{}, false
	}
	meta, err := providerMetaOf(prov)
	if err != nil {
		return grantSite{}, false
	}
	created, err := s.ensureSite(ctx, conn, prov, meta, &core.AnalyticsBinding{OrgID: tx.OrgID, ServiceID: tx.ServiceID, SiteDomain: tx.DataDomain, SiteTimezone: tx.Timezone})
	if err != nil {
		// A 401 on a token issued moments ago says nothing about the grant, so the mark that call
		// left is undone. A refresh the provider rejected (invalid_grant) stays: that grant is dead.
		if errors.Is(err, ErrReauthRequired) {
			if c, cerr := org.AnalyticsConnection(ctx, conn.ID); cerr == nil && c.Status == core.AnalyticsConnectionReauth && c.ProblemCode == problemUnauthorized {
				_ = org.SetAnalyticsConnectionState(ctx, conn.ID, core.AnalyticsConnectionActive, "")
			}
		}
		return grantSite{}, false
	}
	// Same match rule as binding, whether Evumi keeps or strips a leading www.
	site, ok := pickSite([]grantSite{{ID: created.ID, Domain: created.Domain}}, tx.DataDomain)
	if !ok {
		return grantSite{}, false
	}
	if cache, err := json.Marshal(append(g.Sites, site)); err == nil {
		_ = org.SetAnalyticsConnectionSites(ctx, conn.ID, string(cache))
	}
	return site, true
}

// boundElsewhere reports whether a binding other than the given service's uses the connection.
func boundElsewhere(bindings []core.AnalyticsBinding, connID, serviceID, environmentID string) bool {
	for _, b := range bindings {
		if b.ConnectionID == connID && (b.ServiceID != serviceID || b.EnvironmentID != environmentID) {
			return true
		}
	}
	return false
}

// pickSite binds a service with a domain only to that domain's site: another authorized site
// belongs to something else and would show the wrong reports.
func pickSite(sites []grantSite, domain string) (grantSite, bool) {
	if domain != "" {
		domain = strings.ToLower(strings.TrimSpace(domain))
		for _, matches := range []func(grantSite) bool{
			func(st grantSite) bool { return strings.EqualFold(st.Domain, domain) },
			func(st grantSite) bool {
				for _, alias := range st.Aliases {
					if strings.EqualFold(alias, domain) {
						return true
					}
				}
				return false
			},
			func(st grantSite) bool {
				return strings.HasPrefix(domain, "www.") && strings.EqualFold(st.Domain, strings.TrimPrefix(domain, "www."))
			},
		} {
			var found grantSite
			count := 0
			for _, st := range sites {
				if matches(st) {
					found = st
					count++
				}
			}
			if count == 1 {
				return found, true
			}
			if count > 1 {
				return grantSite{}, false
			}
		}
		return grantSite{}, false
	}
	if len(sites) == 1 {
		return sites[0], true
	}
	return grantSite{}, false
}

func withOutcome(returnTo, outcome, code string) string {
	sep := "?"
	if strings.Contains(returnTo, "?") {
		sep = "&"
	}
	out := returnTo + sep + "evumi_connect=" + outcome
	if code != "" {
		out += "&evumi_error=" + url.QueryEscape(code)
	}
	return out
}
