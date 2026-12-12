package api

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/telemetry"
)

type galleryTestPage struct {
	EvumiAvailable *bool `json:"evumi_available"`
	Items          []struct {
		serviceView
		Traffic struct {
			Requests  int64   `json:"requests"`
			Visitors  int64   `json:"visitors"`
			Bytes     int64   `json:"bytes"`
			Status2xx int64   `json:"status_2xx"`
			Status4xx int64   `json:"status_4xx"`
			Status5xx int64   `json:"status_5xx"`
			Sparkline []int64 `json:"sparkline"`
		} `json:"traffic"`
		Evumi struct {
			Tracked    *bool `json:"tracked"`
			Bound      *bool `json:"bound"`
			Collecting *bool `json:"collecting"`
		} `json:"evumi"`
	} `json:"items"`
}

func TestArtifactGalleryProductionTraffic(t *testing.T) {
	h, w, site := staticFixture(t)
	// No telemetry store: the control DB still has historical hourly buckets.
	h.s.d.Telemetry = nil
	now := h.s.now()
	h.s.d.Clock = func() time.Time { return now }
	hour := now.Truncate(time.Hour)
	visitor := core.AddHLL(nil, 1<<63)
	must(t, h.db.Org(w.orgA).MergeEdgeTraffic(t.Context(), []core.EdgeTrafficBucket{
		{ServiceID: site.ID, EnvironmentID: w.prod, Hour: hour, Requests: 10, Bytes: 100, Status2xx: 8, Status4xx: 1, Status5xx: 1, VisitorHLL: visitor},
		{ServiceID: site.ID, EnvironmentID: w.prod, Hour: hour.Add(-48 * time.Hour), Requests: 7, Bytes: 70, Status2xx: 7, VisitorHLL: visitor},
		{ServiceID: site.ID, EnvironmentID: w.prod, Hour: hour.Add(-10 * 24 * time.Hour), Requests: 11, Bytes: 110, Status2xx: 11, VisitorHLL: visitor},
		{ServiceID: site.ID, EnvironmentID: w.prod, Hour: hour.Add(-35 * 24 * time.Hour), Requests: 900},
		{ServiceID: site.ID, EnvironmentID: w.preview, Hour: hour, Requests: 800},
		{ServiceID: w.svc, EnvironmentID: w.prod, Hour: hour, Requests: 700},
	}))
	h.s.d.EdgeTraffic = fakePendingTraffic{buckets: []core.EdgeTrafficBucket{
		{OrgID: w.orgA, ServiceID: site.ID, EnvironmentID: w.prod, Hour: hour, Requests: 4, Bytes: 40, Status2xx: 1, Status4xx: 2, Status5xx: 1,
			VisitorHLL: core.AddHLL(core.AddHLL(nil, 1<<63), 1<<62)},
		{OrgID: w.orgA, ServiceID: site.ID, EnvironmentID: w.preview, Hour: hour, Requests: 600},
		{OrgID: "org_other", ServiceID: site.ID, EnvironmentID: w.prod, Hour: hour, Requests: 500},
	}}
	path := "/orgs/" + w.orgA + "/artifacts"
	for _, tc := range []struct {
		query              string
		requests, visitors int64
	}{
		{"", 21, 3},
		{"?range=7d", 21, 3},
		{"?range=24h", 14, 2},
		{"?range=30d", 32, 4},
	} {
		var page galleryTestPage
		r := w.owner.must(200, "GET", path+tc.query, nil, &page)
		if r.header.Get("Cache-Control") != "no-store" {
			t.Error("gallery response should be private to this request")
		}
		if len(page.Items) != 1 || page.Items[0].ID != site.ID || page.Items[0].ProjectID != w.project || page.Items[0].Kind != core.ServiceKindStatic {
			t.Fatalf("%q: expected only the static service, got %+v", tc.query, page.Items)
		}
		item := page.Items[0]
		if len(item.Environments) != 1 || item.Environments[0].EnvironmentID != w.prod {
			t.Fatalf("expected only the production environment, got %+v", item.Environments)
		}
		for name, flag := range map[string]*bool{"evumi_available": page.EvumiAvailable, "tracked": item.Evumi.Tracked, "bound": item.Evumi.Bound, "collecting": item.Evumi.Collecting} {
			if flag == nil || *flag {
				t.Errorf("%q: expected explicit %s=false without a provider", tc.query, name)
			}
		}
		tr := item.Traffic
		if tr.Requests != tc.requests || tr.Bytes != 10*tc.requests || tr.Visitors != tc.visitors ||
			tr.Status2xx != tc.requests-5 || tr.Status4xx != 3 || tr.Status5xx != 2 {
			t.Errorf("%q: production traffic %+v", tc.query, tr)
		}
		// The seven UTC days of the trend stay fixed when changing the summary window.
		if !slices.Equal(tr.Sparkline, []int64{0, 0, 0, 0, 7, 0, 14}) {
			t.Errorf("%q: unexpected trend %v", tc.query, tr.Sparkline)
		}
	}
	w.owner.must(422, "GET", path+"?range=invalid", nil, nil)
}

