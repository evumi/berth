package gate

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// The analytics profile is set only on production domains of a service bound in host mode to
// an active connection of an active provider.
func TestEdgeInputAnalyticsProfile(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	os := w.db.Org(w.alpha.ID)
	p := &core.AnalyticsProvider{ID: "anp_1", OrgID: w.alpha.ID, Kind: core.AnalyticsManaged, AppURL: "https://evumi.example/", InstanceID: "inst_1",
		Name: "Evumi", ClientID: "client_1", Status: core.AnalyticsProviderActive}
	must(t, os.UpsertAnalyticsProvider(ctx, p))
	c := &core.AnalyticsConnection{ID: "anc_1", OrgID: w.alpha.ID, ProviderID: p.ID, GrantID: "grant_1", TeamID: "team_1", TeamName: "Team",
		Status: core.AnalyticsConnectionActive, GrantedBy: w.ann.ID}
	must(t, os.UpsertAnalyticsConnection(ctx, c))
	prodDomain := core.Domain{ID: "dom_prod", OrgID: w.alpha.ID, ServiceID: w.svc.ID, EnvironmentID: w.prod.ID, Hostname: w.prodHost}
	prDomain := core.Domain{ID: "dom_pr", OrgID: w.alpha.ID, ServiceID: w.svc.ID, EnvironmentID: w.pr1.ID, Hostname: w.prHost}
	bind := func(envID, mode string) {
		must(t, os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "anb_" + envID, OrgID: w.alpha.ID, ServiceID: w.svc.ID, EnvironmentID: envID,
			ConnectionID: c.ID, SiteID: "site_1", SiteDomain: "web.alpha.example.com", CollectionMode: mode,
			CollectionState: "active", CreatedBy: w.ann.ID, UpdatedAt: testNow}))
	}
	profile := func() *core.AnalyticsProfile {
		t.Helper()
		in, err := w.gate.EdgeInput(ctx, []core.Domain{prodDomain, prDomain})
		must(t, err)
		if in.Hosts["dom_pr"].Analytics != nil {
			t.Fatal("preview domain got an analytics profile")
		}
		return in.Hosts["dom_prod"].Analytics
	}

	bind(w.prod.ID, core.AnalyticsCollectionHost)
	got := profile()
	if got == nil {
		t.Fatal("production domain of a host-mode service has no profile")
	}
	if got.ScriptURL != "https://evumi.example/js/script.js" || got.DataAPI != "https://evumi.example/api/event" || got.DataDomain != "web.alpha.example.com" || got.Version == "" {
		t.Fatalf("profile = %+v", got)
	}

	bind(w.prod.ID, core.AnalyticsCollectionSelf)
	if profile() != nil {
		t.Fatal("self mode got a profile")
	}
	bind(w.prod.ID, core.AnalyticsCollectionOff)
	if profile() != nil {
		t.Fatal("off mode got a profile")
	}

	bind(w.prod.ID, core.AnalyticsCollectionHost)
	must(t, os.SetAnalyticsConnectionState(ctx, c.ID, core.AnalyticsConnectionReauth, "token_expired"))
	if profile() == nil {
		t.Fatal("reauth connection lost its profile; collection needs no token")
	}
	must(t, os.SetAnalyticsConnectionState(ctx, c.ID, core.AnalyticsConnectionRevoked, ""))
	if profile() != nil {
		t.Fatal("revoked connection got a profile")
	}
}
