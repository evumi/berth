package sqlite

import (
	"context"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"testing"
)

func TestProjectHTTPSCAS(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	os := db.Org(a.org.ID)
	c, err := os.ProjectHTTPS(ctx, a.project.ID)
	must(t, err)
	stale := *c
	c.Providers = []store.DNSProvider{{ID: "provider", Cipher: []byte("sealed"), Nonce: []byte("nonce")}}
	must(t, os.PutProjectHTTPS(ctx, c))
	if err = os.PutProjectHTTPS(ctx, &stale); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	got, err := os.ProjectHTTPS(ctx, a.project.ID)
	must(t, err)
	if got.Version != 1 || string(got.Providers[0].Cipher) != "sealed" {
		t.Fatal("lost provider")
	}
	got.Requests = []store.CertificateRequest{{ID: "request", Name: "*.example.com", Status: "pending"}}
	must(t, os.PutProjectHTTPS(ctx, got))
	after, err := os.ProjectHTTPS(ctx, a.project.ID)
	must(t, err)
	if len(after.Providers) != 1 || len(after.Requests) != 1 {
		t.Fatal("lost config")
	}
}

func TestOrgHTTPSCAS(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	os := db.Org(a.org.ID)
	c, err := os.OrgHTTPS(ctx)
	must(t, err)
	stale := *c
	c.Providers = []store.DNSProvider{{ID: "org-provider", Cipher: []byte("sealed"), Nonce: []byte("nonce")}}
	must(t, os.PutOrgHTTPS(ctx, c))
	if err = os.PutOrgHTTPS(ctx, &stale); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	got, err := os.OrgHTTPS(ctx)
	must(t, err)
	if got.Version != 1 || string(got.Providers[0].Cipher) != "sealed" {
		t.Fatal("lost provider")
	}
	got.Requests = []store.CertificateRequest{{ID: "request", Name: "*.example.com", Status: "pending", ProjectID: a.project.ID}}
	must(t, os.PutOrgHTTPS(ctx, got))
	after, err := os.OrgHTTPS(ctx)
	must(t, err)
	if len(after.Providers) != 1 || len(after.Requests) != 1 {
		t.Fatal("lost config")
	}
}

func TestOrgHTTPSIdempotent(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	os := db.Org(a.org.ID)

	// Write org HTTPS config
	c := &store.HTTPSConfig{
		OrgID:     a.org.ID,
		Version:   0,
		Providers: []store.DNSProvider{{ID: "p1", Cipher: []byte("c1")}},
		Requests:  []store.CertificateRequest{{ID: "r1", Name: "*.example.com"}},
	}
	must(t, os.PutOrgHTTPS(ctx, c))

	// Write again with same version should conflict
	c2 := &store.HTTPSConfig{
		OrgID:     a.org.ID,
		Version:   0,
		Providers: []store.DNSProvider{{ID: "p2", Cipher: []byte("c2")}},
	}
	if err := os.PutOrgHTTPS(ctx, c2); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}

	// Read back and verify
	got, err := os.OrgHTTPS(ctx)
	must(t, err)
	if got.Version != 1 || len(got.Providers) != 1 || string(got.Providers[0].Cipher) != "c1" {
		t.Fatal("config not persisted correctly")
	}
}

func TestPlatformHTTPSCASAndIsolation(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	graph := buildGraph(t, db, "tenant", 1)
	c, err := db.System().PlatformHTTPS(ctx)
	must(t, err)
	stale := *c
	c.DefaultProviderID = "platform-dns"
	c.Providers = []store.DNSProvider{{ID: "platform-dns", Cipher: []byte("sealed")}}
	must(t, db.System().PutPlatformHTTPS(ctx, c))
	if err = db.System().PutPlatformHTTPS(ctx, &stale); !errors.Is(err, core.ErrConflict) {
		t.Fatal(err)
	}
	got, err := db.System().PlatformHTTPS(ctx)
	must(t, err)
	if got.DefaultProviderID != "platform-dns" || got.Version != 1 {
		t.Fatal(got)
	}
	got.ProjectID = graph.project.ID
	if err = db.System().PutPlatformHTTPS(ctx, got); !errors.Is(err, core.ErrInvalid) {
		t.Fatal("project state accepted in platform store")
	}
	project, err := db.Org(graph.org.ID).ProjectHTTPS(ctx, graph.project.ID)
	must(t, err)
	if len(project.Providers) != 0 {
		t.Fatal("platform providers leaked")
	}
}

// The 0051 backfill folds every project's HTTPS configuration into its org: providers keep
// their ids and remember the project whose AAD still seals their credentials, requests
// remember the project they were made from, and running it again changes nothing.
func TestBackfillOrgHTTPSMergesProjects(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "tenant", 1)
	os := db.Org(g.org.ID)
	second := &core.Project{Slug: "api", Name: "API"}
	if _, err := os.CreateProject(ctx, second); err != nil {
		t.Fatal(err)
	}
	for _, pr := range []struct{ project, provider, request string }{
		{g.project.ID, "dns_a", "crt_a"},
		{second.ID, "dns_b", "crt_b"},
	} {
		c, err := os.ProjectHTTPS(ctx, pr.project)
		must(t, err)
		c.Providers = []store.DNSProvider{{ID: pr.provider, Name: pr.provider, Kind: "cloudflare", Cipher: []byte("sealed-" + pr.provider)}}
		c.Requests = []store.CertificateRequest{{ID: pr.request, ProviderID: pr.provider, Name: "*." + pr.provider + ".example.com", Status: "pending"}}
		must(t, os.PutProjectHTTPS(ctx, c))
	}
	if _, err := db.q.ExecContext(ctx, `DELETE FROM org_https WHERE org_id = ?`, g.org.ID); err != nil {
		t.Fatal(err)
	}
	must(t, db.backfillOrgHTTPS(ctx))
	got, err := os.OrgHTTPS(ctx)
	must(t, err)
	if len(got.Providers) != 2 || len(got.Requests) != 2 {
		t.Fatalf("merged %d providers, %d requests", len(got.Providers), len(got.Requests))
	}
	legacy := map[string]string{}
	for _, p := range got.Providers {
		legacy[p.ID] = p.LegacyProjectID
		if string(p.Cipher) != "sealed-"+p.ID {
			t.Fatalf("provider %s cipher changed", p.ID)
		}
	}
	if legacy["dns_a"] != g.project.ID || legacy["dns_b"] != second.ID {
		t.Fatalf("legacy project ids %v", legacy)
	}
	projects := map[string]string{}
	for _, r := range got.Requests {
		projects[r.ID] = r.ProjectID
	}
	if projects["crt_a"] != g.project.ID || projects["crt_b"] != second.ID {
		t.Fatalf("request project ids %v", projects)
	}
	must(t, db.backfillOrgHTTPS(ctx))
	again, err := os.OrgHTTPS(ctx)
	must(t, err)
	if again.Version != got.Version || len(again.Providers) != 2 {
		t.Fatal("backfill is not idempotent")
	}
}
