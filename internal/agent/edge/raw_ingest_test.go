package edge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/evumi/berth/internal/core"
)

func TestShardedTrafficCollectorConcurrentAndHLL14(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	c := newEdgeTrafficCollector(func() time.Time { return now })
	c.setHLLPrecision(core.EdgeTrafficHLLPrecision14)

	var rawCount atomic.Int64
	c.setRawSink(func(ev core.EdgeTrafficEvent) {
		rawCount.Add(1)
	})

	const workers = 16
	const perWorker = 250
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			svc := fmt.Sprintf("svc_%d", id%4)
			for i := 0; i < perWorker; i++ {
				ip := fmt.Sprintf("198.51.100.%d", (id*perWorker+i)%250+1)
				hdrs := trafficRequestHeaders{
					userAgent:      fmt.Sprintf("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.%d.%d Safari/537.36", id, i),
					secFetchDest:   "document",
					secFetchMode:   "navigate",
					secFetchSite:   "cross-site",
					accept:         "text/html,application/xhtml+xml",
					acceptLanguage: "en-US,en;q=0.9",
					isHTTPS:        true,
				}
				c.recordWithMeta("org_1", svc, "env_1", "app.example.com", "GET", "/pricing", "/pricing",
					"https://google.com/", ip, "text/html", hdrs, 200, 4096, fmt.Sprintf("req-%d-%d", id, i), 1500)
			}
		}(w)
	}
	wg.Wait()

	if got := rawCount.Load(); got != workers*perWorker {
		t.Fatalf("rawSink received %d events, want %d (100%% zero-drop)", got, workers*perWorker)
	}

	deltas := c.drain()
	if len(deltas) != 4 {
		t.Fatalf("drained %d service buckets, want 4", len(deltas))
	}
	var totalReqs uint64
	for _, d := range deltas {
		totalReqs += d.GetRequests()
		if len(d.GetVisitorHll()) != core.EdgeTrafficHLLRegisters14 {
			t.Fatalf("service %s HLL len = %d, want %d (p=14)", d.GetServiceId(), len(d.GetVisitorHll()), core.EdgeTrafficHLLRegisters14)
		}
	}
	if totalReqs != workers*perWorker {
		t.Fatalf("total drained requests = %d, want %d", totalReqs, workers*perWorker)
	}
}

func TestEdgeRawIngestorParquetEncodeAndSpoolReplay(t *testing.T) {
	spoolDir := t.TempDir()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	var failNext atomic.Bool
	failNext.Store(true)
	var mu sync.Mutex
	var delivered []RawParquetBatch

	sink := RawParquetSinkFunc(func(_ context.Context, batch RawParquetBatch) error {
		if failNext.Load() {
			return errors.New("temporary uplink outage")
		}
		mu.Lock()
		delivered = append(delivered, batch)
		mu.Unlock()
		return nil
	})

	in := newEdgeRawIngestor(edgeRawIngestConfig{
		NodeID:   "nod_edge1",
		SpoolDir: spoolDir,
		Sink:     sink,
		Now:      func() time.Time { return now },
	})
	defer in.Stop()

	in.Configure(RawIngestRuntimeConfig{
		Enabled:              true,
		FlushIntervalSeconds: 60,
		FlushMaxRows:         10000,
		MaxBufferMB:          32,
	})

	for i := 0; i < 120; i++ {
		in.Enqueue(core.EdgeTrafficEvent{
			OrgID:         "org_alpha",
			ServiceID:     fmt.Sprintf("svc_%d", i%3),
			EnvironmentID: "env_prod",
			AtNS:          now.Add(time.Duration(i) * time.Millisecond).UnixNano(),
			RequestID:     fmt.Sprintf("req_%04d", i),
			Host:          "site.example.com",
			Method:        "GET",
			Path:          fmt.Sprintf("/docs/%d", i),
			RouteKey:      "/docs/:id",
			Status:        200,
			Bytes:         2048,
			DurationUS:    3200,
			TrafficClass:  "page",
			ReferrerHost:  "github.com",
			VisitorHash:   fmt.Sprintf("%016x", i+1),
		})
	}

	// First flush fails delivery -> batch must be safely spooled to disk (zero data loss).
	if err := in.FlushNow(context.Background()); err == nil {
		t.Fatal("expected first flush to report sink error")
	}
	if len(delivered) != 0 {
		t.Fatalf("expected 0 delivered batches while sink failing, got %d", len(delivered))
	}

	// Sink recovers -> next flush replays the spooled Parquet file intact.
	failNext.Store(false)
	if err := in.FlushNow(context.Background()); err != nil {
		t.Fatalf("second flush failed: %v", err)
	}
	if len(delivered) != 1 {
		t.Fatalf("expected 1 replayed batch, got %d", len(delivered))
	}
	b := delivered[0]
	if b.OrgID != "org_alpha" || b.Dataset != core.ColdDatasetEdgeEvents || b.DayUTC != "2026-12-13" || b.RowCount != 120 {
		t.Fatalf("unexpected batch metadata: %+v", b)
	}

	// Decode the Zstd Parquet payload directly and verify sorted 100% row fidelity.
	pf, err := parquet.OpenFile(bytes.NewReader(b.ParquetRaw), int64(len(b.ParquetRaw)))
	if err != nil {
		t.Fatalf("parquet.OpenFile failed: %v", err)
	}
	r := parquet.NewGenericReader[core.EdgeTrafficEvent](pf)
	defer r.Close()
	rows := make([]core.EdgeTrafficEvent, 200)
	n, _ := r.Read(rows)
	if n != 120 {
		t.Fatalf("decoded %d parquet rows, want 120", n)
	}
	for i := 1; i < n; i++ {
		if rows[i].ServiceID < rows[i-1].ServiceID || (rows[i].ServiceID == rows[i-1].ServiceID && rows[i].AtNS < rows[i-1].AtNS) {
			t.Fatalf("parquet rows not sorted by (service_id, at_ns) at index %d", i)
		}
	}
	if rows[0].NodeID != "nod_edge1" {
		t.Fatalf("expected NodeID nod_edge1, got %q", rows[0].NodeID)
	}
}
