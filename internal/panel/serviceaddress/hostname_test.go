package serviceaddress

import (
	"context"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"testing"
)

func TestHostnameUpgradeAndTenantIsolation(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org_a")
	env := &core.Environment{ID: "env_a", OrgID: "org_a", ProjectID: "project_a", Kind: core.EnvPreview, DNSCode: "abc234"}
	if err := os.CreateService(ctx, &core.Service{ID: "svc_a", ProjectID: env.ProjectID, DNSLabel: "svc-alpha-def567"}); err != nil {
		t.Fatal(err)
	}
	legacy, short := core.ServiceHostname("svc_a", env.ID), env.ServiceHostname("svc_a")
	node := &core.Node{ID: "node", Worker: true, Status: core.NodeOffline}
	if err := st.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		got, err := Hostname(ctx, os, st.System(), "svc_a", env)
		if err != nil || got != want {
			t.Fatalf("host %s want %s: %v", got, want, err)
		}
	}
	check(legacy) // even offline agents must be upgraded before publishing new endpoints
	node.ShortEnvironmentDNS = true
	if err := st.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	check(short)
	// Another tenant's legacy instance must not influence this service's endpoint.
	if err := st.Org("org_b").CreateInstance(ctx, &core.Instance{ID: "foreign", ServiceID: "svc_a", EnvironmentID: env.ID, State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
	check(short)
}

func TestServiceDNSRequiresAgentAndActiveAliasReadiness(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org_a")
	svc := &core.Service{ID: "svc_legacy", ProjectID: "project_a", DNSLabel: "svc-alpha-abc234"}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	env := &core.Environment{ID: "env_a", OrgID: "org_a", ProjectID: svc.ProjectID, Kind: core.EnvProduction, DNSCode: "def567"}
	node := &core.Node{ID: "node", ShortEnvironmentDNS: true}
	if err := st.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		got, err := Hostname(ctx, os, st.System(), svc.ID, env)
		if err != nil || got != want {
			t.Fatalf("got %q, want %q: %v", got, want, err)
		}
	}
	short := env.ServiceHostname(svc.ID)
	check(short)
	in := &core.Instance{ID: "instance", ServiceID: svc.ID, EnvironmentID: env.ID, State: core.InstanceHealthy, DNSCode: env.DNSCode}
	if err := os.CreateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	node.ShortServiceDNS = true
	if err := st.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	check(short)
	in.ServiceDNSLabel = svc.DNSLabel
	if err := os.UpdateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	check(svc.ServiceHostname(*env))
	node.ShortServiceDNS = false
	if err := st.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	check(short)
	env.ProjectID = "other_project"
	if _, err := Hostname(ctx, os, st.System(), svc.ID, env); err != core.ErrNotFound {
		t.Fatalf("cross-project lookup: %v", err)
	}
	if _, err := Hostname(ctx, st.Org("other_org"), st.System(), svc.ID, env); err == nil {
		t.Fatal("cross-org lookup succeeded")
	}
}
