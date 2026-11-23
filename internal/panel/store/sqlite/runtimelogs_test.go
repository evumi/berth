package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func logLine(g *graph, at time.Time, stderr bool, text string) core.RuntimeLogLine {
	return core.RuntimeLogLine{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, DeploymentID: g.deployment.ID,
		InstanceID: g.instance.ID, NodeID: "nod_x", At: at, Stderr: stderr, Line: text}
}

// addRuntimeLogCrossTenantCases covers RuntimeLogStore for TestCrossTenant.
func addRuntimeLogCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(t *testing.T)) {
	ctx := context.Background()
	oa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	now := time.Now().UTC()
	must(t, oa.AppendRuntimeLogs(ctx, []core.RuntimeLogLine{logLine(a, now, false, "alpha secret line")}, now))
	aLines, err := oa.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: a.service.ID, EnvironmentID: a.prod.ID})
	must(t, err)
	if len(aLines) != 1 {
		t.Fatalf("org A lines = %d", len(aLines))
	}
	drain := &core.LogDrain{ID: "ldr_alpha", Name: "otel", Protocol: core.LogDrainHTTP, Endpoint: "https://otel.example.com/v1/logs", Enabled: true}
	must(t, oa.CreateLogDrain(ctx, drain, store.SealedSecret{Cipher: []byte("c"), Nonce: []byte("n")}))
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	cases["AppendRuntimeLogs"] = func(t *testing.T) {
		// B writing a line for A's service or A's environment writes nothing anywhere.
		mixed := logLine(b, now, false, "intrude")
		mixed.EnvironmentID = a.prod.ID
		must(t, sb.AppendRuntimeLogs(ctx, []core.RuntimeLogLine{logLine(a, now, false, "intrude"), mixed}, now))
		got, err := oa.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: a.service.ID, EnvironmentID: a.prod.ID})
		must(t, err)
		if len(got) != 1 || got[0].Line != "alpha secret line" {
			t.Fatalf("org A lines after intrusion = %+v", got)
		}
		got, err = sb.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: b.service.ID, EnvironmentID: a.prod.ID})
		must(t, err)
		if len(got) != 0 {
			t.Fatalf("org B stored a line in A's environment: %+v", got)
		}
	}
	cases["RuntimeLogs"] = func(t *testing.T) {
		got, err := sb.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: a.service.ID, EnvironmentID: a.prod.ID})
		must(t, err)
		if len(got) != 0 {
			t.Fatalf("org B reads A's logs: %+v", got)
		}
	}
	cases["RuntimeLogLine"] = func(t *testing.T) { _, e := sb.RuntimeLogLine(ctx, aLines[0].ID); notFound(t, e) }
	cases["LogDrains"] = func(t *testing.T) {
		l, err := sb.LogDrains(ctx)
		must(t, err)
		if len(l) != 0 {
			t.Fatalf("org B lists A's drains: %+v", l)
		}
	}
	cases["LogDrain"] = func(t *testing.T) { _, e := sb.LogDrain(ctx, drain.ID); notFound(t, e) }
	cases["LogDrainHeaders"] = func(t *testing.T) { _, e := sb.LogDrainHeaders(ctx, drain.ID); notFound(t, e) }
	cases["CreateLogDrain"] = func(t *testing.T) {
		// A project of another org cannot be a drain's scope.
		d := &core.LogDrain{ID: "ldr_bravo", Name: "x", Protocol: core.LogDrainHTTP, Endpoint: "https://x.example.com", ProjectIDs: []string{a.project.ID}}
		notFound(t, sb.CreateLogDrain(ctx, d, store.SealedSecret{}))
	}
	cases["UpdateLogDrain"] = func(t *testing.T) {
		d := *drain
		d.Endpoint = "https://evil.example.com"
		notFound(t, sb.UpdateLogDrain(ctx, &d, nil))
		got, err := oa.LogDrain(ctx, drain.ID)
		must(t, err)
		if got.Endpoint != drain.Endpoint {
			t.Fatal("cross-org update changed the drain")
		}
	}
	cases["DeleteLogDrain"] = func(t *testing.T) {
		notFound(t, sb.DeleteLogDrain(ctx, drain.ID))
		if _, err := oa.LogDrain(ctx, drain.ID); err != nil {
			t.Fatalf("cross-org delete removed the drain: %v", err)
		}
	}
	cases["PutLogDrainDelivery"] = func(t *testing.T) {
		must(t, sb.PutLogDrainDelivery(ctx, drain.ID, time.Time{}, now, "auth"))
		got, err := oa.LogDrain(ctx, drain.ID)
		must(t, err)
		if got.LastErrorClass != "" {
			t.Fatal("cross-org delivery update changed the drain")
		}
	}
}

