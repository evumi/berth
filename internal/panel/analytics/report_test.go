package analytics

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestReportCardAllowlist(t *testing.T) {
	for _, card := range []string{
		"overview", "metrics", "current-visitors", "goals", "properties", "property-values",
		"breakdown/browser", "breakdown/utm_source", "breakdown/a", "breakdown/" + strings.Repeat("a", 64),
		"details/pages", "details/events",
	} {
		if !reportCardPattern.MatchString(card) {
			t.Errorf("card %q rejected", card)
		}
	}
	for _, card := range []string{
		"", "breakdown/", "breakdown/..", "breakdown/.", "breakdown/../overview", "../overview",
		"overview/", "overview/extra", "details", "details/other", "details/pages/extra", "breakdown/a/b",
		"breakdown/" + strings.Repeat("a", 65), "breakdown/Browser", "breakdown/a?x=1", "Overview", "sites",
	} {
		if reportCardPattern.MatchString(card) {
			t.Errorf("card %q accepted", card)
		}
	}
}

func TestReportUnknownCardStopsBeforeStore(t *testing.T) {
	s := New(Config{})
	_, err := s.Report(context.Background(), ReportRequest{Card: "breakdown/../overview"})
	if !errors.Is(err, ErrUnknownCard) {
		t.Fatalf("got %v, want ErrUnknownCard", err)
	}
}

// A report re-applies the binding rule to the service's current domain, from the cached grant
// sites, so a domain change since binding stops reports for the old site until it is rebound.
func TestReportRechecksBoundSiteForDataDomain(t *testing.T) {
	tests := []struct {
		name       string
		dataDomain string
		dropCache  bool
		wantErr    error
		wantState  string
	}{
		{name: "same domain", dataDomain: "example.com", wantState: statusReady},
		{name: "www of the site", dataDomain: "www.example.com", wantState: statusReady},
		{name: "no domain decided", dataDomain: "", wantErr: ErrSiteDomain, wantState: statusNeedsSite},
		{name: "domain changed", dataDomain: "shop.other.test", wantErr: ErrSiteDomain, wantState: statusNeedsSite},
		{name: "subdomain is another site", dataDomain: "blog.example.com", wantErr: ErrSiteDomain, wantState: statusNeedsSite},
		{name: "no cache, bound domain", dataDomain: "example.com", dropCache: true, wantState: statusReady},
		{name: "no cache, domain changed", dataDomain: "shop.other.test", dropCache: true, wantErr: ErrSiteDomain, wantState: statusNeedsSite},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.connectAndFinish(t, "example.com")
			if tt.dropCache {
				for _, c := range e.org.conns {
					c.SiteCacheJSON = ""
				}
			}
			_, err := e.svc.Report(context.Background(), ReportRequest{
				OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "overview", DataDomain: tt.dataDomain,
			})
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("report err = %v, want %v", err, tt.wantErr)
				}
				if len(e.evu.reportBodies) != 0 {
					t.Fatal("report reached Evumi for a mismatched site")
				}
				if _, err := e.svc.Site(context.Background(), "org_1", "usr_1", "svc_1", "env_1", tt.dataDomain); !errors.Is(err, tt.wantErr) {
					t.Fatalf("site err = %v, want %v", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("report: %v", err)
			}
			st, err := e.svc.State(context.Background(), StateRequest{OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", DataDomain: tt.dataDomain})
			if err != nil {
				t.Fatalf("state: %v", err)
			}
			if st.Status != tt.wantState {
				t.Fatalf("state = %s, want %s", st.Status, tt.wantState)
			}
			if tt.wantState == statusNeedsSite && st.Binding != nil {
				t.Fatalf("binding shown for a mismatched site: %+v", st.Binding)
			}
		})
	}
}

