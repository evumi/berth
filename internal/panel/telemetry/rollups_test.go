package telemetry

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestEdgeTrafficRollupAnd3YearQuery(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 2, 10, 15, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dec31 := time.Date(2025, 12, 31, 20, 0, 0, 0, time.UTC)
	jan05 := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	today := time.Date(2026, 2, 10, 14, 0, 0, 0, time.UTC)

	hll := core.AddHLL(nil, 0x1122334455667788)
	if err := st.MergeEdgeTraffic(ctx, "org_1", "acme", []core.EdgeTrafficBucket{
		{ServiceID: "svc_web", EnvironmentID: "env_prod", Hour: dec31, Requests: 120, Pages: 80, Errors: 2, Bytes: 50000, VisitorHLL: hll, TopPages: []core.EdgeTrafficCount{{Key: "/", Count: 80}}},
		{ServiceID: "svc_web", EnvironmentID: "env_prod", Hour: jan05, Requests: 200, Pages: 150, Errors: 1, Bytes: 90000, VisitorHLL: hll, TopPages: []core.EdgeTrafficCount{{Key: "/pricing", Count: 150}}},
		{ServiceID: "svc_web", EnvironmentID: "env_prod", Hour: today, Requests: 30, Pages: 20, Errors: 0, Bytes: 12000, VisitorHLL: hll, TopPages: []core.EdgeTrafficCount{{Key: "/", Count: 20}}},
	}); err != nil {
		t.Fatalf("MergeEdgeTraffic: %v", err)
	}

	// Prune hot edge traffic (>30d) rolls up completed days FIRST and deletes Dec 31 + Jan 5 from hot.db.
	if err := st.PruneEdgeTraffic(ctx, "org_1", "acme", 30, now); err != nil {
		t.Fatalf("PruneEdgeTraffic: %v", err)
	}
	hot, err := st.EdgeTrafficHourly(ctx, "org_1", "acme", "svc_web", "env_prod", dec31.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(hot) != 1 || hot[0].Requests != 30 {
		t.Fatalf("expected only today in hot.db after 30d prune, got %+v", hot)
	}

	// Seal 2025.
	if sealed, err := st.SealPastYears(ctx, "org_1", "acme", now); err != nil || len(sealed) != 1 || sealed[0] != 2025 {
		t.Fatalf("SealPastYears = %v, %v", sealed, err)
	}

	// Daily query spans sealed 2025 + active 2026 + live today from hot.db!
	daily, err := st.EdgeTrafficDaily(ctx, "org_1", "acme", "svc_web", "env_prod", now.Add(-365*24*time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("EdgeTrafficDaily: %v", err)
	}
	if len(daily) != 3 {
		t.Fatalf("expected 3 daily buckets (Dec31, Jan05, today), got %d: %+v", len(daily), daily)
	}
	totalReq := daily[0].Requests + daily[1].Requests + daily[2].Requests
	if totalReq != 350 {
		t.Fatalf("total daily requests = %d, want 350", totalReq)
	}
}

func TestServiceNodeHTTPAndWAFRollups(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Service resource metrics across two instances on yesterday (2026-03-01).
	yest := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if err := st.PutServiceMetrics(ctx, "org_1", "acme", []ServiceMetricSample{
		{InstanceID: "ins_1", ServiceID: "svc_a", EnvironmentID: "env_p", NodeID: "n1", At: yest, CPUMilli: 100, MemoryMB: 128, NetRxBytes: 1000, NetTxBytes: 500},
		{InstanceID: "ins_2", ServiceID: "svc_a", EnvironmentID: "env_p", NodeID: "n1", At: yest, CPUMilli: 200, MemoryMB: 256, NetRxBytes: 2000, NetTxBytes: 1000},
		{InstanceID: "ins_1", ServiceID: "svc_a", EnvironmentID: "env_p", NodeID: "n1", At: yest.Add(time.Minute), CPUMilli: 300, MemoryMB: 200, NetRxBytes: 1500, NetTxBytes: 800},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupServiceMetrics(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	s1h, err := st.ServiceMetrics1h(ctx, "org_1", "acme", "svc_a", "env_p", yest.Add(-time.Hour), now)
	if err != nil || len(s1h) != 1 || s1h[0].ReplicasMax != 2 || s1h[0].CPUMilliMax != 300 {
		t.Fatalf("ServiceMetrics1h = %+v, err=%v", s1h, err)
	}
	s1d, err := st.ServiceMetrics1d(ctx, "org_1", "acme", "svc_a", "env_p", yest.Add(-24*time.Hour), now)
	if err != nil || len(s1d) != 1 || s1d[0].CPUMilliMax != 300 || s1d[0].NetRxBytes != 3500 {
		t.Fatalf("ServiceMetrics1d = %+v, err=%v", s1d, err)
	}

	// 2. Node memory metrics.
	if err := st.PutNodeMetrics(ctx, []store.NodeMetricPoint{
		{NodeID: "nod_1", At: yest, Detailed: true, TotalMB: 4096, UsedMB: 1000, WorkloadsMB: 500},
		{NodeID: "nod_1", At: yest.Add(time.Minute), Detailed: true, TotalMB: 4096, UsedMB: 1400, WorkloadsMB: 700},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupNodeMetrics(ctx, now); err != nil {
		t.Fatal(err)
	}
	n1d, err := st.NodeMetrics1d(ctx, "nod_1", yest.Add(-24*time.Hour), now)
	if err != nil || len(n1d) != 1 || n1d[0].UsedMBMax != 1400 || n1d[0].UsedMBAvg != 1200 {
		t.Fatalf("NodeMetrics1d = %+v, err=%v", n1d, err)
	}

	// 3. HTTP router metrics.
	if err := st.PutHTTPMetrics(ctx, "org_1", "acme", []store.HTTPMetric{
		{ServiceID: "svc_a", EnvironmentID: "env_p", NodeID: "n1", Router: "r1", At: yest, LastSample: yest, Seconds: 60, Statuses: map[int]int64{200: 120, 502: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupHTTPMetrics(ctx, "org_1", "acme", now); err != nil {
		t.Fatal(err)
	}
	h1d, err := st.HTTPMetrics1d(ctx, "org_1", "acme", "svc_a", "env_p", yest.Add(-24*time.Hour), now)
	if err != nil || len(h1d) != 1 || h1d[0].Requests != 123 || h1d[0].Status2xx != 120 || h1d[0].Status5xx != 3 {
		t.Fatalf("HTTPMetrics1d = %+v, err=%v", h1d, err)
	}

	// 4. WAF events -> daily stats + Archive-Before-Prune cold watermark guard.
	if err := st.AddWAFEvents(ctx, "org_1", "acme", []core.WAFEvent{
		{ID: "waf_1", OrgID: "org_1", ProjectID: "prj_1", ServiceID: "svc_a", EnvironmentID: "env_p", At: yest, Action: "block", Matches: []core.WAFMatch{{RuleID: 942100}}},
		{ID: "waf_2", OrgID: "org_1", ProjectID: "prj_1", ServiceID: "svc_a", EnvironmentID: "env_p", At: yest.Add(time.Minute), Action: "log", Matches: []core.WAFMatch{{RuleID: 941100}}},
	}); err != nil {
		t.Fatal(err)
	}
	// Prune with coldWatermarkSec older than yest must keep hot waf_events unpruned while still writing warm daily stats!
	if err := st.PruneWAFEvents(ctx, "org_1", "acme", now, yest.Add(-time.Hour).Unix(), now); err != nil {
		t.Fatal(err)
	}
	kept, err := st.WAFEvents(ctx, "org_1", "acme", core.WAFEventFilter{ProjectID: "prj_1", Limit: 10})
	if err != nil || len(kept) != 2 {
		t.Fatalf("cold watermark failed to protect unarchived WAF events: %d, err=%v", len(kept), err)
	}
	// Once coldWatermark advances past yest, prune removes hot events while warm daily stats persist.
	if err := st.PruneWAFEvents(ctx, "org_1", "acme", now, now.Unix(), now); err != nil {
		t.Fatal(err)
	}
	afterPrune, err := st.WAFEvents(ctx, "org_1", "acme", core.WAFEventFilter{ProjectID: "prj_1", Limit: 10})
	if err != nil || len(afterPrune) != 0 {
		t.Fatalf("expected hot WAF events pruned, got %d", len(afterPrune))
	}
	trend, err := st.WAFDailyTrend(ctx, "org_1", "acme", "prj_1", "", "", yest.Add(-24*time.Hour), now)
	if err != nil || len(trend) != 4 {
		t.Fatalf("WAFDailyTrend = %+v, err=%v (want 4 rows: 2 totals + 2 rules)", trend, err)
	}
}
