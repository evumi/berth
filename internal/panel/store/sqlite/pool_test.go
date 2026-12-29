package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Bursts of concurrent read queries must reuse pooled connections: a reopened connection parses
// the whole schema again, which used to be most of an idle panel's CPU (issue #93).
func TestPoolKeepsConnectionsBetweenBursts(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.readDB == nil {
		t.Fatal("file-backed SQLite store did not open a separate reader pool")
	}
	rmax := readMaxConns()
	if rmax > 8 {
		t.Fatalf("%d readers, each with its own page cache", rmax)
	}
	ctx := context.Background()
	burst := func() {
		conns := make([]*sql.Conn, rmax)
		for i := range conns {
			c, err := d.readDB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.PingContext(ctx); err != nil {
				t.Fatal(err)
			}
			conns[i] = c
		}
		for _, c := range conns {
			_ = c.Close()
		}
	}
	for range 3 {
		burst()
	}
	rs := d.readDB.Stats()
	if rs.MaxIdleClosed != 0 || rs.OpenConnections != rmax || rs.Idle != rmax {
		t.Fatalf("reader connections were closed between bursts: %+v", rs)
	}
	ws := d.db.Stats()
	if ws.MaxOpenConnections != 1 {
		t.Fatalf("writer MaxOpenConnections = %d, want 1", ws.MaxOpenConnections)
	}
}