func TestMultiDomainBindingStateBindCollectionAndReport(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.evu.sites = []grantSite{
		{ID: "site_1", Domain: "app.example.com"},
		{ID: "site_2", Domain: "example.com"},
		{ID: "site_3", Domain: "preview.example.com"},
	}
	e.connectAndFinish(t, "app.example.com")

	allowed := []string{"preview.example.com", "app.example.com"}
	st, err := e.svc.State(ctx, StateRequest{
		OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		DataDomain: "preview.example.com", AllowedDomains: allowed, Manage: true,
	})
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	if st.Status != statusReady || st.DataDomain == nil || *st.DataDomain != "app.example.com" {
		t.Fatalf("state = %s dataDomain = %v, want ready / app.example.com", st.Status, st.DataDomain)
	}
	if len(st.AvailableDomains) != 2 || st.AvailableDomains[0] != "preview.example.com" || st.AvailableDomains[1] != "app.example.com" {
		t.Fatalf("availableDomains = %+v", st.AvailableDomains)
	}
	if _, err := e.svc.Report(ctx, ReportRequest{
		OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "overview",
		DataDomain: "preview.example.com", AllowedDomains: allowed,
	}); err != nil {
		t.Fatalf("report for secondary bound domain failed: %v", err)
	}
	if _, err := e.svc.Site(ctx, "org_1", "usr_1", "svc_1", "env_1", "preview.example.com", allowed...); err != nil {
		t.Fatalf("site for secondary bound domain failed: %v", err)
	}

	// SetCollection accepts a bound secondary domain in AllowedDomains, and rejects stale/empty domains.
	routes := &countRouter{}
	if err := e.svc.SetCollection(ctx, CollectionRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		DataDomain: "preview.example.com", AllowedDomains: allowed, Enabled: true,
	}, routes); err != nil {
		t.Fatalf("enable collection for secondary bound domain: %v", err)
	}
	if err := e.svc.SetCollection(ctx, CollectionRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		Enabled: false,
	}, routes); err != nil {
		t.Fatalf("disable collection: %v", err)
	}
	if err := e.svc.SetCollection(ctx, CollectionRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		DataDomain: "preview.example.com", AllowedDomains: []string{"preview.example.com"}, Enabled: true,
	}, routes); !errors.Is(err, ErrSiteDomain) {
		t.Fatalf("enable collection with removed domain = %v, want ErrSiteDomain", err)
	}
	if err := e.svc.SetCollection(ctx, CollectionRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		Enabled: true,
	}, routes); !errors.Is(err, ErrSiteDomain) {
		t.Fatalf("enable collection with empty domains = %v, want ErrSiteDomain", err)
	}

	// Bind accepts any site matching AllowedDomains and rejects sites outside AllowedDomains.
	if err := e.svc.Bind(ctx, BindRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		SiteID: "site_2", DataDomain: "preview.example.com", AllowedDomains: allowed,
	}); !errors.Is(err, ErrSiteDomain) {
		t.Fatalf("bind foreign domain = %v, want ErrSiteDomain", err)
	}
	if err := e.svc.Bind(ctx, BindRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		SiteID: "site_3", DataDomain: "app.example.com", AllowedDomains: allowed,
	}); err != nil {
		t.Fatalf("bind allowed site_3: %v", err)
	}
	if err := e.svc.Bind(ctx, BindRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		SiteID: "site_1", DataDomain: "preview.example.com", AllowedDomains: allowed,
	}); err != nil {
		t.Fatalf("rebind allowed site_1: %v", err)
	}

	// Removing app.example.com from the active production domains stops reports and moves to needs_site.
	remaining := []string{"preview.example.com"}
	if _, err := e.svc.Report(ctx, ReportRequest{
		OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "overview",
		DataDomain: "preview.example.com", AllowedDomains: remaining,
	}); !errors.Is(err, ErrSiteDomain) {
		t.Fatalf("report after domain removal = %v, want ErrSiteDomain", err)
	}
	st2, err := e.svc.State(ctx, StateRequest{
		OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		DataDomain: "preview.example.com", AllowedDomains: remaining, Manage: true,
	})
	if err != nil {
		t.Fatalf("state after removal: %v", err)
	}
	if st2.Status != statusNeedsSite || st2.Binding != nil {
		t.Fatalf("state after removal = %s binding=%+v", st2.Status, st2.Binding)
	}

	// Unbind resets a pending collection state so ReconcileCollections does not re-create a site.
	b, err := e.org.AnalyticsBinding(ctx, "svc_1", "env_1")
	if err != nil {
		t.Fatalf("load binding: %v", err)
	}
	b.CollectionState = collectionPending
	b.CollectionProblem = "transient"
	if err := e.org.PutAnalyticsBinding(ctx, b); err != nil {
		t.Fatalf("put pending binding: %v", err)
	}
	if err := e.svc.Unbind(ctx, "org_1", "usr_1", "svc_1", "env_1", routes); err != nil {
		t.Fatalf("unbind pending: %v", err)
	}
	after, err := e.org.AnalyticsBinding(ctx, "svc_1", "env_1")
	if err != nil {
		t.Fatalf("load binding after unbind: %v", err)
	}
	if after.CollectionState != collectionIdle || after.CollectionProblem != "" || after.ConnectionID != "" || after.SiteDomain != "" {
		t.Fatalf("binding after pending unbind = %+v", after)
	}
}
