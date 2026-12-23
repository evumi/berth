package otelstore

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

// randomTraces builds traces over four services and two environments. Roots often belong to
// another service than their children, start times collide, and some traces have no spans.
func randomTraces(r *rand.Rand, now time.Time, n int) []otelwire.TraceBundle {
	svc := func() string { return fmt.Sprintf("svc_%d", min(r.IntN(8), r.IntN(8))%4) }
	env := func() string { return fmt.Sprintf("env_%d", r.IntN(4)/3) }
	out := make([]otelwire.TraceBundle, n)
	for i := range out {
		var id [16]byte
		for j := range id {
			id[j] = byte(r.Uint32())
		}
		start := now.Add(-time.Duration(r.IntN(3600)) * time.Second).UnixNano()
		tb := otelwire.TraceBundle{
			TraceID: hex.EncodeToString(id[:]), RequestID: fmt.Sprintf("req%d", i%700),
			ServiceID: svc(), EnvironmentID: env(), RootSpanName: fmt.Sprintf("op%d", r.IntN(3)),
			HTTPStatus: 200 + 300*(r.IntN(10)/9), StartedAtNS: start, DurationUS: int64(r.IntN(2_000_000)),
			Status: []string{"ok", "ok", "unset", "error"}[r.IntN(4)],
		}
		if r.IntN(10) > 0 {
			for j := range 1 + r.IntN(4) {
				sp := otelwire.SpanWire{
					SpanID: fmt.Sprintf("%016x", j+1), ServiceID: svc(), EnvironmentID: env(), Name: "s",
					// Some spans start long after their trace, past any window that holds it.
					StartUnixNS: start + int64(r.IntN(1+r.IntN(2)*600))*int64(time.Second),
				}
				if j == 0 {
					sp.StartUnixNS = start
					sp.ServiceID, sp.EnvironmentID = tb.ServiceID, tb.EnvironmentID
				} else {
					sp.ParentSpanID = fmt.Sprintf("%016x", 1)
				}
				tb.Spans = append(tb.Spans, sp)
			}
		}
		out[i] = tb
	}
	return out
}

func TestQueryTracesStrategiesAgree(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := rand.New(rand.NewPCG(1, 2))
	traces := randomTraces(r, now, 2000)
	for i := 0; i < len(traces); i += 500 {
		if _, err := st.IngestBatch(ctx, "org_q", "query-org", fmt.Sprint("b", i), nil, traces[i:i+500], now); err != nil {
			t.Fatal(err)
		}
	}

	pick := func() bool { return r.IntN(4) == 0 }
	services := []string{"svc_0", "svc_1", "svc_2", "svc_3", "svc_none"}
	nonEmpty := 0
	for i := range 100 {
		f := TraceFilter{Limit: 1 + r.IntN(60)}
		switch r.IntN(3) {
		case 0:
			f.ServiceID = services[r.IntN(len(services))]
		case 1:
			f.ProjectServiceIDs = services[r.IntN(3) : 3+r.IntN(2)]
		default:
			f.ProjectServiceIDs, f.ServiceID = services, services[r.IntN(len(services))]
		}
		if pick() {
			f.EnvironmentID = fmt.Sprintf("env_%d", r.IntN(2))
		}
		if pick() {
			f.From = now.Add(-time.Duration(r.IntN(3600)) * time.Second)
		}
		if pick() {
			f.To = now.Add(-time.Duration(r.IntN(3000)) * time.Second)
		}
		if pick() {
			f.Status = []string{"ok", "error", "unset"}[r.IntN(3)]
		}
		if pick() {
			f.MinDurationMS = float64(r.IntN(1900))
		}
		if pick() {
			f.HTTPStatus = 500
		}
		if pick() {
			f.Operation = "op1"
		}
		if r.IntN(15) == 0 {
			f.TraceID = traces[r.IntN(len(traces))].TraceID
		}
		if r.IntN(15) == 0 {
			f.RequestID = fmt.Sprintf("req%d", r.IntN(700))
		}
		for page := range 4 {
			want, err := st.queryTraces(ctx, "org_q", "query-org", f, traceByMembership)
			if err != nil {
				t.Fatal(err)
			}
			for _, strategy := range []traceStrategy{traceByRecency, traceStrategyAuto} {
				got, err := st.queryTraces(ctx, "org_q", "query-org", f, strategy)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("case %d page %d strategy %d filter %+v:\ngot  %v\nwant %v", i, page, strategy, f, got, want)
				}
			}
			if len(want) == 0 {
				break
			}
			nonEmpty++
			f.BeforeID = want[len(want)-1].ID
		}
	}
	if nonEmpty < 60 {
		t.Fatalf("only %d non-empty pages: the filters are too narrow to compare anything", nonEmpty)
	}
}

