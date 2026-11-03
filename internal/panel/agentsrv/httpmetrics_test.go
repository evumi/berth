package agentsrv

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestHTTPMetricsDeltaAndGaps(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	m := newMetricsAgg(memstore.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	sample := func(node string, sec int, counts map[int32]int64, started float64) {
		at := base.Add(time.Duration(sec) * time.Second)
		m.addHTTP(node, at, &agentpb.Heartbeat{RouterHttpAtUnixNano: at.UnixNano(), TraefikStartedAt: started, RouterHttp: []*agentpb.RouterHTTPMetric{{Router: "dom-domain@file", StatusCounts: counts}}})
	}
	sample("a", 0, map[int32]int64{200: 100}, 1)
	sample("a", 10, map[int32]int64{200: 120, 404: 3, 500: 2}, 1)
	sample("a", 10, map[int32]int64{200: 120, 404: 3, 500: 2}, 1) // duplicate
	sample("b", 0, map[int32]int64{200: 1000}, 1)
	sample("b", 10, map[int32]int64{200: 1030}, 1)
	a := m.httpBuckets[httpKey{"a", "dom-domain@file", base.Unix() / 60}]
	if a == nil || a.Seconds != 10 || a.Statuses[200] != 20 || a.Statuses[404] != 3 || a.Statuses[500] != 2 {
		t.Fatalf("delta %+v", a)
	}
	// The request rate is the same delta over the same seconds (25 requests in 10 s).
	if r, ok := m.HTTPRate("a", base.Add(10*time.Second)); !ok || r.RequestsPerSecond != 2.5 || !r.At.Equal(base.Add(10*time.Second)) {
		t.Fatalf("rate %+v %v", r, ok)
	}
	if _, ok := m.HTTPRate("a", base.Add(2*time.Minute)); ok {
		t.Fatal("a rate older than a minute is still reported")
	}
	if _, ok := m.HTTPRate("c", base); ok {
		t.Fatal("unknown node has a rate")
	}
	if len(m.httpBuckets) != 2 {
		t.Fatal("nodes mixed")
	}
	sample("a", 20, map[int32]int64{200: 2}, 2) // restart
	if _, ok := m.HTTPRate("a", base.Add(20*time.Second)); ok {
		t.Fatal("a restart baseline has a rate")
	}
	sample("a", 30, map[int32]int64{200: 12}, 2)
	if a.Seconds != 20 || a.Statuses[200] != 30 {
		t.Fatalf("restart counted history %+v", a)
	}
	sample("a", 70, map[int32]int64{200: 1000}, 2) // long gap: baseline only
	if len(m.httpBuckets) != 2 {
		t.Fatal("long gap generated traffic")
	}
	m.addHTTP("a", base.Add(75*time.Second), &agentpb.Heartbeat{}) // failed scrape/old agent
	sample("a", 80, map[int32]int64{200: 2000}, 2)
	if len(m.httpBuckets) != 2 {
		t.Fatal("failed scrape generated traffic")
	}
	sample("a", 90, map[int32]int64{200: 2000}, 2)
	z := m.httpBuckets[httpKey{"a", "dom-domain@file", base.Unix()/60 + 1}]
	if z == nil || z.Seconds != 10 || z.Statuses[200] != 0 {
		t.Fatal("observed zero lost")
	}
	if err := m.flushHTTP(context.Background(), base.Add(3*time.Minute), false); err != nil {
		t.Fatal(err)
	}
	if len(m.httpPrev) != 0 || len(m.httpBuckets) != 0 {
		t.Fatal("stale state retained")
	}
}

func httpFixture(t *testing.T, services ...string) (*memstore.Store, string) {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org")
	env, err := os.CreateProject(ctx, &core.Project{ID: "project"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range services {
		if err := os.CreateService(ctx, &core.Service{ID: id, ProjectID: "project"}); err != nil {
			t.Fatal(err)
		}
		if err := os.CreateDomain(ctx, &core.Domain{ID: "domain_" + id, ServiceID: id, EnvironmentID: env.ID, Hostname: id + ".test"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "ingress", Ingress: true}); err != nil {
		t.Fatal(err)
	}
	return st, env.ID
}

func TestHTTPMetricsReadRouter(t *testing.T) {
	st, env := httpFixture(t, "svc")
	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		at := base.Add(time.Duration(i*10) * time.Second)
		m.addHTTP("ingress", at, &agentpb.Heartbeat{RouterHttpAtUnixNano: at.UnixNano(), RouterHttp: []*agentpb.RouterHTTPMetric{
			{Router: "dom-domain_svc@file", StatusCounts: map[int32]int64{500: int64(i * 3)}},
			// routing.Render creates this GET/HEAD-specific router alongside the normal router.
			{Router: "dom-domain_svc-read@file", StatusCounts: map[int32]int64{200: int64(i * 10), 404: int64(i * 2)}},
		}})
	}
	if err := m.flushHTTP(context.Background(), base.Add(90*time.Second), false); err != nil {
		t.Fatal(err)
	}
	ps, err := st.Org("org").HTTPMetrics(context.Background(), "svc", env, base, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].QPS != 1.5 || ps[0].Statuses[200] != 10 || ps[0].Statuses[404] != 2 || ps[0].Statuses[500] != 3 {
		t.Fatalf("read requests lost: %+v", ps)
	}
}

func TestHTTPMetricsClockSkewDoesNotOverwriteFlushedBucket(t *testing.T) {
	for _, skew := range []time.Duration{-50 * time.Second, 40 * time.Second} {
		t.Run(skew.String(), func(t *testing.T) {
			st, env := httpFixture(t, "svc")
			m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
			base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
			for i := 0; i <= 18; i++ {
				received := base.Add(time.Duration(i*10) * time.Second)
				m.addHTTP("ingress", received, &agentpb.Heartbeat{RouterHttpAtUnixNano: received.Add(skew).UnixNano(), RouterHttp: []*agentpb.RouterHTTPMetric{{Router: "dom-domain_svc@file", StatusCounts: map[int32]int64{200: int64(i * 10)}}}})
				if err := m.flushHTTP(context.Background(), received, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.flushHTTP(context.Background(), base.Add(5*time.Minute), false); err != nil {
				t.Fatal(err)
			}
			ps, err := st.Org("org").HTTPMetrics(context.Background(), "svc", env, base.Add(-time.Minute), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			var total int64
			for _, p := range ps {
				total += p.Statuses[200]
			}
			if total != 180 {
				t.Fatalf("clock skew lost requests: got %d, want 180; %+v", total, ps)
			}
		})
	}
}

type httpDeletingStore struct {
	store.Store
	once sync.Once
}
type httpDeletingOrg struct {
	store.OrgStore
	parent *httpDeletingStore
}

func (s *httpDeletingStore) Org(id string) store.OrgStore {
	return &httpDeletingOrg{OrgStore: s.Store.Org(id), parent: s}
}
func (o *httpDeletingOrg) PutHTTPMetrics(ctx context.Context, ps []store.HTTPMetric) error {
	// Delete after the flush's domain snapshot but before its first scoped write.
	o.parent.once.Do(func() { _ = o.parent.Store.Org("org").DeleteService(ctx, "deleted") })
	return o.OrgStore.PutHTTPMetrics(ctx, ps)
}

func TestHTTPMetricsConcurrentDeletionKeepsOtherServices(t *testing.T) {
	st, env := httpFixture(t, "deleted", "healthy")
	m := newMetricsAgg(&httpDeletingStore{Store: st}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		at := base.Add(time.Duration(i*10) * time.Second)
		m.addHTTP("ingress", at, &agentpb.Heartbeat{RouterHttpAtUnixNano: at.UnixNano(), RouterHttp: []*agentpb.RouterHTTPMetric{
			{Router: "dom-domain_deleted@file", StatusCounts: map[int32]int64{200: int64(i * 10)}},
			{Router: "dom-domain_healthy@file", StatusCounts: map[int32]int64{200: int64(i * 20)}},
		}})
	}
	if err := m.flushHTTP(context.Background(), base.Add(90*time.Second), false); err != nil {
		t.Fatal(err)
	}
	ps, err := st.Org("org").HTTPMetrics(context.Background(), "healthy", env, base, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].Statuses[200] != 20 {
		t.Fatalf("healthy service lost alongside deleted service: %+v", ps)
	}
}

func TestHTTPRouterOwnershipNames(t *testing.T) {
	for input, want := range map[string]string{"dom-a@file": "a", "wake-a@file": "a", "notready-a@file": "a", "dom-a@docker": "", "api@internal": "", "dom-a": ""} {
		if got := domainForHTTPRouter(input); got != want {
			t.Fatalf("%s: %q", input, got)
		}
	}
}

func TestHTTPMetricsFlushIngressAndDomainMapping(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org")
	env, err := os.CreateProject(ctx, &core.Project{ID: "project"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "svc", ProjectID: "project"}); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDomain(ctx, &core.Domain{ID: "domain", ServiceID: "svc", EnvironmentID: env.ID, Hostname: "example.test"}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []core.Node{{ID: "a", Ingress: true}, {ID: "b", Ingress: true}, {ID: "worker", Ingress: false}} {
		if err := st.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	for _, node := range []string{"a", "b", "worker"} {
		for i := 0; i < 2; i++ {
			at := base.Add(time.Duration(i*10) * time.Second)
			m.addHTTP(node, at, &agentpb.Heartbeat{RouterHttpAtUnixNano: at.UnixNano(), RouterHttp: []*agentpb.RouterHTTPMetric{
				{Router: "dom-domain@file", StatusCounts: map[int32]int64{200: int64(100 + i*20), 500: int64(i * 5)}},
				{Router: "dom-unknown@file", StatusCounts: map[int32]int64{200: int64(100 + i*200)}},
			}})
		}
	}
	if err := m.flush(ctx, base.Add(90*time.Second), false); err != nil {
		t.Fatal(err)
	}
	ps, err := os.HTTPMetrics(ctx, "svc", env.ID, base, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].QPS != 5 || ps[0].Statuses[200] != 40 || ps[0].Statuses[500] != 10 {
		t.Fatalf("mapped metrics %+v", ps)
	}
}
