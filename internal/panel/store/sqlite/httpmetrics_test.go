package sqlite

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestHTTPMetricsAggregationRetentionAndScope(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 101)
	b := buildGraph(t, db, "bravo", 102)
	os := db.Org(a.org.ID)
	now := time.Now().UTC().Truncate(time.Minute)
	p := store.HTTPMetric{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, NodeID: "a", Router: "dom-a@file", At: now, LastSample: now.Add(50 * time.Second), Seconds: 50, Statuses: map[int]int64{200: 100, 500: 10}}
	q := p
	q.NodeID = "b"
	q.Seconds = 25
	q.Statuses = map[int]int64{200: 50, 404: 5}
	must(t, os.PutHTTPMetrics(ctx, []store.HTTPMetric{p, q}))
	must(t, os.PutHTTPMetrics(ctx, []store.HTTPMetric{p})) // idempotent retry
	got, err := os.HTTPMetrics(ctx, a.service.ID, a.prod.ID, now, time.Minute)
	must(t, err)
	if len(got) != 1 || got[0].QPS != 4.4 || got[0].Statuses[200] != 150 || got[0].Statuses[404] != 5 || got[0].Statuses[500] != 10 {
		t.Fatalf("aggregation %+v", got)
	}
	if _, err := db.Org(b.org.ID).HTTPMetrics(ctx, a.service.ID, a.prod.ID, now, time.Minute); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	bad := p
	bad.EnvironmentID = b.prod.ID
	if err := os.PutHTTPMetrics(ctx, []store.HTTPMetric{bad}); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	p.At = now.Add(-8 * 24 * time.Hour)
	must(t, os.PutHTTPMetrics(ctx, []store.HTTPMetric{p}))
	must(t, db.System().PruneMetrics(ctx, now.Add(-7*24*time.Hour)))
	got, err = os.HTTPMetrics(ctx, a.service.ID, a.prod.ID, time.Time{}, time.Minute)
	must(t, err)
	if len(got) != 1 {
		t.Fatal("retention failed", len(got))
	}
	got, err = os.HTTPMetrics(ctx, a.service.ID, a.preview.ID, time.Time{}, time.Minute)
	must(t, err)
	if len(got) != 0 {
		t.Fatal("environment leak")
	}
}

func TestHTTPMetricsDownsampleMissingMinutesAndStatuses(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 101)
	os := db.Org(a.org.ID)
	base := time.Now().UTC().Truncate(15 * time.Minute)
	ps := []store.HTTPMetric{
		{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, NodeID: "a", Router: "dom-a@file", At: base, LastSample: base.Add(60 * time.Second), Seconds: 60, Statuses: map[int]int64{200: 60, 500: 60}},
		{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, NodeID: "b", Router: "dom-b@file", At: base, LastSample: base.Add(60 * time.Second), Seconds: 30, Statuses: map[int]int64{200: 60}},
		{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, NodeID: "a", Router: "dom-a@file", At: base.Add(2 * time.Minute), LastSample: base.Add(3 * time.Minute), Seconds: 60, Statuses: map[int]int64{200: 60}},
	}
	must(t, os.PutHTTPMetrics(ctx, ps))
	for _, resolution := range []time.Duration{5 * time.Minute, 15 * time.Minute} {
		got, err := os.HTTPMetrics(ctx, a.service.ID, a.prod.ID, base, resolution)
		must(t, err)
		// Minute rates are 4 and 1. Missing minute is excluded; absent 500 in the second
		// observed minute still uses the same two-minute denominator as the 200 series.
		if len(got) != 1 || math.Abs(got[0].QPS-2.5) > 1e-9 || got[0].Statuses[200] != 180 || got[0].Statuses[500] != 60 || !got[0].LastSample.Equal(base.Add(3*time.Minute)) {
			t.Fatalf("%s: %+v", resolution, got)
		}
	}
}
