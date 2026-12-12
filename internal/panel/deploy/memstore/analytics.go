package memstore

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
)

// analyticsTables holds the service analytics rows. Keys: providers and connections by ID,
// bindings and discoveries by org|service|environment, auth transactions by hex(state hash).
type analyticsTables struct {
	providers   map[string]core.AnalyticsProvider
	connections map[string]core.AnalyticsConnection
	bindings    map[string]core.AnalyticsBinding
	discoveries map[string]core.AnalyticsDiscovery
	authTx      map[string]core.AnalyticsAuthTx
}

func newAnalyticsTables() analyticsTables {
	return analyticsTables{
		providers: map[string]core.AnalyticsProvider{}, connections: map[string]core.AnalyticsConnection{},
		bindings: map[string]core.AnalyticsBinding{}, discoveries: map[string]core.AnalyticsDiscovery{},
		authTx: map[string]core.AnalyticsAuthTx{},
	}
}

func analyticsKey(org, service, env string) string { return org + "|" + service + "|" + env }

func conflict(what string) error { return fmt.Errorf("%s: %w", what, core.ErrConflict) }

func (o *orgStore) analyticsTarget(ctx context.Context, serviceID, environmentID string) error {
	svc, err := o.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	// A delayed OAuth callback or collection retry must not recreate
	// the production binding after expiry or teardown.
	if svc.Kind == core.ServiceKindStatic && (svc.Deleting || svc.Paused && svc.StaticExpired(svc.PausedAt)) {
		return core.ErrNotFound
	}
	if svc.Kind == core.ServiceKindStatic && svc.Paused {
		unlock := o.lock()
		_, expired := o.s.staticExpiredAt[serviceID]
		unlock()
		if expired {
			return core.ErrNotFound
		}
	}
	env, err := o.Environment(ctx, environmentID)
	if err != nil {
		return err
	}
	if env.ProjectID != svc.ProjectID {
		return core.ErrNotFound
	}
	if env.Kind != core.EnvProduction {
		return fmt.Errorf("analytics target is not production: %w", core.ErrInvalid)
	}
	return nil
}

func (o *orgStore) UpsertAnalyticsProvider(ctx context.Context, p *core.AnalyticsProvider) error {
	if p.ServiceID != "" {
		svc, err := o.Service(ctx, p.ServiceID)
		if err != nil {
			return err
		}
		if svc.ProjectID != p.ProjectID {
			return core.ErrNotFound
		}
	}
	if p.ProjectID != "" {
		if _, err := o.Project(ctx, p.ProjectID); err != nil {
			return err
		}
	}
	defer o.lock()()
	t := &o.s.analytics
	id := ""
	for k, ex := range t.providers {
		if ex.OrgID != o.org {
			continue
		}
		if ex.InstanceID == p.InstanceID {
			id = k
			continue
		}
		if ex.AppURL == p.AppURL {
			return conflict("analytics provider")
		}
	}
	if id == "" {
		if _, taken := t.providers[p.ID]; taken {
			return conflict("analytics provider")
		}
		id = p.ID
	}
	p.ID, p.OrgID = id, o.org
	t.providers[id] = *p
	return nil
}

func (o *orgStore) UpdateAnalyticsProvider(ctx context.Context, p *core.AnalyticsProvider) error {
	defer o.lock()()
	t := &o.s.analytics
	if ex, ok := t.providers[p.ID]; !ok || ex.OrgID != o.org {
		return notFound("analytics provider", p.ID)
	}
	for k, ex := range t.providers {
		if k != p.ID && ex.OrgID == o.org && (ex.InstanceID == p.InstanceID || ex.AppURL == p.AppURL) {
			return conflict("analytics provider")
		}
	}
	p.OrgID = o.org
	t.providers[p.ID] = *p
	return nil
}

func (o *orgStore) AnalyticsProvider(ctx context.Context, id string) (*core.AnalyticsProvider, error) {
	defer o.lock()()
	if p, ok := o.s.analytics.providers[id]; ok && p.OrgID == o.org {
		return &p, nil
	}
	return nil, notFound("analytics provider", id)
}

