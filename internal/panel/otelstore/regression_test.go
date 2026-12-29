package otelstore

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/otelwire"
)

var regNow = time.Date(2026, 6, 20, 12, 30, 0, 0, time.UTC)

func openRegStore(t *testing.T, dir string) *Store {
	t.Helper()
	st, err := Open(dir, Options{Now: func() time.Time { return regNow }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func regHandle(t *testing.T, st *Store) *orgHandle {
	t.Helper()
	h, release, err := st.acquire(context.Background(), "org_1", "acme", false)
	if err != nil || h == nil {
		t.Fatalf("acquire = %v, %v", h, err)
	}
	t.Cleanup(release)
	return h
}

func regSpan(id, parent, svc string, at time.Time) otelwire.SpanWire {
	return otelwire.SpanWire{SpanID: id, ParentSpanID: parent, ServiceID: svc, ServiceName: svc, EnvironmentID: "env_1",
		Name: "op", StartUnixNS: at.UnixNano(), DurationUS: 100, Status: "ok"}
}

func regTrace(id int, spans ...otelwire.SpanWire) otelwire.TraceBundle {
	return otelwire.TraceBundle{OrgID: "org_1", ServiceID: spans[0].ServiceID, EnvironmentID: "env_1", TraceID: fmt.Sprintf("%032x", id),
		RootSpanName: "GET /", Status: "ok", StartedAtNS: spans[0].StartUnixNS, DurationUS: 500, SpanCount: len(spans), Spans: spans}
}

// regCall is a trace in which source calls target at at.
func regCall(id int, source, target string, at time.Time) otelwire.TraceBundle {
	return regTrace(id, regSpan("a1", "", source, at), regSpan("a2", "a1", target, at.Add(time.Microsecond)))
}

func ingestTraces(t *testing.T, st *Store, batch string, traces ...otelwire.TraceBundle) {
	t.Helper()
	ingestTracesAt(t, st, batch, regNow, traces...)
}

func ingestTracesAt(t *testing.T, st *Store, batch string, now time.Time, traces ...otelwire.TraceBundle) {
	t.Helper()
	if _, err := st.IngestBatch(context.Background(), "org_1", "acme", batch, nil, traces, now); err != nil {
		t.Fatal(err)
	}
}

func serviceMapCalls(t *testing.T, st *Store, from, to time.Time) string {
	t.Helper()
	edges, err := st.QueryServiceMap(context.Background(), "org_1", "acme", nil, "env_1", from, to)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range edges {
		out = append(out, fmt.Sprintf("%s>%s=%d", e.SourceServiceID, e.TargetServiceID, e.Calls))
	}
	return strings.Join(out, " ")
}

func queryInt(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n sql.NullInt64
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n.Int64
}

func mustExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// A file written before the service map was pre-aggregated keeps its edges after an upgrade, also
// once new traces fill the table, and hours covered by both are not counted twice.
func TestServiceMapKeepsEdgesFromBeforeTheTable(t *testing.T) {
	dir := t.TempDir()
	st := openRegStore(t, dir)
	for i := range 5 {
		ingestTraces(t, st, fmt.Sprint("old", i), regCall(i+1, "svc_web", "svc_api", regNow.Add(-48*time.Hour)))
	}
	ingestTraces(t, st, "same-hour", regCall(50, "svc_web", "svc_api", regNow.Add(-20*time.Minute)))
	db, err := regHandle(t, st).getTracesDB(context.Background(), false, regNow)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `DROP TABLE service_map_1h`, `ALTER TABLE otel_meta DROP COLUMN service_map_since`,
		`CREATE INDEX idx_trace_spans_row_id ON trace_spans(trace_row_id)`, `DROP INDEX idx_trace_spans_row_parent`,
		`UPDATE otel_meta SET schema_version = 1`)

	up := openRegStore(t, dir)
	week := regNow.Add(-7 * 24 * time.Hour)
	if got, want := serviceMapCalls(t, up, week, regNow), "svc_web>svc_api=6"; got != want {
		t.Fatalf("after upgrade = %q, want %q", got, want)
	}
	ingestTraces(t, up, "new", regCall(100, "svc_api", "svc_pay", regNow.Add(-10*time.Minute)))
	later := regNow.Add(3 * time.Hour)
	ingestTracesAt(t, up, "later", later, regCall(101, "svc_api", "svc_pay", later.Add(-90*time.Minute)))
	if got, want := serviceMapCalls(t, up, week, later), "svc_web>svc_api=6 svc_api>svc_pay=2"; got != want {
		t.Fatalf("after new traces = %q, want %q", got, want)
	}
	if got := serviceMapCalls(t, up, time.Time{}, time.Time{}); got != "svc_web>svc_api=6 svc_api>svc_pay=2" {
		t.Fatalf("unbounded window = %q", got)
	}
}

// The table holds whole hours; a window that starts or ends inside one must not include the rest.
func TestServiceMapHonorsPartialHours(t *testing.T) {
	st := openRegStore(t, t.TempDir())
	base := regNow.Truncate(time.Hour).Add(-4 * time.Hour)
	for i, m := range []int{5, 50, 90, 125, 170} {
		ingestTraces(t, st, fmt.Sprint(i), regCall(i+1, "svc_web", "svc_api", base.Add(time.Duration(m)*time.Minute)))
	}
	for _, tc := range []struct {
		from, to int
		want     string
	}{
		{0, 240, "svc_web>svc_api=5"},
		{30, 150, "svc_web>svc_api=3"},
		{10, 40, ""},
		{45, 55, "svc_web>svc_api=1"},
		{60, 119, "svc_web>svc_api=1"},
		{55, 170, "svc_web>svc_api=2"},
	} {
		got := serviceMapCalls(t, st, base.Add(time.Duration(tc.from)*time.Minute), base.Add(time.Duration(tc.to)*time.Minute))
		if got != tc.want {
			t.Errorf("minutes %d-%d = %q, want %q", tc.from, tc.to, got, tc.want)
		}
	}
}

// A long trace belongs to the window it started in for every service it reaches.
func TestQueryTracesFindsServiceReachedHoursLater(t *testing.T) {
	st := openRegStore(t, t.TempDir())
	start := regNow.Add(-5 * time.Hour)
	ingestTraces(t, st, "b", regTrace(1, regSpan("a1", "", "svc_web", start), regSpan("a2", "a1", "svc_worker", start.Add(3*time.Hour))))
	for _, strategy := range []traceStrategy{traceByRecency, traceByMembership} {
		got, _, err := st.queryTracesWithStats(context.Background(), "org_1", "acme",
			TraceFilter{ServiceID: "svc_worker", From: start.Add(-time.Minute), To: start.Add(time.Minute), Limit: 10}, strategy)
		if err != nil || len(got) != 1 {
			t.Errorf("strategy %v found %d traces, %v; want 1", strategy, len(got), err)
		}
	}
}

// Adding spans to a trace must seek to their children instead of reading the whole trace.
func TestStitchingChildrenOfLateParents(t *testing.T) {
	st := openRegStore(t, t.TempDir())
	at := regNow.Add(-10 * time.Minute)
	var children, parents []otelwire.SpanWire
	for i := range 700 {
		p := fmt.Sprintf("b%d", i)
		children = append(children, regSpan(fmt.Sprintf("c%d", i), p, "svc_api", at))
		parents = append(parents, regSpan(p, "", "svc_web", at))
	}
	ingestTraces(t, st, "children", regTrace(1, children...))
	ingestTraces(t, st, "parents", regTrace(1, parents...))
	db, err := regHandle(t, st).getTracesDB(context.Background(), false, regNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, db, `SELECT SUM(calls) FROM service_map_1h`); n != 700 {
		t.Errorf("stitched calls = %d, want 700", n)
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN "+stitchedChildrenSQL(2), 1, "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if !strings.Contains(plan, "(trace_row_id=? AND parent_span_id=?)") {
		t.Errorf("children are not found by index seek:\n%s", plan)
	}
}

// ingestDuringPrune runs a prune and ingests late while the prune gives up the write lock
// between two chunks.
func ingestDuringPrune(t *testing.T, st *Store, h *orgHandle, maxBytes int64, late func() error) {
	t.Helper()
	errs := make(chan error, 2)
	h.writeMu.Lock()
	go func() {
		_, err := st.PruneOrgWithWarm(context.Background(), "org_1", "acme", 30, 365, maxBytes, regNow)
		errs <- err
	}()
	time.Sleep(50 * time.Millisecond) // the prune queues for the lock first
	go func() { errs <- late() }()
	time.Sleep(50 * time.Millisecond)
	h.writeMu.Unlock()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

// Request counts that arrive late for a finished day must reach the daily rollup even when the
// size cap is trimming hourly rows at that moment.
func TestLateRequestsDuringSizeTrimReachDailyRollup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		maxBytes int64
	}{{"partial trim", 12 << 20}, {"trim everything rolled up", 100 << 10}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := openRegStore(t, t.TempDir())
			yday := utcDayStart(regNow) - daySec
			ingest := func(batch string, requests int64) error {
				_, err := st.IngestBatch(ctx, "org_1", "acme", batch, []otelwire.REDBucket{{OrgID: "org_1", ServiceID: "svc_1",
					EnvironmentID: "env_1", BucketUnix: yday + 23*3600, Operation: "GET /late", Requests: requests, DurationSumUS: 1}}, nil, regNow)
				return err
			}
			if err := ingest("seed", 1); err != nil {
				t.Fatal(err)
			}
			h := regHandle(t, st)
			mdb, err := h.getMetricsDB(ctx, false, regNow)
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, mdb, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 15999)
				INSERT INTO service_red_1h(service_id, environment_id, bucket_ts, operation_key, requests, hist_blob)
				SELECT 'svc_' || (i%%40), 'env_1', %d - (2 + i%%20)*86400 + (i%%24)*3600, 'op' || i, 1, zeroblob(300) FROM n`, yday))

			ingestDuringPrune(t, st, h, tc.maxBytes, func() error { return ingest("late", 1000) })
			if left := queryInt(t, mdb, `SELECT COUNT(*) FROM service_red_1h`); left > 12000 {
				t.Fatalf("%d hourly rows left: the size cap did not trim", left)
			}
			if err := st.RollupWarm(ctx, "org_1", "acme", regNow); err != nil {
				t.Fatal(err)
			}
			ydb, err := h.getYearDB(ctx, 2026, false, regNow)
			if err != nil {
				t.Fatal(err)
			}
			if n := queryInt(t, ydb, `SELECT SUM(requests) FROM service_red_1d WHERE operation_key = 'GET /late' AND day_utc = ?`, yday); n != 1001 {
				t.Errorf("daily rollup has %d requests, want 1001", n)
			}
		})
	}
}

// The same for errors, whose issues are evicted by the size cap.
func TestLateErrorsDuringSizeTrimReachDailyRollup(t *testing.T) {
	ctx := context.Background()
	st := openRegStore(t, t.TempDir())
	yday := utcDayStart(regNow) - daySec
	ingest := func(batch string, first, n int) error {
		var traces []otelwire.TraceBundle
		for i := range n {
			sp := regSpan("a1", "", "svc_1", time.Unix(yday+23*3600, 0))
			sp.Status, sp.StatusMessage = "error", "late failure"
			tr := regTrace(first+i, sp)
			tr.Status, tr.ErrorType, tr.ErrorMessage, tr.ErrorSpanCount = "error", "LateError", "late failure", 1
			traces = append(traces, tr)
		}
		_, err := st.IngestBatch(ctx, "org_1", "acme", batch, nil, traces, regNow)
		return err
	}
	if err := ingest("seed", 1, 1); err != nil {
		t.Fatal(err)
	}
	h := regHandle(t, st)
	tdb, err := h.getTracesDB(ctx, false, regNow)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, tdb, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 2999)
		INSERT INTO error_issues(id, org_id, service_id, environment_id, fingerprint, error_type, title, culprit, first_seen_at, last_seen_at, sample_stacktrace)
		SELECT 'old' || i, 'org_1', 'svc_1', 'env_1', 'old' || i, 'OldError', 't', 'c', %[1]d, %[1]d + i, hex(zeroblob(300)) FROM n`, (yday-5*daySec)*1000))

	ingestDuringPrune(t, st, h, 256<<10, func() error { return ingest("late", 100, 5) })
	if left := queryInt(t, tdb, `SELECT COUNT(*) FROM error_issues WHERE id LIKE 'old%'`); left > 2000 {
		t.Fatalf("%d old issues left: the size cap did not trim", left)
	}
	if err := st.RollupWarm(ctx, "org_1", "acme", regNow); err != nil {
		t.Fatal(err)
	}
	ydb, err := h.getYearDB(ctx, 2026, false, regNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, ydb, `SELECT SUM(count) FROM error_buckets_1d WHERE day_utc = ?`, yday); n != 6 {
		t.Errorf("daily rollup has %d errors, want 6", n)
	}
}

