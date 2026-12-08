package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/analytics"
)

type fakeAnalytics struct {
	connect       analytics.ConnectRequest
	card          string
	reportDD      string
	reportAllowed []string
	site          int
	siteDD        string
	siteAllowed   []string
	reportErr     error
	stateDD       string
	stateAllowed  []string
	unbound       int
	collection    analytics.CollectionRequest
	collectionErr error
	tracks        map[string]bool
	trackErr      error
	candidates    []core.Service
}

func (f *fakeAnalytics) Tracked(context.Context, string, string) ([]analytics.TrackedService, error) {
	out := []analytics.TrackedService{}
	for id := range f.tracks {
		out = append(out, analytics.TrackedService{ServiceID: id, ServiceName: "svc", DataStatus: "receiving"})
	}
	return out, nil
}

func (f *fakeAnalytics) Candidates(context.Context, string, string) ([]core.Service, error) {
	return f.candidates, nil
}

func (f *fakeAnalytics) Track(_ context.Context, _, _, serviceID, _ string) error {
	if f.trackErr != nil {
		return f.trackErr
	}
	if f.tracks == nil {
		f.tracks = map[string]bool{}
	}
	f.tracks[serviceID] = true
	return nil
}

func (f *fakeAnalytics) Untrack(_ context.Context, _, _, serviceID, _ string, _ analytics.Router) error {
	delete(f.tracks, serviceID)
	return nil
}

func (f *fakeAnalytics) State(_ context.Context, req analytics.StateRequest) (*analytics.HostState, error) {
	f.stateDD = req.DataDomain
	f.stateAllowed = append([]string(nil), req.AllowedDomains...)
	return &analytics.HostState{Contract: 1, Status: "needs_connection", DataDomain: &f.stateDD,
		AvailableDomains: append([]string(nil), req.AllowedDomains...),
		Providers:        []analytics.HostProvider{}, Sites: []analytics.HostSite{},
		Capabilities: analytics.HostCapabilities{CustomProvider: true, Manage: req.Manage}}, nil
}

func (f *fakeAnalytics) Connect(_ context.Context, req analytics.ConnectRequest) (string, error) {
	f.connect = req
	return "https://evumi.test/authorize", nil
}

func (f *fakeAnalytics) Callback(_ context.Context, req analytics.CallbackRequest) (string, error) {
	return "", analytics.ErrStateInvalid
}

func (f *fakeAnalytics) Bind(context.Context, analytics.BindRequest) error { return nil }

func (f *fakeAnalytics) Unbind(context.Context, string, string, string, string, analytics.Router) error {
	f.unbound++
	return nil
}

func (f *fakeAnalytics) Report(_ context.Context, req analytics.ReportRequest) (analytics.ReportResponse, error) {
	f.card = req.Card
	f.reportDD = req.DataDomain
	f.reportAllowed = append([]string(nil), req.AllowedDomains...)
	if f.reportErr != nil {
		return analytics.ReportResponse{}, f.reportErr
	}
	if req.Card == "details/events" {
		return analytics.ReportResponse{}, analytics.ErrUnknownCard
	}
	return analytics.ReportResponse{Status: http.StatusOK, Body: []byte(`{"rows":[]}`)}, nil
}

func (f *fakeAnalytics) Site(_ context.Context, _, _, _, _, dataDomain string, allowedDomains ...string) (analytics.ReportResponse, error) {
	f.site++
	f.siteDD = dataDomain
	f.siteAllowed = append([]string(nil), allowedDomains...)
	return analytics.ReportResponse{Status: http.StatusOK, Body: []byte(`{"id":"site_1"}`)}, nil
}

func (f *fakeAnalytics) DeleteConnection(context.Context, string, string, string, analytics.Router) (bool, error) {
	return true, nil
}

func (f *fakeAnalytics) RemoveProvider(context.Context, string, string, string, analytics.Router) error {
	return nil
}

func (f *fakeAnalytics) SetCollection(_ context.Context, req analytics.CollectionRequest, _ analytics.Router) error {
	f.collection = req
	return f.collectionErr
}