func TestRuntimeLogsFilterAndPaging(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	var lines []core.RuntimeLogLine
	for i := range 10 {
		l := logLine(g, base.Add(time.Duration(i)*time.Second), i%2 == 1, "line "+string(rune('a'+i)))
		if i >= 5 {
			l.InstanceID, l.NodeID = "ins_other", "nod_y"
		}
		lines = append(lines, l)
	}
	// Same timestamp twice: the id breaks the tie.
	lines = append(lines, logLine(g, base.Add(9*time.Second), false, "tie"))
	must(t, os.AppendRuntimeLogs(ctx, lines, base))

	all, err := os.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: g.service.ID, EnvironmentID: g.prod.ID})
	must(t, err)
	if len(all) != 11 || all[0].Line != "tie" || all[1].Line != "line j" || all[10].Line != "line a" {
		t.Fatalf("newest first order wrong: %v", texts(all))
	}
	// Keyset pages cover everything exactly once.
	var paged []core.RuntimeLogLine
	var cur store.RuntimeLogCursor
	for {
		p, err := os.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Limit: 3, Before: cur})
		must(t, err)
		if len(p) == 0 {
			break
		}
		paged = append(paged, p...)
		last := p[len(p)-1]
		cur = store.RuntimeLogCursor{At: last.At, ID: last.ID}
	}
	if strings.Join(texts(paged), ",") != strings.Join(texts(all), ",") {
		t.Fatalf("paging %v != %v", texts(paged), texts(all))
	}
	yes := true
	cases := []struct {
		name string
		f    store.RuntimeLogFilter
		want int
	}{
		{"time window", store.RuntimeLogFilter{From: base.Add(2 * time.Second), To: base.Add(4 * time.Second)}, 2},
		{"stderr", store.RuntimeLogFilter{Stderr: &yes}, 5},
		{"instance", store.RuntimeLogFilter{InstanceID: "ins_other"}, 5},
		{"node", store.RuntimeLogFilter{NodeID: "nod_x"}, 6},
		{"received window hides old", store.RuntimeLogFilter{ReceivedSince: base.Add(time.Second)}, 0},
		{"other environment", store.RuntimeLogFilter{EnvironmentID: g.preview.ID}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := c.f
			f.ServiceID = g.service.ID
			if f.EnvironmentID == "" {
				f.EnvironmentID = g.prod.ID
			}
			got, err := os.RuntimeLogs(ctx, f)
			must(t, err)
			if len(got) != c.want {
				t.Fatalf("got %d lines %v, want %d", len(got), texts(got), c.want)
			}
		})
	}
	// Ascending after a cursor gives the following context.
	mid := all[5]
	after, err := os.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Asc: true,
		After: store.RuntimeLogCursor{At: mid.At, ID: mid.ID}, Limit: 2})
	must(t, err)
	if len(after) != 2 || after[0].Line != all[4].Line {
		t.Fatalf("ascending context %v", texts(after))
	}
	cursors, err := db.System().RuntimeLogCursors(ctx)
	must(t, err)
	if !cursors["ins_other"].Equal(base.Add(9*time.Second)) || !cursors[g.instance.ID].Equal(base.Add(9*time.Second)) {
		t.Fatalf("cursors %v", cursors)
	}
}

func texts(ls []core.RuntimeLogLine) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.Line
	}
	return out
}

