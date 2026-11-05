package analytics

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type collSystem struct{ *fakeSystem }

func (collSystem) ListOrgs(context.Context) ([]core.Org, error) {
	return []core.Org{{ID: "org_1"}}, nil
}

type collStore struct {
	org *fakeOrg
	sys collSystem
}

func (f collStore) Org(string) store.OrgStore { return f.org }
func (f collStore) System() store.SystemStore { return f.sys }

type countRouter struct {
	n   int
	err error
}

func (r *countRouter) RefreshRoutes(context.Context) error {
	r.n++
	return r.err
}

type collEnv struct {
	*testEnv
	routes *countRouter
}

// newCollEnv returns a service with a connection that holds sites:write, bound to the production
// environment of svc_1.
func newCollEnv(t *testing.T) *collEnv {
	t.Helper()
	e := newTestEnv(t)
	e.svc = New(Config{
		Store:    collStore{org: e.org, sys: collSystem{e.sys}},
		Box:      fakeBox{},
		Panel:    fakePanel{},
		Outbound: e.evu.srv.Client(),
		Now:      func() time.Time { return testNow },
	})
	state := e.connect(t)
	if _, err := e.svc.Callback(context.Background(), CallbackRequest{
		UserID: "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL,
	}); err != nil {
		t.Fatalf("callback: %v", err)
	}
	ce := &collEnv{testEnv: e, routes: &countRouter{}}
	ce.setScopes("reports:read sites:write offline_access")
	return ce
}

func (e *collEnv) setScopes(scopes string) {
	for _, c := range e.org.conns {
		c.Scopes = scopes
	}
}

func (e *collEnv) request(enabled bool) CollectionRequest {
	return CollectionRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		DataDomain: "example.com", Enabled: enabled,
	}
}

func (e *collEnv) binding(t *testing.T) *core.AnalyticsBinding {
	t.Helper()
	b := e.org.bindings["svc_1|env_1"]
	if b == nil {
		t.Fatal("no binding")
	}
	return b
}

func TestCollectionEnableCreatesSiteOnce(t *testing.T) {
	e := newCollEnv(t)
	e.binding(t).SiteID = ""
	e.evu.sites = nil
	ctx := context.Background()
	if err := e.svc.SetCollection(ctx, e.request(true), e.routes); err != nil {
		t.Fatalf("enable: %v", err)
	}
	b := e.binding(t)
	if b.CollectionMode != core.AnalyticsCollectionHost || b.CollectionState != collectionActive || b.SiteID != "site_berth" {
		t.Fatalf("binding %+v", b)
	}
	if e.routes.n != 1 || e.evu.siteCreates != 1 {
		t.Fatalf("routes %d, site creates %d", e.routes.n, e.evu.siteCreates)
	}
	if err := e.svc.SetCollection(ctx, e.request(true), e.routes); err != nil {
		t.Fatalf("repeat enable: %v", err)
	}
	if e.evu.siteCreates != 1 {
		t.Fatalf("repeat enable created a second site")
	}
}

func TestCollectionRetriesAfterMidwayFailure(t *testing.T) {
	e := newCollEnv(t)
	e.binding(t).SiteID = ""
	e.evu.sites = nil
	ctx := context.Background()
	e.routes.err = errors.New("route push failed")
	if err := e.svc.SetCollection(ctx, e.request(true), e.routes); err == nil {
		t.Fatal("expected the route refresh failure")
	}
	if b := e.binding(t); b.CollectionState != collectionPending || b.SiteID != "site_berth" {
		t.Fatalf("after failure %+v", b)
	}
	e.routes.err = nil
	if err := e.svc.SetCollection(ctx, e.request(true), e.routes); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if b := e.binding(t); b.CollectionState != collectionActive {
		t.Fatalf("after retry %+v", b)
	}
	if e.evu.siteCreates != 1 {
		t.Fatalf("site creates %d, want 1", e.evu.siteCreates)
	}
}

func TestCollectionReconcileFinishesPendingBinding(t *testing.T) {
	e := newCollEnv(t)
	e.binding(t).SiteID = ""
	e.evu.sites = nil
	ctx := context.Background()
	e.evu.siteFailures = 1
	if err := e.svc.SetCollection(ctx, e.request(true), e.routes); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("enable err = %v", err)
	}
	if b := e.binding(t); b.CollectionState != collectionPending {
		t.Fatalf("state %q, want pending", b.CollectionState)
	}
	if err := e.svc.ReconcileCollections(ctx, e.routes); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if b := e.binding(t); b.CollectionState != collectionActive || b.CollectionMode != core.AnalyticsCollectionHost {
		t.Fatalf("after reconcile %+v", b)
	}
}

func TestCollectionAlreadyCollectingKeepsSelfMode(t *testing.T) {
	e := newCollEnv(t)
	e.org.discoveries["svc_1|env_1"] = &core.AnalyticsDiscovery{
		ServiceID: "svc_1", EnvironmentID: "env_1",
		CandidatesJSON: `[{"url":"https://evumi.test","data_domain":"example.com","source":"script_tag"}]`,
	}
	if err := e.svc.SetCollection(context.Background(), e.request(true), e.routes); !errors.Is(err, ErrAlreadyCollecting) {
		t.Fatalf("err = %v", err)
	}
	if b := e.binding(t); b.CollectionMode != core.AnalyticsCollectionSelf || e.evu.siteCreates != 0 {
		t.Fatalf("binding %+v, creates %d", b, e.evu.siteCreates)
	}
}

