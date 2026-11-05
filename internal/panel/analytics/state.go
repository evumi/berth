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
	"time"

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

	discoveryUnknown    = "unknown"
	discoveryDiscovered = "discovered"

	dataStatusEmpty = "empty"

	problemCodeReauth   = "analytics_reauth_required"
	problemCodeProvider = "analytics_provider_unavailable"
)

// providerReasons is indexed by provider rank: an existing connection, then a managed instance
// of the org, then any other external instance.
var providerReasons = [...]string{"existing_binding", "managed_in_org", ""}

type HostState struct {
	Contract     int              `json:"contract"`
	Status       string           `json:"status"`
	DataDomain   *string          `json:"dataDomain"`
	Providers    []HostProvider   `json:"providers"`
	Connection   *HostConnection  `json:"connection"`
	Binding      *HostBinding     `json:"binding"`
	Sites        []HostSite       `json:"sites"`
	Discovery    HostDiscovery    `json:"discovery"`
	Capabilities HostCapabilities `json:"capabilities"`
	Collection   *HostCollection  `json:"collection"`
	Problem      *HostProblem     `json:"problem"`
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

type HostDiscovery struct {
	Status     string          `json:"status"`
	Candidates []HostCandidate `json:"candidates"`
	CheckedAt  *time.Time      `json:"checkedAt"`
}

type HostCandidate struct {
	URL        string  `json:"url"`
	DataDomain *string `json:"dataDomain"`
	Source     string  `json:"source"`
}

type HostCapabilities struct {
	CustomProvider   bool `json:"customProvider"`
	Manage           bool `json:"manage"`
	Discover         bool `json:"discover"`
	EnableCollection bool `json:"enableCollection"`
}

type HostCollection struct {
	Mode    string       `json:"mode"`
	State   string       `json:"state"`
	Problem *HostProblem `json:"problem"`
}

// StateRequest asks for a service's HostState. DataDomain is the site the panel computed for the
// production environment; Manage is whether the caller may connect, bind and unbind.
type StateRequest struct {
	OrgID         string
	ServiceID     string
	EnvironmentID string
	DataDomain    string
	Manage        bool
}

// State describes what the analytics tab of a service should show. It reads only stored state;
// nothing is fetched from Evumi.
func (s *Service) State(ctx context.Context, req StateRequest) (*HostState, error) {
	org := s.cfg.Store.Org(req.OrgID)
	if _, err := org.Service(ctx, req.ServiceID); err != nil {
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
	b, err := loadBinding(ctx, org, req.ServiceID, req.EnvironmentID)
	if err != nil {
		return nil, err
	}
	d, err := loadDiscovery(ctx, org, req.ServiceID, req.EnvironmentID)
	if err != nil {
		return nil, err
	}
	discovery, err := hostDiscovery(d)
	if err != nil {
		return nil, err
	}

	st := &HostState{
		Contract:     1,
		Status:       statusNeedsConnection,
		DataDomain:   nullableString(req.DataDomain),
		Providers:    hostProviders(provs, conns),
		Sites:        []HostSite{},
		Discovery:    discovery,
		Capabilities: HostCapabilities{CustomProvider: true, Manage: req.Manage, Discover: req.Manage, EnableCollection: req.Manage},
		Collection:   hostCollection(b),
	}
	conn := activeConnection(b, conns)
	if conn == nil {
		s.discoverInBackground(ctx, req, d)
		return st, nil
	}
	st.Connection = hostConnection(conn)
	sites, err := parseSites(conn.SiteCacheJSON)
	if err != nil {
		return nil, err
	}
	prov := providerByID(provs, conn.ProviderID)
	switch {
	case prov == nil || prov.Status == core.AnalyticsProviderDeregistered || prov.Status == core.AnalyticsProviderUnreachable:
		st.Status = statusProviderDown
		st.Problem = &HostProblem{Code: problemCodeProvider, Message: "The analytics provider cannot be reached."}
	case conn.Status == core.AnalyticsConnectionReauth:
		st.Status = statusReauth
		st.Problem = &HostProblem{Code: problemCodeReauth, Message: "Connect Evumi again to restore analytics."}
	case b == nil || b.SiteID == "" || b.ConnectionID != conn.ID || !bindingMatches(sites, b, req.DataDomain):
		st.Status = statusNeedsSite
		st.Sites = siteOptions(sites, req.DataDomain)
	default:
		st.Status = statusReady
		st.Binding = &HostBinding{Site: HostSiteRef{
			ID:       b.SiteID,
			Domain:   b.SiteDomain,
			Timezone: siteTimezone(sites, b.SiteID),
		}}
	}
	return st, nil
}

// activeConnection is the connection a service works through: its binding's connection while that
// is usable, otherwise the most recently refreshed usable connection of the org. Connections are
// per organization, so a fresh authorization can be used by any of its services.
func activeConnection(b *core.AnalyticsBinding, conns []core.AnalyticsConnection) *core.AnalyticsConnection {
	if b != nil && b.ConnectionID != "" {
		for i := range conns {
			if conns[i].ID == b.ConnectionID && usableConnection(conns[i].Status) {
				return &conns[i]
			}
		}
	}
	var best *core.AnalyticsConnection
	for i := range conns {
		c := &conns[i]
		if !usableConnection(c.Status) {
			continue
		}
		if best == nil || c.RefreshedAt.After(best.RefreshedAt) {
			best = c
		}
	}
	return best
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

// siteOptions lists the sites a connection covers, each with how it relates to the data domain.
func siteOptions(sites []grantSite, dataDomain string) []HostSite {
	out := make([]HostSite, 0, len(sites))
	for _, site := range sites {
		out = append(out, HostSite{
			ID:         site.ID,
			Domain:     site.Domain,
			Timezone:   site.Timezone,
			Match:      matchDomain(site.Domain, dataDomain),
			DataStatus: dataStatusEmpty,
		})
	}
	return out
}

// matchDomain reports whether a site is the data domain or one of its parents.
func matchDomain(site, dataDomain string) *string {
	site, dataDomain = strings.ToLower(site), strings.ToLower(dataDomain)
	var m string
	switch {
	case dataDomain == "":
		return nil
	case site == dataDomain:
		m = "exact"
	case strings.HasSuffix(dataDomain, "."+site):
		m = "parent"
	default:
		return nil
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

type storedCandidate struct {
	URL        string  `json:"url"`
	DataDomain *string `json:"data_domain"`
	Source     string  `json:"source"`
}

func hostDiscovery(d *core.AnalyticsDiscovery) (HostDiscovery, error) {
	out := HostDiscovery{Status: discoveryUnknown, Candidates: []HostCandidate{}}
	if d == nil {
		return out, nil
	}
	if !d.CheckedAt.IsZero() {
		t := d.CheckedAt
		out.CheckedAt = &t
	}
	if d.CandidatesJSON == "" {
		return out, nil
	}
	var stored []storedCandidate
	if err := json.Unmarshal([]byte(d.CandidatesJSON), &stored); err != nil {
		return out, fmt.Errorf("analytics discovery candidates: %w", err)
	}
	for _, c := range stored {
		out.Candidates = append(out.Candidates, HostCandidate{URL: c.URL, DataDomain: c.DataDomain, Source: c.Source})
	}
	if len(out.Candidates) > 0 {
		out.Status = discoveryDiscovered
	}
	return out, nil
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

func loadDiscovery(ctx context.Context, org store.OrgStore, serviceID, environmentID string) (*core.AnalyticsDiscovery, error) {
	d, err := org.AnalyticsDiscovery(ctx, serviceID, environmentID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	return d, err
}
