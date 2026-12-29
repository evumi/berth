// Package sqlite implements store.Store on SQLite (modernc.org/sqlite, pure Go).
//
// Every OrgStore query carries `org_id = ?`. Methods that reference a parent object (a
// deployment's service, a variable's environment, ...) load that parent through the same org
// first, so an ID from another org is core.ErrNotFound and never ends up attached to a row of
// this org.
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// migrationsPG is the PostgreSQL schema history; see dialect.go.
//
//go:embed migrations_pg/*.sql
var migrationPGFS embed.FS

// BuildLogCap is the maximum persisted build log per deployment; older bytes are dropped.
const BuildLogCap = 1 << 20

// querier is what *sqlConn and *sqlTx have in common.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	PrepareContext(ctx context.Context, query string) (*sqlStmt, error)
}

// DB is the SQLite store. It is safe for concurrent use.
type DB struct {
	db     *sqlConn
	readDB *sqlConn
	q      querier
	inTx   bool
	pg     bool   // PostgreSQL instead of SQLite
	path   string // SQLite database file; empty for in-memory databases and PostgreSQL
	spN    int    // savepoint counter within this transaction
}

var _ store.Store = (*DB)(nil)

// Connection pool bounds (see Open).
const (
	connIdleTime = 5 * time.Minute
)

// readMaxConns is capped: each reader holds its own page cache, and a host with many cores does
// not need one per core.
func readMaxConns() int {
	return min(max(4, runtime.NumCPU()), 8)
}

// isMemorySQLitePath reports whether path opens a per-connection in-memory or temporary SQLite
// database (`""`, `":memory:"`, or `mode=memory`). Such databases cannot share state across
// separate sql.DB pools without shared-cache lock hazards, so they stay on a single pool.
func isMemorySQLitePath(path string) bool {
	if path == "" || path == ":memory:" {
		return true
	}
	lower := strings.ToLower(path)
	return strings.HasPrefix(lower, "file::memory:") || strings.Contains(lower, "mode=memory")
}

// uriPath escapes the characters a SQLite URI filename reads as syntax: a '#' or '?' in a
// directory name otherwise cuts the path short and opens another file.
func uriPath(p string) string {
	return strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(p)
}

// Open opens (creating if needed) the database at path and applies pending migrations.
// File-backed SQLite databases split into a dedicated single-connection writer pool and a
// concurrent query_only reader pool so reads never queue behind writer transactions.
func Open(path string) (*DB, error) {
	wv := url.Values{}
	wv.Add("_pragma", "busy_timeout(10000)")
	wv.Add("_pragma", "journal_mode(WAL)")
	wv.Add("_pragma", "foreign_keys(1)")
	// A committed task transition must survive an OS crash before we discard agent evidence.
	wv.Add("_pragma", "synchronous(FULL)")
	wv.Add("_pragma", "cache_size(-32000)")
	wv.Add("_pragma", "temp_store(MEMORY)")
	// IMMEDIATE avoids SQLITE_BUSY on read->write lock upgrades, which busy_timeout cannot fix.
	wv.Add("_txlock", "immediate")
	wdb, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+wv.Encode())
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	wdb.SetMaxOpenConns(1)
	wdb.SetMaxIdleConns(1)
	wdb.SetConnMaxIdleTime(connIdleTime)

	writeConn := &sqlConn{DB: wdb, single: true}
	d := &DB{db: writeConn, q: writeConn}
	if err := d.migrate(context.Background()); err != nil {
		_ = wdb.Close()
		return nil, err
	}

	if !isMemorySQLitePath(path) {
		rv := url.Values{}
		rv.Add("_pragma", "busy_timeout(10000)")
		rv.Add("_pragma", "journal_mode(WAL)")
		rv.Add("_pragma", "query_only(1)")
		rv.Add("_pragma", "cache_size(-8000)")
		rv.Add("_pragma", "temp_store(MEMORY)")
		rdb, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+rv.Encode())
		if err != nil {
			_ = wdb.Close()
			return nil, fmt.Errorf("open sqlite reader: %w", err)
		}
		rmax := readMaxConns()
		rdb.SetMaxOpenConns(rmax)
		// database/sql keeps 2 idle connections by default: every burst of more concurrent queries
		// (background loops waking together) closed the extra ones, and the next burst reopened
		// them, re-reading the whole schema each time (most of an idle panel's CPU). Keep them, but
		// close one unused for connIdleTime so a quiet panel holds only what it still uses.
		rdb.SetMaxIdleConns(rmax)
		rdb.SetConnMaxIdleTime(connIdleTime)
		readConn := &sqlConn{DB: rdb}
		d.path = path
		d.readDB = readConn
		d.q = &splitConn{write: writeConn, read: readConn}
	}
	return d, nil
}

