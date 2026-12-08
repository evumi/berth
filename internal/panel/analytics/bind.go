package analytics

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// errNotTracked answers every call for a service analytics does not serve. It is "not found", so
// an untracked service reveals nothing about its project.
var errNotTracked = fmt.Errorf("service is not tracked by analytics: %w", core.ErrNotFound)

// BindRequest points a service's production environment at a site of the service's own
// connection. The site must match one of the service's eligible production domains.
type BindRequest struct {
	OrgID         string
	UserID        string
	ServiceID     string
	EnvironmentID string
	SiteID        string
	// DataDomain is the service's default domain; AllowedDomains lists every eligible production
	// domain of the service (when empty, DataDomain alone is checked).
	DataDomain     string
	AllowedDomains []string
}

// Bind points the environment at a site the service's connection grant covers. The grant is fetched
// again so a site Evumi no longer grants is refused here rather than at query time.
func (s *Service) Bind(ctx context.Context, req BindRequest) error {
	org := s.cfg.Store.Org(req.OrgID)
	b, err := tracked(ctx, org, req.ServiceID, req.EnvironmentID)
	if err != nil {
		return err
	}
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return err
	}
	conn := activeConnection(b, conns)
	if conn == nil {
		return ErrNotBound
	}
	prov, err := org.AnalyticsProvider(ctx, conn.ProviderID)
	if err != nil {
		return err
	}
	meta, err := providerMetaOf(prov)
	if err != nil {
		return err
	}
	access, err := s.token(ctx, req.OrgID, conn.ID, false)
	if err != nil {
		return err
	}
	g, err := s.fetchGrant(ctx, prov, meta, access)
	if err != nil {
		return err
	}
	if g.InstanceID != prov.InstanceID {
		return fmt.Errorf("evumi instance changed: %w", ErrProviderUnavailable)
	}
	site, ok := grantSiteByID(g.Sites, req.SiteID)
	if !ok {
		return fmt.Errorf("site %s is outside the connection's grant: %w", req.SiteID, core.ErrNotFound)
	}
	domains := effectiveDomains(req.DataDomain, req.AllowedDomains)
	if len(domains) == 0 {
		return fmt.Errorf("service has no data domain: %w", ErrSiteDomain)
	}
	matched := false
	for _, d := range domains {
		if m, ok := pickSite(g.Sites, d); ok && m.ID == site.ID {
			matched = true
			break
		}
	}
	if !matched {
		return fmt.Errorf("site %s does not match any production domain of this service: %w", site.ID, ErrSiteDomain)
	}
	cache, err := json.Marshal(g.Sites)
	if err != nil {
		return fmt.Errorf("analytics sites: %w", err)
	}
	if err := org.SetAnalyticsConnectionSites(ctx, conn.ID, string(cache)); err != nil {
		return err
	}

	previous := b.SiteID
	b.SiteID = site.ID
	b.SiteDomain = site.Domain
	b.UpdatedAt = s.now()
	if err := org.PutAnalyticsBinding(ctx, b); err != nil {
		return err
	}
	return audit.Record(ctx, org, req.UserID, "analytics.bind", "analytics_binding:"+req.ServiceID, map[string]any{
		"connection":    conn.ID,
		"site":          site.ID,
		"previous_site": previous,
	})
}

// Track adds a public web service to analytics. The binding has no connection yet; the service's
// own authorization follows through Connect. Tracking a tracked service changes nothing.
func (s *Service) Track(ctx context.Context, orgID, userID, serviceID, environmentID string) error {
	org := s.cfg.Store.Org(orgID)
	svc, err := productionService(ctx, org, serviceID, environmentID)
	if err != nil {
		return err
	}
	ok, err := eligible(ctx, org, svc)
	if err != nil {
		return err
	}
	if !ok {
		return errNotTracked
	}
	existing, err := loadBinding(ctx, org, serviceID, environmentID)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}
	if err := org.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{
		ID:             ids.New(ids.AnalyticsBinding),
		OrgID:          orgID,
		ServiceID:      serviceID,
		EnvironmentID:  environmentID,
		CollectionMode: core.AnalyticsCollectionOff,
		CreatedBy:      userID,
		UpdatedAt:      s.now(),
	}); err != nil {
		return err
	}
	return audit.Record(ctx, org, userID, "analytics.track", "analytics_binding:"+serviceID, nil)
}

