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