func TestArtifactGalleryProjectVisibility(t *testing.T) {
	h, w, site := staticFixture(t)
	org := "/orgs/" + w.orgA
	path := org + "/artifacts"
	var second struct{ Project core.Project }
	w.owner.must(201, "POST", org+"/projects", map[string]string{"name": "Private"}, &second)
	var hidden core.Service
	w.owner.must(201, "POST", org+"/projects/"+second.Project.ID+"/services", map[string]any{
		"name": "Private reports", "kind": "static", "source": map[string]string{"type": "static"},
	}, &hidden)
	var all galleryTestPage
	w.owner.must(200, "GET", path, nil, &all)
	if len(all.Items) != 2 {
		t.Fatalf("owner sees %d sites, want 2", len(all.Items))
	}
	user := h.createUser("gallery-viewer@example.com", "gallery password")
	w.owner.must(201, "POST", org+"/members", map[string]string{"email": user.Email, "role": "viewer", "access_scope": "selected_projects"}, nil)
	w.owner.must(200, "PUT", org+"/projects/"+w.project+"/members/"+user.ID, map[string]string{"role": "viewer"}, nil)
	viewer := h.login(user.Email, "gallery password")
	var token struct{ Secret string }
	w.owner.must(201, "POST", org+"/machine-tokens", map[string]any{
		"name": "gallery", "project_id": w.project, "role": "viewer",
		"scopes": []string{oauth.ScopeServicesRead}, "expires_in_days": 30,
	}, &token)
	machine := h.client()
	machine.bearer = token.Secret
	for _, tc := range []struct {
		c            *client
		filter, want string
	}{
		{w.owner, "?project_id=" + second.Project.ID, hidden.ID},
		{viewer, "", site.ID},
		{viewer, "?project_id=" + w.project, site.ID},
		{machine, "", site.ID},
	} {
		var page galleryTestPage
		r := tc.c.must(200, "GET", path+tc.filter, nil, &page)
		if len(page.Items) != 1 || page.Items[0].ID != tc.want {
			t.Fatalf("filter %q: expected only %s, got %s", tc.filter, tc.want, r.body)
		}
		if tc.c != w.owner && (bytes.Contains(r.body, []byte(hidden.ID)) || bytes.Contains(r.body, []byte(second.Project.ID))) {
			t.Fatal("hidden project leaked into gallery response")
		}
	}
	viewer.must(404, "GET", path+"?project_id="+second.Project.ID, nil, nil)
	machine.must(404, "GET", path+"?project_id="+second.Project.ID, nil, nil)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other gallery"}, &other)
	w.owner.must(404, "GET", "/orgs/"+other.ID+"/artifacts?project_id="+w.project, nil, nil)
}

func TestArtifactGalleryBearerScope(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	site := newStaticSite(t, h, w)
	path := "/orgs/" + w.orgA + "/artifacts"
	ctx := t.Context()
	os := h.db.Org(w.orgA)
	h.s.d.Analytics = &fakeAnalytics{}
	owner, err := h.db.System().UserByEmail(ctx, "owner@example.com")
	must(t, err)
	provider := &core.AnalyticsProvider{
		ID: "anp_gallery", Kind: core.AnalyticsExternal, AppURL: "https://evumi.test",
		InstanceID: "inst_gallery", Name: "Evumi", ClientID: "client_gallery", Status: core.AnalyticsProviderActive,
	}
	must(t, os.UpsertAnalyticsProvider(ctx, provider))
	conn := &core.AnalyticsConnection{
		ID: "anc_gallery", ProviderID: provider.ID, GrantID: "grant_gallery",
		TeamID: "team_gallery", TeamName: "Team", Status: core.AnalyticsConnectionActive, GrantedBy: owner.ID,
	}
	must(t, os.UpsertAnalyticsConnection(ctx, conn))
	must(t, os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{
		ID: "anb_gallery", ServiceID: site.ID, EnvironmentID: w.prod,
		ConnectionID: conn.ID, SiteID: "site_gallery", SiteDomain: "gallery.example.test",
		CollectionMode: core.AnalyticsCollectionHost, CollectionState: "active",
	}))
	reader := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeServicesRead)
	var page galleryTestPage
	r := reader.must(200, "GET", path, nil, &page)
	if len(page.Items) != 1 || page.Items[0].ID != site.ID {
		t.Fatal("services:read could not list the site")
	}
	evumi := page.Items[0].Evumi
	for name, flag := range map[string]*bool{"evumi_available": page.EvumiAvailable, "tracked": evumi.Tracked, "bound": evumi.Bound, "collecting": evumi.Collecting} {
		if flag == nil || !*flag {
			t.Errorf("active Evumi binding missing %s", name)
		}
	}
	for _, internal := range []string{provider.ID, conn.ID, conn.GrantID, "site_gallery", "anb_gallery"} {
		if bytes.Contains(r.body, []byte(internal)) {
			t.Error("analytics identifiers leaked into a services:read response")
		}
	}
	deployer := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeDeploy)
	var e errorBody
	deployer.must(403, "GET", path, nil, &e)
	if e.Error.RequiredScope != oauth.ScopeServicesRead {
		t.Fatalf("required scope %q", e.Error.RequiredScope)
	}
}

