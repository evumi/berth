package analytics

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Status values of HostState (host-contract.md).
const (
	statusNeedsConnection = "needs_connection"
	statusNeedsSite       = "needs_site"
	statusReady           = "ready"
	statusReauth          = "reauth_required"
	statusProviderDown    = "provider_unavailable"

	problemCodeReauth   = "analytics_reauth_required"
	problemCodeProvider = "analytics_provider_unavailable"
)

// providerReasons is indexed by provider rank: an existing connection, then a managed instance
// of the org, then any other external instance.
var providerReasons = [...]string{"existing_binding", "managed_in_org", ""}

type HostState struct {
	Contract         int              `json:"contract"`
	Status           string           `json:"status"`
	DataDomain       *string          `json:"dataDomain"`
	AvailableDomains []string         `json:"availableDomains,omitempty"`
	Providers        []HostProvider   `json:"providers"`
	Connection       *HostConnection  `json:"connection"`
	Binding          *HostBinding     `json:"binding"`
	Sites            []HostSite       `json:"sites"`
	Capabilities     HostCapabilities `json:"capabilities"`
	Collection       *HostCollection  `json:"collection"`
	Problem          *HostProblem     `json:"problem"`
}

type HostProblem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type HostProvider struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Kind        string `json:"kind"`
	Trusted     bool   `json:"trusted"`
	Recommended bool   `json:"recommended"`
	Reason      string `json:"reason,omitempty"`
}

type HostConnection struct {
	ID         string   `json:"id"`
	ProviderID string   `json:"providerId"`
	Team       HostTeam `json:"team"`
	Scopes     []string `json:"scopes"`
	Status     string   `json:"status"`
}

type HostTeam struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type HostBinding struct {
	Site HostSiteRef `json:"site"`
}

type HostSiteRef struct {
	ID       string `json:"id"`
	Domain   string `json:"domain"`
	Timezone string `json:"timezone"`
}

type HostSite struct {
	ID         string  `json:"id"`
	Domain     string  `json:"domain"`
	Timezone   string  `json:"timezone"`
	Match      *string `json:"match"`
	DataStatus string  `json:"dataStatus"`
}

type HostCapabilities struct {
	CustomProvider   bool `json:"customProvider"`
	Manage           bool `json:"manage"`
	EnableCollection bool `json:"enableCollection"`
}

type HostCollection struct {
	Mode    string       `json:"mode"`
	State   string       `json:"state"`
	Problem *HostProblem `json:"problem"`
}

// StateRequest asks for a service's HostState. DataDomain is the default site domain the panel
// computed for the production environment; AllowedDomains lists every eligible production domain
// of the service (when empty, DataDomain alone is used). Manage is whether the caller may connect,
// bind and unbind.
type StateRequest struct {
	OrgID          string
	ServiceID      string
	EnvironmentID  string
	DataDomain     string
	AllowedDomains []string
	Manage         bool
}

