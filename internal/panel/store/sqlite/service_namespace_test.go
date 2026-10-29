package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

func TestServiceNamespace(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	b := buildGraph(t, db, "bravo", 222)
	os := db.Org(a.org.ID)
	svc := &core.Service{ProjectID: a.project.ID, Slug: "new-app", Name: "New app", Source: core.Source{Type: core.SourceImage, Image: "nginx"}}
	svc.Defaults()
	must(t, os.CreateService(ctx, svc))
	if !strings.HasPrefix(svc.ID, "svc_alpha_") || !ids.Valid(ids.Service, svc.ID) {
		t.Fatalf("bad ID %q", svc.ID)
	}
	original := svc.ID
	svc.Name = "Renamed"
	must(t, os.UpdateService(ctx, svc))
	got, err := os.Service(ctx, original)
	must(t, err)
	if got.ID != original {
		t.Fatal("identity changed")
	}
	if _, err = db.Org(b.org.ID).Service(ctx, original); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross tenant: %v", err)
	}
	duplicate := *svc
	duplicate.Slug = "other-name"
	if err = os.CreateService(ctx, &duplicate); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate ID: %v", err)
	}
	legacy := *svc
	legacy.ID = ids.New(ids.Service)
	legacy.Slug = "legacy"
	must(t, os.CreateService(ctx, &legacy))
	_, err = os.Service(ctx, legacy.ID)
	must(t, err)
}
