package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const traefikMetrics = `# HELP traefik_router_requests_total How many HTTP requests are processed on a router, partitioned by service, status code, protocol, and method.
# TYPE traefik_router_requests_total counter
traefik_router_requests_total{code="200",method="GET",protocol="http",router="dom-dom_abc@file",service="svc-a@file"} 12
traefik_router_requests_total{code="404",method="GET",protocol="http",router="dom-dom_abc@file",service="svc-a@file"} 3
traefik_router_requests_total{code="200",method="POST",protocol="http",router="wake-dom_xyz@file",service="berth-panel@file"} 1.5e+01
traefik_router_requests_total{code="200",method="GET",protocol="http",router="odd\"name@file",service="x@file"} 2
traefik_router_requests_total{code="200",method="GET",protocol="http",service="x@file"} 9
traefik_service_requests_total{code="200",method="GET",protocol="http",service="svc-a@file"} 99
traefik_router_requests_total{code="200",router="bad@file"} NaN
`

func TestParseRouterRequests(t *testing.T) {
	got := parseRouterRequests(strings.NewReader(traefikMetrics))
	want := map[string]int64{"dom-dom_abc@file": 12, "wake-dom_xyz@file": 15, `odd"name@file`: 2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestRouterMetricsSample(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(traefikMetrics)) }))
	defer srv.Close()
	m := &routerMetrics{url: srv.URL}
	if got := m.sample(context.Background()); got["dom-dom_abc@file"] != 12 {
		t.Fatalf("sample = %v", got)
	}
	var off *routerMetrics
	if off.sample(context.Background()) != nil || (&routerMetrics{}).sample(context.Background()) != nil {
		t.Fatal("disabled scraper returned data")
	}
	down := &routerMetrics{url: "http://127.0.0.1:1/metrics"}
	if down.sample(context.Background()) != nil {
		t.Fatal("unreachable endpoint returned data")
	}
}

func TestHTTPMetricsAllStatusesAndIncompleteScrape(t *testing.T) {
	s, err := parseRouterHTTP(strings.NewReader(traefikMetrics + `
process_start_time_seconds 1000
traefik_router_requests_total{code="503",router="dom-dom_abc@file",method="GET"} 5
traefik_router_requests_total{code="503",router="dom-dom_abc@file",method="POST"} 2
traefik_router_requests_total{code="700",router="dom-dom_abc@file"} 100
`))
	if err != nil {
		t.Fatal(err)
	}
	if s.started != 1000 || s.at.IsZero() {
		t.Fatalf("missing scrape identity: %+v", s)
	}
	found := false
	for _, r := range s.routers {
		if r.Router == "dom-dom_abc@file" {
			found = true
			if !reflect.DeepEqual(r.StatusCounts, map[int32]int64{200: 12, 404: 3, 503: 7}) {
				t.Fatal(r)
			}
		}
	}
	if !found {
		t.Fatal("missing router")
	}
	if successfulRouterRequests(s)["dom-dom_abc@file"] != 12 {
		t.Fatal("changed preview activity semantics")
	}
	if partial, err := parseRouterHTTP(strings.NewReader(traefikMetrics + strings.Repeat("x", 2<<20))); err == nil || partial != nil {
		t.Fatal("accepted a partial scrape")
	}
}
