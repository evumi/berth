package agentsrv

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func TestEdgeTrafficMultiNodeIngestFlushAndPending(t *testing.T) {
	ctx := context.Background()
	st, envID := httpFixture(t, "svc_1")
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Ingress: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "nod_2", Ingress: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "nod_worker", Ingress: false}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 8, 11, 30, 0, 0, time.UTC)
	hour := now.Truncate(time.Hour)
	reg := &Registry{
		metrics: newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil))),
		now:     func() time.Time { return now },
	}

	hash := func(i int) uint64 {
		sum := sha256.Sum256([]byte(fmt.Sprintf("user-%d", i)))
		return binary.BigEndian.Uint64(sum[:8])
	}
	var hll1, hll2 []byte
	for i := 0; i < 40; i++ {
		hll1 = core.AddHLL(hll1, hash(i))
	}
	for i := 20; i < 60; i++ {
		hll2 = core.AddHLL(hll2, hash(i))
	}

	reg.metrics.addEdgeTraffic("nod_1", now, &agentpb.EdgeStatus{
		TrafficDeltas: []*agentpb.EdgeTrafficDelta{{
			OrgId: "org", ServiceId: "svc_1", EnvironmentId: envID, HourUnix: hour.Unix(),
			Requests: 120, Pages: 70, Errors: 2, Bytes: 5000,
			Status_2Xx: 110, Status_4Xx: 8, Status_5Xx: 2,
			AssetRequests: 30, AssetBytes: 2000, ProbeRequests: 12,
			VisitorHll:  hll1,
			TopPages:    []*agentpb.EdgeTrafficCount{{Key: "/", Count: 50}},
			BrokenLinks: []*agentpb.EdgeTrafficCount{{Key: "/old", Count: 5}},
		}},
	})
	reg.metrics.addEdgeTraffic("nod_2", now, &agentpb.EdgeStatus{
		TrafficDeltas: []*agentpb.EdgeTrafficDelta{{
			OrgId: "org", ServiceId: "svc_1", EnvironmentId: envID, HourUnix: hour.Unix(),
			Requests: 80, Pages: 40, Errors: 1, Bytes: 3000,
			Status_2Xx: 75, Status_4Xx: 4, Status_5Xx: 1,
			AssetRequests: 20, AssetBytes: 1500, ProbeRequests: 8,
			VisitorHll:  hll2,
			TopPages:    []*agentpb.EdgeTrafficCount{{Key: "/", Count: 30}, {Key: "/pricing", Count: 10}},
			BrokenLinks: []*agentpb.EdgeTrafficCount{{Key: "/old", Count: 2}},
		}},
	})
	// Non-ingress worker node traffic must be ignored in both PendingEdgeTraffic and flushEdgeTraffic.
	reg.metrics.addEdgeTraffic("nod_worker", now, &agentpb.EdgeStatus{
		TrafficDeltas: []*agentpb.EdgeTrafficDelta{{
			OrgId: "org", ServiceId: "svc_1", EnvironmentId: envID, HourUnix: hour.Unix(),
			Requests: 9999, Pages: 9999,
		}},
	})

	// Before flush, PendingEdgeTraffic exposes merged in-memory snapshot.
	pending := reg.PendingEdgeTraffic("org", "svc_1", envID, hour, hour.Add(time.Hour))
	if len(pending) != 1 || pending[0].Requests != 200 || len(pending[0].IngressNodes) != 2 {
		t.Fatalf("unexpected pending buckets: %+v", pending)
	}

	if err := reg.metrics.flushEdgeTraffic(ctx); err != nil {
		t.Fatal(err)
	}
	if rem := reg.PendingEdgeTraffic("org", "svc_1", envID, hour, hour.Add(time.Hour)); len(rem) != 0 {
		t.Fatalf("expected 0 pending after flush, got %d", len(rem))
	}

	stored, err := st.Org("org").EdgeTraffic(ctx, "svc_1", envID, hour, hour.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 {
		t.Fatalf("expected 1 stored bucket, got %d", len(stored))
	}
	b := stored[0]
	if b.Requests != 200 || b.Pages != 110 || b.Errors != 3 || b.ProbeRequests != 20 || len(b.IngressNodes) != 2 {
		t.Fatalf("unexpected stored bucket: %+v", b)
	}
	if est := core.EstimateHLL(b.VisitorHLL); est < 52 || est > 68 {
		t.Fatalf("expected ~60 deduplicated visitors across 2 nodes, got %d", est)
	}
}

