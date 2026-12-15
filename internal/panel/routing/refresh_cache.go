package routing

import (
	"context"
	"reflect"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type refreshCacheKey struct{}

// CachedStore returns a per-refresh read-through caching view of fallback when ctx carries a
// refresh cache bound to the same underlying store, or fallback itself otherwise. Every
// org-scoped entry is keyed by (orgID, ...) and populated only through fallback.Org(orgID),
// preserving Hard Rule 2 tenant isolation.
func CachedStore(ctx context.Context, fallback store.Store) store.Store {
	if fallback == nil {
		return nil
	}
	rc, _ := ctx.Value(refreshCacheKey{}).(*refreshCache)
	if rc == nil || !sameStore(rc.base, fallback) {
		return fallback
	}
	return rc
}

func sameStore(a, b store.Store) bool {
	if a == nil || b == nil {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

func withRefreshCache(ctx context.Context, rc *refreshCache) context.Context {
	return context.WithValue(ctx, refreshCacheKey{}, rc)
}

type cachedResult[T any] struct {
	val T
	err error
}

type refreshCache struct {
	store.Store
	base store.Store

	mu          sync.Mutex
	nodesLoaded bool
	nodes       []core.Node
	nodesErr    error
	settings    map[string]cachedResult[[]byte]

	services      map[[2]string]cachedResult[*core.Service]
	environments  map[[2]string]cachedResult[*core.Environment]
	projects      map[[2]string]cachedResult[*core.Project]
	liveDeploys   map[[3]string]cachedResult[*core.Deployment]
	latestDeploys map[[3]string]cachedResult[[]core.Deployment]
	edgeRedirects map[[2]string]cachedResult[[]core.EdgeRedirect]
	edgeCaches    map[[2]string]cachedResult[*core.ServiceEdgeCache]
	wafSettings   map[[2]string]cachedResult[*core.WAFSettings]
	geoRoutings   map[[2]string]cachedResult[*core.ServiceGeoRouting]
	scriptBinds   map[[2]string]cachedResult[[]core.ScriptBinding]
	scriptVers    map[[2]string]cachedResult[*core.ScriptVersion]
	analyticsBind map[[3]string]cachedResult[*core.AnalyticsBinding]
	analyticsConn map[[2]string]cachedResult[*core.AnalyticsConnection]
	analyticsProv map[[2]string]cachedResult[*core.AnalyticsProvider]
}

func newRefreshCache(base store.Store) *refreshCache {
	return &refreshCache{
		Store:         base,
		base:          base,
		settings:      map[string]cachedResult[[]byte]{},
		services:      map[[2]string]cachedResult[*core.Service]{},
		environments:  map[[2]string]cachedResult[*core.Environment]{},
		projects:      map[[2]string]cachedResult[*core.Project]{},
		liveDeploys:   map[[3]string]cachedResult[*core.Deployment]{},
		latestDeploys: map[[3]string]cachedResult[[]core.Deployment]{},
		edgeRedirects: map[[2]string]cachedResult[[]core.EdgeRedirect]{},
		edgeCaches:    map[[2]string]cachedResult[*core.ServiceEdgeCache]{},
		wafSettings:   map[[2]string]cachedResult[*core.WAFSettings]{},
		geoRoutings:   map[[2]string]cachedResult[*core.ServiceGeoRouting]{},
		scriptBinds:   map[[2]string]cachedResult[[]core.ScriptBinding]{},
		scriptVers:    map[[2]string]cachedResult[*core.ScriptVersion]{},
		analyticsBind: map[[3]string]cachedResult[*core.AnalyticsBinding]{},
		analyticsConn: map[[2]string]cachedResult[*core.AnalyticsConnection]{},
		analyticsProv: map[[2]string]cachedResult[*core.AnalyticsProvider]{},
	}
}

func (c *refreshCache) System() store.SystemStore {
	return &cachedSysStore{SystemStore: c.base.System(), c: c}
}

func (c *refreshCache) Org(orgID string) store.OrgStore {
	return &cachedOrgStore{OrgStore: c.base.Org(orgID), c: c, org: orgID}
}

type cachedSysStore struct {
	store.SystemStore
	c *refreshCache
}

func (s *cachedSysStore) ListNodes(ctx context.Context) ([]core.Node, error) {
	s.c.mu.Lock()
	if s.c.nodesLoaded {
		ns, err := s.c.nodes, s.c.nodesErr
		s.c.mu.Unlock()
		return ns, err
	}
	s.c.mu.Unlock()
	ns, err := s.SystemStore.ListNodes(ctx)
	s.c.mu.Lock()
	s.c.nodes, s.c.nodesErr, s.c.nodesLoaded = ns, err, true
	s.c.mu.Unlock()
	return ns, err
}

func (s *cachedSysStore) SystemSetting(ctx context.Context, key string) ([]byte, error) {
	s.c.mu.Lock()
	if r, ok := s.c.settings[key]; ok {
		s.c.mu.Unlock()
		return r.val, r.err
	}
	s.c.mu.Unlock()
	val, err := s.SystemStore.SystemSetting(ctx, key)
	s.c.mu.Lock()
	s.c.settings[key] = cachedResult[[]byte]{val: val, err: err}
	s.c.mu.Unlock()
	return val, err
}

type cachedOrgStore struct {
	store.OrgStore
	c   *refreshCache
	org string
}

func (o *cachedOrgStore) Service(ctx context.Context, id string) (*core.Service, error) {
	k := [2]string{o.org, id}
	o.c.mu.Lock()
	if r, ok := o.c.services[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.Service(ctx, id)
	o.c.mu.Lock()
	o.c.services[k] = cachedResult[*core.Service]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) Environment(ctx context.Context, id string) (*core.Environment, error) {
	k := [2]string{o.org, id}
	o.c.mu.Lock()
	if r, ok := o.c.environments[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.Environment(ctx, id)
	o.c.mu.Lock()
	o.c.environments[k] = cachedResult[*core.Environment]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) Project(ctx context.Context, id string) (*core.Project, error) {
	k := [2]string{o.org, id}
	o.c.mu.Lock()
	if r, ok := o.c.projects[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.Project(ctx, id)
	o.c.mu.Lock()
	o.c.projects[k] = cachedResult[*core.Project]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) LiveDeployment(ctx context.Context, svcID, envID string) (*core.Deployment, error) {
	k := [3]string{o.org, svcID, envID}
	o.c.mu.Lock()
	if r, ok := o.c.liveDeploys[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.LiveDeployment(ctx, svcID, envID)
	o.c.mu.Lock()
	o.c.liveDeploys[k] = cachedResult[*core.Deployment]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) Deployments(ctx context.Context, svcID, envID string, limit int) ([]core.Deployment, error) {
	if limit != 1 {
		return o.OrgStore.Deployments(ctx, svcID, envID, limit)
	}
	k := [3]string{o.org, svcID, envID}
	o.c.mu.Lock()
	if r, ok := o.c.latestDeploys[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.Deployments(ctx, svcID, envID, limit)
	o.c.mu.Lock()
	o.c.latestDeploys[k] = cachedResult[[]core.Deployment]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) EdgeRedirects(ctx context.Context, svcID string) ([]core.EdgeRedirect, error) {
	k := [2]string{o.org, svcID}
	o.c.mu.Lock()
	if r, ok := o.c.edgeRedirects[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.EdgeRedirects(ctx, svcID)
	o.c.mu.Lock()
	o.c.edgeRedirects[k] = cachedResult[[]core.EdgeRedirect]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) ServiceEdgeCache(ctx context.Context, svcID string) (*core.ServiceEdgeCache, error) {
	k := [2]string{o.org, svcID}
	o.c.mu.Lock()
	if r, ok := o.c.edgeCaches[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.ServiceEdgeCache(ctx, svcID)
	o.c.mu.Lock()
	o.c.edgeCaches[k] = cachedResult[*core.ServiceEdgeCache]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) WAFSettings(ctx context.Context, projectID string) (*core.WAFSettings, error) {
	k := [2]string{o.org, projectID}
	o.c.mu.Lock()
	if r, ok := o.c.wafSettings[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.WAFSettings(ctx, projectID)
	o.c.mu.Lock()
	o.c.wafSettings[k] = cachedResult[*core.WAFSettings]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) ServiceGeoRouting(ctx context.Context, svcID string) (*core.ServiceGeoRouting, error) {
	k := [2]string{o.org, svcID}
	o.c.mu.Lock()
	if r, ok := o.c.geoRoutings[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.ServiceGeoRouting(ctx, svcID)
	o.c.mu.Lock()
	o.c.geoRoutings[k] = cachedResult[*core.ServiceGeoRouting]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) ScriptBindings(ctx context.Context, projectID string) ([]core.ScriptBinding, error) {
	k := [2]string{o.org, projectID}
	o.c.mu.Lock()
	if r, ok := o.c.scriptBinds[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.ScriptBindings(ctx, projectID)
	o.c.mu.Lock()
	o.c.scriptBinds[k] = cachedResult[[]core.ScriptBinding]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) ScriptVersion(ctx context.Context, id string) (*core.ScriptVersion, error) {
	k := [2]string{o.org, id}
	o.c.mu.Lock()
	if r, ok := o.c.scriptVers[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.ScriptVersion(ctx, id)
	o.c.mu.Lock()
	o.c.scriptVers[k] = cachedResult[*core.ScriptVersion]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) AnalyticsBinding(ctx context.Context, svcID, envID string) (*core.AnalyticsBinding, error) {
	k := [3]string{o.org, svcID, envID}
	o.c.mu.Lock()
	if r, ok := o.c.analyticsBind[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.AnalyticsBinding(ctx, svcID, envID)
	o.c.mu.Lock()
	o.c.analyticsBind[k] = cachedResult[*core.AnalyticsBinding]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) AnalyticsConnection(ctx context.Context, id string) (*core.AnalyticsConnection, error) {
	k := [2]string{o.org, id}
	o.c.mu.Lock()
	if r, ok := o.c.analyticsConn[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.AnalyticsConnection(ctx, id)
	o.c.mu.Lock()
	o.c.analyticsConn[k] = cachedResult[*core.AnalyticsConnection]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}

func (o *cachedOrgStore) AnalyticsProvider(ctx context.Context, id string) (*core.AnalyticsProvider, error) {
	k := [2]string{o.org, id}
	o.c.mu.Lock()
	if r, ok := o.c.analyticsProv[k]; ok {
		o.c.mu.Unlock()
		return r.val, r.err
	}
	o.c.mu.Unlock()
	val, err := o.OrgStore.AnalyticsProvider(ctx, id)
	o.c.mu.Lock()
	o.c.analyticsProv[k] = cachedResult[*core.AnalyticsProvider]{val: val, err: err}
	o.c.mu.Unlock()
	return val, err
}
