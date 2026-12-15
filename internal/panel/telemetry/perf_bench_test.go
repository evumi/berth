package telemetry

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func BenchmarkTelemetryWarmRollupQuery(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC)
	st, err := Open(b.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })

	// Populate 60 days of hot hourly rows (60*24 + 14 = 1,454 hourly rows), roll up to warm
	// yearly shard (setting watermark = todaySec) while keeping all 60d hot hourly rows.
	from := now.AddDate(0, 0, -60).Truncate(24 * time.Hour)

	edgeBuckets := make([]core.EdgeTrafficBucket, 0, 61*24)
	httpPts := make([]store.HTTPMetric, 0, 61*24)
	svcSamples := make([]ServiceMetricSample, 0, 61*24)
	var hll []byte
	for i := uint64(1); i <= 30; i++ {
		hll = core.AddHLL(hll, i*0x9e3779b97f4a7c15)
	}

	for day := 0; day <= 60; day++ {
		dayStart := from.AddDate(0, 0, day)
		maxHr := 24
		if day == 60 {
			maxHr = now.Hour()
		}
		for hr := 0; hr < maxHr; hr++ {
			t := dayStart.Add(time.Duration(hr) * time.Hour)
			edgeBuckets = append(edgeBuckets, core.EdgeTrafficBucket{
				OrgID:         "org_a",
				ServiceID:     "svc_web",
				EnvironmentID: "env_prod",
				Hour:          t,
				Requests:      500,
				Pages:         300,
				Errors:        2,
				Bytes:         1_500_000,
				Status2xx:     480,
				Status4xx:     18,
				Status5xx:     2,
				VisitorHLL:    hll,
				TopPages: []core.EdgeTrafficCount{
					{Key: "/", Count: 120},
					{Key: "/pricing", Count: 80},
					{Key: "/docs/getting-started", Count: 60},
					{Key: "/blog/release", Count: 40},
				},
				TopReferrers: []core.EdgeTrafficCount{
					{Key: "google.com", Count: 150},
					{Key: "github.com", Count: 90},
				},
				StatusCodes: []core.EdgeTrafficCount{
					{Key: "200", Count: 480},
					{Key: "404", Count: 18},
					{Key: "500", Count: 2},
				},
				IngressNodes: []string{"nod_1"},
			})
			httpPts = append(httpPts, store.HTTPMetric{
				ServiceID:     "svc_web",
				EnvironmentID: "env_prod",
				NodeID:        "nod_1",
				Router:        "dom-web@file",
				At:            t,
				LastSample:    t.Add(30 * time.Second),
				Seconds:       60,
				Statuses:      map[int]int64{200: 480, 404: 18, 500: 2},
			})
			svcSamples = append(svcSamples, ServiceMetricSample{
				InstanceID:    "ins_1",
				ServiceID:     "svc_web",
				EnvironmentID: "env_prod",
				NodeID:        "nod_1",
				At:            t,
				CPUMilli:      250,
				MemoryMB:      512,
				NetRxBytes:    int64((day*24 + hr + 1) * 100000),
				NetTxBytes:    int64((day*24 + hr + 1) * 50000),
			})
		}
	}

	if err := st.MergeEdgeTraffic(ctx, "org_a", "acme", edgeBuckets); err != nil {
		b.Fatal(err)
	}
	if err := st.RollupEdgeTrafficDaily(ctx, "org_a", "acme", now); err != nil {
		b.Fatal(err)
	}
	if err := st.PutHTTPMetrics(ctx, "org_a", "acme", httpPts); err != nil {
		b.Fatal(err)
	}
	if err := st.RollupHTTPMetrics(ctx, "org_a", "acme", now); err != nil {
		b.Fatal(err)
	}
	if err := st.PutServiceMetrics(ctx, "org_a", "acme", svcSamples); err != nil {
		b.Fatal(err)
	}
	if err := st.RollupServiceMetrics(ctx, "org_a", "acme", now); err != nil {
		b.Fatal(err)
	}

	// Also seed 60 days of node metrics for LatestNodeMetrics & NodeMetrics1d.
	nodePts := make([]store.NodeMetricPoint, 0, 10*120)
	for n := 0; n < 10; n++ {
		nodeID := fmt.Sprintf("nod_%02d", n)
		for m := 0; m < 120; m++ {
			nodePts = append(nodePts, store.NodeMetricPoint{
				NodeID:      nodeID,
				At:          now.Add(-time.Duration(m) * time.Minute),
				TotalMB:     16384,
				UsedMB:      8192,
				WorkloadsMB: 4096,
			})
		}
	}
	if err := st.PutNodeMetrics(ctx, nodePts); err != nil {
		b.Fatal(err)
	}

	b.Run("EdgeTrafficDaily60d", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got, err := st.EdgeTrafficDaily(ctx, "org_a", "acme", "svc_web", "env_prod", from, now)
			if err != nil || len(got) < 60 {
				b.Fatalf("EdgeTrafficDaily failed: len=%d err=%v", len(got), err)
			}
		}
	})

	b.Run("ServiceMetrics1d60d", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got, err := st.ServiceMetrics1d(ctx, "org_a", "acme", "svc_web", "env_prod", from, now)
			if err != nil || len(got) < 60 {
				b.Fatalf("ServiceMetrics1d failed: len=%d err=%v", len(got), err)
			}
		}
	})

	b.Run("HTTPMetrics1d60d", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got, err := st.HTTPMetrics1d(ctx, "org_a", "acme", "svc_web", "env_prod", from, now)
			if err != nil || len(got) < 60 {
				b.Fatalf("HTTPMetrics1d failed: len=%d err=%v", len(got), err)
			}
		}
	})

	b.Run("LatestNodeMetrics", func(b *testing.B) {
		since := now.Add(-2 * time.Hour)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got, err := st.LatestNodeMetrics(ctx, since)
			if err != nil || len(got) != 10 {
				b.Fatalf("LatestNodeMetrics failed: len=%d err=%v", len(got), err)
			}
		}
	})
}
