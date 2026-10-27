package main

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func TestStorageDomainUsesS3PrefixAndPreservesAttachedDomain(t *testing.T) {
	for _, base := range []string{"preview.example.com", ""} {
		t.Run(base, func(t *testing.T) {
			st := memstore.New()
			ctx := context.Background()
			org := &core.Org{ID: "org_a", Slug: "acme"}
			if err := st.System().CreateOrg(ctx, org, "usr_a", &core.OrgKey{}); err != nil {
				t.Fatal(err)
			}
			os := st.Org(org.ID)
			p := &core.Project{ID: "prj_a", Slug: "shop"}
			env, err := os.CreateProject(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			svc := &core.Service{ID: "svc_a", ProjectID: p.ID, Slug: "existing", Public: true, Port: 9000}
			if err := os.CreateService(ctx, svc); err != nil {
				t.Fatal(err)
			}
			if err := os.CreateDomain(ctx, &core.Domain{ID: "dom_existing", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "existing.example.com", Generated: true}); err != nil {
				t.Fatal(err)
			}
			host, err := ensureStorageDomain(ctx, st, org.ID, svc, env, base, "203.0.113.7", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(host, "s3-shop-production") {
				t.Fatalf("no s3 prefix: %s", host)
			}
			if base == "" && !strings.HasSuffix(host, ".203.0.113.7.sslip.io") {
				t.Fatal(host)
			}
			again, err := ensureStorageDomain(ctx, st, org.ID, svc, env, base, "203.0.113.7", nil, nil)
			if err != nil || again != host {
				t.Fatalf("unstable endpoint: %s %v", again, err)
			}
			ds, err := os.Domains(ctx, svc.ID, env.ID)
			if err != nil || len(ds) != 2 {
				t.Fatalf("existing domain changed: %+v %v", ds, err)
			}
		})
	}
}
