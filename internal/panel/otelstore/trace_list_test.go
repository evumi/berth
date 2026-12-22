package otelstore

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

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
	traces := randomTraces(r, now, 3000)
	for i := 0; i < len(traces); i += 500 {
		if _, err := st.IngestBatch(ctx, "org_q", "query-org", fmt.Sprint("b", i), nil, traces[i:i+500], now); err != nil {
			t.Fatal(err)
		}
	}

	pick := func() bool { return r.IntN(4) == 0 }
	services := []string{"svc_0", "svc_1", "svc_2", "svc_3", "svc_none"}
	nonEmpty := 0
	for i := range 200 {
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
	if nonEmpty < 100 {
		t.Fatalf("only %d non-empty pages: the filters are too narrow to compare anything", nonEmpty)
	}
}
