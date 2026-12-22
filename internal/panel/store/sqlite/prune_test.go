package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// pruneReference are the single-statement deletes that chunking replaced.
var pruneReference = []string{
	`DELETE FROM metrics WHERE at < ?`,
	`DELETE FROM node_metrics WHERE at < ?`,
	`DELETE FROM http_metrics WHERE at < ?`,
}

// countingQuerier counts autocommit writes, each of which is its own transaction.
type countingQuerier struct {
	querier
	execs int
	after func()
}

func (c *countingQuerier) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	res, err := c.querier.ExecContext(ctx, q, args...)
	c.execs++
	if c.after != nil {
		c.after()
	}
	return res, err
}

// seedPrune fills the three pruned tables unevenly, several chunks past the cutoff in two.
func seedPrune(t *testing.T, db *DB, g *graph, cutoff int64) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(5, 6))
	must(t, db.atomic(ctx, func(d *DB) error {
		for i := range 3*pruneChunk + 123 {
			at := cutoff + int64(rng.IntN(5*pruneChunk)-4*pruneChunk)
			if i < 2 {
				at = cutoff - int64(i) // the boundary itself is kept
			}
			if _, err := d.q.ExecContext(ctx, `INSERT INTO metrics(org_id, instance_id, at) VALUES (?,?,?) ON CONFLICT DO NOTHING`,
				g.org.ID, fmt.Sprintf("seed_%d", i%7), at); err != nil {
				return err
			}
			if i%2 == 0 {
				if _, err := d.q.ExecContext(ctx, `INSERT INTO node_metrics(node_id, at) VALUES (?,?) ON CONFLICT DO NOTHING`,
					fmt.Sprintf("nod_%d", i%3), at); err != nil {
					return err
				}
			}
			if i%11 == 0 {
				if _, err := d.q.ExecContext(ctx, `INSERT INTO http_metrics(org_id, service_id, environment_id, node_id, router, at, last_sample, seconds, statuses)
					VALUES (?,?,?,?,?,?,?,1,'{}') ON CONFLICT DO NOTHING`,
					g.org.ID, g.service.ID, g.prod.ID, "nod_1", fmt.Sprintf("r%d", i%2), at, at); err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

func prunedKeys(t *testing.T, db *DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'm ' || instance_id || ' ' || at FROM metrics`,
		`SELECT 'n ' || node_id || ' ' || at FROM node_metrics`,
		`SELECT 'h ' || router || ' ' || at FROM http_metrics`,
	} {
		rows, err := db.q.QueryContext(context.Background(), q)
		must(t, err)
		for rows.Next() {
			var s string
			must(t, rows.Scan(&s))
			out = append(out, s)
		}
		must(t, rows.Err())
		rows.Close()
	}
	slices.Sort(out)
	return out
}

func TestPruneMetricsInChunks(t *testing.T) {
	ctx := context.Background()
	cutoff := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ref, db := openTest(t), openTest(t)
	seedPrune(t, ref, buildGraph(t, ref, "alpha", 1), ts(cutoff))
	seedPrune(t, db, buildGraph(t, db, "alpha", 1), ts(cutoff))
	for _, q := range pruneReference {
		_, err := ref.q.ExecContext(ctx, q, ts(cutoff))
		must(t, err)
	}
	counting := &countingQuerier{querier: db.q}
	sys := &systemStore{d: &DB{db: db.db, q: counting, pg: db.pg}}
	must(t, sys.PruneMetrics(ctx, cutoff))
	// buildGraph's own samples are stamped with the wall clock, after the cutoff in both.
	strip := func(keys []string) []string {
		return slices.DeleteFunc(keys, func(k string) bool { return !strings.Contains(k, " seed_") && strings.HasPrefix(k, "m ") })
	}
	got, want := strip(prunedKeys(t, db)), strip(prunedKeys(t, ref))
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("kept %d rows, single statement keeps %d", len(got), len(want))
	}
	if counting.execs <= len(pruneQueries) {
		t.Fatalf("%d statements: the backlog was not split into chunks", counting.execs)
	}
}

func TestPruneMetricsStopsWithContext(t *testing.T) {
	cutoff := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	db := openTest(t)
	seedPrune(t, db, buildGraph(t, db, "alpha", 1), ts(cutoff))
	before := len(prunedKeys(t, db))
	ctx, cancel := context.WithCancel(context.Background())
	counting := &countingQuerier{querier: db.q, after: cancel}
	sys := &systemStore{d: &DB{db: db.db, q: counting, pg: db.pg}}
	if err := sys.PruneMetrics(ctx, cutoff); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if counting.execs != 1 {
		t.Fatalf("%d statements after the context ended", counting.execs)
	}
	// The first chunk committed on its own.
	if got := before - len(prunedKeys(t, db)); got != pruneChunk {
		t.Fatalf("deleted %d rows, want %d", got, pruneChunk)
	}
}

func TestPruneQueriesUseIndexes(t *testing.T) {
	skipPG(t)
	db := openTest(t)
	for _, q := range append(slices.Clone(pruneQueries), pruneEdgeTraffic) {
		for _, step := range explain(t, db, q, 0, pruneChunk) {
			if strings.HasPrefix(step, "SCAN ") && !strings.Contains(step, "INDEX") {
				t.Fatalf("%s: %s", q, step)
			}
		}
	}
}
