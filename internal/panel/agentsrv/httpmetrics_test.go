package agentsrv

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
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
	for i := range 2 {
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
	for i := range 2 {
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
		for i := range 2 {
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

func TestEdgeLatencyValidationMergeAndEviction(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// 1. Invalid bounds (non-increasing / non-positive) are rejected and ignored.
	m.addEdgeLatency("bad_bounds", base, &agentpb.EdgeStatus{
		MetricsAtUnix:         base.Unix(),
		LatencyBucketBoundsMs: []int32{100, 100, 50},
		ServiceMetrics: []*agentpb.EdgeServiceLatency{{
			ServiceId: "svc1", EnvironmentId: "env1",
			LatencyBuckets: []uint64{1, 1, 1}, SampleCount: 3, AvgInFlight: 5,
		}},
	})
	if len(m.edgeLatency) != 0 {
		t.Fatalf("invalid bounds should be rejected, got %+v", m.edgeLatency)
	}

	// 2. NaN / +Inf / negative AvgInFlight are clamped to 0 and never corrupt aggregation.
	bounds := []int32{50, 200, 1000}
	m.addEdgeLatency("nod1", base, &agentpb.EdgeStatus{
		MetricsAtUnix:         base.Unix(),
		LatencyBucketBoundsMs: bounds,
		ServiceMetrics: []*agentpb.EdgeServiceLatency{
			{ServiceId: "svc_nan", EnvironmentId: "env1", LatencyBuckets: []uint64{10, 0, 0}, SampleCount: 10, AvgInFlight: math.NaN()},
			{ServiceId: "svc_inf", EnvironmentId: "env1", LatencyBuckets: []uint64{10, 0, 0}, SampleCount: 10, AvgInFlight: math.Inf(1)},
			{ServiceId: "svc_neg", EnvironmentId: "env1", LatencyBuckets: []uint64{10, 0, 0}, SampleCount: 10, AvgInFlight: -3.5},
			{ServiceId: "svc_ok", EnvironmentId: "env1", LatencyBuckets: []uint64{0, 10, 0}, SampleCount: 10, AvgInFlight: 4.0},
		},
	})
	// 3. Second node with mismatched bounds does NOT corrupt svc_ok's histogram buckets during merge.
	m.addEdgeLatency("nod2", base, &agentpb.EdgeStatus{
		MetricsAtUnix:         base.Unix(),
		LatencyBucketBoundsMs: []int32{10, 500, 5000},
		ServiceMetrics: []*agentpb.EdgeServiceLatency{
			{ServiceId: "svc_ok", EnvironmentId: "env1", LatencyBuckets: []uint64{0, 0, 1000}, SampleCount: 1000, AvgInFlight: 2.0},
		},
	})

	load, ok := m.EdgeLoad(base.Add(5*time.Second), 2*time.Minute)
	if !ok {
		t.Fatal("expected haveEdge=true")
	}
	for _, id := range []string{"svc_nan", "svc_inf", "svc_neg"} {
		el := load[[2]string{id, "env1"}]
		if math.IsNaN(el.AvgInFlight) || math.IsInf(el.AvgInFlight, 0) || el.AvgInFlight != 0 {
			t.Fatalf("%s AvgInFlight = %v, want 0", id, el.AvgInFlight)
		}
	}
	okLoad := load[[2]string{"svc_ok", "env1"}]
	if okLoad.AvgInFlight != 6.0 {
		t.Fatalf("svc_ok AvgInFlight = %v, want 6.0 (4.0+2.0)", okLoad.AvgInFlight)
	}
	// If mismatched nod2's 1000x 5000ms bucket had been merged into nod1's 1000ms bucket, P95 would be ~1000ms instead of <=200ms!
	// Deterministic node ordering ensures nod1 always wins over nod2 across repeated calls.
	for i := 0; i < 20; i++ {
		got, ok := m.EdgeLoad(base.Add(5*time.Second), 2*time.Minute)
		if !ok {
			t.Fatal("expected haveEdge=true")
		}
		el := got[[2]string{"svc_ok", "env1"}]
		if !el.HaveP95 || el.P95LatencyMS > 250 || el.SampleCount != 10 {
			t.Fatalf("iter %d: mismatched bounds corrupted P95: %+v", i, el)
		}
	}

	// Canonical default bounds take precedence over a mismatched node even if that node sorts earlier.
	m.addEdgeLatency("nod0_custom", base, &agentpb.EdgeStatus{
		MetricsAtUnix:         base.Unix(),
		LatencyBucketBoundsMs: []int32{10, 500, 5000},
		ServiceMetrics: []*agentpb.EdgeServiceLatency{
			{ServiceId: "svc_canon", EnvironmentId: "env1", LatencyBuckets: []uint64{0, 0, 1000}, SampleCount: 1000, AvgInFlight: 1.0},
		},
	})
	defBuckets := make([]uint64, len(defaultLatencyBoundsMS))
	defBuckets[4] = 20 // 15ms bucket
	m.addEdgeLatency("nod9_default", base, &agentpb.EdgeStatus{
		MetricsAtUnix:         base.Unix(),
		LatencyBucketBoundsMs: defaultLatencyBoundsMS,
		ServiceMetrics: []*agentpb.EdgeServiceLatency{
			{ServiceId: "svc_canon", EnvironmentId: "env1", LatencyBuckets: defBuckets, SampleCount: 20, AvgInFlight: 3.0},
		},
	})
	canonLoad, ok := m.EdgeLoad(base.Add(5*time.Second), 2*time.Minute)
	if !ok {
		t.Fatal("expected haveEdge=true")
	}
	canon := canonLoad[[2]string{"svc_canon", "env1"}]
	if !canon.HaveP95 || canon.P95LatencyMS > 20 || canon.SampleCount != 20 || canon.AvgInFlight != 4.0 {
		t.Fatalf("canonical bounds did not win over mismatched earlier node: %+v", canon)
	}

	// 4. dropHTTP evicts dropped node; flushHTTP evicts expired nodes.
	m.dropHTTP("nod0_custom")
	m.dropHTTP("nod9_default")
	m.dropHTTP("nod2")
	if _, exists := m.edgeLatency["nod2"]; exists {
		t.Fatal("dropHTTP did not evict nod2 from edgeLatency")
	}
	if err := m.flushHTTP(ctx, base.Add(3*time.Minute), false); err != nil {
		t.Fatal(err)
	}
	if len(m.edgeLatency) != 0 {
		t.Fatalf("flushHTTP did not evict stale edgeLatency nodes: %+v", m.edgeLatency)
	}
}

func BenchmarkFlushHTTPMetricsBatch(b *testing.B) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "acme", Name: "Acme"}, "usr_1", nil); err != nil {
		b.Fatal(err)
	}
	os := st.Org("org_a")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj_1"})
	if err != nil {
		b.Fatal(err)
	}
	const numServices = 25
	routers := make([]*agentpb.RouterHTTPMetric, numServices)
	for i := 0; i < numServices; i++ {
		sid := fmt.Sprintf("svc_%02d", i)
		did := fmt.Sprintf("dom_%02d", i)
		if err := os.CreateService(ctx, &core.Service{ID: sid, ProjectID: "prj_1"}); err != nil {
			b.Fatal(err)
		}
		if err := os.CreateDomain(ctx, &core.Domain{ID: did, ServiceID: sid, EnvironmentID: env.ID, Hostname: sid + ".test"}); err != nil {
			b.Fatal(err)
		}
		routers[i] = &agentpb.RouterHTTPMetric{
			Router:       "dom-" + did + "@file",
			StatusCounts: map[int32]int64{200: 100, 404: 2},
		}
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Ingress: true}); err != nil {
		b.Fatal(err)
	}
	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	telStore, err := telemetry.Open(b.TempDir(), telemetry.Options{Now: func() time.Time { return base }})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = telStore.Close() })

	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.telemetry = telStore

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := base.Add(time.Duration(i*2) * time.Minute)
		t1 := t0.Add(10 * time.Second)
		hb0 := &agentpb.Heartbeat{RouterHttpAtUnixNano: t0.UnixNano(), TraefikStartedAt: 1, RouterHttp: routers}
		routersNext := make([]*agentpb.RouterHTTPMetric, numServices)
		for j := 0; j < numServices; j++ {
			routersNext[j] = &agentpb.RouterHTTPMetric{
				Router:       routers[j].Router,
				StatusCounts: map[int32]int64{200: int64(100 + (i+1)*10), 404: 2},
			}
		}
		hb1 := &agentpb.Heartbeat{RouterHttpAtUnixNano: t1.UnixNano(), TraefikStartedAt: 1, RouterHttp: routersNext}
		b.StopTimer()
		m.addHTTP("nod_1", t0, hb0)
		m.addHTTP("nod_1", t1, hb1)
		b.StartTimer()
		if err := m.flushHTTP(ctx, t1.Add(90*time.Second), true); err != nil {
			b.Fatal(err)
		}
	}
}

