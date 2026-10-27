package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
			want := "s3.acme.preview.example.com"
			if base == "" {
				want = "s3-acme.203.0.113.7.sslip.io"
			}
			if host != want {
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

func TestStorageShortDomainCollisionAndLegacyAlias(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	org := &core.Org{ID: "org", Slug: "acme"}
	if err := st.System().CreateOrg(ctx, org, "user", &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	os := st.Org(org.ID)
	var hosts []string
	for _, id := range []string{"shop", "docs"} {
		project := &core.Project{ID: id, Slug: id}
		env, err := os.CreateProject(ctx, project)
		if err != nil {
			t.Fatal(err)
		}
		svc := &core.Service{ID: "svc_" + id, ProjectID: id, Slug: id, Port: 9000}
		if err := os.CreateService(ctx, svc); err != nil {
			t.Fatal(err)
		}
		legacy := "s3-" + id + "-production.acme.example.com"
		if err := os.CreateDomain(ctx, &core.Domain{ID: "old_" + id, ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: legacy, StorageEndpoint: true}); err != nil {
			t.Fatal(err)
		}
		host, err := ensureStorageDomain(ctx, st, org.ID, svc, env, "example.com", "", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		hosts = append(hosts, host)
		again, err := ensureStorageDomain(ctx, st, org.ID, svc, env, "example.com", "", nil, nil)
		if err != nil || again != host {
			t.Fatalf("unstable endpoint: %s %s %v", host, again, err)
		}
		domains, err := os.Domains(ctx, svc.ID, env.ID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, domain := range domains {
			found = found || domain.Hostname == legacy
			if domain.ServiceID != svc.ID || domain.EnvironmentID != env.ID {
				t.Fatal("endpoint crossed a project/source boundary")
			}
		}
		if !found {
			t.Fatal("legacy endpoint removed")
		}
	}
	if hosts[0] != "s3.acme.example.com" || hosts[1] != "s3-docs-production.acme.example.com" {
		t.Fatalf("short name collision routed projects together: %v", hosts)
	}
}

func TestStorageDomainUsesStableFallbackWhenShortAndLegacyAreTaken(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	mustCreate := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mustCreate(st.System().CreateOrg(ctx, &core.Org{ID: "org", Slug: "acme"}, "user", &core.OrgKey{}))
	os := st.Org("org")
	env, err := os.CreateProject(ctx, &core.Project{ID: "project", Slug: "shop"})
	mustCreate(err)
	svc := &core.Service{ID: "s3", ProjectID: "project", Slug: "storage", Port: 9000}
	mustCreate(os.CreateService(ctx, svc))
	for i, host := range []string{"s3.acme.example.com", "s3-shop-production.acme.example.com"} {
		mustCreate(os.CreateDomain(ctx, &core.Domain{ID: []string{"taken_short", "taken_long"}[i], ServiceID: "other-service", EnvironmentID: "other-env", Hostname: host, StorageEndpoint: true}))
	}
	host, err := ensureStorageDomain(ctx, st, "org", svc, env, "example.com", "", nil, nil)
	mustCreate(err)
	hash := sha256.Sum256([]byte("project/" + env.ID))
	want := "s3-shop-production-" + hex.EncodeToString(hash[:5]) + ".acme.example.com"
	if host != want {
		t.Fatalf("unstable collision fallback: got %s want %s", host, want)
	}
	again, err := ensureStorageDomain(ctx, st, "org", svc, env, "example.com", "", nil, nil)
	mustCreate(err)
	if again != host {
		t.Fatalf("retry allocated another endpoint: %s -> %s", host, again)
	}
}