func (f *fakeAnalytics) Enroll(context.Context, string, analytics.EnrollRequest) (analytics.EnrollResponse, error) {
	return analytics.EnrollResponse{}, analytics.ErrEnrollUnauthorized
}

func analyticsWorld(t *testing.T) (*harness, *world, *fakeAnalytics, string) {
	t.Helper()
	h := newHarness(t)
	w := setupWorld(t, h)
	fake := &fakeAnalytics{}
	h.s.d.Analytics = fake
	return h, w, fake, "/orgs/" + w.orgA + "/services/" + w.svc + "/analytics"
}

func addAnalyticsUser(t *testing.T, h *harness, w *world, email, role string) *client {
	t.Helper()
	h.createUser(email, "analytics password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": email, "role": role}, nil)
	return h.login(email, "analytics password")
}

func TestAnalyticsViewerReadsAndReportsOnly(t *testing.T) {
	h, w, fake, base := analyticsWorld(t)
	viewer := addAnalyticsUser(t, h, w, "viewer-analytics@example.com", "viewer")
	member := addAnalyticsUser(t, h, w, "member-analytics@example.com", "member")

	if r := viewer.must(200, "GET", base, nil, nil); r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("state Cache-Control %q", r.header.Get("Cache-Control"))
	}
	rep := viewer.must(200, "POST", base+"/reports/breakdown/browser", map[string]any{"siteId": "other-site"}, nil)
	if fake.card != "breakdown/browser" {
		t.Fatalf("card %q", fake.card)
	}
	if rep.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("report Cache-Control %q", rep.header.Get("Cache-Control"))
	}
	viewer.must(200, "POST", base+"/reports/details/pages", nil, nil)
	viewer.must(404, "POST", base+"/reports/details/events", nil, nil)
	site := viewer.must(200, "GET", base+"/site", nil, nil)
	if fake.site != 1 || !strings.Contains(string(site.body), "site_1") || site.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("site %q %q", site.body, site.header.Get("Cache-Control"))
	}
	// The panel's own data domain reaches the report proxy so the binding is re-checked.
	viewer.must(200, "GET", base, nil, nil)
	if fake.reportDD == "" || fake.reportDD != fake.stateDD || fake.siteDD != fake.stateDD {
		t.Fatalf("report data domain %q, site %q, state %q", fake.reportDD, fake.siteDD, fake.stateDD)
	}

	viewer.must(403, "POST", base+"/connect", map[string]string{"providerId": "p", "returnTo": "/o/" + w.orgA + "/services/" + w.svc + "/analytics"}, nil)
	viewer.must(403, "POST", base+"/bind", map[string]string{"siteId": "s"}, nil)
	viewer.must(403, "DELETE", base, nil, nil)
	viewer.must(403, "DELETE", "/orgs/"+w.orgA+"/analytics/providers/p", nil, nil)
	viewer.must(403, "DELETE", "/orgs/"+w.orgA+"/analytics/connections/c", nil, nil)

	member.must(200, "POST", base+"/bind", map[string]string{"siteId": "s"}, nil)
	member.must(200, "DELETE", base, nil, nil)
}

