package analytics

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func bindReq(siteID string) BindRequest {
	return BindRequest{OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1", SiteID: siteID}
}

func TestBindRefusesServiceWithoutDomain(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	if err := e.svc.Bind(context.Background(), bindReq("site_1")); !errors.Is(err, ErrSiteDomain) {
		t.Fatalf("err = %v, want ErrSiteDomain", err)
	}
}

func TestBindSitesForTheServiceDomain(t *testing.T) {
	e := newTestEnv(t)
	e.evu.sites = []grantSite{
		{ID: "site_1", Domain: "example.com", Timezone: "UTC"},
		{ID: "site_2", Domain: "blog.test", Timezone: "Europe/Berlin"},
	}
	e.connectAndFinish(t, "example.com")
	req := bindReq("site_1")
	req.DataDomain = "example.com"
	if err := e.svc.Bind(context.Background(), req); err != nil {
		t.Fatalf("bind: %v", err)
	}
	b := e.org.bindings["svc_1|env_1"]
	if b == nil || b.SiteID != "site_1" || b.SiteDomain != "example.com" || b.ConnectionID == "" {
		t.Fatalf("binding = %+v", b)
	}
	if last := e.org.audits[len(e.org.audits)-1]; last.Action != "analytics.bind" {
		t.Fatalf("audit = %+v", e.org.audits)
	}
}

// The store keys bindings by ID; an empty ID would collide with the next new binding.
func TestNewBindingsGetIDs(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	if b := e.org.bindings["svc_1|env_1"]; b == nil || !strings.HasPrefix(b.ID, "anb_") {
		t.Fatalf("callback binding = %+v", b)
	}
	if err := e.svc.Untrack(context.Background(), "org_1", "usr_1", "svc_1", "env_1", nil); err != nil {
		t.Fatalf("untrack: %v", err)
	}
	if err := e.svc.Track(context.Background(), "org_1", "usr_1", "svc_1", "env_1"); err != nil {
		t.Fatalf("track: %v", err)
	}
	if b := e.org.bindings["svc_1|env_1"]; b == nil || !strings.HasPrefix(b.ID, "anb_") {
		t.Fatalf("retracked binding = %+v", b)
	}
}

func TestCallbackCreatesDomainSiteOnlyWithWritePermission(t *testing.T) {
	for _, writable := range []bool{false, true} {
		t.Run(fmt.Sprint(writable), func(t *testing.T) {
			e := newTestEnv(t)
			e.evu.sites = []grantSite{}
			if writable {
				e.evu.grantScopes = []string{"reports:read", "sites:write", "offline_access"}
			}
			e.connectAndFinish(t, "new.example")
			b := e.org.bindings["svc_1|env_1"]
			if writable {
				if e.evu.siteCreates != 1 || b == nil || b.SiteID != "site_berth" || b.SiteDomain != "new.example" {
					t.Fatalf("creates = %d, binding = %+v", e.evu.siteCreates, b)
				}
			} else if e.evu.siteCreates != 0 || b == nil || b.SiteID != "" || b.ConnectionID == "" {
				t.Fatalf("unexpected creation or binding: %d, %+v", e.evu.siteCreates, b)
			}
		})
	}
}

func TestBindRefusesSiteOutsideGrant(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	if err := e.svc.Bind(context.Background(), bindReq("site_9")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if b := e.org.bindings["svc_1|env_1"]; b == nil || b.SiteID != "site_1" {
		t.Fatalf("binding changed: %+v", b)
	}
}

func TestBindWithoutConnectionIsNotBound(t *testing.T) {
	e := newTestEnv(t)
	if err := e.svc.Bind(context.Background(), bindReq("site_1")); !errors.Is(err, ErrNotBound) {
		t.Fatalf("err = %v, want ErrNotBound", err)
	}
}

func TestBindRequiresProduction(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	e.org.env.Kind = core.EnvPreview
	if err := e.svc.Bind(context.Background(), bindReq("site_1")); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

func TestUnbindKeepsConnection(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	if err := e.svc.Unbind(context.Background(), "org_1", "usr_1", "svc_1", "env_1", nil); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	if b := e.org.bindings["svc_1|env_1"]; b == nil || b.SiteID != "" || b.ConnectionID != "" {
		t.Fatalf("binding not cleared: %+v", b)
	}
	if len(e.org.conns) != 1 {
		t.Fatalf("connections = %d, want 1", len(e.org.conns))
	}
	if err := e.svc.Unbind(context.Background(), "org_1", "usr_1", "svc_1", "env_1", nil); err != nil {
		t.Fatalf("second unbind: %v", err)
	}
	unbinds := 0
	for _, a := range e.org.audits {
		if a.Action == "analytics.unbind" {
			unbinds++
		}
	}
	if unbinds != 1 {
		t.Fatalf("unbind audits = %d, want 1", unbinds)
	}
}

func TestUnbindUnknownServiceIsNotFound(t *testing.T) {
	e := newTestEnv(t)
	if err := e.svc.Unbind(context.Background(), "org_1", "usr_1", "svc_other", "env_1", nil); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestBindRefusesSiteOfAnotherDomain(t *testing.T) {
	e := newTestEnv(t)
	e.evu.sites = []grantSite{
		{ID: "site_1", Domain: "example.com", Timezone: "UTC"},
		{ID: "site_2", Domain: "blog.test", Timezone: "UTC"},
	}
	e.connectAndFinish(t, "example.com")
	req := bindReq("site_2")
	req.DataDomain = "example.com"
	if err := e.svc.Bind(context.Background(), req); !errors.Is(err, ErrSiteDomain) {
		t.Fatalf("err = %v, want ErrSiteDomain", err)
	}
	req = bindReq("site_1")
	req.DataDomain = "EXAMPLE.com"
	if err := e.svc.Bind(context.Background(), req); err != nil {
		t.Fatalf("bind matching site: %v", err)
	}
}

func TestPickSiteMatchesTheDomainOnly(t *testing.T) {
	only := []grantSite{{ID: "site_2", Domain: "blog.test"}}
	tests := []struct {
		name   string
		sites  []grantSite
		domain string
		want   string
	}{
		{"matching domain", []grantSite{{ID: "site_2", Domain: "blog.test"}, {ID: "site_1", Domain: "example.com"}}, "Example.com", "site_1"},
		{"only site of another domain", only, "example.com", ""},
		{"only site without a domain", only, "", "site_2"},
		{"several sites without a domain", []grantSite{{ID: "a"}, {ID: "b"}}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := pickSite(tt.sites, tt.domain)
			if ok != (tt.want != "") || got.ID != tt.want {
				t.Fatalf("pickSite = %+v, %v; want %q", got, ok, tt.want)
			}
		})
	}
}

func TestPickSiteAuthorisedDomainMatching(t *testing.T) {
	sites := []grantSite{{ID: "one", Domain: "example.com", Aliases: []string{"alias.test"}}, {ID: "two", Domain: "other.test"}}
	for _, tt := range []struct{ domain, want string }{{"EXAMPLE.COM", "one"}, {"www.example.com", "one"}, {"alias.test", "one"}, {"sub.example.com", ""}, {"unrelated.test", ""}} {
		got, _ := pickSite(sites, tt.domain)
		if got.ID != tt.want {
			t.Errorf("%s: got %q, want %q", tt.domain, got.ID, tt.want)
		}
	}
	sites = append(sites, grantSite{ID: "three", Domain: "third.test", Aliases: []string{"alias.test"}})
	if _, ok := pickSite(sites, "alias.test"); ok {
		t.Fatal("ambiguous alias matched")
	}
}

func TestDefaultScopesIncludeSiteCreation(t *testing.T) {
	scopes, err := requestedScopes(nil)
	if err != nil || !hasScope(strings.Join(scopes, " "), scopeSites) {
		t.Fatalf("scopes %v, err %v", scopes, err)
	}
}
