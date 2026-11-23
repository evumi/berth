package sqlite

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestObjectStorageScopeAndLifecycle(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a, b := buildGraph(t, db, "alpha", 111), buildGraph(t, db, "beta", 222)
	oa, ob := db.Org(a.org.ID), db.Org(b.org.ID)
	if _, err := oa.ObjectStorage(ctx, a.project.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("new project: %v", err)
	}
	row := &store.ProjectObjectStorage{ProjectID: a.project.ID, Data: []byte(`{"version":1,"enabled":true}`)}
	must(t, oa.PutObjectStorage(ctx, row))
	if row.OrgID != a.org.ID {
		t.Fatal("missing organization")
	}
	if _, err := ob.ObjectStorage(ctx, a.project.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org read: %v", err)
	}
	if err := ob.PutObjectStorage(ctx, row); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org write: %v", err)
	}
	if err := ob.DeleteObjectStorage(ctx, a.project.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org delete: %v", err)
	}
	got, err := oa.ObjectStorage(ctx, a.project.ID)
	must(t, err)
	if string(got.Data) != string(row.Data) {
		t.Fatalf("document changed: %s", got.Data)
	}
	must(t, oa.SetProjectCapability(ctx, a.project.ID, core.CapabilityStorage, true, a.user.ID, time.Time{}))
	// Disabling the capability must not cascade into stored objects or their connection.
	must(t, oa.SetProjectCapability(ctx, a.project.ID, core.CapabilityStorage, false, a.user.ID, time.Time{}))
	_, err = oa.ObjectStorage(ctx, a.project.ID)
	must(t, err)
	all, err := db.System().ObjectStorages(ctx)
	must(t, err)
	if len(all) != 1 || all[0].ProjectID != a.project.ID {
		t.Fatalf("reconcile rows: %+v", all)
	}
	domain := &core.Domain{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hostname: "assets.example.test", StorageBucket: "uploads"}
	must(t, oa.CreateDomain(ctx, domain))
	domains, err := oa.Domains(ctx, a.service.ID, a.prod.ID)
	must(t, err)
	if len(domains) != 2 || domains[1].StorageBucket != "uploads" {
		t.Fatalf("bucket domain: %+v", domains)
	}
	must(t, oa.DeleteObjectStorage(ctx, a.project.ID))
	if _, err = oa.ObjectStorage(ctx, a.project.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("delete: %v", err)
	}
}

func TestStorageMigrationPreservesEnabledCapabilities(t *testing.T) {
	skipPG(t) // edits or reads the SQLite schema directly
	db := openTest(t)
	g := buildGraph(t, db, "existing", 334)
	ctx := context.Background()
	os := db.Org(g.org.ID)
	must(t, os.SetProjectCapability(ctx, g.project.ID, core.CapabilityKV, true, g.user.ID, time.Unix(1234, 0)))
	must(t, os.SetProjectCapability(ctx, g.project.ID, core.CapabilityQueues, true, g.user.ID, time.Unix(1235, 0)))
	body, err := migrationFS.ReadFile("migrations/0030_object_storage.sql")
	must(t, err)
	rebuild, _, ok := strings.Cut(string(body), "CREATE TABLE project_object_storage")
	if !ok {
		t.Fatal("capability rebuild missing")
	}
	_, err = db.db.ExecContext(ctx, rebuild)
	must(t, err)
	capabilities, err := os.ProjectCapabilities(ctx, g.project.ID)
	must(t, err)
	if !slices.Contains(capabilities, core.CapabilityKV) || !slices.Contains(capabilities, core.CapabilityQueues) || len(capabilities) != 2 {
		t.Fatalf("upgrade lost capabilities: %v", capabilities)
	}
	must(t, os.SetProjectCapability(ctx, g.project.ID, core.CapabilityStorage, true, g.user.ID, time.Now()))
}
