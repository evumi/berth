package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"net/url"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
)

// Advisory lock keys ("berth" in ASCII, then a purpose). Panels sharing one database use them
// to serialize write transactions and schema migrations.
const (
	pgTxLockKey      int64 = 0x6265727468_01
	pgMigrateLockKey int64 = 0x6265727468_02
	pgWriterLockKey  int64 = 0x6265727468_03
)

// pgOrgTxLockKey derives a per-org advisory lock key disjoint from the fixed system keys above
// (bit 62 is set here and clear on all fixed keys), so concurrent org transactions do not block
// each other on PostgreSQL.
func pgOrgTxLockKey(orgID string) int64 {
	if orgID == "" {
		return pgTxLockKey
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte("berth-org-tx:"))
	_, _ = h.Write([]byte(orgID))
	return int64((h.Sum64() &^ (uint64(1) << 63)) | (uint64(1) << 62))
}

// pgMaxConns bounds the pool. PostgreSQL's default max_connections is 100; one panel stays well
// below it and leaves room for other panels and tools.
const pgMaxConns = 16

// IsPostgresURL reports whether s names a PostgreSQL database (as opposed to a SQLite path).
func IsPostgresURL(s string) bool {
	return strings.HasPrefix(s, "postgres://") || strings.HasPrefix(s, "postgresql://")
}

// OpenPostgres opens the PostgreSQL database at url and applies pending migrations.
func OpenPostgres(dsn string) (*DB, error) {
	if !IsPostgresURL(dsn) {
		return nil, fmt.Errorf("database url must start with postgres:// or postgresql://")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", redactDSN(err, dsn))
	}
	db.SetMaxOpenConns(pgMaxConns)
	db.SetMaxIdleConns(pgMaxConns)
	db.SetConnMaxIdleTime(connIdleTime)
	pingCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to postgres: %w", redactDSN(err, dsn))
	}
	conn := &sqlConn{DB: db, pg: true}
	d := &DB{db: conn, q: conn, pg: true}
	if err := d.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return d, nil
}

// Postgres reports whether the store runs on PostgreSQL.
func (d *DB) Postgres() bool { return d.pg }

// redactDSN keeps the password out of an error that might echo the connection string.
func redactDSN(err error, dsn string) error {
	u, perr := url.Parse(dsn)
	if perr != nil || u.User == nil {
		return err
	}
	if pw, ok := u.User.Password(); ok && pw != "" {
		return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), pw, "***"))
	}
	return err
}

// AcquireSingleWriter makes this process the one panel writing to the database. Only one panel
// may run on a database: its loops (deploys, routes, scheduler, retention) assume they are
// alone. On SQLite the data directory's lock file does this and the call is a no-op. On
// PostgreSQL it takes a session advisory lock on a connection held until release; a second
// panel on the same database fails at start. lost is closed if that connection breaks (the
// lock is then gone and the caller should stop).
func (d *DB) AcquireSingleWriter(ctx context.Context) (release func(), lost <-chan struct{}, err error) {
	if !d.pg {
		return func() {}, nil, nil
	}
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("writer lock: %w", err)
	}
	var ok bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, pgWriterLockKey).Scan(&ok); err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("writer lock: %w", err)
	}
	if !ok {
		conn.Close()
		return nil, nil, fmt.Errorf("another panel is already running on this database (advisory lock %#x is held); only one panel may write to it", pgWriterLockKey)
	}
	stop := make(chan struct{})
	gone := make(chan struct{})
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := conn.PingContext(pctx)
				cancel()
				if err != nil {
					close(gone)
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, pgWriterLockKey)
		conn.Close()
	}, gone, nil
}
