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