func TestRuntimeLogsRetention(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	now := time.Now().UTC()
	old := now.Add(-8 * 24 * time.Hour)
	must(t, db.Org(a.org.ID).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{logLine(a, old, false, "expired")}, old))
	var fresh []core.RuntimeLogLine
	for i := range 10 {
		fresh = append(fresh, logLine(a, now.Add(time.Duration(i)*time.Millisecond), false, strings.Repeat("x", 72)))
	}
	must(t, db.Org(a.org.ID).AppendRuntimeLogs(ctx, fresh, now))
	must(t, db.Org(b.org.ID).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{logLine(b, now, false, "bravo")}, now))

	// Each fresh line counts 72+128 = 200 bytes: a 1000-byte service budget keeps the newest 5.
	n, err := db.System().PruneRuntimeLogs(ctx, store.RuntimeLogRetention{ReceivedBefore: now.Add(-7 * 24 * time.Hour), ServiceMaxBytes: 1000, OrgMaxBytes: 1 << 20})
	must(t, err)
	if n != 6 {
		t.Fatalf("pruned %d, want 6 (1 expired + 5 over budget)", n)
	}
	got, err := db.Org(a.org.ID).RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: a.service.ID, EnvironmentID: a.prod.ID})
	must(t, err)
	if len(got) != 5 || !got[0].At.Equal(fresh[9].At) || !got[4].At.Equal(fresh[5].At) {
		t.Fatalf("kept %v", got)
	}
	// The org budget trims org B only when it is over its own budget.
	_, err = db.System().PruneRuntimeLogs(ctx, store.RuntimeLogRetention{OrgMaxBytes: 600})
	must(t, err)
	got, _ = db.Org(a.org.ID).RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: a.service.ID, EnvironmentID: a.prod.ID})
	gb, _ := db.Org(b.org.ID).RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: b.service.ID, EnvironmentID: b.prod.ID})
	if len(got) != 3 || len(gb) != 1 {
		t.Fatalf("org budget kept A=%d B=%d", len(got), len(gb))
	}
	// Deleting the service does not touch its history in the request; the next sweep drops it.
	must(t, db.Org(b.org.ID).DeleteService(ctx, b.service.ID))
	if _, err := db.Org(b.org.ID).RuntimeLogLine(ctx, gb[0].ID); err != nil {
		t.Fatalf("delete cascaded into the log table: %v", err)
	}
	_, err = db.System().PruneRuntimeLogs(ctx, store.RuntimeLogRetention{})
	must(t, err)
	if _, err := db.Org(b.org.ID).RuntimeLogLine(ctx, gb[0].ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("line of a deleted service after the sweep: %v", err)
	}
	var usage int
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_log_usage WHERE service_id = ?`, b.service.ID).Scan(&usage))
	if usage != 0 {
		t.Fatal("usage row of a deleted service kept")
	}
}

func TestLogDrainCRUD(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	d := &core.LogDrain{ID: "ldr_1", Name: "grafana", Protocol: core.LogDrainHTTP, Endpoint: "https://otlp.example.com/otlp/v1/logs",
		Headers: []core.LogDrainHeader{{Name: "Authorization", Last4: "abcd"}}, ProjectIDs: []string{g.project.ID}, Enabled: true}
	must(t, os.CreateLogDrain(ctx, d, store.SealedSecret{Cipher: []byte("sealed"), Nonce: []byte("nonce")}))
	dup := *d
	dup.ID = "ldr_2"
	if err := os.CreateLogDrain(ctx, &dup, store.SealedSecret{}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	d.Name, d.IncludeBuildLogs, d.Headers = "renamed", true, nil
	must(t, os.UpdateLogDrain(ctx, d, nil))
	got, err := os.LogDrain(ctx, d.ID)
	must(t, err)
	if got.Name != "renamed" || !got.IncludeBuildLogs || len(got.Headers) != 1 || got.ProjectIDs[0] != g.project.ID {
		t.Fatalf("after update %+v", got)
	}
	sec, err := os.LogDrainHeaders(ctx, d.ID)
	must(t, err)
	if string(sec.Cipher) != "sealed" {
		t.Fatal("headers changed without new headers")
	}
	must(t, os.PutLogDrainDelivery(ctx, d.ID, time.Unix(100, 0), time.Unix(200, 0), "auth"))
	all, err := db.System().AllLogDrains(ctx)
	must(t, err)
	if len(all) != 1 || all[0].LastErrorClass != "auth" || all[0].OrgID != g.org.ID {
		t.Fatalf("all drains %+v", all)
	}
	must(t, os.DeleteLogDrain(ctx, d.ID))
	if _, err := os.LogDrain(ctx, d.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

// usageMatches checks the running totals against the log table.
func usageMatches(t *testing.T, db *DB) {
	t.Helper()
	var bad int
	must(t, db.q.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM (
		SELECT u.org_id, u.service_id, u.environment_id, u.bytes, COALESCE(SUM(l.size_bytes), 0) AS actual
		FROM runtime_log_usage u LEFT JOIN runtime_logs l
		ON l.org_id = u.org_id AND l.service_id = u.service_id AND l.environment_id = u.environment_id
		GROUP BY u.org_id, u.service_id, u.environment_id HAVING u.bytes != COALESCE(SUM(l.size_bytes), 0))`).Scan(&bad))
	if bad != 0 {
		t.Fatalf("%d usage totals differ from the log table", bad)
	}
}

