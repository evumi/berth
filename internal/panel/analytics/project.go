package analytics

import (
	"context"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// TrackedService is a service of a project that analytics serves.
type TrackedService struct {
	ServiceID        string
	ServiceName      string
	SiteID           string
	SiteDomain       string
	ConnectionStatus string
	DataStatus       string
}

// Tracked lists the project's tracked web services. A project without the analytics capability
// has none.
func (s *Service) Tracked(ctx context.Context, orgID, projectID string) ([]TrackedService, error) {
	org := s.cfg.Store.Org(orgID)
	svcs, bindings, enabled, err := projectBindings(ctx, org, projectID)
	if err != nil || !enabled {
		return []TrackedService{}, err
	}
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return nil, err
	}
	out := []TrackedService{}
	var probes []func()
	for i := range svcs {
		svc := &svcs[i]
		b := bindings[svc.ID]
		if b == nil || !svc.IsWeb() {
			continue
		}
		row := TrackedService{ServiceID: svc.ID, ServiceName: svc.Name, SiteID: b.SiteID, SiteDomain: b.SiteDomain}
		if conn := connectionOf(b, conns); conn != nil {
			row.ConnectionStatus = conn.Status
			if usable := activeConnection(b, conns); usable != nil && b.SiteID != "" {
				prov, err := org.AnalyticsProvider(ctx, usable.ProviderID)
				if err != nil {
					return nil, err
				}
				n, siteID := len(out), b.SiteID
				probes = append(probes, func() { out[n].DataStatus = s.dataStatus(ctx, orgID, usable, prov, siteID) })
			}
		}
		out = append(out, row)
	}
	// Probes run side by side: with Evumi unreachable each one waits for its timeout, and in
	// sequence a project page would wait that long once per tracked service.
	var g errgroup.Group
	g.SetLimit(trackedProbes)
	for _, probe := range probes {
		g.Go(func() error { probe(); return nil })
	}
	_ = g.Wait()
	return out, nil
}

const trackedProbes = 4

// Candidates lists the project's web services that analytics does not track yet.
func (s *Service) Candidates(ctx context.Context, orgID, projectID string) ([]core.Service, error) {
	org := s.cfg.Store.Org(orgID)
	svcs, bindings, enabled, err := projectBindings(ctx, org, projectID)
	if err != nil || !enabled {
		return []core.Service{}, err
	}
	out := []core.Service{}
	for _, svc := range svcs {
		if svc.IsWeb() && bindings[svc.ID] == nil {
			out = append(out, svc)
		}
	}
	return out, nil
}

// projectBindings returns the project's services, their bindings by service ID, and whether the
// project has analytics on.
func projectBindings(ctx context.Context, org store.OrgStore, projectID string) ([]core.Service, map[string]*core.AnalyticsBinding, bool, error) {
	caps, err := org.ProjectCapabilities(ctx, projectID)
	if err != nil {
		return nil, nil, false, err
	}
	if !slices.Contains(caps, core.CapabilityAnalytics) {
		return nil, nil, false, nil
	}
	svcs, err := org.Services(ctx, projectID)
	if err != nil {
		return nil, nil, false, err
	}
	envs, err := org.Environments(ctx, projectID)
	if err != nil {
		return nil, nil, false, err
	}
	prod := ""
	for _, e := range envs {
		if e.Kind == core.EnvProduction {
			prod = e.ID
		}
	}
	all, err := org.AnalyticsBindings(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	// Only the production binding tracks a service; a row for another environment must not stand
	// in for it.
	byService := make(map[string]*core.AnalyticsBinding, len(all))
	for i := range all {
		if all[i].EnvironmentID == prod {
			byService[all[i].ServiceID] = &all[i]
		}
	}
	return svcs, byService, true, nil
}

// connectionOf is the binding's connection in any state, so a removed or reauthorizing connection
// is still reported as such.
func connectionOf(b *core.AnalyticsBinding, conns []core.AnalyticsConnection) *core.AnalyticsConnection {
	if b.ConnectionID == "" {
		return nil
	}
	for i := range conns {
		if conns[i].ID == b.ConnectionID {
			return &conns[i]
		}
	}
	return nil
}