func TestEdgeTrafficFlushIsolatedPerServiceAndOverflowConserved(t *testing.T) {
	ctx := context.Background()
	st, envID := httpFixture(t, "svc_live")
	now := time.Date(2026, 12, 8, 12, 15, 0, 0, time.UTC)
	hour := now.Truncate(time.Hour)
	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Excess TopPages beyond EdgeTrafficMaxPages must fold into TopPagesOther rather than disappearing.
	manyPages := make([]*agentpb.EdgeTrafficCount, 0, core.EdgeTrafficMaxPages+10)
	for i := 0; i < core.EdgeTrafficMaxPages+10; i++ {
		manyPages = append(manyPages, &agentpb.EdgeTrafficCount{Key: fmt.Sprintf("/p/%03d", i), Count: 2})
	}
	m.addEdgeTraffic("ingress", now, &agentpb.EdgeStatus{
		TrafficDeltas: []*agentpb.EdgeTrafficDelta{
			{
				OrgId: "org", ServiceId: "svc_deleted", EnvironmentId: envID, HourUnix: hour.Unix(),
				Requests: 50, Pages: 20,
			},
			{
				OrgId: "org", ServiceId: "svc_live", EnvironmentId: envID, HourUnix: hour.Unix(),
				Requests: 120, Pages: uint64(len(manyPages) * 2), TopPages: manyPages,
			},
		},
	})
	if err := m.flushEdgeTraffic(ctx); err != nil {
		t.Fatalf("flushEdgeTraffic returned unexpected error: %v", err)
	}
	stored, err := st.Org("org").EdgeTraffic(ctx, "svc_live", envID, hour, hour.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].Requests != 120 {
		t.Fatalf("deleted sibling service dropped live service traffic: %+v", stored)
	}
	var sum int64
	for _, p := range stored[0].TopPages {
		sum += p.Count
	}
	if sum+stored[0].TopPagesOther != int64(len(manyPages)*2) {
		t.Fatalf("overflow not conserved: sum=%d other=%d want=%d", sum, stored[0].TopPagesOther, len(manyPages)*2)
	}
}

func TestPendingEdgeTrafficBatch(t *testing.T) {
	ctx := t.Context()
	st, env := httpFixture(t, "svc_a")
	for _, n := range []*core.Node{{ID: "ingress_a", Ingress: true}, {ID: "ingress_b", Ingress: true}, {ID: "worker"}} {
		if err := st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	reg := &Registry{metrics: newMetricsAgg(st, slog.New(slog.DiscardHandler))}
	push := func(node, org, svc, env string, h time.Time, n uint64) {
		reg.metrics.addEdgeTraffic(node, at, &agentpb.EdgeStatus{TrafficDeltas: []*agentpb.EdgeTrafficDelta{{
			OrgId: org, ServiceId: svc, EnvironmentId: env, HourUnix: h.Unix(), Requests: n,
			VisitorHll: core.AddHLL(nil, 0x0011223344556677),
		}}})
	}
	push("ingress_a", "org", "svc_a", env, at, 5)
	push("ingress_b", "org", "svc_a", env, at, 2)
	push("ingress_a", "org", "svc_b", "env_b", at, 4)
	push("ingress_a", "org", "svc_b", "env_b", at.Add(-time.Hour), 1)
	push("ingress_a", "org", "svc_b", "env_b", at.Add(time.Hour), 900)
	push("ingress_a", "org", "svc_a", "env_b", at, 900)
	push("ingress_a", "org", "svc_c", env, at, 900)
	push("ingress_a", "org_other", "svc_a", env, at, 900)
	push("worker", "org", "svc_a", env, at, 900)
	targets := map[string]string{"svc_a": env, "svc_b": "env_b"}
	read := func() []core.EdgeTrafficBucket {
		return reg.PendingEdgeTrafficBatch(ctx, "org", targets, at.Add(-time.Hour), at.Add(time.Hour))
	}
	batches := read()
	if len(batches) != 3 || batches[0].ServiceID != "svc_a" || batches[0].Requests != 7 || batches[1].Requests != 1 || batches[2].Requests != 4 || core.EstimateHLL(batches[0].VisitorHLL) != 1 {
		t.Fatalf("invalid pending traffic: %+v", batches)
	}
	clear(batches[2].VisitorHLL)
	if core.EstimateHLL(read()[2].VisitorHLL) != 1 {
		t.Fatal("snapshot mutated the accumulator")
	}
}

func BenchmarkFlushEdgeTrafficBatch(b *testing.B) {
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
	for i := 0; i < numServices; i++ {
		sid := fmt.Sprintf("svc_%02d", i)
		if err := os.CreateService(ctx, &core.Service{ID: sid, ProjectID: "prj_1"}); err != nil {
			b.Fatal(err)
		}
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Ingress: true}); err != nil {
		b.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	hour := now.Truncate(time.Hour)
	telStore, err := telemetry.Open(b.TempDir(), telemetry.Options{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = telStore.Close() })

	m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.telemetry = telStore

	deltas := make([]*agentpb.EdgeTrafficDelta, numServices)
	for i := 0; i < numServices; i++ {
		deltas[i] = &agentpb.EdgeTrafficDelta{
			OrgId:         "org_a",
			ServiceId:     fmt.Sprintf("svc_%02d", i),
			EnvironmentId: env.ID,
			HourUnix:      hour.Unix(),
			Requests:      100,
			Pages:         60,
			Status_2Xx:    95,
			Status_4Xx:    4,
			Status_5Xx:    1,
			TopPages:      []*agentpb.EdgeTrafficCount{{Key: "/", Count: 60}},
		}
	}
	es := &agentpb.EdgeStatus{TrafficDeltas: deltas}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.addEdgeTraffic("nod_1", now, es)
		if err := m.flushEdgeTraffic(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