func TestArtifactGalleryStaticQuota(t *testing.T) {
	_, w, site := staticFixture(t)
	org := "/orgs/" + w.orgA
	create := org + "/projects/" + w.project + "/services"
	svc := org + "/services/" + site.ID
	w.owner.must(200, "PATCH", org, map[string]int{"max_services": 2, "max_static_sites": 1, "max_static_mb": 10}, nil)
	var dep staticPublishResponse
	w.owner.must(201, "POST", svc+"/static-upload?filename=index.html", []byte("first"), &dep)
	forkBody := map[string]string{"name": "Copy", "deployment_id": dep.ID}
	createBody := map[string]any{"name": "Second", "kind": "static", "source": map[string]string{"type": "static"}}
	check := func(limit, used int) {
		t.Helper()
		var q quotaView
		w.owner.must(200, "GET", org+"/quota", nil, &q)
		if q.Limits.MaxServices != 2 || q.Usage.Services != 2 || q.Limits.MaxStaticSites != limit || q.Usage.StaticSites != used ||
			q.Limits.MaxStaticMB != 10 || q.Usage.StaticBytes <= 0 {
			t.Fatalf("unexpected quota: limits %+v usage %+v", q.Limits, q.Usage)
		}
	}
	check(1, 1)
	for path, body := range map[string]any{create: createBody, svc + "/static-fork": forkBody} {
		if r := w.owner.must(429, "POST", path, body, nil); r.errCode() != "quota_exceeded" {
			t.Fatalf("%s: %s", path, r.body)
		}
	}
	check(1, 1)
	// Raising only the static limit must let both operations through.
	w.owner.must(200, "PATCH", org, map[string]int{"max_static_sites": 3}, nil)
	w.owner.must(201, "POST", create, createBody, nil)
	w.owner.must(201, "POST", svc+"/static-fork", forkBody, nil)
	check(3, 3)
}

func TestArtifactGalleryDuringTelemetryMigration(t *testing.T) {
	h, w, site := staticFixture(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 15, 0, 0, time.UTC)
	h.s.d.Clock = func() time.Time { return now }
	ts, err := telemetry.Open(t.TempDir(), telemetry.Options{Now: h.s.d.Clock})
	must(t, err)
	defer ts.Close()
	h.s.d.Telemetry = telemetry.NewManager(telemetry.ManagerConfig{Store: ts, MainStore: h.db, Now: h.s.d.Clock})
	os := h.db.Org(w.orgA)
	org, err := os.Get(ctx)
	must(t, err)
	row := func(age int, n int64) core.EdgeTrafficBucket {
		return core.EdgeTrafficBucket{OrgID: w.orgA, ServiceID: site.ID, EnvironmentID: w.prod, Hour: now.Truncate(time.Hour).Add(-time.Duration(age) * time.Hour), Requests: n, Status2xx: n, Bytes: 12 * n, VisitorHLL: core.AddHLL(nil, 1<<63)}
	}
	must(t, os.MergeEdgeTraffic(ctx, []core.EdgeTrafficBucket{row(0, 12), row(48, 4)}))
	must(t, ts.MergeEdgeTraffic(ctx, w.orgA, org.Slug, []core.EdgeTrafficBucket{row(0, 12), row(1, 5)}))
	must(t, ts.RollupEdgeTrafficDaily(ctx, w.orgA, org.Slug, now))
	h.s.d.EdgeTraffic = fakePendingTraffic{buckets: []core.EdgeTrafficBucket{row(0, 3)}}
	base := "/orgs/" + w.orgA
	var page artifactGallery
	w.owner.must(200, "GET", base+"/artifacts", nil, &page)
	var report core.EdgeTrafficReport
	w.owner.must(200, "GET", base+"/services/"+site.ID+"/edge-traffic?range=7d", nil, &report)
	if len(page.Items) != 1 {
		t.Fatal(page)
	}
	tr := page.Items[0].Traffic
	if tr.Requests != 24 || tr.Visitors != 2 || tr.Sparkline != [7]int64{0, 0, 0, 0, 4, 0, 20} ||
		report.Summary.Requests != tr.Requests || report.Summary.Bytes != tr.Bytes || report.Summary.Visitors != tr.Visitors {
		t.Fatalf("gallery %+v vs report %+v", tr, report.Summary)
	}
}