// A sweep that stops half way must leave the pruned range recorded: rolling a partly deleted day
// up again would replace its totals with what is left.
func TestPruneRecordsRangeBeforeDeleting(t *testing.T) {
	st := openRegStore(t, t.TempDir())
	old := regNow.Add(-40 * 24 * time.Hour)
	if _, err := st.IngestBatch(context.Background(), "org_1", "acme", "b", []otelwire.REDBucket{{OrgID: "org_1", ServiceID: "svc_1",
		EnvironmentID: "env_1", BucketUnix: old.Unix(), Operation: "GET /", Requests: 1}}, nil, regNow); err != nil {
		t.Fatal(err)
	}
	h := regHandle(t, st)
	mdb, err := h.getMetricsDB(context.Background(), false, regNow)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, mdb, `CREATE TRIGGER stop BEFORE DELETE ON service_red_1h BEGIN SELECT RAISE(ABORT, 'stopped'); END`)
	if _, err := st.PruneOrgWithWarm(context.Background(), "org_1", "acme", 30, 365, 0, regNow); err == nil {
		t.Fatal("the prune was not interrupted")
	}
	if got, want := h.loadWarmState().REDHotPrunedBefore, regNow.Add(-30*24*time.Hour).Unix(); got != want {
		t.Errorf("pruned before = %d, want %d", got, want)
	}
}