// State describes what the analytics tab of a service should show. It reads stored state, and asks
// Evumi only for the data status of the sites it lists, which is cached briefly.
func (s *Service) State(ctx context.Context, req StateRequest) (*HostState, error) {
	org := s.cfg.Store.Org(req.OrgID)
	b, err := tracked(ctx, org, req.ServiceID, req.EnvironmentID)
	if err != nil {
		return nil, err
	}
	provs, err := org.AnalyticsProviders(ctx)
	if err != nil {
		return nil, err
	}
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return nil, err
	}
	domains := effectiveDomains(req.DataDomain, req.AllowedDomains)
	defaultDomain := normalizeDomainName(req.DataDomain)
	if len(domains) > 0 && (defaultDomain == "" || !slices.Contains(domains, defaultDomain)) {
		defaultDomain = domains[0]
	}
	st := &HostState{
		Contract:         1,
		Status:           statusNeedsConnection,
		DataDomain:       nullableString(defaultDomain),
		AvailableDomains: domains,
		Providers:        hostProviders(provs, conns),
		Sites:            []HostSite{},
		Capabilities:     HostCapabilities{CustomProvider: true, Manage: req.Manage, EnableCollection: req.Manage},
		Collection:       hostCollection(b),
	}
	conn := activeConnection(b, conns)
	if conn == nil {
		return st, nil
	}
	st.Connection = hostConnection(conn)
	sites, err := parseSites(conn.SiteCacheJSON)
	if err != nil {
		return nil, err
	}
	prov := providerByID(provs, conn.ProviderID)
	matchedDom, matched := matchedBindingDomain(sites, b, domains)
	switch {
	case prov == nil || prov.Status == core.AnalyticsProviderDeregistered || prov.Status == core.AnalyticsProviderUnreachable:
		st.Status = statusProviderDown
		st.Problem = &HostProblem{Code: problemCodeProvider, Message: "The analytics provider cannot be reached."}
	case conn.Status == core.AnalyticsConnectionReauth:
		st.Status = statusReauth
		st.Problem = &HostProblem{Code: problemCodeReauth, Message: "Connect Evumi again to restore analytics."}
		if matchedDom != "" {
			st.DataDomain = nullableString(matchedDom)
		}
	case b == nil || b.SiteID == "" || b.ConnectionID != conn.ID || !matched:
		st.Status = statusNeedsSite
		st.Sites = s.siteOptions(ctx, req.OrgID, conn, prov, sites, domains)
	default:
		st.Status = statusReady
		st.DataDomain = nullableString(matchedDom)
		site, ok := grantSiteByID(sites, b.SiteID)
		if !ok {
			site = grantSite{ID: b.SiteID, Domain: b.SiteDomain}
		}
		st.Sites = []HostSite{s.hostSite(ctx, req.OrgID, conn, prov, site, siteMatch(site, matchedDom))}
		st.Binding = &HostBinding{Site: HostSiteRef{
			ID:       b.SiteID,
			Domain:   b.SiteDomain,
			Timezone: siteTimezone(sites, b.SiteID),
		}}
	}
	return st, nil
}

// activeConnection is the connection of a binding, while it is usable. A service works only
// through its own authorization: another service's connection is never a fallback, since its
// sites belong to another domain.
func activeConnection(b *core.AnalyticsBinding, conns []core.AnalyticsConnection) *core.AnalyticsConnection {
	if b == nil || b.ConnectionID == "" {
		return nil
	}
	for i := range conns {
		if conns[i].ID == b.ConnectionID && usableConnection(conns[i].Status) {
			return &conns[i]
		}
	}
	return nil
}

func usableConnection(status string) bool {
	return status == core.AnalyticsConnectionActive || status == core.AnalyticsConnectionReauth
}

func hostConnection(c *core.AnalyticsConnection) *HostConnection {
	return &HostConnection{
		ID:         c.ID,
		ProviderID: c.ProviderID,
		Team:       HostTeam{ID: c.TeamID, Name: c.TeamName},
		Scopes:     strings.Fields(c.Scopes),
		Status:     c.Status,
	}
}

// hostProviders lists the instances the org can connect through, deregistered ones excluded. The
// first entry is recommended; with a single entry the reason is only_one.
func hostProviders(provs []core.AnalyticsProvider, conns []core.AnalyticsConnection) []HostProvider {
	connected := make(map[string]bool, len(conns))
	for _, c := range conns {
		if usableConnection(c.Status) {
			connected[c.ProviderID] = true
		}
	}
	type ranked struct {
		p    core.AnalyticsProvider
		rank int
	}
	list := make([]ranked, 0, len(provs))
	for _, p := range provs {
		if p.Status == core.AnalyticsProviderDeregistered {
			continue
		}
		rank := 2
		switch {
		case connected[p.ID]:
			rank = 0
		case p.Kind == core.AnalyticsManaged:
			rank = 1
		}
		list = append(list, ranked{p: p, rank: rank})
	}
	slices.SortFunc(list, func(a, b ranked) int {
		return cmp.Or(a.rank-b.rank, strings.Compare(a.p.Name, b.p.Name), strings.Compare(a.p.ID, b.p.ID))
	})
	out := make([]HostProvider, 0, len(list))
	for i, r := range list {
		hp := HostProvider{
			ID:      r.p.ID,
			Name:    providerName(r.p),
			URL:     r.p.AppURL,
			Kind:    r.p.Kind,
			Trusted: r.p.Status == core.AnalyticsProviderActive,
		}
		switch {
		case len(list) == 1:
			hp.Recommended, hp.Reason = true, "only_one"
		case i == 0:
			hp.Recommended, hp.Reason = true, providerReasons[r.rank]
		}
		out = append(out, hp)
	}
	return out
}

