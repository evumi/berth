package edge

import (
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestEdgeLatencyTrackerHistogramAndInFlight(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	tr := newEdgeLatencyTracker(clock)
	// 19 fast requests (10ms) and 1 slow request (500ms) -> P95 should sit near 500ms.
	for i := 0; i < 19; i++ {
		done := tr.begin("svc_a", "env_prod")
		advance(10 * time.Millisecond)
		done()
	}
	// Hold 2 concurrent requests for 3 seconds to build measurable in-flight area.
	d1 := tr.begin("svc_a", "env_prod")
	d2 := tr.begin("svc_a", "env_prod")
	advance(3 * time.Second)
	d1()
	d2()

	snaps, winSec, atUnix, bounds := tr.snapshot()
	if winSec != 30 || atUnix != clock().Unix() || len(bounds) != 24 {
		t.Fatalf("meta win=%d at=%d bounds=%d", winSec, atUnix, len(bounds))
	}
	if len(snaps) != 1 || snaps[0].ServiceId != "svc_a" || snaps[0].EnvironmentId != "env_prod" {
		t.Fatalf("unexpected snaps: %+v", snaps)
	}
	s := snaps[0]
	if s.SampleCount != 21 {
		t.Fatalf("count=%d want 21", s.SampleCount)
	}
	p95, ok := ApproxP95MS(s.LatencyBuckets, bounds)
	if !ok || p95 < 2000 || p95 > 3500 {
		t.Fatalf("p95=%v ok=%v (want near 3000ms)", p95, ok)
	}
	// 2 concurrent requests for 3s + 19*0.01s = 6.19 req-s / 30s ≈ 0.206 avg in-flight.
	if s.AvgInFlight < 0.18 || s.AvgInFlight > 0.25 {
		t.Fatalf("avgInFlight=%v want ~0.206", s.AvgInFlight)
	}

	// Advance past the 30s sliding window: old samples roll off cleanly.
	advance(35 * time.Second)
	snaps, _, _, _ = tr.snapshot()
	if len(snaps) != 0 {
		t.Fatalf("expected empty after sliding window, got %+v", snaps)
	}
}

func TestEdgeLatencyTrackerConstantConcurrencyNoSawtooth(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	tr := newEdgeLatencyTracker(clock)
	// Start 4 constant in-flight requests and hold them across multiple 5s slot boundaries.
	dones := make([]func(), 4)
	for i := range dones {
		dones[i] = tr.begin("svc_const", "env_prod")
	}
	advance(35 * time.Second) // fill the entire 30s sliding window

	// Sample at every 1-second offset across a full 5-second slot boundary.
	for step := 0; step < 8; step++ {
		snaps, _, _, _ := tr.snapshot()
		if len(snaps) != 1 {
			t.Fatalf("step %d: expected 1 snap, got %+v", step, snaps)
		}
		got := snaps[0].AvgInFlight
		if got < 3.85 || got > 4.15 {
			t.Fatalf("step %d (t=%s): AvgInFlight=%v, want ~4.0 without sawtooth bias", step, clock().Format(time.RFC3339), got)
		}
		advance(1 * time.Second)
	}
	for _, done := range dones {
		done()
	}
}

func TestEdgeLatencyTrackerRetainsZeroForRoutedIdleServices(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	tr := newEdgeLatencyTracker(clock)
	tr.setRouted([]latencyKey{
		{serviceID: "svc_burst", envID: "env_prod"},
		{serviceID: "svc_idle", envID: "env_prod"},
	})

	// Burst traffic on svc_burst; svc_idle sees no traffic at all.
	done := tr.begin("svc_burst", "env_prod")
	advance(2 * time.Second)
	done()

	snaps, _, _, _ := tr.snapshot()
	if len(snaps) != 2 {
		t.Fatalf("expected 2 snaps during burst, got %+v", snaps)
	}
	if snaps[0].ServiceId != "svc_burst" || snaps[0].SampleCount != 1 || snaps[0].AvgInFlight <= 0 {
		t.Fatalf("unexpected burst snap: %+v", snaps[0])
	}
	if snaps[1].ServiceId != "svc_idle" || snaps[1].SampleCount != 0 || snaps[1].AvgInFlight != 0 || snaps[1].CurrentInFlight != 0 {
		t.Fatalf("expected explicit zero snap for routed idle service, got %+v", snaps[1])
	}

	// Advance past the 30s sliding window: burst rolls off, yet both routed services keep explicit zero load.
	advance(35 * time.Second)
	snaps, _, _, _ = tr.snapshot()
	if len(snaps) != 2 {
		t.Fatalf("expected 2 explicit zero snaps after 35s inactivity, got %+v", snaps)
	}
	for _, s := range snaps {
		if s.SampleCount != 0 || s.AvgInFlight != 0 || s.CurrentInFlight != 0 {
			t.Fatalf("expected zero observation for idle routed service %s, got %+v", s.ServiceId, s)
		}
	}

	// Advance past serviceIdleTTL (2m): pruned from active map, still emitted as explicit zero while routed.
	advance(3 * time.Minute)
	snaps, _, _, _ = tr.snapshot()
	if len(snaps) != 2 {
		t.Fatalf("expected 2 explicit zero snaps after idle TTL, got %+v", snaps)
	}
	for _, s := range snaps {
		if s.SampleCount != 0 || s.AvgInFlight != 0 || s.CurrentInFlight != 0 {
			t.Fatalf("expected zero observation after idle TTL for %s, got %+v", s.ServiceId, s)
		}
	}

	// Removing svc_idle from the route table stops reporting it.
	tr.setRouted([]latencyKey{{serviceID: "svc_burst", envID: "env_prod"}})
	snaps, _, _, _ = tr.snapshot()
	if len(snaps) != 1 || snaps[0].ServiceId != "svc_burst" {
		t.Fatalf("expected only svc_burst after unrouting svc_idle, got %+v", snaps)
	}
}

func TestServerLatencySnapshotReportsIdleRoutedService(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	srv := New(Config{Now: func() time.Time { return now }})
	err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{
			{
				Host:      "app.example.com",
				OrgId:     "org_1",
				EnvId:     "env_prod",
				ServiceId: "svc_web",
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:8080", Weight: 1}},
			},
			{
				Host:      "cdn.example.com",
				OrgId:     "org_1",
				EnvId:     "env_prod",
				ServiceId: "svc_storage",
				Storage:   &agentpb.EdgeStorage{Bucket: "assets"},
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9000", Weight: 1}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	snaps, _, _, _ := srv.LatencySnapshot()
	if len(snaps) != 1 || snaps[0].ServiceId != "svc_web" || snaps[0].EnvironmentId != "env_prod" || snaps[0].AvgInFlight != 0 {
		t.Fatalf("expected explicit zero snap for routed app service only, got %+v", snaps)
	}

	// Clearing hosts clears routed zero observations.
	if err := srv.Apply(&agentpb.ApplyEdge{Version: "2"}); err != nil {
		t.Fatalf("Apply clear: %v", err)
	}
	snaps, _, _, _ = srv.LatencySnapshot()
	if len(snaps) != 0 {
		t.Fatalf("expected empty snaps after routes cleared, got %+v", snaps)
	}
}

func TestEdgeLatencyTrackerConcurrentBeginDoneAndPrune(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	tr := newEdgeLatencyTracker(clock)
	key := latencyKey{serviceID: "svc_race", envID: "env_prod"}
	sh := &tr.shards[latencyShardIndex(key.serviceID, key.envID)]

	// Deterministic check: once pruned, a stale entry is marked pruned and removed, and a
	// fresh begin() recreates a live entry whose in-flight count is visible to snapshot().
	d0 := tr.begin(key.serviceID, key.envID)
	d0()
	sh.mu.RLock()
	oldSL := sh.svcs[key]
	sh.mu.RUnlock()
	advance(serviceIdleTTL + time.Second)
	sh.mu.Lock()
	sh.pruneLocked(clock())
	sh.mu.Unlock()
	oldSL.mu.Lock()
	wasPruned := oldSL.pruned
	oldSL.mu.Unlock()
	if !wasPruned {
		t.Fatal("expected idle serviceLatency to be marked pruned")
	}
	d1 := tr.begin(key.serviceID, key.envID)
	snaps, _, _, _ := tr.snapshot()
	if len(snaps) != 1 || snaps[0].CurrentInFlight != 1 {
		t.Fatalf("expected recreated live entry with CurrentInFlight=1, got %+v", snaps)
	}
	d1()

	// Concurrent stress (-race): hammer begin/done against snapshot() + pruneLocked() while
	// advancing the clock past serviceIdleTTL so pruning actively races with new requests.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				done := tr.begin(key.serviceID, key.envID)
				done()
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				advance(serviceIdleTTL + time.Second)
				_, _, _, _ = tr.snapshot()
				sh.mu.Lock()
				sh.pruneLocked(clock())
				sh.mu.Unlock()
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()

	// No leaked in-flight count and a fresh request still registers cleanly.
	d2 := tr.begin(key.serviceID, key.envID)
	snaps, _, _, _ = tr.snapshot()
	if len(snaps) != 1 || snaps[0].CurrentInFlight != 1 {
		t.Fatalf("after concurrent prune race: snaps=%+v, want CurrentInFlight=1", snaps)
	}
	d2()
	snaps, _, _, _ = tr.snapshot()
	if len(snaps) != 1 || snaps[0].CurrentInFlight != 0 {
		t.Fatalf("after done: snaps=%+v, want CurrentInFlight=0", snaps)
	}
}
