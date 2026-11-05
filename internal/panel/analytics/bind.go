package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// BindRequest points a service's production environment at a site. ConnectionID is optional; the
// service's current connection is used when it is empty.
type BindRequest struct {
	OrgID         string
	UserID        string
	ServiceID     string
	EnvironmentID string
	ConnectionID  string
	SiteID        string
	// DataDomain is the service's domain the panel decided; when set, only its site is bound.
	DataDomain string
}

// Bind points the environment at a site the connection's grant covers. The grant is fetched again
// so a site Evumi no longer grants is refused here rather than at query time.
func (s *Service) Bind(ctx context.Context, req BindRequest) error {
	org := s.cfg.Store.Org(req.OrgID)
	if err := productionTarget(ctx, org, req.ServiceID, req.EnvironmentID); err != nil {
		return err
	}
	conn, err := s.bindConnection(ctx, org, req)
	if err != nil {
		return err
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
	matched, matches := pickSite(g.Sites, req.DataDomain)
	if req.DataDomain != "" && (!matches || matched.ID != site.ID) {
		return fmt.Errorf("site %s is not %s: %w", site.ID, req.DataDomain, ErrSiteDomain)
	}
	cache, err := json.Marshal(g.Sites)
	if err != nil {
		return fmt.Errorf("analytics sites: %w", err)
	}
	if err := org.SetAnalyticsConnectionSites(ctx, conn.ID, string(cache)); err != nil {
		return err
	}

	b, err := loadBinding(ctx, org, req.ServiceID, req.EnvironmentID)
	if err != nil {
		return err
	}
	previous := ""
	if b == nil {
		b = &core.AnalyticsBinding{
			ID:             ids.New(ids.AnalyticsBinding),
			OrgID:          req.OrgID,
			ServiceID:      req.ServiceID,
			EnvironmentID:  req.EnvironmentID,
			CollectionMode: core.AnalyticsCollectionOff,
			CreatedBy:      req.UserID,
		}
	} else {
		previous = b.SiteID
	}
	b.ConnectionID = conn.ID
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

// Unbind removes the environment's binding. The connection stays, so the site can be bound again
// without another authorization. Unbinding an unbound environment changes nothing.
func (s *Service) Unbind(ctx context.Context, orgID, userID, serviceID, environmentID string, routes Router) error {
	org := s.cfg.Store.Org(orgID)
	if _, err := org.Service(ctx, serviceID); err != nil {
		return err
	}
	b, err := loadBinding(ctx, org, serviceID, environmentID)
	if err != nil {
		return err
	}
	err = org.DeleteAnalyticsBinding(ctx, serviceID, environmentID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := audit.Record(ctx, org, userID, "analytics.unbind", "analytics_binding:"+serviceID, nil); err != nil {
		return err
	}
	// Edge keeps injecting the script until the routes no longer carry the binding.
	if b != nil && b.CollectionMode == core.AnalyticsCollectionHost {
		return refreshRoutes(ctx, routes)
	}
	return nil
}

// bindConnection resolves the connection a bind uses: the one named in the request, otherwise the
// one the service already works through.
func (s *Service) bindConnection(ctx context.Context, org store.OrgStore, req BindRequest) (*core.AnalyticsConnection, error) {
	if req.ConnectionID != "" {
		conn, err := org.AnalyticsConnection(ctx, req.ConnectionID)
		if err != nil {
			return nil, err
		}
		if conn.Status == core.AnalyticsConnectionRevoked {
			return nil, core.ErrNotFound
		}
		return conn, nil
	}
	b, err := loadBinding(ctx, org, req.ServiceID, req.EnvironmentID)
	if err != nil {
		return nil, err
	}
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return nil, err
	}
	conn := activeConnection(b, conns)
	if conn == nil {
		return nil, ErrNotBound
	}
	return conn, nil
}

// productionTarget checks that the service belongs to the org and the environment is its
// production environment; analytics is only offered there.
func productionTarget(ctx context.Context, org store.OrgStore, serviceID, environmentID string) error {
	if _, err := org.Service(ctx, serviceID); err != nil {
		return err
	}
	env, err := org.Environment(ctx, environmentID)
	if err != nil {
		return err
	}
	if env.Kind != core.EnvProduction {
		return fmt.Errorf("analytics is only available for production: %w", core.ErrInvalid)
	}
	return nil
}

func grantSiteByID(sites []grantSite, id string) (grantSite, bool) {
	for _, site := range sites {
		if site.ID == id {
			return site, true
		}
	}
	return grantSite{}, false
}
