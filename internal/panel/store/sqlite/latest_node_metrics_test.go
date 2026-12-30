package sqlite

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// latestNodeMetricsReference is the grouped query the per-node seek replaced.
const latestNodeMetricsReference = `SELECT m.node_id, m.at, m.detailed, m.mem_total_mb, m.mem_used_mb, m.workloads_mb, m.buildkit_mb, m.ingress_mb,
	m.proxies_mb, m.registry_mb, m.agent_mb, m.panel_mb, m.system_other_mb, m.headscale_mb
	FROM node_metrics m
	JOIN (SELECT node_id, MAX(at) AS max_at FROM node_metrics WHERE at >= ? GROUP BY node_id) latest
	ON m.node_id = latest.node_id AND m.at = latest.max_at`

// explain returns SQLite's plan, one step per line.
func explain(t *testing.T, db *DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.q.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	must(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		must(t, rows.Scan(&id, &parent, &unused, &detail))
		out = append(out, detail)
	}
	must(t, rows.Err())
	return out
}

func TestLatestNodeMetricsMatchesGroupedQuery(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System().(*systemStore)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	got, err := sys.LatestNodeMetrics(ctx, base)
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("empty table returned %v", got)
	}

	rng := rand.New(rand.NewPCG(1, 2))
	for n := range 17 {
		// Uneven histories: gaps, a single point, and nodes that stopped reporting long ago.
		for range 1 + rng.IntN(40) {
			at := base.Add(time.Duration(rng.IntN(500)) * time.Minute)
			if n%5 == 0 {
				at = at.Add(-48 * time.Hour)
			}
			_, err := db.q.ExecContext(ctx, `INSERT INTO node_metrics(node_id, at, detailed, mem_total_mb, mem_used_mb) VALUES (?,?,?,?,?)
				ON CONFLICT(node_id, at) DO NOTHING`, fmt.Sprintf("nod_%02d", n), ts(at), rng.IntN(2), rng.IntN(9000), rng.IntN(9000))
			must(t, err)
		}
	}
	for _, offset := range []time.Duration{-1000 * time.Hour, -47 * time.Hour, 0, 250 * time.Minute, 498 * time.Minute, 499 * time.Minute, 1000 * time.Hour} {
		since := base.Add(offset)
		pts, err := sys.queryNodeMetrics(ctx, latestNodeMetricsReference, ts(since))
		must(t, err)
		want := map[string]store.NodeMetricPoint{}
		for _, p := range pts {
			want[p.NodeID] = p
		}
		got, err := sys.LatestNodeMetrics(ctx, since)
		must(t, err)
		if !maps.Equal(got, want) {
			t.Fatalf("since %s:\ngot  %+v\nwant %+v", since, got, want)
		}
	}
}

func TestLatestNodeMetricsSeeksPerNode(t *testing.T) {
	skipPG(t)
	db := openTest(t)
	plan := explain(t, db, latestNodeMetricsQuery, 0)
	for _, step := range plan {
		if strings.HasPrefix(step, "SCAN node_metrics") || strings.HasPrefix(step, "SCAN m ") || step == "SCAN m" {
			t.Fatalf("reads the whole table:\n%s", strings.Join(plan, "\n"))
		}
	}
}