func TestCollectionNeedsSitesScope(t *testing.T) {
	e := newCollEnv(t)
	e.binding(t).SiteID = ""
	e.evu.sites = nil
	e.setScopes("reports:read offline_access")
	if err := e.svc.SetCollection(context.Background(), e.request(true), e.routes); !errors.Is(err, ErrScopeRequired) {
		t.Fatalf("err = %v", err)
	}
	if e.evu.siteCreates != 0 {
		t.Fatal("site created without sites:write")
	}
}

func TestCollectionForbiddenSiteIsPermanent(t *testing.T) {
	e := newCollEnv(t)
	e.binding(t).SiteID = ""
	e.evu.sites = nil
	ctx := context.Background()
	e.evu.siteForbidden = true
	if err := e.svc.SetCollection(ctx, e.request(true), e.routes); !errors.Is(err, ErrScopeRequired) {
		t.Fatalf("err = %v", err)
	}
	if b := e.binding(t); b.CollectionState != collectionFailed || b.CollectionProblem != "analytics_scope_required" {
		t.Fatalf("binding %+v", b)
	}
	if err := e.svc.ReconcileCollections(ctx, e.routes); err != nil {
		t.Fatalf("reconcile of a permanent failure: %v", err)
	}
}

func TestCollectionDisableRemovesScriptFromRoutes(t *testing.T) {
	e := newCollEnv(t)
	ctx := context.Background()
	if err := e.svc.SetCollection(ctx, e.request(true), e.routes); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetCollection(ctx, e.request(false), e.routes); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if b := e.binding(t); b.CollectionMode != core.AnalyticsCollectionOff || e.routes.n != 2 {
		t.Fatalf("binding %+v, routes %d", b, e.routes.n)
	}
	if err := e.svc.SetCollection(ctx, e.request(false), e.routes); err != nil || e.routes.n != 2 {
		t.Fatalf("second disable: err %v, routes %d", err, e.routes.n)
	}
}

func TestUnbindRemovesInjectedScriptFromRoutes(t *testing.T) {
	e := newCollEnv(t)
	ctx := context.Background()
	if err := e.svc.SetCollection(ctx, e.request(true), e.routes); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Unbind(ctx, "org_1", "usr_1", "svc_1", "env_1", e.routes); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	if e.routes.n != 2 {
		t.Fatalf("routes refreshed %d times, want 2", e.routes.n)
	}
	if err := e.svc.Unbind(ctx, "org_1", "usr_1", "svc_1", "env_1", e.routes); err != nil || e.routes.n != 2 {
		t.Fatalf("second unbind: err %v, routes %d", err, e.routes.n)
	}
}

func TestCollectionRequiresProduction(t *testing.T) {
	e := newCollEnv(t)
	e.org.env.Kind = core.EnvPreview
	if err := e.svc.SetCollection(context.Background(), e.request(true), e.routes); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	if e.evu.siteCreates != 0 {
		t.Fatal("preview created a site")
	}
}

func TestDiscoverIsLimitedPerService(t *testing.T) {
	e := newCollEnv(t)
	ctx := context.Background()
	req := DiscoverRequest{OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", DataDomain: "example.com"}
	if err := e.svc.Discover(ctx, req); err != nil {
		t.Fatalf("discover: %v", err)
	}
	if d := e.org.discoveries["svc_1|env_1"]; d == nil || d.ProblemCode != problemPageUnreachable {
		t.Fatalf("discovery %+v", d)
	}
	if err := e.svc.Discover(ctx, req); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("second discover err = %v", err)
	}
}

func TestScanTrackersFindsScriptAndMeta(t *testing.T) {
	base, err := url.Parse("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	page := `<html><head><meta name="evumi-site" content="domain=example.com; api=https://evumi.test"></head>` +
		`<body><script defer src="https://evumi.test/js/script.js" data-domain="example.com" data-api="https://evumi.test/api/event"></script>` +
		`<script src="/app.js"></script></body></html>`
	got := scanTrackers([]byte(page), base)
	if len(got) != 1 || got[0].origin != "https://evumi.test" || got[0].dataDomain == nil || *got[0].dataDomain != "example.com" {
		t.Fatalf("trackers %+v", got)
	}
}

func TestScanTrackersSkipsTheInjectedTag(t *testing.T) {
	base, _ := url.Parse("https://example.com/")
	page := `<body><script defer src="https://evumi.test/js/script.js" data-domain="example.com" data-api="https://evumi.test/api/event" data-berth></script></body>`
	if got := scanTrackers([]byte(page), base); len(got) != 0 {
		t.Fatalf("trackers %+v, want Berth's own tag ignored", got)
	}
}

func TestCollectionReusesGrantedSite(t *testing.T) {
	e := newCollEnv(t)
	e.setScopes("reports:read offline_access")
	if err := e.svc.SetCollection(context.Background(), e.request(true), e.routes); err != nil {
		t.Fatal(err)
	}
	if e.evu.siteCreates != 0 || e.binding(t).SiteID != "site_1" {
		t.Fatalf("site was replaced: %+v", e.binding(t))
	}
}

func TestCollectionRejectsRevokedSite(t *testing.T) {
	e := newCollEnv(t)
	e.evu.sites = nil
	if err := e.svc.SetCollection(context.Background(), e.request(true), e.routes); !errors.Is(err, ErrSiteDomain) {
		t.Fatalf("error = %v", err)
	}
	if e.evu.siteCreates != 0 || e.routes.n != 0 {
		t.Fatal("revoked site used")
	}
}
