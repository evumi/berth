package telemetry

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestEdgeTrafficSummaries(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2027, 1, 4, 12, 30, 0, 0, time.UTC)
	trend := now.Truncate(24*time.Hour).AddDate(0, 0, -6)
	end := now.Truncate(time.Hour).Add(time.Hour)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	visitor := core.AddHLL(nil, 0x1022334455667788)
	second := core.AddHLL(nil, 0x8022334455667788)
	at := func(day, hour int) time.Time { return trend.Add(time.Duration(24*day+hour) * time.Hour) }
	bucket := func(day, hour int, n int64) core.EdgeTrafficBucket {
		return core.EdgeTrafficBucket{ServiceID: "site", EnvironmentID: "prod", Hour: at(day, hour), Requests: n, Bytes: 100 * n, Status2xx: n * 2, Status4xx: n * 3, Status5xx: n * 4, VisitorHLL: visitor}
	}
	two := bucket(6, 12, 9)
	two.VisitorHLL = core.MergeHLL(core.MergeHLL(nil, visitor), second)
	rows := []core.EdgeTrafficBucket{
		bucket(-1, 1, 20), bucket(0, 6, 1), bucket(2, 1, 2), bucket(2, 7, 3),
		bucket(3, 1, 4), bucket(3, 16, 5), bucket(4, 8, 6), bucket(5, 5, 7),
		bucket(6, 3, 8), two, bucket(6, 13, 101),
		{ServiceID: "site", EnvironmentID: "preview", Hour: at(2, 8), Requests: 200},
		{ServiceID: "other", EnvironmentID: "prod", Hour: at(4, 2), Requests: 13},
		{ServiceID: "other", EnvironmentID: "prod", Hour: at(6, 2), Requests: 10},
		{ServiceID: "foreign", EnvironmentID: "prod", Hour: at(6, 1), Requests: 200},
		{ServiceID: "high", EnvironmentID: "prod", Hour: at(6, 1), Requests: math.MaxInt64, Bytes: math.MaxInt64, VisitorHLL: visitor},
		{ServiceID: "high", EnvironmentID: "prod", Hour: at(6, 2), Requests: 1, Bytes: 1, VisitorHLL: second},
	}
	if err := st.MergeEdgeTraffic(ctx, "org_1", "acme", rows); err != nil {
		t.Fatal(err)
	}
	if err := st.MergeEdgeTraffic(ctx, "org_2", "example", []core.EdgeTrafficBucket{bucket(6, 4, 900)}); err != nil {
		t.Fatal(err)
	}
	// Pruning cuts Jan 1 in half. Both Dec 31 hours survive only in the
	// sealed previous year, while Jan 2 is dirty after a late arrival.
	if err := st.PruneEdgeTraffic(ctx, "org_1", "acme", 3, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SealPastYears(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	if err := st.MergeEdgeTraffic(ctx, "org_1", "acme", []core.EdgeTrafficBucket{bucket(4, 18, 11)}); err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{"site": "prod", "other": "prod", "unused": "prod", "high": "prod"}
	for _, tc := range []struct {
		name               string
		from               time.Time
		requests, visitors int64
	}{
		{"wide", at(-1, 0), 76, 8},
		{"week", trend, 56, 7},
		{"last day", at(5, 13), 17, 2},
		{"last hour", at(6, 12), 9, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := st.EdgeTrafficSummaries(ctx, "org_1", "acme", targets, tc.from, end, trend)
			if err != nil {
				t.Fatal(err)
			}
			v := out["site"]
			if h := out["high"]; h.Sparkline[6] != math.MaxInt64 || tc.name != "last hour" && (h.Requests != math.MaxInt64 || h.Bytes != math.MaxInt64 || h.Visitors != 2) {
				t.Fatal("overflow or lost HLL in a saturated daily aggregate")
			}
			if v.Requests != tc.requests || v.Bytes != 100*tc.requests || v.Visitors != tc.visitors || v.Status2xx != tc.requests*2 || v.Status4xx != tc.requests*3 || v.Status5xx != tc.requests*4 || v.Sparkline != [7]int64{1, 0, 5, 9, 17, 7, 17} {
				t.Fatalf("incorrect totals %d, %d visitors, %d bytes, trend %v", v.Requests, v.Visitors, v.Bytes, v.Sparkline)
			}
			if _, leaked := out["foreign"]; leaked || out["unused"].Requests != 0 || out["other"].Sparkline != [7]int64{0, 0, 0, 0, 13, 0, 10} {
				t.Fatalf("unexpected scope or missing trend: %v", out["other"].Sparkline)
			}
			if !v.Covers(at(2, 20)) || !v.Covers(at(3, 2)) || !v.Covers(at(6, 12)) || v.Covers(at(6, 8)) || v.Covers(at(6, 13)) {
				t.Fatal("invalid legacy coverage")
			}
			combined := v.Add(bucket(6, 12, 3), tc.from, end, trend)
			if combined.Requests != v.Requests+3 || combined.Visitors != v.Visitors || combined.Sparkline[6] != 20 {
				t.Fatal("pending visitor counted twice or requests omitted")
			}
		})
	}
	if _, err := st.EdgeTrafficSummaries(ctx, "org_2", "acme", targets, trend, end, trend); !errors.Is(err, ErrOrgMismatch) {
		t.Fatalf("foreign org slug accepted: %v", err)
	}
}

func TestEdgeSummaryAdd(t *testing.T) {
	day := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	trend := day.AddDate(0, 0, -6)
	from, to := day.Add(-time.Hour), day.Add(2*time.Hour)
	first := core.AddHLL(nil, 0x0123456789abcdef)
	second := core.AddHLL(nil, 0x7123456789abcdef)
	b := core.EdgeTrafficBucket{Hour: from, Requests: 1, Bytes: 2, Status2xx: 1, VisitorHLL: first}
	v := EdgeSummary{}.Add(b, from, to, trend)
	b.Hour = day
	v = v.Add(b, from, to, trend)
	b.Hour = day.Add(time.Hour)
	b.VisitorHLL = second
	added := v.Add(b, from, to, trend)
	if added.Visitors != 3 || added.Requests != 3 || added.Sparkline[6] != 2 || v.Add(b, from, to, trend).Visitors != 3 {
		t.Fatal("HLL was not deduplicated by UTC day or previous value was mutated")
	}
	b.Hour = to
	added = added.Add(b, from, to, trend)
	b.Hour = trend
	added = added.Add(b, from, to, trend)
	raw, err := json.Marshal(added)
	if err != nil || string(raw) != `{"requests":3,"visitors":3,"bytes":6,"status_2xx":3,"status_4xx":0,"status_5xx":0,"sparkline":[1,0,0,0,0,1,2]}` {
		t.Fatalf("summary JSON %s, %v", raw, err)
	}
}
