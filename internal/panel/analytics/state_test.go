package analytics

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func stateReq() StateRequest {
	return StateRequest{OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", DataDomain: "example.com", Manage: true}
}

// connectAndFinish runs the whole authorization for dataDomain, so the service has a connection.
func (e *testEnv) connectAndFinish(t *testing.T, dataDomain string) {
	t.Helper()
	state := e.connectFor(t, dataDomain)
	if _, err := e.svc.Callback(context.Background(), CallbackRequest{UserID: "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL}); err != nil {
		t.Fatalf("callback: %v", err)
	}
}

func (e *testEnv) mustState(t *testing.T, req StateRequest) *HostState {
	t.Helper()
	st, err := e.svc.State(context.Background(), req)
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	return st
}

func TestStateNeedsConnectionWithOnlyProvider(t *testing.T) {
	e := newTestEnv(t)
	st := e.mustState(t, stateReq())
	if st.Contract != 1 || st.Status != statusNeedsConnection || st.Connection != nil || st.Binding != nil {
		t.Fatalf("state = %+v", st)
	}
	if len(st.Providers) != 1 || !st.Providers[0].Recommended || st.Providers[0].Reason != "only_one" || !st.Providers[0].Trusted {
		t.Fatalf("providers = %+v", st.Providers)
	}
	if st.DataDomain == nil || *st.DataDomain != "example.com" {
		t.Fatalf("dataDomain = %v", st.DataDomain)
	}
	if !st.Capabilities.CustomProvider || !st.Capabilities.Manage || !st.Capabilities.Discover || !st.Capabilities.EnableCollection {
		t.Fatalf("capabilities = %+v", st.Capabilities)
	}
	if st.Discovery.Status != discoveryUnknown || st.Collection != nil || st.Problem != nil {
		t.Fatalf("discovery/collection/problem = %+v %v %v", st.Discovery, st.Collection, st.Problem)
	}
}

func TestStateManageFollowsCaller(t *testing.T) {
	e := newTestEnv(t)
	req := stateReq()
	req.Manage = false
	if st := e.mustState(t, req); st.Capabilities.Manage || st.Capabilities.Discover || st.Capabilities.EnableCollection {
		t.Fatalf("viewer got manage capabilities: %+v", st.Capabilities)
	}
}

func TestStateReadyAfterConnect(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	st := e.mustState(t, stateReq())
	if st.Status != statusReady || st.Problem != nil {
		t.Fatalf("state = %+v", st)
	}
	if st.Binding == nil || st.Binding.Site.ID != "site_1" || st.Binding.Site.Domain != "example.com" || st.Binding.Site.Timezone != "UTC" {
		t.Fatalf("binding = %+v", st.Binding)
	}
	if st.Connection == nil || st.Connection.Status != core.AnalyticsConnectionActive || st.Connection.Team.Name != "Acme" || !slices.Contains(st.Connection.Scopes, "reports:read") {
		t.Fatalf("connection = %+v", st.Connection)
	}
	if len(st.Sites) != 0 {
		t.Fatalf("sites listed while ready: %+v", st.Sites)
	}
}

func TestStateNeedsSiteOffersMatches(t *testing.T) {
	e := newTestEnv(t)
	e.evu.sites = []grantSite{
		{ID: "site_1", Domain: "example.com", Timezone: "UTC"},
		{ID: "site_2", Domain: "blog.test", Timezone: "Europe/Berlin"},
	}
	state := e.connectFor(t, "shop.example.com")
	redirect, err := e.svc.Callback(context.Background(), CallbackRequest{UserID: "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if redirect != testReturnTo+"?evumi_connect=needs_site" {
		t.Fatalf("redirect = %q", redirect)
	}
	st := e.mustState(t, StateRequest{OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", DataDomain: "shop.example.com", Manage: true})
	if st.Status != statusNeedsSite || st.Binding != nil || st.Connection == nil {
		t.Fatalf("state = %+v", st)
	}
	if len(st.Sites) != 2 || st.Sites[0].Match == nil || *st.Sites[0].Match != "parent" || st.Sites[1].Match != nil {
		t.Fatalf("sites = %+v", st.Sites)
	}
}

func TestStateReauthRequired(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	for _, c := range e.org.conns {
		c.Status = core.AnalyticsConnectionReauth
		c.ProblemCode = problemInvalidGrant
	}
	st := e.mustState(t, stateReq())
	if st.Status != statusReauth || st.Problem == nil || st.Problem.Code != problemCodeReauth {
		t.Fatalf("state = %+v problem = %+v", st.Status, st.Problem)
	}
}

func TestStateProviderUnavailable(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	e.org.providers["anp_1"].Status = core.AnalyticsProviderUnreachable
	st := e.mustState(t, stateReq())
	if st.Status != statusProviderDown || st.Problem == nil || st.Problem.Code != problemCodeProvider || len(st.Providers) != 1 {
		t.Fatalf("state = %+v", st)
	}
}

func TestStateDeregisteredProviderIsNotOffered(t *testing.T) {
	e := newTestEnv(t)
	e.org.providers["anp_1"].Status = core.AnalyticsProviderDeregistered
	if st := e.mustState(t, stateReq()); len(st.Providers) != 0 {
		t.Fatalf("providers = %+v", st.Providers)
	}
}

func TestStateOrdersProviders(t *testing.T) {
	e := newTestEnv(t)
	e.org.providers["anp_2"] = &core.AnalyticsProvider{
		ID: "anp_2", OrgID: "org_1", Kind: core.AnalyticsManaged, Status: core.AnalyticsProviderActive,
		Name: "Managed Evumi", AppURL: "https://managed.example",
	}
	st := e.mustState(t, stateReq())
	if len(st.Providers) != 2 || st.Providers[0].ID != "anp_2" || st.Providers[0].Reason != "managed_in_org" || !st.Providers[0].Recommended {
		t.Fatalf("providers = %+v", st.Providers)
	}
	if st.Providers[1].Recommended || st.Providers[1].Reason != "" {
		t.Fatalf("second provider marked: %+v", st.Providers[1])
	}

	e.connectAndFinish(t, "example.com")
	st = e.mustState(t, stateReq())
	if st.Providers[0].ID != "anp_1" || st.Providers[0].Reason != "existing_binding" || !st.Providers[0].Recommended {
		t.Fatalf("providers after connect = %+v", st.Providers)
	}
}

func TestStateUnknownServiceIsNotFound(t *testing.T) {
	e := newTestEnv(t)
	req := stateReq()
	req.ServiceID = "svc_other"
	if _, err := e.svc.State(context.Background(), req); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}
