package otelstore

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/otelwire"
)

func ingestErrorBurst(t *testing.T, st *Store, batchID string, at time.Time) {
	t.Helper()
	if _, err := st.IngestBatch(context.Background(), "org_r", "red-res", batchID, []otelwire.REDBucket{{
		OrgID: "org_r", ServiceID: "svc_1", EnvironmentID: "env_1", BucketUnix: at.Unix(),
		Operation: "GET /x", Requests: 100, Errors: 100, DurationSumUS: 100_000, Hist: histFromUS(1000),
	}}, nil, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestQueryREDIdleWindowIsEmpty(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 47, 0, 0, time.UTC)
	cases := []struct {
		name     string
		burst    time.Time
		from, to time.Time
	}{
		{"earlier in the same hour", now.Add(-40 * time.Minute), now.Add(-5 * time.Minute), now},
		{"in an earlier hour", now.Add(-6 * time.Hour), now.Add(-5 * time.Minute), now},
		{"on an earlier day", now.Add(-30 * time.Hour), now.Add(-5 * time.Minute), now},
		{"one hour window after the burst", now.Add(-3 * time.Hour), now.Add(-time.Hour), now},
		{"one day window after the burst", now.Add(-35 * time.Hour), now.Add(-24 * time.Hour), now},
		{"idle hourly window", now.Add(-20 * 24 * time.Hour), now.Add(-15 * 24 * time.Hour), now.Add(-12 * 24 * time.Hour)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			ingestErrorBurst(t, st, "b1", tc.burst)
			red, err := st.QueryRED(context.Background(), "org_r", "red-res", "svc_1", "env_1", tc.from, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			if red.TotalRequests != 0 || red.TotalErrors != 0 || len(red.Series) != 0 {
				t.Fatalf("idle window = req:%d err:%d series:%v", red.TotalRequests, red.TotalErrors, red.Series)
			}
		})
	}
}

func TestQueryREDCoarseResolutions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 12, 47, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ingestErrorBurst(t, st, "hourly", now.Add(-10*24*time.Hour))
	ingestErrorBurst(t, st, "daily", now.Add(-40*24*time.Hour))
	ingestErrorBurst(t, st, "recent", now.Add(-3*time.Hour))

	check := func(name string, from, to time.Time, wantReq int64, wantRes int) {
		t.Helper()
		red, err := st.QueryRED(ctx, "org_r", "red-res", "svc_1", "env_1", from, to)
		if err != nil {
			t.Fatal(err)
		}
		if red.TotalRequests != wantReq || red.ResolutionSeconds != wantRes {
			t.Fatalf("%s: req:%d res:%d, want %d %d", name, red.TotalRequests, red.ResolutionSeconds, wantReq, wantRes)
		}
		for _, p := range red.Series {
			if p.Bucket.After(to) {
				t.Fatalf("%s: bucket %v after %v", name, p.Bucket, to)
			}
		}
	}
	check("1h", now.Add(-12*24*time.Hour), now.Add(-9*24*time.Hour), 100, 3600)
	check("1d", now.Add(-45*24*time.Hour), now, 300, 86400)

	// The disk cap evicts 1m buckets before 1h ones.
	h, release, err := st.acquire(ctx, "org_r", "red-res", false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	db, err := h.getMetricsDB(ctx, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM service_red_1m`); err != nil {
		t.Fatal(err)
	}
	check("evicted 1m, window holding the hour", now.Add(-24*time.Hour), now, 100, 3600)
	// The 09:00 bucket holds the burst but starts before this window.
	check("evicted 1m, window starting mid-hour", now.Add(-3*time.Hour), now, 0, 0)
}

// A bucket without latencies must not fail the batch it came in: the node would send it forever.
func TestIngestREDWithoutHistogram(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 47, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := otelwire.REDBucket{OrgID: "org_r", ServiceID: "svc_1", EnvironmentID: "env_1", BucketUnix: now.Add(-time.Minute).Unix(), Operation: "GET /x", Requests: 3}
	for _, batch := range []string{"b1", "b2"} {
		if _, err := st.IngestBatch(context.Background(), "org_r", "red-res", batch, []otelwire.REDBucket{b}, nil, now); err != nil {
			t.Fatal(err)
		}
	}
	red, err := st.QueryRED(context.Background(), "org_r", "red-res", "svc_1", "env_1", now.Add(-10*time.Minute), now)
	if err != nil || red.TotalRequests != 6 {
		t.Fatalf("requests = %d, err = %v; want 6", red.TotalRequests, err)
	}
}
