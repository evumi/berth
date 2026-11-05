package api

import (
	"context"
	"encoding/json"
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
	site          int
	siteDD        string
	reportErr     error
	stateDD       string
	collection    analytics.CollectionRequest
	collectionErr error
	discovered    analytics.DiscoverRequest
}

func (f *fakeAnalytics) State(_ context.Context, req analytics.StateRequest) (*analytics.HostState, error) {
	f.stateDD = req.DataDomain
	return &analytics.HostState{Contract: 1, Status: "needs_connection", DataDomain: &f.stateDD,
		Providers: []analytics.HostProvider{}, Sites: []analytics.HostSite{},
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
	return nil
}

func (f *fakeAnalytics) Report(_ context.Context, req analytics.ReportRequest) (analytics.ReportResponse, error) {
	f.card = req.Card
	f.reportDD = req.DataDomain
	if f.reportErr != nil {
		return analytics.ReportResponse{}, f.reportErr
	}
	if req.Card == "details/events" {
		return analytics.ReportResponse{}, analytics.ErrUnknownCard
	}
	return analytics.ReportResponse{Status: http.StatusOK, Body: []byte(`{"rows":[]}`)}, nil
}

func (f *fakeAnalytics) Site(_ context.Context, _, _, _, _, dataDomain string) (analytics.ReportResponse, error) {
	f.site++
	f.siteDD = dataDomain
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

func (f *fakeAnalytics) Discover(_ context.Context, req analytics.DiscoverRequest) error {
	f.discovered = req
	return nil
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

func TestAnalyticsConnectIgnoresClientDataDomain(t *testing.T) {
	h, w, fake, base := analyticsWorld(t)
	member := addAnalyticsUser(t, h, w, "member-dd@example.com", "member")
	state := member.must(200, "GET", base, nil, nil)
	var st analytics.HostState
	state.json(t, &st)
	member.must(200, "POST", base+"/connect", map[string]any{
		"providerId": "p1", "url": "https://evumi.test", "scopes": []string{"reports:read"},
		"returnTo": "/o/" + w.orgA + "/services/" + w.svc + "/analytics", "dataDomain": "attacker.example",
	}, nil)
	if fake.connect.DataDomain == "" || fake.connect.DataDomain == "attacker.example" || fake.connect.DataDomain != fake.stateDD {
		t.Fatalf("data domain %q", fake.connect.DataDomain)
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
	viewer.must(403, "POST", base+"/discover", nil, nil)
	member.must(422, "POST", base+"/collection", map[string]string{}, nil)
	member.must(200, "POST", base+"/collection", map[string]bool{"enabled": true}, nil)
	if !fake.collection.Enabled || fake.collection.DataDomain == "" {
		t.Fatalf("collection request %+v", fake.collection)
	}
	member.must(200, "POST", base+"/discover", nil, nil)
	if fake.discovered.ServiceID == "" {
		t.Fatal("discover not forwarded")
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
