package otel

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/otelstore"
)

// cappedStore reports a chosen disk usage in front of a real store.
type cappedStore struct {
	*otelstore.Store
	bytes int64
}

func (s *cappedStore) DiskUsageBytes(string, string) (int64, error) { return s.bytes, nil }

func TestHandleBatchOverCapKeepsREDAndCountsDroppedTraces(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	tel, err := otelstore.Open(t.TempDir(), otelstore.Options{Now: func() time.Time { return fx.now }})
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Close()
	if err := fx.st.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Name: "n1", Worker: true}); err != nil {
		t.Fatal(err)
	}
	capped := &cappedStore{Store: tel}
	m := New(Config{Store: fx.st, Telemetry: capped, Now: func() time.Time { return fx.now }})
	send := func(batchID, traceID string) {
		t.Helper()
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if err := json.NewEncoder(zw).Encode(otelwire.UplinkBatch{
			Version: 1, NodeID: "nod_1",
			REDBuckets: []otelwire.REDBucket{{OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, BucketUnix: fx.now.Unix(), Operation: "GET /", Requests: 7, Hist: []uint32{7}}},
			Traces: []otelwire.TraceBundle{{OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, TraceID: traceID, StartedAtNS: fx.now.UnixNano(),
				Spans: []otelwire.SpanWire{{SpanID: "0000000000000001", Name: "s", StartUnixNS: fx.now.UnixNano()}}}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if ack := m.HandleBatch(ctx, "nod_1", &agentpb.OtelTelemetryBatch{BatchId: batchID, GzipPayload: buf.Bytes()}); !ack.GetAccepted() {
			t.Fatalf("ack = %+v", ack)
		}
	}
	send("b1", "11111111111111111111111111111111")
	capped.bytes = 1 << 40
	send("b2", "22222222222222222222222222222222")

	red, err := tel.QueryRED(ctx, fx.orgA, "acmeinc", fx.svcA.ID, fx.envA, fx.now.Add(-5*time.Minute), fx.now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if red.TotalRequests != 14 {
		t.Fatalf("requests = %d, want 14", red.TotalRequests)
	}
	traces, err := tel.QueryTraces(ctx, fx.orgA, "acmeinc", otelstore.TraceFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 1 {
		t.Fatalf("traces = %d, want only the one stored before the cap", len(traces))
	}
	view, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Nodes) != 1 || view.Nodes[0].Dropped != 1 {
		t.Fatalf("nodes = %+v, want 1 dropped trace", view.Nodes)
	}
}
