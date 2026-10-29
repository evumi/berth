package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestCapabilityMigrationPreservesLegacyDataAndCronNames(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "old.db")+"?_pragma=foreign_keys(1)")
	must(t, err)
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	db := &DB{db: raw, q: raw}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	must(t, err)
	sort.Strings(names)
	// Every migration except the ones under test: later migrations add columns today's fixture
	// helpers write, so stopping at 0041 would break this test with each new column.
	for _, name := range names {
		if name >= "migrations/0041" && name < "migrations/0043" {
			continue
		}
		body, err := migrationFS.ReadFile(name)
		must(t, err)
		_, err = raw.Exec(string(body))
		must(t, err)
	}
	// Fixture helpers use today's columns. Remove the empty compatibility columns before upgrading.
	_, err = raw.Exec(`ALTER TABLE environments ADD COLUMN capability_scope INTEGER NOT NULL DEFAULT 0; ALTER TABLE queues ADD COLUMN bindings TEXT NOT NULL DEFAULT '[]'`)
	must(t, err)
	g := buildGraph(t, db, "upgrade", 1)
	os := db.Org(g.org.ID)
	d2 := &core.Service{ProjectID: g.project.ID, Name: "D2", Slug: "d2", Platform: core.PlatformD2, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}}
	must(t, os.CreateService(ctx, d2))
	must(t, os.CreateDeployment(ctx, &core.Deployment{ServiceID: d2.ID, EnvironmentID: g.prod.ID, Status: core.DeployLive, Image: "libsql:existing"}))
	j := uiJob(g, "same-name")
	j.Previews = true
	must(t, os.CreateCronJob(ctx, j))
	_, err = os.SyncFileCronJobs(ctx, g.service.ID, g.prod.ID, "berth.json", []berthjson.Cron{cronDef("same-name", "@hourly")}, time.Now())
	must(t, err)
	q := &store.Queue{EnvironmentID: g.preview.ID, Name: "legacy", Mode: "push", ConsumerServiceID: g.service.ID, Path: "/queue"}
	must(t, os.CreateQueue(ctx, q, 20))
	// A representative data reference must keep its original environment and ciphertext.
	before, err := os.Variables(ctx, g.preview.ID)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE environments DROP COLUMN capability_scope; ALTER TABLE queues DROP COLUMN bindings`)
	must(t, err)
	body, err := migrationFS.ReadFile("migrations/0041_capability_scopes.sql")
	must(t, err)
	_, err = raw.Exec(string(body))
	must(t, err)
	jobs, err := os.CronJobs(ctx, g.project.ID)
	must(t, err)
	if len(jobs) != 3 {
		t.Fatalf("cron names collided or lost: %+v", jobs)
	}
	legacy, err := os.Queue(ctx, g.preview.ID, "legacy")
	must(t, err)
	if legacy.EnvironmentID != g.preview.ID || len(legacy.BindingServiceIDs) != 1 || legacy.BindingServiceIDs[0] != g.service.ID {
		t.Fatal("legacy queue moved or binding lost")
	}
	after, err := os.Variables(ctx, g.preview.ID)
	must(t, err)
	a, _ := json.Marshal(before)
	b, _ := json.Marshal(after)
	if string(a) != string(b) {
		t.Fatal("legacy encrypted values changed")
	}
	scope, err := os.Environment(ctx, "env_resources_"+g.project.ID)
	must(t, err)
	if !scope.CapabilityScope || scope.Kind != core.EnvPreview {
		t.Fatal("missing durable scope")
	}
	previewDeploys, err := os.Deployments(ctx, d2.ID, scope.ID, 10)
	must(t, err)
	if len(previewDeploys) != 1 || previewDeploys[0].Status != core.DeployQueued {
		t.Fatalf("shared preview database not queued: %+v", previewDeploys)
	}
	prodDeploys, err := os.Deployments(ctx, d2.ID, g.prod.ID, 10)
	must(t, err)
	if len(prodDeploys) != 1 || prodDeploys[0].Status != core.DeployLive || prodDeploys[0].Image != "libsql:existing" {
		t.Fatalf("production database changed: %+v", prodDeploys)
	}
}

func TestWorkerHistoryMigrationDeletesOldBlobs(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "history-upgrade", 1)
	os := db.Org(g.org.ID)
	doc := &store.WorkerDocument{ProjectID: g.project.ID, ServiceID: g.service.ID, Revision: "current", Files: []store.WorkerFile{{Path: "app.ts", Content: "current"}}}
	must(t, os.PutWorkerDocument(ctx, doc, ""))
	for i := 0; i < 10; i++ {
		doc.Revision = fmt.Sprint(i)
		raw, err := json.Marshal(doc)
		must(t, err)
		_, err = db.q.ExecContext(ctx, `INSERT INTO worker_versions(project_id,org_id,revision,document,created_at,lockfile) VALUES(?,?,?,?,?,?)`, g.project.ID, g.org.ID, doc.Revision, raw, i, "old-lock")
		must(t, err)
	}
	body, err := migrationFS.ReadFile("migrations/0042_worker_history_limit.sql")
	must(t, err)
	_, err = db.q.ExecContext(ctx, string(body))
	must(t, err)
	var count int
	must(t, db.q.QueryRowContext(ctx, `SELECT count(*) FROM worker_versions WHERE org_id=? AND project_id=?`, g.org.ID, g.project.ID).Scan(&count))
	if count != 5 {
		t.Fatalf("migration retained %d snapshots", count)
	}
	current, err := os.WorkerDocument(ctx, g.project.ID)
	must(t, err)
	if current.Revision != "current" {
		t.Fatal("migration removed current source")
	}
}
