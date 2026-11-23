package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

// pgDSNEnv names a PostgreSQL server the store suite also runs against, for example
// postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable. The user must be able to create
// and drop databases; every test works in a throwaway database cloned from one migrated template.
// Unset, the suite runs on SQLite only.
const pgDSNEnv = "BERTH_TEST_PG_DSN"

var (
	pgTplOnce sync.Once
	pgTplName string
	pgTplErr  error
	pgSeq     atomic.Int64
)

func TestMain(m *testing.M) {
	code := m.Run()
	if pgTplName != "" {
		if admin, err := sql.Open("pgx", os.Getenv(pgDSNEnv)); err == nil {
			_, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + pgTplName + ` WITH (FORCE)`)
			admin.Close()
		}
	}
	os.Exit(code)
}

func pgEnabled() bool { return os.Getenv(pgDSNEnv) != "" }

// skipPG skips a test that exercises SQLite-only behaviour (files, pragmas, pre-0094 migrations).
func skipPG(t *testing.T) {
	t.Helper()
	if pgEnabled() {
		t.Skip("SQLite-only test")
	}
}

func pgDSNFor(base, db string) string {
	u, err := url.Parse(base)
	if err != nil {
		panic(err)
	}
	u.Path = "/" + db
	return u.String()
}

// openTestPG returns a store on a fresh PostgreSQL database.
func openTestPG(t *testing.T) *DB {
	t.Helper()
	base := os.Getenv(pgDSNEnv)
	ctx := context.Background()
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	pgTplOnce.Do(func() {
		name := fmt.Sprintf("berth_tpl_%d", os.Getpid())
		if _, pgTplErr = admin.ExecContext(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); pgTplErr != nil {
			return
		}
		if _, pgTplErr = admin.ExecContext(ctx, `CREATE DATABASE `+name); pgTplErr != nil {
			return
		}
		pgTplName = name
		var d *DB
		if d, pgTplErr = OpenPostgres(pgDSNFor(base, name)); pgTplErr == nil {
			pgTplErr = d.Close()
		}
	})
	if pgTplErr != nil {
		t.Fatal(pgTplErr)
	}
	name := fmt.Sprintf("berth_t_%d_%d", os.Getpid(), pgSeq.Add(1))
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+name+` TEMPLATE `+pgTplName); err != nil {
		t.Fatal(err)
	}
	db, err := OpenPostgres(pgDSNFor(base, name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		a, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer a.Close()
		_, _ = a.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`)
	})
	return db
}

// newRawDB wraps a hand-opened SQLite handle (migration tests start from an old schema).
func newRawDB(raw *sql.DB) *DB {
	c := &sqlConn{DB: raw}
	return &DB{db: c, q: c}
}