// Untrack turns collection off and removes the service from analytics. The service's connection
// stays in the organization's list, so the same authorization can be reused.
func (s *Service) Untrack(ctx context.Context, orgID, userID, serviceID, environmentID string, routes Router) error {
	s.collect.Lock()
	defer s.collect.Unlock()
	org := s.cfg.Store.Org(orgID)
	b, err := tracked(ctx, org, serviceID, environmentID)
	if err != nil {
		return err
	}
	if err := s.disableCollection(ctx, org, b, routes); err != nil {
		return err
	}
	if err := org.DeleteAnalyticsBinding(ctx, serviceID, environmentID); err != nil {
		return err
	}
	return audit.Record(ctx, org, userID, "analytics.untrack", "analytics_binding:"+serviceID, nil)
}

// Unbind drops the site and connection of the environment, which stops the site's reports. The
// service stays tracked, and collection is left as it is; Untrack also turns the injected script off.
func (s *Service) Unbind(ctx context.Context, orgID, userID, serviceID, environmentID string, routes Router) error {
	org := s.cfg.Store.Org(orgID)
	b, err := tracked(ctx, org, serviceID, environmentID)
	if err != nil {
		return err
	}
	if b.ConnectionID == "" && b.SiteID == "" && b.SiteDomain == "" {
		return nil
	}
	wasHost := b.CollectionMode == core.AnalyticsCollectionHost
	b.ConnectionID, b.SiteID, b.SiteDomain = "", "", ""
	if b.CollectionState == collectionPending {
		b.CollectionState = collectionIdle
		b.CollectionProblem = ""
	}
	b.UpdatedAt = s.now()
	if err := org.PutAnalyticsBinding(ctx, b); err != nil {
		return err
	}
	if err := audit.Record(ctx, org, userID, "analytics.unbind", "analytics_binding:"+serviceID, nil); err != nil {
		return err
	}
	// Edge keeps injecting the script until the routes no longer carry the binding.
	if wasHost {
		return refreshRoutes(ctx, routes)
	}
	return nil
}

// tracked returns the service's binding in the production environment. Analytics serves a service
// only while its project has the capability, the service is a public web service and the service
// was added to analytics; any other service is not found.
func tracked(ctx context.Context, org store.OrgStore, serviceID, environmentID string) (*core.AnalyticsBinding, error) {
	svc, err := productionService(ctx, org, serviceID, environmentID)
	if err != nil {
		return nil, err
	}
	ok, err := eligible(ctx, org, svc)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotTracked
	}
	b, err := loadBinding(ctx, org, serviceID, environmentID)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, errNotTracked
	}
	return b, nil
}

// eligible reports whether the service's project has analytics on and the service is a public web
// service.
func eligible(ctx context.Context, org store.OrgStore, svc *core.Service) (bool, error) {
	if !svc.IsWeb() {
		return false, nil
	}
	caps, err := org.ProjectCapabilities(ctx, svc.ProjectID)
	if err != nil {
		return false, err
	}
	return slices.Contains(caps, core.CapabilityAnalytics), nil
}

// productionService loads the service and checks that the environment is its own production
// environment; analytics is only offered there.
func productionService(ctx context.Context, org store.OrgStore, serviceID, environmentID string) (*core.Service, error) {
	svc, err := org.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	env, err := org.Environment(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	if env.ProjectID != svc.ProjectID {
		return nil, fmt.Errorf("environment %s is not in the service's project: %w", environmentID, core.ErrNotFound)
	}
	if env.Kind != core.EnvProduction {
		return nil, fmt.Errorf("analytics is only available for production: %w", core.ErrInvalid)
	}
	return svc, nil
}

func grantSiteByID(sites []grantSite, id string) (grantSite, bool) {
	for _, site := range sites {
		if site.ID == id {
			return site, true
		}
	}
	return grantSite{}, false
}