// Regression test with >20,000 spans per service proving:
// 1. Busy service recent listing uses the bounded recency path and matches traceByMembership.
// 2. Minority service with >20,000 lifetime spans falls back to indexed membership lookup
//    instead of forcing a full idx_trace_summaries_fifo scan across the whole org.
// 3. Selective filters (Status, HTTPStatus, Operation, DeploymentID, MinDurationMS) never
//    use the FIFO recency scan even on a busy service.
// 4. Historical quiet windows for a busy service fall back cleanly without scanning unrelated traces.
func TestQueryTracesBusyVsMinorityAndFilteredOver20kSpans(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed svc_minority with 1,050 traces x 20 spans = 21,000 spans (> 20,000) mostly in [now-3h, now-2h],
	// plus 5 recent traces in [now-1h, now], and svc_busy with 10,500 traces x 2 spans = 21,000 spans
	// (> 20,000) in [now-1h, now] (99.95% of recent org traffic), only 5 of which have status=error.
	traceSeq := 0
	var pending []otelwire.TraceBundle
	flush := func() {
		if len(pending) == 0 {
			return
		}
		if _, err := st.IngestBatch(ctx, "org_big", "big-org", fmt.Sprintf("b_%d", traceSeq), nil, pending, now); err != nil {
			t.Fatal(err)
		}
		pending = pending[:0]
	}

	// 1,050 minority traces x 20 spans = 21,000 spans in [now-3h, now-2h].
	histStart := now.Add(-3 * time.Hour)
	for i := range 1050 {
		traceSeq++
		ts := histStart.Add(time.Duration(i) * time.Second).UnixNano()
		spans := make([]otelwire.SpanWire, 20)
		for j := range spans {
			sp := otelwire.SpanWire{
				SpanID:        fmt.Sprintf("%016x", j+1),
				ServiceID:     "svc_minority",
				EnvironmentID: "env_prod",
				Name:          "worker",
				StartUnixNS:   ts + int64(j)*1000,
				DurationUS:    1000,
				Status:        "ok",
			}
			if j > 0 {
				sp.ParentSpanID = fmt.Sprintf("%016x", 1)
			}
			spans[j] = sp
		}
		pending = append(pending, otelwire.TraceBundle{
			OrgID: "org_big", OrgSlug: "big-org",
			TraceID: fmt.Sprintf("%032x", traceSeq),
			ServiceID: "svc_minority", EnvironmentID: "env_prod",
			RootSpanName: "worker", Status: "ok",
			StartedAtNS: ts, DurationUS: 5000, SpanCount: len(spans),
			Spans: spans,
		})
		if len(pending) >= 250 {
			flush()
		}
	}
	flush()

	// 10,500 busy traces x 2 spans = 21,000 spans in [now-1h, now], interspersed with 5 minority traces.
	recentStart := now.Add(-time.Hour)
	for i := range 10500 {
		traceSeq++
		ts := recentStart.Add(time.Duration(i) * 300 * time.Millisecond).UnixNano()
		svc := "svc_busy"
		status := "ok"
		httpStatus := 200
		op := "GET /items"
		dep := "dep_norm"
		durUS := int64(10_000)

		if i < 5 {
			status = "error"
			if i == 0 {
				httpStatus = 500
				op = "POST /checkout"
				dep = "dep_hot"
				durUS = 5_000_000
			}
		}
		if i > 0 && i%2000 == 0 {
			svc = "svc_minority"
		}
		pending = append(pending, otelwire.TraceBundle{
			OrgID: "org_big", OrgSlug: "big-org",
			TraceID: fmt.Sprintf("%032x", traceSeq),
			ServiceID: svc, EnvironmentID: "env_prod",
			DeploymentID: dep, RootSpanName: op, HTTPStatus: httpStatus,
			Status: status, StartedAtNS: ts, DurationUS: durUS, SpanCount: 2,
			Spans: []otelwire.SpanWire{
				{SpanID: "0000000000000001", ServiceID: svc, EnvironmentID: "env_prod", Name: op, StartUnixNS: ts, DurationUS: durUS, Status: status},
				{SpanID: "0000000000000002", ParentSpanID: "0000000000000001", ServiceID: svc, EnvironmentID: "env_prod", Name: "db", StartUnixNS: ts + 1000, DurationUS: 1000, Status: "ok"},
			},
		})
		if len(pending) >= 1000 {
			flush()
		}
	}
	flush()

	check := func(name string, f TraceFilter, wantAttempted, wantUsedRecency bool, wantLen int) []core.OTelTraceSummary {
		t.Helper()
		want, err := st.queryTraces(ctx, "org_big", "big-org", f, traceByMembership)
		if err != nil {
			t.Fatalf("%s membership err: %v", name, err)
		}
		got, stats, err := st.queryTracesWithStats(ctx, "org_big", "big-org", f, traceStrategyAuto)
		if err != nil {
			t.Fatalf("%s auto err: %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s auto != membership (got %d, want %d)", name, len(got), len(want))
		}
		if wantLen >= 0 && len(got) != wantLen {
			t.Fatalf("%s len = %d, want %d", name, len(got), wantLen)
		}
		if stats.recencyAttempted != wantAttempted || stats.usedRecency != wantUsedRecency {
			t.Fatalf("%s stats = %+v, want attempted=%v usedRecency=%v", name, stats, wantAttempted, wantUsedRecency)
		}
		return got
	}

	// 1. Busy service recent listing uses bounded recency fast path (page 1 & page 2).
	page1 := check("busy-page1", TraceFilter{ServiceID: "svc_busy", EnvironmentID: "env_prod", Limit: 50}, true, true, 50)
	check("busy-page2", TraceFilter{ServiceID: "svc_busy", EnvironmentID: "env_prod", Limit: 50, BeforeID: page1[len(page1)-1].ID}, true, true, 50)

	// 2. Minority service (>20k lifetime spans, <1% of recent traces) falls back to membership.
	check("minority-unbounded", TraceFilter{ServiceID: "svc_minority", EnvironmentID: "env_prod", Limit: 50}, true, false, 50)
	check("minority-recent-window", TraceFilter{ServiceID: "svc_minority", EnvironmentID: "env_prod", From: recentStart, To: now, Limit: 50}, true, false, 5)

	// 3. Selective filters on the busy service NEVER attempt recency scan.
	check("busy-status-error", TraceFilter{ServiceID: "svc_busy", Status: "error", Limit: 50}, false, false, 5)
	check("busy-http-500", TraceFilter{ServiceID: "svc_busy", HTTPStatus: 500, Limit: 50}, false, false, 1)
	check("busy-operation", TraceFilter{ServiceID: "svc_busy", Operation: "POST /checkout", Limit: 50}, false, false, 1)
	check("busy-deployment", TraceFilter{ServiceID: "svc_busy", DeploymentID: "dep_hot", Limit: 50}, false, false, 1)
	check("busy-min-duration", TraceFilter{ServiceID: "svc_busy", MinDurationMS: 4000, Limit: 50}, false, false, 1)

	// 4. Busy service in historical window where only svc_minority ran falls back cleanly to 0 rows.
	check("busy-quiet-historical-window", TraceFilter{ServiceID: "svc_busy", From: histStart, To: histStart.Add(time.Hour), Limit: 50}, true, false, 0)
}
