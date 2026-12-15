package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestRewritePG(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`SELECT a FROM t WHERE x = ? AND y = ?`, `SELECT a FROM t WHERE x = $1 AND y = $2`},
		{`SELECT '?' || ?`, `SELECT '?' || $1`},
		{`SELECT 'it''s ?', ?`, `SELECT 'it''s ?', $1`},
		{`UPDATE t SET a = max(a, ?) WHERE id = ?`, `UPDATE t SET a = GREATEST(a, $1) WHERE id = $2`},
		{`UPDATE t SET a = MAX(0, a - ?)`, `UPDATE t SET a = GREATEST(0, a - $1)`},
		{`SELECT MAX(s.last_sample), j.key FROM s`, `SELECT MAX(s.last_sample), j.key FROM s`},
		{`SELECT x FROM t WHERE instr(lower(a), lower(?)) > 0`, `SELECT x FROM t WHERE strpos(lower(a), lower($1)) > 0`},
		{`SELECT x FROM t LIMIT -1 OFFSET ?`, `SELECT x FROM t LIMIT ALL OFFSET $1`},
		{`INSERT OR IGNORE INTO t(a) VALUES (?)`, `INSERT INTO t(a) VALUES ($1) ON CONFLICT DO NOTHING`},
		{`INSERT OR IGNORE INTO t(a) VALUES (?) RETURNING a`, `INSERT INTO t(a) VALUES ($1) ON CONFLICT DO NOTHING RETURNING a`},
		{"INSERT OR IGNORE INTO t(a) VALUES (?);\n", `INSERT INTO t(a) VALUES ($1) ON CONFLICT DO NOTHING`},
		{`INSERT INTO t(a) VALUES (?) ON CONFLICT(a) DO NOTHING`, `INSERT INTO t(a) VALUES ($1) ON CONFLICT(a) DO NOTHING`},
	} {
		if got := rewritePGUncached(tc.in); got != tc.want {
			t.Errorf("rewritePG(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

func TestPGArgs(t *testing.T) {
	got := pgArgs([]any{true, false, []byte(nil), []byte("x"), "s", int64(3)})
	if got[0] != int64(1) || got[1] != int64(0) || string(got[2].([]byte)) != "" || got[2].([]byte) == nil || string(got[3].([]byte)) != "x" {
		t.Fatalf("%#v", got)
	}
	in := []any{"a", 1}
	if out := pgArgs(in); &out[0] != &in[0] {
		t.Fatal("arguments that need no change are copied")
	}
}

// The two schema histories must stay in step: a migration added for SQLite needs a PostgreSQL
// file of the same name (the baseline stands for everything up to 0094).
func TestMigrationHistoriesMatch(t *testing.T) {
	const baseline = 94
	num := regexp.MustCompile(`^(\d{4})_`)
	set := func(pg bool) map[string]bool {
		dir, fs := "migrations", migrationFS
		if pg {
			dir, fs = "migrations_pg", migrationPGFS
		}
		ents, err := fs.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, e := range ents {
			name := strings.TrimSuffix(e.Name(), ".sql")
			if !strings.HasSuffix(e.Name(), ".sql") {
				continue
			}
			var n int
			for _, c := range num.FindStringSubmatch(name)[1] {
				n = n*10 + int(c-'0')
			}
			if n > baseline {
				m[name] = true
			}
		}
		return m
	}
	lite, pg := set(false), set(true)
	for n := range lite {
		if !pg[n] {
			t.Errorf("migration %s has no PostgreSQL counterpart in migrations_pg/", n)
		}
	}
	for n := range pg {
		if !lite[n] {
			t.Errorf("migrations_pg/%s has no SQLite counterpart", n)
		}
	}
}

// The PostgreSQL schema must offer every table and column SQLite has (and nothing else but the
// rowid ordering columns), so a query written for one runs on the other.
func TestSchemasMatch(t *testing.T) {
	if !pgEnabled() {
		t.Skip(pgDSNEnv + " is not set")
	}
	ctx := context.Background()
	lite, err := Open(filepath.Join(t.TempDir(), "berth.db"))
	must(t, err)
	defer lite.Close()
	pg := openTestPG(t)
	cols := func(d *DB) map[string]bool {
		out := map[string]bool{}
		tables, err := sqliteTablesOrPG(ctx, d)
		must(t, err)
		for _, tbl := range tables {
			var l []string
			if d.pg {
				rows, err := d.q.QueryContext(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ?`, tbl)
				must(t, err)
				l, err = scanStrings(rows)
				must(t, err)
			} else {
				rows, err := d.q.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, tbl)
				must(t, err)
				l, err = scanStrings(rows)
				must(t, err)
			}
			for _, c := range l {
				if c != "rowid" {
					out[tbl+"."+c] = true
				}
			}
		}
		return out
	}
	a, b := cols(lite), cols(pg)
	for k := range a {
		if !b[k] {
			t.Errorf("%s exists in SQLite only", k)
		}
	}
	for k := range b {
		if !a[k] {
			t.Errorf("%s exists in PostgreSQL only", k)
		}
	}
}

func sqliteTablesOrPG(ctx context.Context, d *DB) ([]string, error) {
	if d.pg {
		return pgTables(ctx, d)
	}
	return sqliteTables(ctx, d)
}

// Behaviour that depends on the engine's own features rather than shared SQL.
func TestEngineSpecifics(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)

	// Email addresses are unique and found regardless of case (NOCASE on SQLite, lower() on PostgreSQL).
	err := db.System().CreateUser(ctx, &core.User{Email: strings.ToUpper(g.user.Email), Name: "dup", PasswordHash: "x"})
	if !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate email with other case: %v", err)
	}
	u, err := db.System().UserByEmail(ctx, strings.ToUpper(g.user.Email))
	must(t, err)
	if u.ID != g.user.ID {
		t.Fatalf("lookup by upper-case email found %s", u.ID)
	}

	// A DNS identity cannot be changed once set.
	if _, err := db.q.ExecContext(ctx, `UPDATE environments SET dns_code = 'zzzzzz' WHERE id = ?`, g.prod.ID); err == nil {
		t.Fatal("environment DNS code was mutable")
	}

	// Insertion order breaks ties between equal timestamps on both engines.
	at := time.Now().UTC()
	os := db.Org(g.org.ID)
	var ids []string
	for range 4 {
		d := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Status: core.DeployFailed, CreatedAt: at}
		must(t, os.CreateDeployment(ctx, d))
		ids = append(ids, d.ID)
	}
	l, err := os.Deployments(ctx, g.service.ID, g.prod.ID, 3)
	must(t, err)
	if len(l) != 3 || l[0].ID != ids[3] || l[1].ID != ids[2] || l[2].ID != ids[1] {
		t.Fatalf("order of equal timestamps: got %v want newest first %v", l, ids)
	}
}

// migrate-db: a populated SQLite store is copied into an empty PostgreSQL one, row counts are
// compared per table, and a non-empty target is refused.
func TestCopyToPostgres(t *testing.T) {
	if !pgEnabled() {
		t.Skip(pgDSNEnv + " is not set")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "berth.db")
	lite, err := Open(path)
	must(t, err)
	a := buildGraph(t, lite, "alpha", 1)
	b := buildGraph(t, lite, "bravo", 2)
	for _, g := range []*graph{a, b} {
		os := lite.Org(g.org.ID)
		must(t, os.AppendRuntimeLogs(ctx, []core.RuntimeLogLine{logLine(g, time.Now().UTC(), false, "hello"), logLine(g, time.Now().UTC().Add(time.Millisecond), false, "world")}, time.Now().UTC()))
	}
	must(t, lite.Close())

	pg := openTestPG(t)
	var seen []string
	counts, err := CopyToPostgres(ctx, path, pg, func(table string, rows int64) { seen = append(seen, table) })
	must(t, err)
	if len(counts) < 50 || len(seen) != len(counts) {
		t.Fatalf("copied %d tables, progress for %d", len(counts), len(seen))
	}
	var users int64
	for _, c := range counts {
		if c.Source != c.Target {
			t.Errorf("%s: %d != %d", c.Table, c.Source, c.Target)
		}
		if c.Table == "users" {
			users = c.Target
		}
	}
	if users != 4 {
		t.Fatalf("users = %d", users)
	}

	// The copy is usable: data reads back through the org-scoped store, identity sequences continue
	// past the copied ids, and new rows sort after the copied ones.
	got, err := pg.Org(a.org.ID).Service(ctx, a.service.ID)
	must(t, err)
	if got.Slug != a.service.Slug {
		t.Fatalf("service = %+v", got)
	}
	if _, err := pg.Org(b.org.ID).Service(ctx, a.service.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant read after copy: %v", err)
	}
	must(t, pg.Org(a.org.ID).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{logLine(a, time.Now().UTC().Add(time.Second), false, "after")}, time.Now().UTC()))
	lines, err := pg.Org(a.org.ID).RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: a.service.ID, EnvironmentID: a.prod.ID})
	must(t, err)
	if len(lines) != 3 {
		t.Fatalf("runtime logs after copy: %d lines", len(lines))
	}
	d := &core.Deployment{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Status: core.DeployQueued}
	must(t, pg.Org(a.org.ID).CreateDeployment(ctx, d))
	latest, err := pg.Org(a.org.ID).Deployments(ctx, a.service.ID, a.prod.ID, 1)
	must(t, err)
	if len(latest) != 1 || latest[0].ID != d.ID {
		t.Fatalf("new deployment does not sort after the copied ones: %+v", latest)
	}

	// A second copy into the same database is refused and changes nothing.
	if _, err := CopyToPostgres(ctx, path, pg, nil); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("copy into a non-empty database: %v", err)
	}
	var n int64
	must(t, pg.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n))
	if n != 4 {
		t.Fatalf("users after refused copy = %d", n)
	}

	// A failure part-way (here: a table the SQLite side does not have) leaves the target empty.
	pg2 := openTestPG(t)
	if _, err := pg2.q.ExecContext(ctx, `CREATE TABLE zz_extra(id TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := CopyToPostgres(ctx, path, pg2, nil); err == nil || !strings.Contains(err.Error(), "zz_extra") {
		t.Fatalf("schema mismatch: %v", err)
	}
	must(t, pg2.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n))
	if n != 0 {
		t.Fatalf("users after refused copy = %d", n)
	}
}

type recordedExec struct {
	query string
	args  []any
}

type pgRecordDriver struct {
	mu          sync.Mutex
	execs       []recordedExec
	queryFail   error
	rowsAffect  int64
}

func (r *pgRecordDriver) Connect(context.Context) (driver.Conn, error) { return &pgRecordConn{r: r}, nil }
func (r *pgRecordDriver) Driver() driver.Driver                        { return nil }

func (r *pgRecordDriver) reset() {
	r.mu.Lock()
	r.execs = nil
	r.mu.Unlock()
}

func (r *pgRecordDriver) snapshot() []recordedExec {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedExec, len(r.execs))
	copy(out, r.execs)
	return out
}

type pgRecordConn struct{ r *pgRecordDriver }

func (c *pgRecordConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unsupported") }
func (c *pgRecordConn) Close() error                        { return nil }
func (c *pgRecordConn) Begin() (driver.Tx, error)           { return &pgRecordTx{}, nil }
func (c *pgRecordConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &pgRecordTx{}, nil
}
func (c *pgRecordConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.r.mu.Lock()
	c.r.execs = append(c.r.execs, recordedExec{query: query, args: vals})
	aff := c.r.rowsAffect
	c.r.mu.Unlock()
	return driver.RowsAffected(aff), nil
}
func (c *pgRecordConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.r.queryFail != nil {
		return nil, c.r.queryFail
	}
	return &pgEmptyRows{}, nil
}

type pgRecordTx struct{}

func (*pgRecordTx) Commit() error   { return nil }
func (*pgRecordTx) Rollback() error { return nil }

type pgEmptyRows struct{}

func (*pgEmptyRows) Columns() []string              { return []string{"v"} }
func (*pgEmptyRows) Close() error                   { return nil }
func (*pgEmptyRows) Next([]driver.Value) error      { return io.EOF }

func newRecordedPGDB(t *testing.T, queryFail error, rowsAffect int64) (*DB, *pgRecordDriver) {
	t.Helper()
	rec := &pgRecordDriver{queryFail: queryFail, rowsAffect: rowsAffect}
	raw := sql.OpenDB(rec)
	t.Cleanup(func() { _ = raw.Close() })
	conn := &sqlConn{DB: raw, pg: true}
	return &DB{db: conn, q: conn, pg: true}, rec
}

func TestPGAdvisoryLockHierarchyAndGlobalPortLocks(t *testing.T) {
	ctx := context.Background()
	db, rec := newRecordedPGDB(t, sql.ErrNoRows, 1)

	// 1. Global DB.Tx takes EXCLUSIVE(pgTxLockKey) only.
	must(t, db.Tx(ctx, func(store.Store) error { return nil }))
	got := rec.snapshot()
	if len(got) != 1 || got[0].query != "SELECT pg_advisory_xact_lock($1)" || got[0].args[0] != pgTxLockKey {
		t.Fatalf("DB.Tx locks = %+v, want exclusive pgTxLockKey", got)
	}

	// 2. Org-scoped tx takes SHARED(pgTxLockKey) FIRST, then EXCLUSIVE(pgOrgTxLockKey(org)).
	rec.reset()
	orgID := "org_alpha"
	os := db.Org(orgID).(*orgStore)
	must(t, os.tx(ctx, func(*orgStore) error { return nil }))
	got = rec.snapshot()
	if len(got) != 2 ||
		got[0].query != "SELECT pg_advisory_xact_lock_shared($1)" || got[0].args[0] != pgTxLockKey ||
		got[1].query != "SELECT pg_advisory_xact_lock($1)" || got[1].args[0] != pgOrgTxLockKey(orgID) {
		t.Fatalf("orgStore.tx locks = %+v, want shared(global) then exclusive(org)", got)
	}

	// 3. Cross-org port operations serialize under EXCLUSIVE(pgTxLockKey), never per-org shared lock.
	portCases := []struct {
		name string
		call func() error
	}{
		{"SetServicePublicPorts", func() error {
			return db.Org(orgID).SetServicePublicPorts(ctx, "svc_1", nil)
		}},
		{"HoldPublicPort", func() error {
			return db.Org(orgID).HoldPublicPort(ctx, &core.PublicPortHold{
				InstanceID: "ins_1", NodeID: "nod_1", Protocol: core.PublicPortTCP, HostPort: 9000, ContainerPort: 8080,
			})
		}},
		{"SetExternalAccess", func() error {
			return db.Org(orgID).SetExternalAccess(ctx, &store.ExternalAccess{
				ServiceID: "svc_1", Enabled: true, Port: 15432, NodeID: "nod_1",
			})
		}},
		{"SetExternalIngressNodes", func() error {
			return db.Org(orgID).SetExternalIngressNodes(ctx, "svc_1", []string{"nod_1"})
		}},
		{"HoldExternalPort", func() error {
			return db.Org(orgID).HoldExternalPort(ctx, &store.ExternalHold{
				InstanceID: "ins_1", NodeID: "nod_1", Port: 15432, ContainerPort: 5432,
			})
		}},
	}
	for _, tc := range portCases {
		t.Run(tc.name, func(t *testing.T) {
			rec.reset()
			_ = tc.call() // fails after lock on stubbed lookup; we assert the lock acquired first
			got := rec.snapshot()
			if len(got) == 0 || got[0].query != "SELECT pg_advisory_xact_lock($1)" || got[0].args[0] != pgTxLockKey {
				t.Fatalf("%s first lock = %+v, want exclusive pgTxLockKey", tc.name, got)
			}
			for _, ex := range got {
				if strings.Contains(ex.query, "pg_advisory_xact_lock_shared") {
					t.Fatalf("%s unexpectedly used shared lock: %+v", tc.name, got)
				}
			}
		})
	}
}

func TestPGAppendBuildLogUsesTxCastAndOrgWhere(t *testing.T) {
	ctx := context.Background()
	db, rec := newRecordedPGDB(t, nil, 1)
	orgID := "org_logs"

	// Normal chunk (< BuildLogCap)
	must(t, db.Org(orgID).AppendBuildLog(ctx, "dep_1", []byte("hello\n")))
	got := rec.snapshot()
	if len(got) != 3 {
		t.Fatalf("expected 2 lock queries + 1 upsert, got %d: %+v", len(got), got)
	}
	if got[0].query != "SELECT pg_advisory_xact_lock_shared($1)" || got[0].args[0] != pgTxLockKey {
		t.Fatalf("first lock = %+v", got[0])
	}
	if got[1].query != "SELECT pg_advisory_xact_lock($1)" || got[1].args[0] != pgOrgTxLockKey(orgID) {
		t.Fatalf("second lock = %+v", got[1])
	}
	q := got[2].query
	if !strings.Contains(q, "FROM CAST(octet_length(build_logs.log) + octet_length(excluded.log) - $5 + 1 AS integer)") {
		t.Fatalf("missing explicit integer CAST in PG substring: %s", q)
	}
	if !strings.Contains(q, "WHERE build_logs.org_id = excluded.org_id") {
		t.Fatalf("missing org_id conflict guard in PG AppendBuildLog: %s", q)
	}

	// Oversized chunk (>= BuildLogCap) also runs inside s.tx with org_id guard.
	rec.reset()
	big := make([]byte, BuildLogCap+16)
	must(t, db.Org(orgID).AppendBuildLog(ctx, "dep_1", big))
	got = rec.snapshot()
	if len(got) != 3 || got[0].query != "SELECT pg_advisory_xact_lock_shared($1)" || got[1].query != "SELECT pg_advisory_xact_lock($1)" {
		t.Fatalf("big chunk locks = %+v", got)
	}
	if !strings.Contains(got[2].query, "WHERE build_logs.org_id = excluded.org_id") {
		t.Fatalf("missing org_id conflict guard for big chunk: %s", got[2].query)
	}
}
