package api

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

func TestHTTPMetricsAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	now := h.s.now().Truncate(time.Minute)
	ps := []store.HTTPMetric{
		{ServiceID: w.svc, EnvironmentID: w.prod, NodeID: "a", Router: "dom-a@file", At: now.Add(-time.Minute), LastSample: now, Seconds: 50, Statuses: map[int]int64{200: 100, 404: 10, 500: 5}},
		{ServiceID: w.svc, EnvironmentID: w.prod, NodeID: "b", Router: "dom-a@file", At: now.Add(-time.Minute), LastSample: now, Seconds: 50, Statuses: map[int]int64{200: 50}},
	}
	if err := h.db.Org(w.orgA).PutHTTPMetrics(context.Background(), ps); err != nil {
		t.Fatal(err)
	}
	path := "/orgs/" + w.orgA + "/services/" + w.svc + "/http-metrics"
	var got httpMetricsResponse
	w.owner.must(200, "GET", path, nil, &got)
	if len(got.Points) != 1 || got.Points[0].Requests != 165 || math.Abs(got.Points[0].QPS-3.3) > 1e-9 || got.Stale || got.ResolutionSeconds != 60 {
		t.Fatalf("got %+v", got)
	}
	w.owner.must(200, "GET", path+"?environment="+w.preview, nil, &got)
	if len(got.Points) != 0 || got.LastSample != nil {
		t.Fatal("environment leaked", got)
	}
	w.owner.must(422, "GET", path+"?since=broken", nil, nil)
	w.owner.must(404, "GET", path+"?environment=missing", nil, nil)
	w.owner.must(200, "GET", path+"?since="+now.Add(-7*24*time.Hour).Format(time.RFC3339), nil, &got)
	if got.ResolutionSeconds != 900 || len(got.Points) != 1 || got.Points[0].Requests != 165 {
		t.Fatalf("downsample %+v", got)
	}
}
