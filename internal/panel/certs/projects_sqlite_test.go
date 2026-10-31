package certs

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/testutil/dbtemplate"
)

var checkSharedNameFixtureSchema dbtemplate.Template

func openSharedNameTestDB(t *testing.T) *sqlite.DB {
	t.Helper()
	path := checkSharedNameFixtureSchema.Clone(t, func(path string) error {
		db, err := sqlite.Open(path)
		if err != nil {
			return err
		}
		return db.Close()
	})
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// Regression for checkSharedNameOwned calling OrgStore.Domains(ctx, "", "") to try to list
// every domain the org owns. That method has no "all services" mode: it always filters
// service_id = serviceID, so passing an empty service id filters on an empty service_id and
// returns zero rows against the real sqlite backend. Every org that owns a domain through a real service would
// then be rejected as "not owned" whenever it tried to use a shared platform provider.
// memstore treats "" as a wildcard match, so the unit tests built on it never caught this.
func TestSharedProviderOwnedNameAgainstSQLite(t *testing.T) {
	ctx := context.Background()
	db := openSharedNameTestDB(t)

	owner := &core.User{Email: "owner@example.com", Name: "Owner", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, owner); err != nil {
		t.Fatal(err)
	}
	org := &core.Org{Slug: "org1", Name: "Org One"}
	if err := db.System().CreateOrg(ctx, org, owner.ID, &core.OrgKey{WrappedDEK: []byte("wrapped"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	os := db.Org(org.ID)
	project := &core.Project{Slug: "app", Name: "App"}
	env, err := os.CreateProject(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ProjectID: project.ID, Slug: "web", Name: "web", Port: 8080}
	svc.Defaults()
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "custom.example.net"}); err != nil {
		t.Fatal(err)
	}

	m := NewWithIssuer(Config{BaseDomain: "apps.example.com"}, db, fakeKeys{}, nil, &fakeIssuer{})
	platformProvider, err := m.SaveDNSProvider(ctx, "", "", "Shared", DNSCredentials{Kind: "cloudflare", Token: "platform-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetProviderShares(ctx, platformProvider, []string{org.ID}); err != nil {
		t.Fatal(err)
	}

	if err := m.RequestCertificates(ctx, org.ID, platformProvider, []string{"custom.example.net"}); err != nil {
		t.Fatalf("owned name rejected via shared provider against sqlite backend: %v", err)
	}
}
