package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestServiceTombstone(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	must(t, os.MarkServiceDeleting(ctx, g.service.ID))
	must(t, os.MarkServiceDeleting(ctx, g.service.ID)) // idempotent
	s, err := os.Service(ctx, g.service.ID)
	must(t, err)
	if !s.Deleting {
		t.Fatal("tombstone not read back")
	}
	if err := os.CreateDeployment(ctx, &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("CreateDeployment of a deleting service = %v, want ErrNotFound", err)
	}
	// UpdateService never clears it.
	s.Deleting = false
	must(t, os.UpdateService(ctx, s))
	if s, _ := os.Service(ctx, g.service.ID); !s.Deleting {
		t.Fatal("UpdateService cleared the tombstone")
	}
	pairs, err := db.System().DeletingServices(ctx)
	must(t, err)
	if len(pairs) != 1 || pairs[0] != [2]string{g.org.ID, g.service.ID} {
		t.Fatalf("DeletingServices = %v", pairs)
	}
	if err := os.MarkServiceDeleting(ctx, "svc_missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing service: %v", err)
	}

	// DeleteService also drops the metrics of its instances (no foreign key there).
	must(t, os.DeleteService(ctx, g.service.ID))
	m, err := os.Metrics(ctx, []string{g.instance.ID}, time.Time{})
	must(t, err)
	if len(m) != 0 {
		t.Fatalf("metrics of a deleted service kept: %v", m)
	}
	if pairs, _ := db.System().DeletingServices(ctx); len(pairs) != 0 {
		t.Fatalf("tombstone outlived the row: %v", pairs)
	}
}

func TestProjectTombstone(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	other := buildGraph(t, db, "bravo", 2)
	os := db.Org(g.org.ID)

	must(t, os.MarkProjectDeleting(ctx, g.project.ID))
	p, err := os.Project(ctx, g.project.ID)
	must(t, err)
	s, err := os.Service(ctx, g.service.ID)
	must(t, err)
	if !p.Deleting || !s.Deleting {
		t.Fatalf("project %v service %v: want both tombstoned", p.Deleting, s.Deleting)
	}
	if err := os.CreateService(ctx, &core.Service{ProjectID: g.project.ID, Slug: "new", Name: "new"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("CreateService in a deleting project = %v", err)
	}
	if err := os.CreateEnvironment(ctx, &core.Environment{ProjectID: g.project.ID, Kind: core.EnvPreview, Name: "pr-99"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("CreateEnvironment in a deleting project = %v", err)
	}
	pp, err := db.System().DeletingProjects(ctx)
	must(t, err)
	if len(pp) != 1 || pp[0][1] != g.project.ID {
		t.Fatalf("DeletingProjects = %v", pp)
	}
	must(t, os.DeleteProject(ctx, g.project.ID))
	if m, _ := os.Metrics(ctx, []string{g.instance.ID}, time.Time{}); len(m) != 0 {
		t.Fatal("metrics of a deleted project kept")
	}
	// The other org's metrics are untouched.
	if m, _ := db.Org(other.org.ID).Metrics(ctx, []string{other.instance.ID}, time.Time{}); len(m) != 1 {
		t.Fatal("another org's metrics were deleted")
	}
}

func TestRemovalQueue(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "nod_a", Name: "a", Status: core.NodeOnline}))
	r1 := &core.Removal{ID: core.RemovalID(core.RemoveContainerKind, "nod_a", "c1"), OrgID: "org_1", NodeID: "nod_a",
		Kind: core.RemoveContainerKind, ContainerID: "c1", InstanceID: "ins_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		To: core.InstanceStopped, CreatedAt: time.Unix(100, 0)}
	r2 := &core.Removal{ID: core.RemovalID(core.RemoveVolumesKind, "nod_a", "org_1", "svc_1", ""), OrgID: "org_1", NodeID: "nod_a",
		Kind: core.RemoveVolumesKind, ServiceID: "svc_1", CreatedAt: time.Unix(200, 0)}
	r3 := &core.Removal{ID: core.RemovalID(core.RemoveNetworkKind, "nod_b", "env_1"), OrgID: "org_1", NodeID: "nod_b",
		Kind: core.RemoveNetworkKind, EnvironmentID: "env_1", CreatedAt: time.Unix(300, 0)}
	for _, r := range []*core.Removal{r1, r2, r3} {
		must(t, sys.PutRemoval(ctx, r))
	}
	r1.Attempts, r1.LastError = 2, "node offline"
	must(t, sys.PutRemoval(ctx, r1)) // replace by id
	got, err := sys.Removals(ctx, "nod_a")
	must(t, err)
	if len(got) != 2 || got[0].ID != r1.ID || got[0].Attempts != 2 || got[0].To != core.InstanceStopped || got[1].Kind != core.RemoveVolumesKind {
		t.Fatalf("Removals(nod_a) = %+v", got)
	}
	all, _ := sys.Removals(ctx, "")
	if len(all) != 3 {
		t.Fatalf("Removals(\"\") = %d entries", len(all))
	}
	must(t, sys.DeleteRemoval(ctx, r2.ID))
	must(t, sys.DeleteRemoval(ctx, r2.ID)) // missing is fine
	// Removing a node drops its queue.
	must(t, sys.(interface {
		DeleteNode(context.Context, string) error
	}).DeleteNode(ctx, "nod_a"))
	if got, _ := sys.Removals(ctx, "nod_a"); len(got) != 0 {
		t.Fatalf("queue of a removed node kept: %+v", got)
	}
	if got, _ := sys.Removals(ctx, "nod_b"); len(got) != 1 {
		t.Fatal("another node's queue was dropped")
	}
	var _ store.SystemStore = sys
}