func (o *orgStore) AnalyticsProviderByURL(ctx context.Context, appURL string) (*core.AnalyticsProvider, error) {
	defer o.lock()()
	for _, p := range o.s.analytics.providers {
		if p.OrgID == o.org && p.AppURL == appURL {
			return &p, nil
		}
	}
	return nil, notFound("analytics provider", appURL)
}

func (o *orgStore) AnalyticsProviders(ctx context.Context) ([]core.AnalyticsProvider, error) {
	defer o.lock()()
	out := []core.AnalyticsProvider{}
	for _, p := range o.s.analytics.providers {
		if p.OrgID == o.org {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o *orgStore) DeleteAnalyticsProvider(ctx context.Context, id string) error {
	defer o.lock()()
	t := &o.s.analytics
	if p, ok := t.providers[id]; !ok || p.OrgID != o.org {
		return notFound("analytics provider", id)
	}
	for cid, c := range t.connections {
		if c.OrgID != o.org || c.ProviderID != id {
			continue
		}
		for k, b := range t.bindings {
			if b.ConnectionID == cid {
				delete(t.bindings, k)
			}
		}
		delete(t.connections, cid)
	}
	delete(t.providers, id)
	return nil
}

func (o *orgStore) UpsertAnalyticsConnection(ctx context.Context, c *core.AnalyticsConnection) error {
	if _, err := o.AnalyticsProvider(ctx, c.ProviderID); err != nil {
		return err
	}
	defer o.lock()()
	t := &o.s.analytics
	id := ""
	for k, ex := range t.connections {
		if ex.OrgID == o.org && ex.ProviderID == c.ProviderID && ex.GrantID == c.GrantID {
			id = k
			c.CreatedAt = ex.CreatedAt
		}
	}
	if id == "" {
		if _, taken := t.connections[c.ID]; taken {
			return conflict("analytics connection")
		}
		id = c.ID
	}
	c.ID, c.OrgID = id, o.org
	t.connections[id] = *c
	return nil
}

func (o *orgStore) AnalyticsConnection(ctx context.Context, id string) (*core.AnalyticsConnection, error) {
	defer o.lock()()
	if c, ok := o.s.analytics.connections[id]; ok && c.OrgID == o.org {
		return &c, nil
	}
	return nil, notFound("analytics connection", id)
}

func (o *orgStore) AnalyticsConnections(ctx context.Context) ([]core.AnalyticsConnection, error) {
	defer o.lock()()
	out := []core.AnalyticsConnection{}
	for _, c := range o.s.analytics.connections {
		if c.OrgID == o.org {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// updateConnection applies fn to the org's connection id under the lock.
func (o *orgStore) updateConnection(id string, fn func(*core.AnalyticsConnection)) error {
	defer o.lock()()
	t := &o.s.analytics
	c, ok := t.connections[id]
	if !ok || c.OrgID != o.org {
		return notFound("analytics connection", id)
	}
	fn(&c)
	t.connections[id] = c
	return nil
}

func (o *orgStore) SetAnalyticsConnectionTokens(ctx context.Context, c *core.AnalyticsConnection) error {
	return o.updateConnection(c.ID, func(x *core.AnalyticsConnection) {
		x.RefreshCipher, x.RefreshNonce = c.RefreshCipher, c.RefreshNonce
		x.AccessCipher, x.AccessNonce = c.AccessCipher, c.AccessNonce
		x.AccessExpiresAt, x.RefreshedAt = c.AccessExpiresAt, c.RefreshedAt
	})
}

func (o *orgStore) SetAnalyticsConnectionState(ctx context.Context, id, status, problemCode string) error {
	return o.updateConnection(id, func(x *core.AnalyticsConnection) {
		x.Status, x.ProblemCode = status, problemCode
	})
}

func (o *orgStore) SetAnalyticsConnectionSites(ctx context.Context, id, siteCacheJSON string) error {
	return o.updateConnection(id, func(x *core.AnalyticsConnection) { x.SiteCacheJSON = siteCacheJSON })
}

func (o *orgStore) DeleteAnalyticsConnection(ctx context.Context, id string) error {
	defer o.lock()()
	t := &o.s.analytics
	if c, ok := t.connections[id]; !ok || c.OrgID != o.org {
		return notFound("analytics connection", id)
	}
	for k, b := range t.bindings {
		if b.ConnectionID == id {
			b.ConnectionID, b.SiteID, b.SiteDomain = "", "", ""
			t.bindings[k] = b
		}
	}
	delete(t.connections, id)
	return nil
}

func (o *orgStore) PutAnalyticsBinding(ctx context.Context, b *core.AnalyticsBinding) error {
	if err := o.analyticsTarget(ctx, b.ServiceID, b.EnvironmentID); err != nil {
		return err
	}
	if b.ConnectionID != "" {
		if _, err := o.AnalyticsConnection(ctx, b.ConnectionID); err != nil {
			return err
		}
	}
	defer o.lock()()
	t := &o.s.analytics
	key := analyticsKey(o.org, b.ServiceID, b.EnvironmentID)
	if ex, ok := t.bindings[key]; ok {
		b.ID = ex.ID
	} else {
		for _, ex := range t.bindings {
			if ex.ID == b.ID {
				return conflict("analytics binding")
			}
		}
	}
	b.OrgID = o.org
	t.bindings[key] = *b
	return nil
}

func (o *orgStore) AnalyticsBinding(ctx context.Context, serviceID, environmentID string) (*core.AnalyticsBinding, error) {
	defer o.lock()()
	if b, ok := o.s.analytics.bindings[analyticsKey(o.org, serviceID, environmentID)]; ok {
		return &b, nil
	}
	return nil, notFound("analytics binding", serviceID)
}

func (o *orgStore) AnalyticsBindings(ctx context.Context) ([]core.AnalyticsBinding, error) {
	defer o.lock()()
	out := []core.AnalyticsBinding{}
	for _, b := range o.s.analytics.bindings {
		if b.OrgID == o.org {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServiceID != out[j].ServiceID {
			return out[i].ServiceID < out[j].ServiceID
		}
		return out[i].EnvironmentID < out[j].EnvironmentID
	})
	return out, nil
}

func (o *orgStore) DeleteAnalyticsBinding(ctx context.Context, serviceID, environmentID string) error {
	defer o.lock()()
	key := analyticsKey(o.org, serviceID, environmentID)
	if _, ok := o.s.analytics.bindings[key]; !ok {
		return notFound("analytics binding", serviceID)
	}
	delete(o.s.analytics.bindings, key)
	return nil
}

func (o *orgStore) PutAnalyticsDiscovery(ctx context.Context, d *core.AnalyticsDiscovery) error {
	if err := o.analyticsTarget(ctx, d.ServiceID, d.EnvironmentID); err != nil {
		return err
	}
	defer o.lock()()
	d.OrgID = o.org
	o.s.analytics.discoveries[analyticsKey(o.org, d.ServiceID, d.EnvironmentID)] = *d
	return nil
}

func (o *orgStore) AnalyticsDiscovery(ctx context.Context, serviceID, environmentID string) (*core.AnalyticsDiscovery, error) {
	defer o.lock()()
	if d, ok := o.s.analytics.discoveries[analyticsKey(o.org, serviceID, environmentID)]; ok {
		return &d, nil
	}
	return nil, notFound("analytics discovery", serviceID)
}

func (y *system) ConsumeAnalyticsAuthTx(ctx context.Context, stateHash []byte, now time.Time) (*core.AnalyticsAuthTx, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	key := hex.EncodeToString(stateHash)
	x, ok := s.analytics.authTx[key]
	if !ok || !x.ConsumedAt.IsZero() || !x.ExpiresAt.After(now) {
		return nil, notFound("analytics auth", key)
	}
	x.ConsumedAt = now
	s.analytics.authTx[key] = x
	return &x, nil
}

func (y *system) CreateAnalyticsAuthTx(ctx context.Context, x *core.AnalyticsAuthTx) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	key := hex.EncodeToString(x.StateHash)
	if _, ok := s.analytics.authTx[key]; ok {
		return conflict("analytics auth")
	}
	s.analytics.authTx[key] = *x
	return nil
}

func (y *system) DeleteExpiredAnalyticsAuthTx(ctx context.Context, now time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, x := range s.analytics.authTx {
		if !x.ExpiresAt.After(now) {
			delete(s.analytics.authTx, k)
		}
	}
	return nil
}