func providerName(p core.AnalyticsProvider) string {
	if p.Name != "" {
		return p.Name
	}
	if u, err := url.Parse(p.AppURL); err == nil && u.Host != "" {
		return u.Host
	}
	return p.AppURL
}

func providerByID(provs []core.AnalyticsProvider, id string) *core.AnalyticsProvider {
	for i := range provs {
		if provs[i].ID == id {
			return &provs[i]
		}
	}
	return nil
}

// siteOptions offers every site in the connection's grant that matches any eligible domain of
// the service, deduplicated by site ID. Sites outside the service's domains are never offered.
func (s *Service) siteOptions(ctx context.Context, orgID string, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider, sites []grantSite, domains []string) []HostSite {
	out := []HostSite{}
	seen := make(map[string]bool, len(domains))
	for _, d := range domains {
		site, ok := pickSite(sites, d)
		if !ok || seen[site.ID] {
			continue
		}
		seen[site.ID] = true
		out = append(out, s.hostSite(ctx, orgID, conn, prov, site, siteMatch(site, d)))
	}
	return out
}

func normalizeDomainName(raw string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
}

func effectiveDomains(primary string, allowed []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		d := normalizeDomainName(raw)
		if d == "" || seen[d] {
			return
		}
		seen[d] = true
		out = append(out, d)
	}
	if len(allowed) > 0 {
		for _, d := range allowed {
			add(d)
		}
		if len(out) > 0 {
			return out
		}
	}
	add(primary)
	return out
}

func (s *Service) hostSite(ctx context.Context, orgID string, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider, site grantSite, match *string) HostSite {
	return HostSite{
		ID:         site.ID,
		Domain:     site.Domain,
		Timezone:   site.Timezone,
		Match:      match,
		DataStatus: s.dataStatus(ctx, orgID, conn, prov, site.ID),
	}
}

// siteMatch names how a site that pickSite selected covers the data domain.
func siteMatch(site grantSite, dataDomain string) *string {
	d := strings.ToLower(strings.TrimSpace(dataDomain))
	m := "exact"
	if !strings.EqualFold(site.Domain, d) && slices.ContainsFunc(site.Aliases, func(a string) bool { return strings.EqualFold(a, d) }) {
		m = "alias"
	}
	return &m
}

// SiteCount is the number of sites a connection's cached grant lists; 0 when the cache is unreadable.
func SiteCount(cache string) int {
	sites, err := parseSites(cache)
	if err != nil {
		return 0
	}
	return len(sites)
}

func parseSites(cache string) ([]grantSite, error) {
	if cache == "" {
		return nil, nil
	}
	var sites []grantSite
	if err := json.Unmarshal([]byte(cache), &sites); err != nil {
		return nil, fmt.Errorf("analytics site cache: %w", err)
	}
	return sites, nil
}

func siteTimezone(sites []grantSite, id string) string {
	for _, site := range sites {
		if site.ID == id {
			return site.Timezone
		}
	}
	return ""
}

func hostCollection(b *core.AnalyticsBinding) *HostCollection {
	if b == nil || b.CollectionMode == "" {
		return nil
	}
	hc := &HostCollection{Mode: b.CollectionMode, State: b.CollectionState}
	if b.CollectionProblem != "" {
		hc.Problem = &HostProblem{Code: b.CollectionProblem, Message: "Berth could not finish turning on analytics collection."}
	}
	return hc
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// loadBinding returns the binding of a service's environment, or nil when there is none.
func loadBinding(ctx context.Context, org store.OrgStore, serviceID, environmentID string) (*core.AnalyticsBinding, error) {
	b, err := org.AnalyticsBinding(ctx, serviceID, environmentID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	return b, err
}