func TestHTTPMetricsClampSecondsAndIsolateInvalidTarget(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "acme", Name: "Acme"}, "usr_1", nil); err != nil {
		t.Fatal(err)
	}
	os := st.Org("org_a")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj_1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"svc_ok", "svc_bad", "svc_fast"} {
		if err := os.CreateService(ctx, &core.Service{ID: id, ProjectID: "prj_1"}); err != nil {
			t.Fatal(err)
		}
		if err := os.CreateDomain(ctx, &core.Domain{ID: "dom_" + id, ServiceID: id, EnvironmentID: env.ID, Hostname: id + ".test"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Ingress: true}); err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 6, 10, 10, 0, 0, 0, time.UTC)
	telStore, err := telemetry.Open(t.TempDir(), telemetry.Options{Now: func() time.Time { return base }})
	if err != nil {
		t.Fatal(err)
	}
	defer telStore.Close()

	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.telemetry = telStore

	// 1. Accumulating >120s of source clock intervals in one panel minute (while each scrape
	// stays within the +/-60s clock-skew gate) clamps Seconds to 120 in addHTTP and persists
	// cleanly without PutHTTPMetrics returning core.ErrInvalid.
	for i := 0; i <= 5; i++ {
		received := base.Add(time.Duration(i*5) * time.Second)
		srcAt := base.Add(-55*time.Second + time.Duration(i*25)*time.Second) // 5 * 25s = 125s > 120s
		m.addHTTP("nod_1", received, &agentpb.Heartbeat{
			RouterHttpAtUnixNano: srcAt.UnixNano(),
			TraefikStartedAt:     1,
			RouterHttp: []*agentpb.RouterHTTPMetric{{
				Router:       "dom-dom_svc_fast@file",
				StatusCounts: map[int32]int64{200: int64(i * 10)},
			}},
		})
	}
	// 2. Inject a healthy sibling target and an invalid sibling target (bad status code + NaN seconds)
	// directly into the same flush minute: healthy sibling must persist without being retried for 5m.
	minKey := base.Unix() / 60
	m.mu.Lock()
	m.httpBuckets[httpKey{node: "nod_1", router: "dom-dom_svc_ok@file", minute: minKey}] = &store.HTTPMetric{
		NodeID:     "nod_1",
		Router:     "dom-dom_svc_ok@file",
		At:         base,
		LastSample: base.Add(10 * time.Second),
		Seconds:    0.25, // clamped to 1
		Statuses:   map[int]int64{200: 42},
	}
	m.httpBuckets[httpKey{node: "nod_1", router: "dom-dom_svc_bad@file", minute: minKey}] = &store.HTTPMetric{
		NodeID:     "nod_1",
		Router:     "dom-dom_svc_bad@file",
		At:         base,
		LastSample: base.Add(10 * time.Second),
		Seconds:    math.NaN(),
		Statuses:   map[int]int64{99: -5},
	}
	m.mu.Unlock()

	if err := m.flushHTTP(ctx, base.Add(90*time.Second), false); err != nil {
		t.Fatalf("flushHTTP returned unexpected error: %v", err)
	}
	m.mu.Lock()
	leftover := len(m.httpBuckets)
	m.mu.Unlock()
	if leftover != 0 {
		t.Fatalf("expected 0 retried buckets after flush, got %d", leftover)
	}

	okPts, err := telStore.HTTPMetrics1m(ctx, "org_a", "acme", "svc_ok", env.ID, base.Add(-time.Minute), time.Minute)
	if err != nil || len(okPts) != 1 || okPts[0].Statuses[200] != 42 {
		t.Fatalf("healthy sibling svc_ok = %+v err=%v, want 42", okPts, err)
	}
	fastPts, err := telStore.HTTPMetrics1m(ctx, "org_a", "acme", "svc_fast", env.ID, base.Add(-time.Minute), time.Minute)
	if err != nil || len(fastPts) != 1 || fastPts[0].Statuses[200] != 50 {
		t.Fatalf("clamped >120s svc_fast = %+v err=%v, want 50", fastPts, err)
	}
}
