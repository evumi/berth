package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestCronExecutionIdentityAndRecoveryAreTenantScoped(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "recovery", 1)
	os := db.Org(g.org.ID)
	j := uiJob(g, "recover")
	must(t, os.CreateCronJob(ctx, j))
	r := &store.CronRun{JobID: j.ID, EnvironmentID: g.prod.ID, Trigger: store.TriggerManual, Status: store.RunRunning,
		ExecutionKind: "command", NodeID: "node-original", DeploymentID: "deployment-original", TimeoutSeconds: 300}
	must(t, os.CreateCronRun(ctx, r, time.Time{}))
	r.Status, r.CancelRequested = store.RunRecovering, true
	must(t, os.UpdateCronRun(ctx, r, store.RunRunning))
	if _, err := db.Org("other-org").CronRun(ctx, r.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org read: %v", err)
	}
	if err := db.Org("other-org").UpdateCronRun(ctx, r, store.RunRecovering); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org update: %v", err)
	}
	got, err := os.UnfinishedCronRun(ctx, j.ID, g.prod.ID)
	must(t, err)
	if got.Status != store.RunRecovering || !got.CancelRequested || got.DeploymentID != r.DeploymentID {
		t.Fatalf("persisted %+v", got)
	}
	stale := *got
	stale.CancelRequested = false
	must(t, os.UpdateCronRun(ctx, &stale, store.RunRecovering))
	got, err = os.CronRun(ctx, r.ID)
	must(t, err)
	if !got.CancelRequested {
		t.Fatal("a stale observer cleared cancellation")
	}
	for _, change := range []func(*store.CronRun){
		func(r *store.CronRun) { r.NodeID = "another-node" },
		func(r *store.CronRun) { r.ExecutionKind = "http" },
		func(r *store.CronRun) { r.DeploymentID = "another-deployment" },
		func(r *store.CronRun) { r.TimeoutSeconds++ },
	} {
		next := *got
		change(&next)
		if err := os.UpdateCronRun(ctx, &next, store.RunRecovering); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("execution moved: %v", err)
		}
	}
	r.Status, r.FinishedAt = store.RunResultUnknown, time.Now().UTC()
	must(t, os.UpdateCronRun(ctx, r, store.RunRecovering))
	if err := os.UpdateCronRun(ctx, r, store.RunRecovering); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale completion accepted: %v", err)
	}
	if _, err := os.UnfinishedCronRun(ctx, j.ID, g.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown still unfinished: %v", err)
	}
}

func TestCronRecoveryMigrationPreservesExistingRunsAndLogs(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "old.db")+"?_pragma=foreign_keys(1)")
	must(t, err)
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	db := newRawDB(raw)
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	must(t, err)
	sort.Strings(names)
	for _, name := range names {
		// Keep unrelated tables current for buildGraph while leaving only the
		// migration under test unapplied.
		if name == "migrations/0031_cron_recovery.sql" {
			continue
		}
		body, err := migrationFS.ReadFile(name)
		must(t, err)
		_, err = raw.Exec(string(body))
		must(t, err)
	}
	g := buildGraph(t, db, "old-recovery", 1)
	os := db.Org(g.org.ID)
	j := uiJob(g, "old")
	must(t, os.CreateCronJob(ctx, j))
	_, err = raw.Exec(`INSERT INTO cron_runs(id, org_id, project_id, job_id, service_id, environment_id, job_name, trigger, status, node_id, created_at)
		VALUES ('old-run',?,?,?,?,?,'old','manual','running','old-node',1)`, g.org.ID, g.project.ID, j.ID, g.service.ID, g.prod.ID)
	must(t, err)
	_, err = raw.Exec(`INSERT INTO cron_run_logs VALUES ('old-run',?,?)`, g.org.ID, []byte("saved execution output"))
	must(t, err)
	body, err := migrationFS.ReadFile("migrations/0031_cron_recovery.sql")
	must(t, err)
	must(t, db.atomic(ctx, func(tx *DB) error { _, err := tx.q.ExecContext(ctx, string(body)); return err }))
	r, err := os.CronRun(ctx, "old-run")
	must(t, err)
	if r.Status != store.RunRunning || r.NodeID != "old-node" || r.ExecutionKind != "" {
		t.Fatalf("migration changed identity: %+v", r)
	}
	log, err := os.CronRunLog(ctx, "old-run")
	must(t, err)
	if string(log) != "saved execution output" {
		t.Fatalf("log lost: %q", log)
	}
	r.Status = store.RunResultUnknown
	must(t, os.UpdateCronRun(ctx, r, store.RunRunning))
	must(t, os.DeleteCronJob(ctx, j.ID))
	var count int
	must(t, raw.QueryRow(`SELECT count(*) FROM cron_run_logs WHERE run_id='old-run'`).Scan(&count))
	if count != 0 {
		t.Fatal("migration lost log cascade")
	}
}

