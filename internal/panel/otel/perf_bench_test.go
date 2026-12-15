package otel

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/otelstore"
)

func BenchmarkOTelStoreHandleBatchUsage(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "acmeinc", Name: "Acme"}, "usr_a", nil); err != nil {
		b.Fatal(err)
	}
	os := st.Org("org_a")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj_a", Slug: "shop", Name: "Shop"})
	if err != nil {
		b.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "svc_a", ProjectID: "prj_a", Slug: "api", Name: "api"}); err != nil {
		b.Fatal(err)
	}

	telStore, err := otelstore.Open(b.TempDir(), otelstore.Options{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = telStore.Close() })

	// Pre-populate 20,000 existing trace_summaries rows in batches of 500.
	const totalExisting = 20000
	const seedChunk = 500
	for start := 0; start < totalExisting; start += seedChunk {
		traces := make([]otelwire.TraceBundle, seedChunk)
		for i := 0; i < seedChunk; i++ {
			idx := start + i
			ts := now.Add(-time.Duration(totalExisting-idx) * time.Second).UnixNano()
			traces[i] = otelwire.TraceBundle{
				OrgID:         "org_a",
				OrgSlug:       "acmeinc",
				ProjectID:     "prj_a",
				ServiceID:     "svc_a",
				ServiceName:   "api",
				EnvironmentID: env.ID,
				TraceID:       fmt.Sprintf("%032x", idx+1),
				RootSpanName:  "GET /orders",
				RootKind:      "server",
				HTTPMethod:    "GET",
				HTTPRoute:     "/orders",
				HTTPStatus:    200,
				Status:        "ok",
				StartedAtNS:   ts,
				DurationUS:    12000,
				SpanCount:     1,
			}
		}
		if _, err := telStore.IngestBatch(ctx, "org_a", "acmeinc", fmt.Sprintf("seed:%d", start), nil, traces, now); err != nil {
			b.Fatal(err)
		}
	}

	mgr := New(Config{
		Store:     st,
		Telemetry: telStore,
		Now:       func() time.Time { return now },
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	hist := make([]uint32, otelwire.NumHistBuckets)
	hist[4] = 10

	// Build a realistic small uplink batch (1 RED bucket) compressed with gzip.
	wire := otelwire.UplinkBatch{
		Version:         1,
		NodeID:          "node_1",
		GeneratedAtUnix: now.Unix(),
		REDBuckets: []otelwire.REDBucket{{
			OrgID:         "org_a",
			OrgSlug:       "acmeinc",
			ServiceID:     "svc_a",
			EnvironmentID: env.ID,
			BucketUnix:    now.Truncate(time.Minute).Unix(),
			Operation:     "GET /orders",
			Requests:      10,
			Errors:        0,
			DurationSumUS: 120000,
			DurationMaxUS: 25000,
			Hist:          hist,
		}},
	}
	rawJSON, err := json.Marshal(wire)
	if err != nil {
		b.Fatal(err)
	}
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	if _, err := zw.Write(rawJSON); err != nil {
		b.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		b.Fatal(err)
	}
	gzPayload := gzBuf.Bytes()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ack := mgr.HandleBatch(ctx, "node_1", &agentpb.OtelTelemetryBatch{
			BatchId:     fmt.Sprintf("bench:%d", i),
			NodeId:      "node_1",
			GzipPayload: gzPayload,
		})
		if !ack.GetAccepted() {
			b.Fatalf("batch not accepted: %+v", ack)
		}
	}
}
