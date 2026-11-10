package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestServiceMigrations(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "a", 4201)
	os := db.Org(a.org.ID)
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	m := &core.ServiceMigration{ID: "mig_1", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, FromNodeID: "n1", ToNodeID: "n2",
		State: core.MigrationMoving, CreatedBy: "usr_1", CreatedAt: at, Volumes: []string{"berth-a-data", "berth-a-cache"}}
	if err := os.CreateServiceMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if m.OrgID != a.org.ID {
		t.Fatalf("org %q", m.OrgID)
	}
	// One moving migration per service and environment: a second copy of the same volumes is refused.
	dup := &core.ServiceMigration{ID: "mig_2", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, FromNodeID: "n1", ToNodeID: "n3", State: core.MigrationMoving, CreatedAt: at, Dormant: true}
	if err := os.CreateServiceMigration(ctx, dup); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second moving migration: %v", err)
	}
	pending, err := db.System().PendingServiceMigrations(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != "mig_1" || len(pending[0].Volumes) != 2 || pending[0].CreatedBy != "usr_1" || !pending[0].CreatedAt.Equal(at) {
		t.Fatalf("%+v %v", pending, err)
	}

	// The copy's progress is written with the row and read back.
	m.Phase, m.CopiedBytes = core.MigrationCopying, 5<<30
	if err := os.UpdateServiceMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ServiceMigrations(ctx, a.service.ID, 1); len(got) != 1 || got[0].CopiedBytes != 5<<30 || got[0].Phase != core.MigrationCopying {
		t.Fatalf("copied bytes: %+v", got)
	}
	m.State, m.Phase, m.Reason, m.FinishedAt = core.MigrationDone, core.MigrationSwitched, "", at.Add(time.Minute)
	m.SourceCleanupAt = m.FinishedAt.Add(72 * time.Hour)
	if err := os.UpdateServiceMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	// Done with source volumes left: still pending, for the cleanup. Another move may start.
	pending, _ = db.System().PendingServiceMigrations(ctx)
	if len(pending) != 1 || pending[0].State != core.MigrationDone || !pending[0].SourceCleanupAt.Equal(m.SourceCleanupAt) || !pending[0].SourceRemovedAt.IsZero() {
		t.Fatalf("%+v", pending)
	}
	if err := os.CreateServiceMigration(ctx, dup); err != nil {
		t.Fatalf("a move after a finished one: %v", err)
	}
	dup.State, dup.Phase, dup.Reason, dup.FinishedAt = core.MigrationFailed, core.MigrationCopying, "copy failed", at.Add(2*time.Minute)
	if err := os.UpdateServiceMigration(ctx, dup); err != nil {
		t.Fatal(err)
	}
	m.SourceRemovedAt = at.Add(73 * time.Hour)
	if err := os.UpdateServiceMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if pending, _ = db.System().PendingServiceMigrations(ctx); len(pending) != 0 {
		t.Fatalf("nothing is left to do: %+v", pending)
	}
	list, err := os.ServiceMigrations(ctx, a.service.ID, 10)
	if err != nil || len(list) != 2 || list[0].ID != "mig_1" && list[0].ID != "mig_2" {
		t.Fatalf("%+v %v", list, err)
	}
	// Dormant is set when the row is created and never rewritten.
	for _, r := range list {
		if r.Dormant != (r.ID == "mig_2") {
			t.Fatalf("dormant: %+v", r)
		}
	}
	if one, _ := os.ServiceMigrations(ctx, a.service.ID, 1); len(one) != 1 {
		t.Fatalf("limit: %+v", one)
	}
	if err := os.UpdateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_none"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown migration: %v", err)
	}
	// The rows go with the service.
	if err := os.DeleteService(ctx, a.service.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ = os.ServiceMigrations(ctx, a.service.ID, 10); len(list) != 0 {
		t.Fatalf("rows outlived the service: %+v", list)
	}
}
