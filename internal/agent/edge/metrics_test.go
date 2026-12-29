package edge

import (
	"fmt"
	"sync"
	"sync/atomic"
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
	wasPruned := oldSL.pruned.Load()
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

func TestEdgeLatencyTrackerFirstAccessSnapshotImmutable(t *testing.T) {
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

	// Deterministic structural check across every shard: construction, first publish,
	// subsequent publish, prune back to empty, and re-insert after prune must never
	// mutate a previously published snapshot map.
	tr := newEdgeLatencyTracker(clock)
	var initSnaps [latencyShardCount]*map[latencyKey]*serviceLatency
	for i := range tr.shards {
		snap := tr.shards[i].snap.Load()
		if snap == nil {
			t.Fatalf("shard %d: expected non-nil initial snapshot", i)
		}
		if len(*snap) != 0 {
			t.Fatalf("shard %d: expected empty initial snapshot, got len=%d", i, len(*snap))
		}
		initSnaps[i] = snap
	}

	// Collect one key per shard and one second key colliding on shard 0.
	var shardKeys [latencyShardCount]latencyKey
	var seen [latencyShardCount]bool
	seenCount := 0
	var secondShard0 latencyKey
	hasSecondShard0 := false
	for i := 0; seenCount < latencyShardCount || !hasSecondShard0; i++ {
		if i > 100000 {
			t.Fatalf("failed to find keys covering all %d shards (found %d)", latencyShardCount, seenCount)
		}
		k := latencyKey{serviceID: fmt.Sprintf("svc_snap_%d", i), envID: "env_prod"}
		idx := latencyShardIndex(k.serviceID, k.envID)
		if !seen[idx] {
			seen[idx] = true
			shardKeys[idx] = k
			seenCount++
		} else if idx == 0 && !hasSecondShard0 {
			secondShard0 = k
			hasSecondShard0 = true
		}
	}

	// First access on every shard must publish a fresh snapshot and leave the initial snapshot empty.
	for i, k := range shardKeys {
		done := tr.begin(k.serviceID, k.envID)
		done()
		if len(*initSnaps[i]) != 0 || (*initSnaps[i])[k] != nil {
			t.Fatalf("shard %d: initial snapshot was mutated on first access (aliased sh.svcs)", i)
		}
		cur := tr.shards[i].snap.Load()
		if cur == nil || cur == initSnaps[i] || len(*cur) != 1 || (*cur)[k] == nil {
			t.Fatalf("shard %d: expected fresh 1-entry snapshot after first access", i)
		}
	}

	// Second key on shard 0 must not mutate the 1-entry snapshot.
	sh0 := &tr.shards[0]
	snap1 := sh0.snap.Load()
	done2 := tr.begin(secondShard0.serviceID, secondShard0.envID)
	done2()
	if len(*snap1) != 1 || (*snap1)[secondShard0] != nil {
		t.Fatal("shard 0: 1-entry snapshot was mutated on second key insert")
	}
	snap2 := sh0.snap.Load()
	if snap2 == nil || snap2 == snap1 || len(*snap2) != 2 || (*snap2)[shardKeys[0]] == nil || (*snap2)[secondShard0] == nil {
		t.Fatal("shard 0: expected fresh 2-entry snapshot after second key insert")
	}

	// Prune shard 0 back to empty: prior snapshot stays intact and new snapshot is independent.
	advance(serviceIdleTTL + time.Second)
	sh0.mu.Lock()
	sh0.pruneLocked(clock())
	sh0.mu.Unlock()
	if len(*snap2) != 2 || (*snap2)[shardKeys[0]] == nil || (*snap2)[secondShard0] == nil {
		t.Fatal("shard 0: pre-prune snapshot was mutated by pruneLocked")
	}
	emptyAfterPrune := sh0.snap.Load()
	if emptyAfterPrune == nil || emptyAfterPrune == snap2 || len(*emptyAfterPrune) != 0 {
		t.Fatal("shard 0: expected fresh empty snapshot after pruning all entries")
	}

	// Re-inserting after pruning to empty must not mutate emptyAfterPrune.
	done3 := tr.begin(shardKeys[0].serviceID, shardKeys[0].envID)
	done3()
	if len(*emptyAfterPrune) != 0 || (*emptyAfterPrune)[shardKeys[0]] != nil {
		t.Fatal("shard 0: post-prune empty snapshot was mutated on re-insert")
	}
	snapAfterReinsert := sh0.snap.Load()
	if snapAfterReinsert == nil || snapAfterReinsert == emptyAfterPrune || len(*snapAfterReinsert) != 1 || (*snapAfterReinsert)[shardKeys[0]] == nil {
		t.Fatal("shard 0: expected fresh 1-entry snapshot after re-insert")
	}

	// Concurrent first-access (-race): actively read the initial snapshot while the first
	// trackInto populates the shard, then release a synchronized burst of cold callers.
	tr2 := newEdgeLatencyTracker(clock)
	sh := &tr2.shards[0]
	initSnap := sh.snap.Load()
	if initSnap == nil {
		t.Fatal("expected non-nil initial shard snapshot")
	}
	readerReady := make(chan struct{})
	writerDone := make(chan struct{})
	var sawAliased atomic.Bool
	var rwg sync.WaitGroup
	rwg.Add(1)
	go func() {
		defer rwg.Done()
		if (*initSnap)[shardKeys[0]] != nil {
			sawAliased.Store(true)
			close(readerReady)
			return
		}
		close(readerReady)
		for {
			if (*initSnap)[shardKeys[0]] != nil {
				sawAliased.Store(true)
				return
			}
			select {
			case <-writerDone:
				return
			default:
			}
		}
	}()
	<-readerReady
	var firstReq latencyRequest
	firstLR := tr2.trackInto(&firstReq, shardKeys[0].serviceID, shardKeys[0].envID)
	close(writerDone)
	rwg.Wait()
	if sawAliased.Load() {
		t.Fatal("initial shard snapshot observed entry written by concurrent first trackInto")
	}
	if firstLR == nil {
		t.Fatal("expected first trackInto to succeed")
	}
	firstLR.finish()

	const callers = 8
	for _, k := range shardKeys[1:] {
		start := make(chan struct{})
		var ready sync.WaitGroup
		var doneWG sync.WaitGroup
		ready.Add(callers)
		doneWG.Add(callers)
		for range callers {
			go func(key latencyKey) {
				defer doneWG.Done()
				ready.Done()
				<-start
				var req latencyRequest
				lr := tr2.trackInto(&req, key.serviceID, key.envID)
				if lr != nil {
					lr.finish()
				}
			}(k)
		}
		ready.Wait()
		close(start)
		doneWG.Wait()
	}

	snaps, _, _, _ := tr2.snapshot()
	if len(snaps) != latencyShardCount {
		t.Fatalf("expected %d tracked services after concurrent first access, got %d", latencyShardCount, len(snaps))
	}
	for _, s := range snaps {
		wantCount := uint64(callers)
		if s.ServiceId == shardKeys[0].serviceID {
			wantCount = 1
		}
		if s.SampleCount != wantCount || s.CurrentInFlight != 0 {
			t.Fatalf("service %s: count=%d want %d, inFlight=%d want 0", s.ServiceId, s.SampleCount, wantCount, s.CurrentInFlight)
		}
	}
}