func (d *DB) Close() error {
	var rerr error
	if d.readDB != nil && d.readDB != d.db {
		rerr = d.readDB.Close()
	}
	werr := d.db.Close()
	return errors.Join(rerr, werr)
}

func (d *DB) Org(orgID string) store.OrgStore { return &orgStore{d: d, org: orgID} }

func (d *DB) System() store.SystemStore { return &systemStore{d: d} }

// Tx runs fn in one IMMEDIATE transaction. Nested calls reuse the outer transaction.
func (d *DB) Tx(ctx context.Context, fn func(store.Store) error) error {
	return d.atomic(ctx, func(t *DB) error { return fn(t) })
}

func (d *DB) atomic(ctx context.Context, fn func(*DB) error) error {
	return d.atomicKey(ctx, pgTxLockKey, fn)
}

func (d *DB) atomicKey(ctx context.Context, lockKey int64, fn func(*DB) error) error {
	if d.inTx {
		return fn(d)
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	// A panic in fn must not keep the only writer connection. After Commit this does nothing.
	defer func() { _ = tx.Rollback() }()
	if d.db.single {
		id := goroutineID()
		d.db.txOwner.Store(id)
		// The next transaction may already own the connection once this one has committed.
		defer d.db.txOwner.CompareAndSwap(id, 0)
	}
	t := &DB{db: d.db, readDB: d.readDB, q: tx, inTx: true, pg: d.pg, path: d.path}
	if d.pg {
		// SQLite's IMMEDIATE transactions run one writer at a time, and the store's
		// read-then-write sequences rely on it. Mirror that on PostgreSQL with a two-level
		// advisory lock hierarchy:
		//   - global/system/cross-org transactions take EXCLUSIVE(pgTxLockKey)
		//   - org-scoped transactions take SHARED(pgTxLockKey), then EXCLUSIVE(orgKey)
		// Disjoint orgs run concurrently, same-org writes serialize, and global writes
		// strictly exclude all org-scoped writes with no lock-order inversion.
		if lockKey == pgTxLockKey {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?)`, pgTxLockKey); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("lock: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(?)`, pgTxLockKey); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("lock: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?)`, lockKey); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("lock: %w", err)
			}
		}
	}
	if err := fn(t); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// migrationAliases maps a migration's current name to the names it had on main before it was
// renamed. A database that recorded an old name already ran it. Never rename a migration once it
// is on main (see migrations/README); this table only repairs the renames that happened.
var migrationAliases = map[string][]string{
	// shipped as 0008 in def758a, renamed one commit later (cb5aff5)
	"0009_preview_protection": {"0008_preview_protection"},
	// Local Worker previews used 0032 before storage_custom occupied that number on main.
	"0033_workers": {"0032_workers"},
}

