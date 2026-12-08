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
)

func TestEdgeTrafficMultiNodeIngestFlushAndPending(t *testing.T) {
	ctx := context.Background()
	st, envID := httpFixture(t, "svc_1")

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