func TestRuntimeLogsPruneInChunksKeepsUsage(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	now := time.Now().UTC()
	old := now.Add(-8 * 24 * time.Hour)
	var expired, fresh []core.RuntimeLogLine
	for i := range 23 {
		expired = append(expired, logLine(g, old.Add(time.Duration(i)*time.Millisecond), false, "old"))
		fresh = append(fresh, logLine(g, now.Add(time.Duration(i)*time.Millisecond), false, strings.Repeat("f", 72)))
	}
	must(t, os.AppendRuntimeLogs(ctx, expired, old))
	must(t, os.AppendRuntimeLogs(ctx, fresh, now))
	usageMatches(t, db)
	n, err := db.System().PruneRuntimeLogs(ctx, store.RuntimeLogRetention{ReceivedBefore: now.Add(-7 * 24 * time.Hour),
		ServiceMaxBytes: 2000, ChunkRows: 4, ChunkPause: time.Microsecond})
	must(t, err)
	// 23 expired, then 200 bytes per fresh line: the 2000-byte budget keeps the newest 10.
	if n != 23+13 {
		t.Fatalf("pruned %d", n)
	}
	got, err := os.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: g.service.ID, EnvironmentID: g.prod.ID})
	must(t, err)
	if len(got) != 10 || !got[9].At.Equal(fresh[13].At) {
		t.Fatalf("kept %d lines", len(got))
	}
	usageMatches(t, db)
	// The org budget works from the same totals.
	_, err = db.System().PruneRuntimeLogs(ctx, store.RuntimeLogRetention{OrgMaxBytes: 1000, ChunkRows: 2, ChunkPause: time.Microsecond})
	must(t, err)
	if got, _ = os.RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: g.service.ID, EnvironmentID: g.prod.ID}); len(got) != 5 {
		t.Fatalf("org budget kept %d", len(got))
	}
	usageMatches(t, db)
	// Deleting an environment leaves its lines to the sweep, too.
	must(t, os.AppendRuntimeLogs(ctx, []core.RuntimeLogLine{{ServiceID: g.service.ID, EnvironmentID: g.preview.ID,
		InstanceID: "ins_p", At: now, Line: "preview"}}, now))
	_, err = db.q.ExecContext(ctx, `DELETE FROM environments WHERE id = ?`, g.preview.ID)
	must(t, err)
	_, err = db.System().PruneRuntimeLogs(ctx, store.RuntimeLogRetention{ChunkRows: 2})
	must(t, err)
	var left int
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_logs WHERE environment_id = ?`, g.preview.ID).Scan(&left))
	if left != 0 {
		t.Fatalf("%d lines of a deleted environment left", left)
	}
	usageMatches(t, db)
}

func TestWriteRuntimeLogsOneTransactionOrgScoped(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	now := time.Now().UTC()
	must(t, db.Org(a.org.ID).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{logLine(a, now, false, "first")}, now))
	sys := logLine(a, now.Add(time.Hour), true, "[berth] 3 log lines were dropped: x")
	sys.System, sys.InstanceID = true, ""
	bad := logLine(a, now, false, "bad \xff utf8")
	err := db.System().WriteRuntimeLogs(ctx, []store.RuntimeLogWrite{
		{OrgID: a.org.ID, Lines: []core.RuntimeLogLine{bad, sys}, Cursors: map[string]time.Time{a.instance.ID: now.Add(time.Second)}},
		// B claims A's service and A's instance: nothing is written for either.
		{OrgID: b.org.ID, Lines: []core.RuntimeLogLine{logLine(a, now, false, "intrude"), logLine(b, now, false, "bravo")},
			Cursors: map[string]time.Time{a.instance.ID: now.Add(48 * time.Hour), b.instance.ID: now}},
	}, now)
	must(t, err)
	got, err := db.Org(a.org.ID).RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: a.service.ID, EnvironmentID: a.prod.ID})
	must(t, err)
	if len(got) != 3 || !got[0].System || got[0].Line != sys.Line || got[1].Line != "bad � utf8" {
		t.Fatalf("org A lines %+v", got)
	}
	gb, _ := db.Org(b.org.ID).RuntimeLogs(ctx, store.RuntimeLogFilter{ServiceID: b.service.ID, EnvironmentID: b.prod.ID})
	if len(gb) != 1 {
		t.Fatalf("org B lines %+v", gb)
	}
	cur, err := db.System().RuntimeLogCursors(ctx)
	must(t, err)
	if !cur[a.instance.ID].Equal(now.Add(time.Second)) || !cur[b.instance.ID].Equal(now) {
		t.Fatalf("cursors %v", cur)
	}
	usageMatches(t, db)
}