func TestReadWritePoolSplitAndMemoryMode(t *testing.T) {
	ctx := context.Background()

	// File-backed DB: reads succeed concurrently while a write transaction is open,
	// reader pool enforces query_only, and writes inside a tx see uncommitted rows.
	d, err := Open(filepath.Join(t.TempDir(), "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var queryOnly int
	if err := d.readDB.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&queryOnly); err != nil {
		t.Fatal(err)
	}
	if queryOnly != 1 {
		t.Fatalf("readDB PRAGMA query_only = %d, want 1", queryOnly)
	}
	if _, err := d.readDB.ExecContext(ctx, `INSERT INTO system_settings(key, value) VALUES ('x', X'01')`); err == nil {
		t.Fatal("readDB unexpectedly allowed a write")
	}

	g := buildGraph(t, d, "alpha", 1)
	// Hold the single writer open in a transaction and verify a non-tx read completes on readDB.
	err = d.Tx(ctx, func(tx store.Store) error {
		if err := tx.System().PutSystemSetting(ctx, "in_tx_key", []byte("uncommitted")); err != nil {
			return err
		}
		// Inside tx: sees uncommitted write via tx.
		v, err := tx.System().SystemSetting(ctx, "in_tx_key")
		if err != nil || string(v) != "uncommitted" {
			t.Fatalf("in-tx read = %q, %v; want uncommitted", v, err)
		}
		// Outside tx (hits readDB concurrently without blocking on the single writer):
		// sees committed org and does NOT see uncommitted write.
		gotOrg, err := d.Org(g.org.ID).Get(ctx)
		if err != nil || gotOrg.ID != g.org.ID {
			t.Fatalf("concurrent readDB read failed while writer held tx: %+v, %v", gotOrg, err)
		}
		if _, err := d.System().SystemSetting(ctx, "in_tx_key"); err == nil {
			t.Fatal("readDB saw uncommitted write")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// After commit, readDB immediately observes the committed WAL frame.
	v, err := d.System().SystemSetting(ctx, "in_tx_key")
	if err != nil || string(v) != "uncommitted" {
		t.Fatalf("post-commit readDB read = %q, %v", v, err)
	}

	// In-memory and empty (private temporary) DB paths keep a single shared pool and work seamlessly.
	for _, path := range []string{":memory:", ""} {
		mem, err := Open(path)
		if err != nil {
			t.Fatalf("Open(%q): %v", path, err)
		}
		if mem.readDB != nil {
			_ = mem.Close()
			t.Fatalf("Open(%q) should use single shared pool", path)
		}
		if err := mem.System().PutSystemSetting(ctx, "k", []byte("v")); err != nil {
			_ = mem.Close()
			t.Fatal(err)
		}
		got, err := mem.System().SystemSetting(ctx, "k")
		_ = mem.Close()
		if err != nil || string(got) != "v" {
			t.Fatalf("Open(%q) round-trip = %q, %v", path, got, err)
		}
	}
}

func TestIsReadOnlyQuery(t *testing.T) {
	cases := []struct {
		q    string
		want bool
	}{
		{"SELECT 1", true},
		{"  \n-- comment\n/* block */ select * from users", true},
		{"WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"WITH RECURSIVE seen(nid) AS (SELECT 1 UNION ALL SELECT 2) SELECT nid FROM seen", true},
		{"WITH a AS (SELECT 1), b(x) AS (SELECT 2) SELECT * FROM a JOIN b", true},
		{"WITH cte AS (SELECT 1) DELETE FROM users WHERE id IN (SELECT * FROM cte)", false},
		{"WITH cte AS (SELECT 1) INSERT INTO users(id) SELECT * FROM cte", false},
		{"WITH cte AS (SELECT 1) UPDATE users SET name = 'x'", false},
		{"INSERT INTO alert_incidents(id) VALUES (?) RETURNING id", false},
		{"UPDATE join_tokens SET used_at = ? RETURNING id", false},
		{"DELETE FROM auth_flows WHERE id_hash = ? RETURNING id_hash", false},
		{"PRAGMA foreign_keys", false},
		{"VACUUM INTO ?", false},
	}
	for _, tc := range cases {
		if got := isReadOnlyQuery(tc.q); got != tc.want {
			t.Errorf("isReadOnlyQuery(%q) = %v, want %v", tc.q, got, tc.want)
		}
	}
}

func TestPerfIndexesUsedByQueries(t *testing.T) {
	skipPG(t)
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	ctx := context.Background()
	_ = db.Org(g.org.ID).CreateDeployment(ctx, &core.Deployment{
		ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Status: core.DeployBuilding,
	})

	type check struct {
		name  string
		query string
		args  []any
		index string
	}
	checks := []check{
		{
			name:  "ActiveDeployments uses deployments_active",
			query: `SELECT org_id, id FROM deployments WHERE status IN ('dispatching','waiting_runner','building','artifact_ready','staging','starting','healthy','switching') ORDER BY created_at, rowid`,
			index: "deployments_active",
		},
		{
			name:  "DeployLogScopes uses deployments_unpruned",
			query: `SELECT DISTINCT deployments.org_id, deployments.service_id, deployments.environment_id FROM deployments WHERE deployments.logs_pruned = 0 AND deployments.status IN ('failed','rolled_back','superseded','cancelled')`,
			index: "deployments_unpruned",
		},
		{
			name:  "Deployments of a service uses deployments_svc_created",
			query: `SELECT id FROM deployments WHERE org_id = ? AND service_id = ? ORDER BY created_at DESC, rowid DESC LIMIT ?`,
			args:  []any{"org", "svc", 20},
			index: "deployments_svc_created",
		},
		{
			name:  "expired sessions uses sessions_expires",
			query: `DELETE FROM sessions WHERE expires_at <= ?`,
			args:  []any{0},
			index: "sessions_expires",
		},
	}
	// Every index costs each write: one that no query picks must not be in the migration.
	migration, err := migrationFS.ReadFile("migrations/0126_perf_indexes.sql")
	must(t, err)
	for _, m := range regexp.MustCompile(`INDEX IF NOT EXISTS (\w+)`).FindAllStringSubmatch(string(migration), -1) {
		if !slices.ContainsFunc(checks, func(c check) bool { return c.index == m[1] }) {
			t.Errorf("index %s has no query that uses it", m[1])
		}
	}
	for _, tc := range checks {
		plan := explain(t, db, tc.query, tc.args...)
		joined := strings.Join(plan, " | ")
		if !strings.Contains(joined, tc.index) {
			t.Errorf("%s: expected index %q in plan, got %s", tc.name, tc.index, joined)
		}
	}
}
