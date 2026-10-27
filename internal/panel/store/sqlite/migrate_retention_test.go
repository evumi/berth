package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Migrations are keyed by their whole file name. main shipped 0008_preview_protection.sql
// (def758a) and renamed it to 0009_preview_protection.sql one commit later (cb5aff5); a panel
// database opened by def758a has "0008_preview_protection" recorded, so the renamed file is
// applied again and its ALTER TABLE ADD COLUMN fails: the panel no longer starts.
func TestMigrationRenamedOnMainIsNotReapplied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "berth.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// What a database migrated by def758a records.
	if _, err := db.db.Exec(`UPDATE schema_migrations SET version = '0008_preview_protection' WHERE version = '0009_preview_protection'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening a database migrated before the 0008->0009 rename: %v", err)
	}
	db2.Close()
}

func TestWorkerPreviewMigrationIsNotReapplied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "berth.db")
	db, err := Open(path)
	must(t, err)
	_, err = db.db.Exec(`UPDATE schema_migrations SET version = '0032_workers' WHERE version = '0033_workers'`)
	must(t, err)
	must(t, db.Close())
	db, err = Open(path)
	must(t, err)
	defer db.Close()
	var count int
	must(t, db.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = '0033_workers'`).Scan(&count))
	if count != 1 {
		t.Fatal("Worker preview migration was not retained")
	}
}

// Cursor pagination over deployments that share created_at must return each row exactly once.
func TestDeploymentPageTiedTimestamps(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	at := time.Now().UTC().Truncate(time.Second)
	want := map[string]bool{g.deployment.ID: true}
	for i := 0; i < 7; i++ {
		d := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "push", CreatedAt: at}
		must(t, os.CreateDeployment(ctx, d))
		want[d.ID] = true
	}
	for _, f := range []store.DeploymentFilter{{Limit: 2}, {Limit: 3, EnvironmentID: g.prod.ID}, {Limit: 1, Statuses: []core.DeployStatus{core.DeployQueued}}} {
		seen := map[string]int{}
		cur := store.DeploymentCursor{}
		for page := 0; page < 20; page++ {
			f.Before = cur
			ds, err := os.DeploymentPage(ctx, g.service.ID, f)
			must(t, err)
			for _, d := range ds {
				seen[d.ID]++
			}
			if len(ds) < f.Limit {
				break
			}
			cur = store.DeploymentCursor{At: ds[len(ds)-1].CreatedAt, ID: ds[len(ds)-1].ID}
		}
		for id, n := range seen {
			if n != 1 {
				t.Errorf("filter %+v: %s seen %d times", f, id, n)
			}
		}
		for id := range want {
			d, _ := os.Deployment(ctx, id)
			if seen[id] == 0 && (len(f.Statuses) == 0 || d.Status == core.DeployQueued) {
				t.Errorf("filter %+v: %s skipped", f, id)
			}
		}
	}
}

// DeployLogScopes names every service with more than Keep deployments forever, even when
// nothing is left to prune (the prunable ones are all within the newest Keep), so the hourly
// sweep re-runs PruneDeployLogs for each of them for nothing.
func TestDeployLogScopesOnlyWithPrunableRows(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	now := time.Now().UTC()
	// 12 deployments, the oldest two running (never prunable), the rest recent and superseded.
	specs := append([]depSpec{{"prod", core.DeployBuilding, 2 * time.Hour}, {"prod", core.DeployQueued, 2 * time.Hour}},
		repeat(10, depSpec{"prod", core.DeploySuperseded, time.Hour}, time.Minute)...)
	svc, _ := seedDeps(t, db, g, now, specs)
	r := store.DeployLogRetention{Keep: 10, Since: now.Add(-5 * 24 * time.Hour)}
	n, err := db.Org(g.org.ID).PruneDeployLogs(ctx, svc, g.prod.ID, r)
	must(t, err)
	if n != 0 {
		t.Fatalf("pruned %d", n)
	}
	sc, err := db.System().DeployLogScopes(ctx, r)
	must(t, err)
	for _, s := range sc {
		if s.ServiceID == svc {
			t.Errorf("scope %+v listed with nothing to prune", s)
		}
	}
}

// A failed deployment that still serves (a partial rolling update) keeps its logs; the scope
// sweep does not list it for that deployment either.
func TestPruneKeepsServingFailedDeployment(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	now := time.Now().UTC()
	svc, ids := seedDeps(t, db, g, now, []depSpec{{"prod", core.DeployFailed, 10 * 24 * time.Hour}})
	os := db.Org(g.org.ID)
	must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: ids[0], ServiceID: svc, EnvironmentID: g.prod.ID, State: core.InstanceHealthy, Weight: 100}))
	r := store.DeployLogRetention{Keep: 10, Since: now.Add(-5 * 24 * time.Hour)}
	sc, err := db.System().DeployLogScopes(ctx, r)
	must(t, err)
	for _, s := range sc {
		if s.ServiceID == svc {
			t.Errorf("serving deployment's scope listed: %+v", s)
		}
	}
	n, err := os.PruneDeployLogs(ctx, svc, g.prod.ID, r)
	must(t, err)
	if n != 0 {
		t.Fatalf("pruned %d", n)
	}
}