func TestAnalyticsConnectDomainSelectionAndValidation(t *testing.T) {
	h, w, fake, base := analyticsWorld(t)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	member := addAnalyticsUser(t, h, w, "member-dd@example.com", "member")

	// Mark existing custom domain issued, add a second issued custom domain and one pending custom domain.
	ds, err := os.Domains(ctx, w.svc, w.prod)
	must(t, err)
	for i := range ds {
		if !ds[i].Generated {
			ds[i].CertStatus = "issued"
			must(t, os.UpdateDomain(ctx, &ds[i]))
		}
	}
	second := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "app.example.com", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, second))
	pending := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "pending.example.com", CertStatus: "waiting_dns"}
	must(t, os.CreateDomain(ctx, pending))

	var st analytics.HostState
	member.must(200, "GET", base, nil, &st)
	if len(st.AvailableDomains) != 2 || st.AvailableDomains[0] != "shop.example.com" || st.AvailableDomains[1] != "app.example.com" {
		t.Fatalf("availableDomains = %+v", st.AvailableDomains)
	}

	// Foreign and unissued domains are rejected with 422.
	ret := "/o/" + w.orgA + "/services/" + w.svc + "/analytics"
	member.must(422, "POST", base+"/connect", map[string]any{
		"providerId": "p1", "returnTo": ret, "dataDomain": "attacker.example",
	}, nil)
	member.must(422, "POST", base+"/connect", map[string]any{
		"providerId": "p1", "returnTo": ret, "dataDomain": "pending.example.com",
	}, nil)
	member.must(422, "POST", base+"/connect", map[string]any{
		"providerId": "p1", "returnTo": ret, "dataDomain": ".",
	}, nil)

	// Selecting the second issued production domain succeeds and passes it as evumi_site_hint.
	member.must(200, "POST", base+"/connect", map[string]any{
		"providerId": "p1", "returnTo": ret, "dataDomain": "APP.EXAMPLE.COM",
	}, nil)
	if fake.connect.DataDomain != "app.example.com" {
		t.Fatalf("connect data domain = %q, want app.example.com", fake.connect.DataDomain)
	}

	// Omitting dataDomain defaults to the first issued domain.
	member.must(200, "POST", base+"/connect", map[string]any{
		"providerId": "p1", "returnTo": ret,
	}, nil)
	if fake.connect.DataDomain != "shop.example.com" {
		t.Fatalf("default connect data domain = %q, want shop.example.com", fake.connect.DataDomain)
	}
}