func (d *DB) migrate(ctx context.Context) error {
	if d.pg {
		// Panels starting together must not run the same migration twice.
		conn, err := d.db.Conn(ctx)
		if err != nil {
			return fmt.Errorf("migrations lock: %w", err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, pgMigrateLockKey); err != nil {
			return fmt.Errorf("migrations lock: %w", err)
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, pgMigrateLockKey)
	}
	if _, err := d.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		return fmt.Errorf("migrations table: %w", err)
	}
	fsys, dir := fs.FS(migrationFS), "migrations"
	if d.pg {
		fsys, dir = migrationPGFS, "migrations_pg"
	}
	names, err := fs.Glob(fsys, dir+"/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	// One read instead of a transaction per migration: every open of an up-to-date database
	// (each panel start, each test) otherwise paid ~100 IMMEDIATE transactions. A pending
	// migration is still re-checked inside its own transaction below.
	applied, err := d.appliedMigrations(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		version := strings.TrimSuffix(strings.TrimPrefix(name, dir+"/"), ".sql")
		if applied[version] {
			continue
		}
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		err = d.atomic(ctx, func(t *DB) error {
			var n int
			if err := t.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return nil
			}
			for _, old := range migrationAliases[version] {
				if err := t.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, old).Scan(&n); err != nil {
					return err
				}
				if n > 0 { // applied under its old name: record the current one, do not run it again
					_, err := t.q.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, version, time.Now().UnixNano())
					return err
				}
			}
			if _, err := t.q.ExecContext(ctx, string(body)); err != nil {
				return err
			}
			if d.pg {
				_, err := t.q.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, version, time.Now().UnixNano())
				return err
			}
			if version == "0046_service_dns" {
				if err := t.backfillServiceDNS(ctx); err != nil {
					return err
				}
			}
			if version == "0044_environment_dns" {
				if err := t.backfillEnvironmentDNS(ctx); err != nil {
					return err
				}
			}
			if version == "0051_org_https" {
				if err := t.backfillOrgHTTPS(ctx); err != nil {
					return err
				}
			}
			_, err := t.q.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, version, time.Now().UnixNano())
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", version, err)
		}
	}
	// A temporarily downgraded panel may have inserted environments using the column
	// default. Recover those identities too, without changing any assigned code.
	return d.atomic(ctx, func(t *DB) error {
		if err := t.backfillEnvironmentDNS(ctx); err != nil {
			return err
		}
		return t.backfillServiceDNS(ctx)
	})
}

func (d *DB) appliedMigrations(ctx context.Context) (map[string]bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("applied migrations: %w", err)
	}
	defer rows.Close()
	applied := map[string]bool{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("applied migrations: %w", err)
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

// ---- helpers ----

func ts(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromTS(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func now() time.Time { return time.Now().UTC() }

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// mapErr turns driver errors into core sentinels. what names the object for the message.
func mapErr(err error, what string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, core.ErrNotFound)
	}
	if pe, ok := pgError(err); ok {
		switch pe.Code {
		case "23505": // unique_violation
			return fmt.Errorf("%s already exists: %w", what, core.ErrConflict)
		case "23503": // foreign_key_violation
			return fmt.Errorf("%s: referenced object: %w", what, core.ErrNotFound)
		case "23514", "23502": // check_violation, not_null_violation
			return fmt.Errorf("%s: %w", what, core.ErrInvalid)
		}
	}
	if se, ok := errors.AsType[*sqlite.Error](err); ok {
		switch se.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
			return fmt.Errorf("%s already exists: %w", what, core.ErrConflict)
		case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
			return fmt.Errorf("%s: referenced object: %w", what, core.ErrNotFound)
		case sqlite3.SQLITE_CONSTRAINT_CHECK, sqlite3.SQLITE_CONSTRAINT_NOTNULL:
			return fmt.Errorf("%s: %w", what, core.ErrInvalid)
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// affected returns ErrNotFound when an UPDATE/DELETE touched no row.
func affected(res sql.Result, err error, what string) error {
	if err != nil {
		return mapErr(err, what)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%s: %w", what, core.ErrNotFound)
	}
	return nil
}

type scanner interface{ Scan(dest ...any) error }

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}