func TestOpenUsesFullDurabilityOnEveryConnection(t *testing.T) {
	skipPG(t) // edits or reads the SQLite schema directly
	db := openTest(t)
	ctx := context.Background()

	// The dedicated single writer connection must run synchronous=FULL + WAL.
	c, err := db.db.Conn(ctx)
	must(t, err)
	var mode int
	var journal string
	must(t, c.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&mode))
	must(t, c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal))
	_ = c.Close()
	if mode != 2 || strings.ToLower(journal) != "wal" {
		t.Fatalf("writer durability mode=%d journal=%s", mode, journal)
	}

	// Concurrent reader connections must run WAL + query_only=1.
	var conns []*sql.Conn
	defer func() {
		for _, rc := range conns {
			_ = rc.Close()
		}
	}()
	for range 3 {
		rc, err := db.readDB.Conn(ctx)
		must(t, err)
		conns = append(conns, rc)
		var qonly int
		var rjournal string
		must(t, rc.QueryRowContext(ctx, "PRAGMA query_only").Scan(&qonly))
		must(t, rc.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&rjournal))
		if qonly != 1 || strings.ToLower(rjournal) != "wal" {
			t.Fatalf("reader query_only=%d journal=%s", qonly, rjournal)
		}
	}
}

func TestCronCleanupRetainsUnknownIdentityBeyondHistoryPage(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "cleanup", 1)
	os := db.Org(g.org.ID)
	j := uiJob(g, "cleanup")
	must(t, os.CreateCronJob(ctx, j))
	env := &core.Environment{ProjectID: g.project.ID, Name: "pr-1", Kind: core.EnvPreview, Status: core.EnvArchiving}
	must(t, os.CreateEnvironment(ctx, env))
	old := time.Now().UTC().Add(-24 * time.Hour)
	unknown := &store.CronRun{ID: "old-unknown", JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerManual,
		Status: store.RunResultUnknown, NodeID: "original-node", CreatedAt: old, FinishedAt: old}
	must(t, os.CreateCronRun(ctx, unknown, time.Time{}))
	must(t, os.AppendCronRunLog(ctx, unknown.ID, []byte("old output")))
	recovering := &store.CronRun{ID: "old-recovering", JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerManual,
		Status: store.RunRecovering, NodeID: "recovery-node", ExecutionKind: "command", CreatedAt: old.Add(time.Second)}
	must(t, os.CreateCronRun(ctx, recovering, time.Time{}))
	for i := range store.CronRunsKept + 5 {
		r := &store.CronRun{ID: fmt.Sprintf("new-%02d", i), JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerSchedule,
			Status: store.RunSkipped, CreatedAt: old.Add(time.Hour + time.Duration(i)*time.Second)}
		must(t, os.CreateCronRun(ctx, r, time.Time{}))
	}
	otherEnv := &store.CronRun{JobID: j.ID, EnvironmentID: g.prod.ID, Trigger: store.TriggerManual,
		Status: store.RunResultUnknown, NodeID: unknown.NodeID, CreatedAt: old}
	must(t, os.CreateCronRun(ctx, otherEnv, time.Time{}))
	page, err := os.CronRuns(ctx, j.ID, env.ID, 50)
	must(t, err)
	if len(page) != 50 || page[len(page)-1].ID == unknown.ID {
		t.Fatalf("unexpected history page: %+v", page)
	}
	all, err := os.CronRunsForCleanup(ctx, env.ID)
	must(t, err)
	if len(all) != 52 || all[0].ID != unknown.ID || all[1].ID != recovering.ID {
		t.Fatalf("cleanup lost older execution identities: %+v", all)
	}
	for _, r := range all {
		if r.OrgID != g.org.ID || r.EnvironmentID != env.ID {
			t.Fatalf("cleanup escaped scope: %+v", r)
		}
	}
	if !all[0].Finished() || !all[0].LogsPruned {
		t.Fatalf("unknown should remain terminal with bounded logs: %+v", all[0])
	}
	log, err := os.CronRunLog(ctx, unknown.ID)
	must(t, err)
	if len(log) != 0 {
		t.Fatalf("old unknown output not pruned: %q", log)
	}
	if _, err := db.Org("other-org").CronRunsForCleanup(ctx, env.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org cleanup enumeration: %v", err)
	}
	if _, err := os.CronRunsForCleanup(ctx, "missing-env"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing environment: %v", err)
	}
	must(t, os.DeleteCronJob(ctx, j.ID))
	all, err = os.CronRunsForCleanup(ctx, env.ID)
	must(t, err)
	if len(all) != 0 {
		t.Fatalf("job deletion retained unknown records: %+v", all)
	}
}
