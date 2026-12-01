package otel

import (
	"context"
	"maps"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
)

type stubEdgeSource struct {
	out *routing.EdgeInput
}

func (s stubEdgeSource) EdgeInput(context.Context, []core.Domain) (*routing.EdgeInput, error) {
	cp := *s.out
	cp.Hosts = maps.Clone(s.out.Hosts)
	return &cp, nil
}

func TestEdgeInputBrowserRUM(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	st, orgID, prodID, svcID := fx.st, fx.orgA, fx.envA, fx.svcA.ID

	dm := &core.Domain{
		ID:            "dom_rum1",
		OrgID:         orgID,
		ServiceID:     svcID,
		EnvironmentID: prodID,
		Hostname:      "app.example.com",
	}
	baseEdge := stubEdgeSource{
		out: &routing.EdgeInput{
			Hosts: map[string]routing.EdgeHost{
				dm.ID: {},
			},
		},
	}
	mgr := New(Config{
		Store: st,
		Edge:  baseEdge,
	})

	// 1. Plugin off -> no RUM profile attached.
	out, err := mgr.EdgeInput(ctx, []core.Domain{*dm})
	if err != nil {
		t.Fatal(err)
	}
	if out.Hosts[dm.ID].OTelRUM != nil {
		t.Fatalf("expected nil OTelRUM while plugin disabled")
	}

	// 2. Enable plugin and service browser_rum with explicit extra origin (capability already enabled in fixture).
	if err := mgr.PutSettings(ctx, core.OTelPlatform{Enabled: true, CPU: 1, MemoryMB: 128, RetentionDays: 90, MaxStorageMBPerOrg: 100}); err != nil {
		t.Fatal(err)
	}
	svc, err := st.Org(orgID).Service(ctx, svcID)
	if err != nil {
		t.Fatal(err)
	}
	svc.OTel = &core.ServiceOTel{
		Mode:                  core.OTelModeOn,
		ServiceName:           "storefront",
		BrowserRUM:            true,
		BrowserAllowedOrigins: []string{"https://docs.example.com"},
	}
	if err := st.Org(orgID).UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}

	out, err = mgr.EdgeInput(ctx, []core.Domain{*dm})
	if err != nil {
		t.Fatal(err)
	}
	rp := out.Hosts[dm.ID].OTelRUM
	if rp == nil {
		t.Fatal("expected OTelRUM profile attached")
	}
	if rp.OrgID != orgID || rp.ServiceID != svcID || rp.ServiceName != "storefront" || rp.EnvironmentKind != string(core.EnvProduction) {
		t.Fatalf("unexpected identity: %+v", rp)
	}
	if len(rp.AllowedOrigins) != 2 || rp.AllowedOrigins[0] != "https://app.example.com" || rp.AllowedOrigins[1] != "https://docs.example.com" {
		t.Fatalf("unexpected allowed origins: %+v", rp.AllowedOrigins)
	}

	// 3. mode="on" works for Browser RUM even WITHOUT project otel capability!
	if err := st.Org(orgID).SetProjectCapability(ctx, fx.prjA, core.CapabilityOTel, false, "usr_a", fx.now); err != nil {
		t.Fatal(err)
	}
	out, err = mgr.EdgeInput(ctx, []core.Domain{*dm})
	if err != nil {
		t.Fatal(err)
	}
	if out.Hosts[dm.ID].OTelRUM == nil {
		t.Fatal("expected OTelRUM attached for mode=on even without project otel capability")
	}

	// mode="auto" without project capability does NOT attach RUM.
	svc.OTel.Mode = core.OTelModeAuto
	if err := st.Org(orgID).UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	out, err = mgr.EdgeInput(ctx, []core.Domain{*dm})
	if err != nil {
		t.Fatal(err)
	}
	if out.Hosts[dm.ID].OTelRUM != nil {
		t.Fatalf("expected nil OTelRUM for mode=auto without capability, got %+v", out.Hosts[dm.ID].OTelRUM)
	}

	// 4. berth.json fallback from live deployment applies when svc.OTel is nil.
	svc.OTel = nil
	if err := st.Org(orgID).UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	dep := &core.Deployment{
		ID: "dep_rum_live", OrgID: orgID, ProjectID: fx.prjA, ServiceID: svcID, EnvironmentID: prodID,
		Status: core.DeployLive, CreatedAt: fx.now,
	}
	if err := st.Org(orgID).CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	if err := st.Org(orgID).SetDeploymentJobConfig(ctx, dep.ID, []byte(`{"otel":{"mode":"on","service_name":"repo-rum","browser_rum":true,"browser_allowed_origins":["https://cdn.example.com"]}}`)); err != nil {
		t.Fatal(err)
	}
	out, err = mgr.EdgeInput(ctx, []core.Domain{*dm})
	if err != nil {
		t.Fatal(err)
	}
	rp = out.Hosts[dm.ID].OTelRUM
	if rp == nil || rp.ServiceName != "repo-rum" || rp.EnvironmentKind != string(core.EnvProduction) {
		t.Fatalf("berth.json RUM fallback failed: %+v", rp)
	}
	if len(rp.AllowedOrigins) != 2 || rp.AllowedOrigins[1] != "https://cdn.example.com" {
		t.Fatalf("berth.json RUM origins = %+v", rp.AllowedOrigins)
	}
}

func TestEdgeInputEdgeTracingWithoutBrowserRUM(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	st, orgID, prodID, svcID := fx.st, fx.orgA, fx.envA, fx.svcA.ID

	dm := &core.Domain{
		ID:            "dom_edge1",
		OrgID:         orgID,
		ServiceID:     svcID,
		EnvironmentID: prodID,
		Hostname:      "api.example.com",
	}
	baseEdge := stubEdgeSource{
		out: &routing.EdgeInput{
			Hosts: map[string]routing.EdgeHost{dm.ID: {}},
		},
	}
	mgr := New(Config{Store: st, Edge: baseEdge})
	if err := mgr.PutSettings(ctx, core.OTelPlatform{Enabled: true, CPU: 1, MemoryMB: 128, RetentionDays: 90, MaxStorageMBPerOrg: 100}); err != nil {
		t.Fatal(err)
	}
	svc, err := st.Org(orgID).Service(ctx, svcID)
	if err != nil {
		t.Fatal(err)
	}
	svc.OTel = &core.ServiceOTel{
		Mode:        core.OTelModeOn,
		ServiceName: "frontend-api",
		EdgeTracing: true,
		BrowserRUM:  false,
	}
	if err := st.Org(orgID).UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}

	out, err := mgr.EdgeInput(ctx, []core.Domain{*dm})
	if err != nil {
		t.Fatal(err)
	}
	rp := out.Hosts[dm.ID].OTelRUM
	if rp == nil {
		t.Fatal("expected OTelRUM profile attached for edge_tracing=true even when browser_rum=false")
	}
	if !rp.EdgeTracing || rp.BrowserRUM || len(rp.AllowedOrigins) != 0 {
		t.Fatalf("unexpected profile flags/origins: %+v", rp)
	}
}