// Reclaiming space holds the write lock, so a query still reading must not make it wait.
func TestReclaimDoesNotWaitForReaders(t *testing.T) {
	ctx := context.Background()
	st := openRegStore(t, t.TempDir())
	for i := range 20 {
		ingestTraces(t, st, fmt.Sprint(i), regCall(i+1, "svc_web", "svc_api", regNow))
	}
	h := regHandle(t, st)
	rdb, err := h.getTracesReadDB(ctx, regNow)
	if err != nil {
		t.Fatal(err)
	}
	wdb, err := h.getTracesDB(ctx, false, regNow)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := rdb.Query(`SELECT id FROM trace_summaries`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	rows.Next()
	ingestTraces(t, st, "after", regCall(100, "svc_web", "svc_api", regNow))

	start := time.Now()
	reclaimDB(ctx, wdb)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("reclaim waited %v for a reader", d)
	}
	if ms := queryInt(t, wdb, `PRAGMA busy_timeout`); ms != 5000 {
		t.Errorf("busy_timeout left at %d", ms)
	}
	if got, disk := reclaimedBytes(ctx, wdb, h.tracesPath), dbDiskBytes(h.tracesPath); got >= disk {
		t.Errorf("reclaimed size %d counts the pinned WAL (%d on disk)", got, disk)
	}
	_ = rows.Close()
	reclaimDB(ctx, wdb)
	if fi, err := os.Stat(h.tracesPath + "-wal"); err != nil || fi.Size() != 0 {
		t.Errorf("WAL not truncated once the reader left: %v, %v", fi, err)
	}
}