func TestDeleteDomainWorksAcrossRolesAndUnbindsBoundAnalytics(t *testing.T) {
	h, w, fake, _ := analyticsWorld(t)
	ctx := context.Background()
	os := h.db.Org(w.orgA)

	// Find or create the production generated domain, plus two custom domains on w.svc.
	existingDoms, err := os.Domains(ctx, w.svc, w.prod)
	must(t, err)
	var gen *core.Domain
	for i := range existingDoms {
		if existingDoms[i].Generated {
			gen = &existingDoms[i]
			break
		}
	}
	if gen == nil {
		gen = &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "web-prod.acme.berth.test", Generated: true, CertStatus: "issued"}
		must(t, os.CreateDomain(ctx, gen))
	}
	d1 := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "preview.flux.test", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, d1))
	d2 := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "flux.test", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, d2))

	// Bind Evumi to preview.flux.test.
	ownerUser, err := h.db.System().UserByEmail(ctx, "owner@example.com")
	must(t, err)
	prov := &core.AnalyticsProvider{
		ID: "anp_1", OrgID: w.orgA, Kind: core.AnalyticsExternal, AppURL: "https://evumi.test",
		InstanceID: "inst_1", Name: "Evumi", ClientID: "client_1", Status: core.AnalyticsProviderActive,
	}
	must(t, os.UpsertAnalyticsProvider(ctx, prov))
	conn := &core.AnalyticsConnection{
		ID: "anc_1", OrgID: w.orgA, ProviderID: prov.ID, GrantID: "grant_1",
		TeamID: "team_1", TeamName: "Team", Status: core.AnalyticsConnectionActive, GrantedBy: ownerUser.ID,
	}
	must(t, os.UpsertAnalyticsConnection(ctx, conn))
	must(t, os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{
		ID: "anb_1", OrgID: w.orgA, ServiceID: w.svc, EnvironmentID: w.prod,
		ConnectionID: conn.ID, SiteID: "site_1", SiteDomain: "preview.flux.test",
		CollectionMode: core.AnalyticsCollectionHost, CollectionState: "active",
	}))

	viewer := addAnalyticsUser(t, h, w, "viewer-deldom@example.com", "viewer")
	viewer.must(403, "DELETE", "/orgs/"+w.orgA+"/domains/"+d1.ID, nil, nil)

	// Generated domains cannot be deleted through the API.
	w.owner.must(422, "DELETE", "/orgs/"+w.orgA+"/domains/"+gen.ID, nil, nil)

	// Deleting an unrelated custom domain works (204) and does NOT unbind preview.flux.test.
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/domains/"+d2.ID, nil, nil)
	if fake.unbound != 0 {
		t.Fatalf("deleting unrelated domain triggered unbind: %d", fake.unbound)
	}

	// Deleting the bound custom domain works (204) and unbinds Evumi cleanly.
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/domains/"+d1.ID, nil, nil)
	if fake.unbound != 1 {
		t.Fatalf("deleting bound domain did not trigger unbind: %d", fake.unbound)
	}
	w.owner.must(404, "DELETE", "/orgs/"+w.orgA+"/domains/"+d1.ID, nil, nil)

	// Deleting an alias-matched bound custom domain also unbinds Evumi (cached grant aliases).
	aliasDom := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "alias.flux.test", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, aliasDom))
	must(t, os.SetAnalyticsConnectionSites(ctx, conn.ID, `[{"id":"site_2","domain":"canonical.flux.test","aliases":["alias.flux.test"]}]`))
	must(t, os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{
		ID: "anb_1", OrgID: w.orgA, ServiceID: w.svc, EnvironmentID: w.prod,
		ConnectionID: conn.ID, SiteID: "site_2", SiteDomain: "canonical.flux.test",
		CollectionMode: core.AnalyticsCollectionHost, CollectionState: "active",
	}))
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/domains/"+aliasDom.ID, nil, nil)
	if fake.unbound != 2 {
		t.Fatalf("deleting alias-matched bound domain did not trigger unbind: %d", fake.unbound)
	}

	// Deleting a www. sibling when the apex domain remains does NOT unbind Evumi.
	apexDom := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "keep.flux.test", CertStatus: "issued"}
	wwwDom := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "www.keep.flux.test", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, apexDom))
	must(t, os.CreateDomain(ctx, wwwDom))
	must(t, os.SetAnalyticsConnectionSites(ctx, conn.ID, `[{"id":"site_3","domain":"keep.flux.test"}]`))
	must(t, os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{
		ID: "anb_1", OrgID: w.orgA, ServiceID: w.svc, EnvironmentID: w.prod,
		ConnectionID: conn.ID, SiteID: "site_3", SiteDomain: "keep.flux.test",
		CollectionMode: core.AnalyticsCollectionHost, CollectionState: "active",
	}))
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/domains/"+wwwDom.ID, nil, nil)
	if fake.unbound != 2 {
		t.Fatalf("deleting www sibling while apex remains triggered unbind: %d", fake.unbound)
	}
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/domains/"+apexDom.ID, nil, nil)
	if fake.unbound != 3 {
		t.Fatalf("deleting last matching apex domain did not trigger unbind: %d", fake.unbound)
	}

	// Deleting a domain while collection site creation is still pending (SiteID == "") also unbinds.
	pendDom := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "pending-col.flux.test", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, pendDom))
	must(t, os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{
		ID: "anb_1", OrgID: w.orgA, ServiceID: w.svc, EnvironmentID: w.prod,
		ConnectionID: conn.ID, SiteID: "", SiteDomain: "pending-col.flux.test",
		CollectionMode: core.AnalyticsCollectionOff, CollectionState: "pending",
	}))
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/domains/"+pendDom.ID, nil, nil)
	if fake.unbound != 4 {
		t.Fatalf("deleting pending-collection domain did not trigger unbind: %d", fake.unbound)
	}

	// Storage domains (endpoint, bucket, custom) always return 404 for both owner and qa.
	qa := addAnalyticsUser(t, h, w, "qa-deldom@example.com", "qa")
	for _, sdom := range []*core.Domain{
		{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "s3-ep.flux.test", StorageEndpoint: true, CertStatus: "issued"},
		{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "s3-bkt.flux.test", StorageBucket: "assets", CertStatus: "issued"},
		{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "s3-cust.flux.test", StorageEndpoint: true, StorageCustom: true, CertStatus: "issued"},
	} {
		must(t, os.CreateDomain(ctx, sdom))
		w.owner.must(404, "DELETE", "/orgs/"+w.orgA+"/domains/"+sdom.ID, nil, nil)
		qa.must(404, "DELETE", "/orgs/"+w.orgA+"/domains/"+sdom.ID, nil, nil)
	}

	// Project-scoped engineer can delete domains only in authorized projects.
	d3 := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "scoped.flux.test", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, d3))
	var otherProj struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other Project"}, &otherProj)
	otherEnvs, err := os.Environments(ctx, otherProj.Project.ID)
	must(t, err)
	otherSvc := &core.Service{ProjectID: otherProj.Project.ID, Slug: "other-web", Name: "other-web", Port: 8080, Public: true}
	otherSvc.Defaults()
	must(t, os.CreateService(ctx, otherSvc))
	otherDom := &core.Domain{ServiceID: otherSvc.ID, EnvironmentID: otherEnvs[0].ID, Hostname: "secret.other.test", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, otherDom))

	uScoped := h.createUser("scoped-eng@example.com", "scoped password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]any{
		"email": uScoped.Email, "role": "eng", "access_scope": "selected_projects",
	}, nil)
	w.owner.must(200, "PUT", "/orgs/"+w.orgA+"/projects/"+w.project+"/members/"+uScoped.ID, map[string]string{
		"role": "eng",
	}, nil)
	scoped := h.login(uScoped.Email, "scoped password")
	scoped.must(404, "DELETE", "/orgs/"+w.orgA+"/domains/"+otherDom.ID, nil, nil)
	scoped.must(204, "DELETE", "/orgs/"+w.orgA+"/domains/"+d3.ID, nil, nil)

	// Project-scoped machine tokens (projectOrg) isolate Domains, UpdateDomain, and deletion to their project.
	d4 := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "token.flux.test", CertStatus: "issued"}
	must(t, os.CreateDomain(ctx, d4))
	po := projectOrg{OrgStore: os, projectID: w.project}
	poDoms, err := po.Domains(ctx, "", "")
	must(t, err)
	for _, dom := range poDoms {
		if dom.ID == otherDom.ID {
			t.Fatalf("projectOrg.Domains leaked other project's domain %s", otherDom.ID)
		}
	}
	// Spoofing ServiceID on a foreign project's domain ID must fail with ErrNotFound; partial own update succeeds.
	if err := po.UpdateDomain(ctx, &core.Domain{ID: otherDom.ID, ServiceID: w.svc, CertStatus: "failed"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("projectOrg.UpdateDomain spoofed foreign domain: got %v, want ErrNotFound", err)
	}
	must(t, po.UpdateDomain(ctx, &core.Domain{ID: d4.ID, CertStatus: "issued"}))

	must(t, os.SetAnalyticsConnectionSites(ctx, conn.ID, `[{"id":"site_4","domain":"token.flux.test"}]`))
	must(t, os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{
		ID: "anb_1", OrgID: w.orgA, ServiceID: w.svc, EnvironmentID: w.prod,
		ConnectionID: conn.ID, SiteID: "site_4", SiteDomain: "token.flux.test",
		CollectionMode: core.AnalyticsCollectionHost, CollectionState: "active",
	}))
	var tok struct {
		Secret string `json:"secret"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/machine-tokens", map[string]any{
		"name":            "proj-domains-ci",
		"project_id":      w.project,
		"role":            "member",
		"scopes":          []string{"services:read", "services:write"},
		"expires_in_days": 7,
	}, &tok)
	tokClient := h.client()
	tokClient.bearer = tok.Secret
	tokClient.must(404, "DELETE", "/orgs/"+w.orgA+"/domains/"+otherDom.ID, nil, nil)
	tokClient.must(204, "DELETE", "/orgs/"+w.orgA+"/domains/"+d4.ID, nil, nil)
	if fake.unbound != 5 {
		t.Fatalf("machine token deleting bound domain did not trigger unbind: %d", fake.unbound)
	}
}

func TestAnalyticsReturnToIsLimitedToServicePage(t *testing.T) {
	h, w, _, base := analyticsWorld(t)
	member := addAnalyticsUser(t, h, w, "member-return@example.com", "member")
	page := "/o/" + w.orgA + "/services/" + w.svc + "/analytics"
	for _, bad := range []string{
		"", "/", "/o/other/services/" + w.svc + "/analytics", page + "x", "https://evil.example" + page,
		"//evil.example" + page, "/o/" + w.orgA + "/services/other/analytics",
	} {
		member.must(422, "POST", base+"/connect", map[string]string{"providerId": "p", "returnTo": bad}, nil)
	}
	member.must(200, "POST", base+"/connect", map[string]string{"providerId": "p", "returnTo": page + "?tab=analytics"}, nil)
}

func TestAnalyticsCollectionRoutesAreMemberOnly(t *testing.T) {
	h, w, fake, base := analyticsWorld(t)
	viewer := addAnalyticsUser(t, h, w, "viewer-collection@example.com", "viewer")
	member := addAnalyticsUser(t, h, w, "member-collection@example.com", "member")

	viewer.must(403, "POST", base+"/collection", map[string]bool{"enabled": true}, nil)
	member.must(422, "POST", base+"/collection", map[string]string{}, nil)
	member.must(200, "POST", base+"/collection", map[string]bool{"enabled": true}, nil)
	if !fake.collection.Enabled || fake.collection.DataDomain == "" {
		t.Fatalf("collection request %+v", fake.collection)
	}
}

func TestAnalyticsCollectionErrorCodes(t *testing.T) {
	h, w, fake, base := analyticsWorld(t)
	member := addAnalyticsUser(t, h, w, "member-collection-codes@example.com", "member")
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{analytics.ErrAlreadyCollecting, http.StatusConflict, "analytics_already_collecting"},
		{analytics.ErrScopeRequired, http.StatusConflict, "analytics_scope_required"},
		{analytics.ErrSiteConflict, http.StatusConflict, "analytics_site_conflict"},
	} {
		fake.collectionErr = tc.err
		r := member.do("POST", base+"/collection", map[string]bool{"enabled": true})
		if r.status != tc.status || r.errCode() != tc.code {
			t.Fatalf("%v: status %d code %q", tc.err, r.status, r.errCode())
		}
	}
}

func TestAnalyticsCrossOrgServiceIsNotFound(t *testing.T) {
	_, w, _, base := analyticsWorld(t)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other analytics org"}, &other)
	foreign := "/orgs/" + other.ID + "/services/" + w.svc + "/analytics"
	w.owner.must(404, "GET", foreign, nil, nil)
	w.owner.must(404, "GET", foreign+"/site", nil, nil)
	w.owner.must(404, "POST", foreign+"/reports/overview", nil, nil)
	w.owner.must(404, "POST", foreign+"/bind", map[string]string{"siteId": "s"}, nil)
	_ = base
}

func TestAnalyticsErrorCodes(t *testing.T) {
	h, w, fake, base := analyticsWorld(t)
	viewer := addAnalyticsUser(t, h, w, "viewer-codes@example.com", "viewer")
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{analytics.ErrNotBound, http.StatusConflict, "analytics_not_bound"},
		{analytics.ErrReauthRequired, http.StatusConflict, "analytics_reauth_required"},
		{analytics.ErrProviderUnavailable, http.StatusServiceUnavailable, "analytics_provider_unavailable"},
		{analytics.ErrUnsupportedVersion, http.StatusUnprocessableEntity, "analytics_unsupported_version"},
		{analytics.ErrRateLimited, http.StatusTooManyRequests, "rate_limited"},
		{analytics.ErrSiteDomain, http.StatusConflict, "analytics_site_domain"},
		{analytics.ErrProviderConflict, http.StatusConflict, "analytics_provider_conflict"},
	} {
		fake.reportErr = tc.err
		r := viewer.do("POST", base+"/reports/overview", nil)
		if r.status != tc.status || r.errCode() != tc.code {
			t.Fatalf("%v: status %d code %q", tc.err, r.status, r.errCode())
		}
	}
}

func TestAnalyticsListsMatchWebShape(t *testing.T) {
	h, w, _, _ := analyticsWorld(t)
	viewer := addAnalyticsUser(t, h, w, "viewer-lists@example.com", "viewer")
	for _, path := range []string{"/orgs/" + w.orgA + "/analytics/providers", "/orgs/" + w.orgA + "/analytics/connections"} {
		var out struct {
			Items []json.RawMessage `json:"items"`
			Next  *string           `json:"next"`
		}
		viewer.must(200, "GET", path, nil, &out)
		if out.Items == nil || out.Next == nil {
			t.Fatalf("%s is not an items envelope", path)
		}
	}
}

func TestAnalyticsProjectTrackingRoutes(t *testing.T) {
	h, w, fake, _ := analyticsWorld(t)
	viewer := addAnalyticsUser(t, h, w, "viewer-track@example.com", "viewer")
	member := addAnalyticsUser(t, h, w, "member-track@example.com", "member")
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/analytics"
	type listing struct {
		Items []struct {
			ServiceID string `json:"service_id"`
		} `json:"items"`
	}

	viewer.must(200, "GET", base+"/services", nil, nil)
	viewer.must(403, "POST", base+"/services", map[string]string{"service_id": w.svc}, nil)
	viewer.must(403, "DELETE", base+"/services/"+w.svc, nil, nil)
	member.must(422, "POST", base+"/services", map[string]string{}, nil)
	member.must(404, "POST", base+"/services", map[string]string{"service_id": "svc_missing"}, nil)
	member.must(404, "DELETE", base+"/services/svc_missing", nil, nil)

	fake.candidates = []core.Service{{ID: w.svc2, Name: "second"}}
	var cands struct {
		Items []struct {
			ServiceID string `json:"service_id"`
		} `json:"items"`
	}
	viewer.must(200, "GET", base+"/candidates", nil, &cands)
	if len(cands.Items) != 1 || cands.Items[0].ServiceID != w.svc2 {
		t.Fatalf("candidates = %+v", cands.Items)
	}

	member.must(204, "POST", base+"/services", map[string]string{"service_id": w.svc}, nil)
	var listed listing
	viewer.must(200, "GET", base+"/services", nil, &listed)
	if len(listed.Items) != 1 || listed.Items[0].ServiceID != w.svc {
		t.Fatalf("tracked = %+v", listed.Items)
	}
	member.must(204, "DELETE", base+"/services/"+w.svc, nil, nil)
	if fake.tracks[w.svc] {
		t.Fatal("service still tracked after delete")
	}
}

func TestAnalyticsCallbackUnknownStateRedirectsToPanel(t *testing.T) {
	_, w, _, _ := analyticsWorld(t)
	w.owner.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r := w.owner.must(303, "GET", "/analytics/oauth/callback?state=forged&code=c&iss=https%3A%2F%2Fevumi.test", nil, nil)
	if loc := r.header.Get("Location"); loc != "/" {
		t.Fatalf("Location %q", loc)
	}
}

func TestIntegrationJWKSIsPublicWithoutPrivateKeys(t *testing.T) {
	h := newHarness(t)
	signer, err := h.box.IntegrationSigner(context.Background(), h.db.System(), time.Now)
	must(t, err)
	h.s.d.Integrations = signer
	r := h.client().must(200, "GET", "/integrations/jwks.json", nil, nil)
	if cc := r.header.Get("Cache-Control"); !strings.HasPrefix(cc, "public") {
		t.Fatalf("Cache-Control %q", cc)
	}
	var jwks struct {
		Keys []map[string]any `json:"keys"`
	}
	r.json(t, &jwks)
	if len(jwks.Keys) == 0 {
		t.Fatal("no keys published")
	}
	for _, k := range jwks.Keys {
		if _, ok := k["d"]; ok {
			t.Fatal("JWKS publishes private key material")
		}
	}
}

var _ = core.ErrNotFound
