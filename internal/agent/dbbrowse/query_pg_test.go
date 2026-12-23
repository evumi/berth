package dbbrowse

import (
	"context"
	"net/url"
	"os"
	"runtime"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Needs a PostgreSQL server like the store suite does, for example
// BERTH_TEST_PG_DSN=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable.
func TestPostgresQueryLimitsAgainstRealServer(t *testing.T) {
	dsn := os.Getenv("BERTH_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("BERTH_TEST_PG_DSN is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	env := map[string]string{"POSTGRES_USER": u.User.Username(), "POSTGRES_PASSWORD": pw, "POSTGRES_DB": u.Path[1:]}
	run := func(sql string) (*QueryResult, error) {
		out := &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Columns: []string{}, Rows: [][]*string{}, Mode: "read"}}
		return out, queryPostgres(context.Background(), u.Host, env, &agentpb.DatabaseQuery{Sql: sql}, out)
	}
	// A 1 GB value must be refused before it is read into memory.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = run("SELECT repeat('x', 1000000000)")
	runtime.ReadMemStats(&after)
	if !resultTooLarge(err) {
		t.Fatalf("err = %v, want a too-large result", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
		t.Fatalf("allocated %d MiB for one oversized value", got>>20)
	}
	// 2000 rows of 5 KB are 10 MB: the rows that fit are returned, not an error.
	out, err := run("SELECT repeat('x', 5000) FROM generate_series(1, 2000)")
	if err != nil || !out.Truncated || len(out.Rows) == 0 || len(out.Rows) >= QueryMaxRows {
		t.Fatalf("rows=%d truncated=%v err=%v", len(out.Rows), out.Truncated, err)
	}
}
