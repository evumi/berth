package sqlite

import (
	"context"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/store"
	"testing"
	"time"
)

func TestCapabilityScopesAndBindingIsolation(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "scope-a", 1)
	b := buildGraph(t, db, "scope-b", 2)
	os := db.Org(a.org.ID)
	p2 := &core.Project{Slug: "second", Name: "second"}
	_, err := os.CreateProject(ctx, p2)
	must(t, err)
	first, err := capabilityscope.Resolve(ctx, os, a.project.ID, "preview")
	must(t, err)
	second, err := capabilityscope.Resolve(ctx, os, p2.ID, "preview")
	must(t, err)
	if first.ID == second.ID || !first.CapabilityScope {
		t.Fatal("project scopes mixed")
	}
	for i, name := range []string{"pr-1", "compose-preview", "docker-preview"} {
		e := &core.Environment{ProjectID: a.project.ID, Kind: core.EnvPreview, Name: name, PRNumber: i + 1}
		must(t, os.CreateEnvironment(ctx, e))
		scope, err := capabilityscope.Resolve(ctx, os, a.project.ID, e.ID)
		must(t, err)
		if scope.ID != first.ID {
			t.Fatal("deployment got independent resources")
		}
		must(t, os.UpdateEnvironmentStatus(ctx, e.ID, core.EnvActive, core.EnvDeleted, "", time.Time{}))
	}
	prod, err := capabilityscope.Resolve(ctx, os, a.project.ID, a.prod.ID)
	must(t, err)
	if prod.ID == first.ID {
		t.Fatal("preview reached production")
	}
	for _, tc := range []struct{ org, project, env string }{{b.org.ID, a.project.ID, first.ID}, {a.org.ID, p2.ID, first.ID}, {a.org.ID, a.project.ID, second.ID}} {
		if _, err := capabilityscope.Resolve(ctx, db.Org(tc.org), tc.project, tc.env); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("scope leak: %v", err)
		}
	}
	if err := os.UpdateEnvironmentStatus(ctx, first.ID, core.EnvActive, core.EnvDeleted, "", time.Time{}); !errors.Is(err, core.ErrConflict) {
		t.Fatal("resource host can be closed", err)
	}
	other := &core.Service{ProjectID: a.project.ID, Slug: "other-app", Name: "other", Source: core.Source{Type: core.SourceImage}}
	must(t, os.CreateService(ctx, other))
	q := &store.Queue{EnvironmentID: first.ID, Name: "shared", Mode: "pull", BindingServiceIDs: []string{a.service.ID, other.ID}}
	must(t, os.CreateQueue(ctx, q, 20))
	q.BindingServiceIDs = []string{b.service.ID}
	if err := os.UpdateQueue(ctx, q); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("cross tenant binding", err)
	}
	must(t, os.DeleteService(ctx, other.ID))
	got, err := os.Queue(ctx, first.ID, q.Name)
	must(t, err)
	if len(got.BindingServiceIDs) != 1 || got.BindingServiceIDs[0] != a.service.ID {
		t.Fatal("deletion damaged queue or other binding")
	}
	if err := os.CreateDeployment(ctx, &core.Deployment{ServiceID: a.service.ID, EnvironmentID: first.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("app can enter resource network", err)
	}
	previews, err := db.System().PreviewEnvironments(ctx)
	must(t, err)
	for _, e := range previews {
		if e.CapabilityScope {
			t.Fatal("resource host swept as PR")
		}
	}
}
