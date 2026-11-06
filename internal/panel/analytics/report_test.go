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
