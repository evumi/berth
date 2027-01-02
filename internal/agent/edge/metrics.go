package edge

import (
	"fmt"
	"hash/maphash"
	"io"
	"maps"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// LatencyBucketBoundsMS are the 24 log-spaced upper bounds (in milliseconds) of the edge's
// per-service latency histogram. Values > 60000 ms fall into the last bucket.
var LatencyBucketBoundsMS = [24]int32{
	1, 2, 5, 10, 15, 25, 40, 60,
	80, 100, 150, 200, 300, 400, 500, 750,
	1000, 1500, 2000, 3000, 5000, 10000, 20000, 60000,
}

const (
	latencyWindowSeconds       = 30
	latencySlotSeconds         = 5
	latencySlotCount           = latencyWindowSeconds / latencySlotSeconds // 6 × 5s = 30s
	maxTrackedServices         = 2048
	latencyShardCount          = 32
	maxTrackedServicesPerShard = maxTrackedServices / latencyShardCount
	serviceIdleTTL             = 2 * time.Minute
)

type latencyKey struct {
	serviceID string
	envID     string
}

const (
	// activeCountShift packs activeInSlot (upper 20 positive bits, up to 1,048,575 concurrent
	// requests per service per 5s slot) and activeStartSumUS (lower 43 bits, microsecond offsets
	// within the 5s slot: max 1,048,575 * 5,000,000 = 5.24e12 < 2^43 = 8.79e12) into a single
	// atomic.Int64, halving per-request atomic RMWs and guaranteeing zero tearing between count
	// and start-offset sum.
	activeCountShift = 43
	activeSumMask    = (int64(1) << activeCountShift) - 1
	maxSlotOffsetUS  = latencySlotSeconds * 1_000_000
)

type latencySlot struct {
	epoch           int64 // immutable once published into serviceLatency.slots
	_               [120]byte
	buckets         [24]atomic.Uint64
	_               [64]byte
	activePacked    atomic.Int64 // (activeInSlot << 43) | activeStartSumUS
	_               [120]byte
	completedAreaNS atomic.Int64 // exact overlap nanoseconds of completed requests in this slot
	_               [120]byte
}

type serviceLatency struct {
	mu           sync.Mutex // only acquired on 5-second slot rollover and idle pruning
	slots        [latencySlotCount]atomic.Pointer[latencySlot]
	lastActiveNS atomic.Int64
	pruned       atomic.Bool
	_            [64]byte // separate read-mostly fields from hot inFlight counter
	inFlight     atomic.Int64
	_            [120]byte // pad to avoid false sharing between adjacent services on 128B cache lines
}

type latencyShard struct {
	snap atomic.Pointer[map[latencyKey]*serviceLatency] // copy-on-write map for lock-free reads
	mu   sync.RWMutex
	svcs map[latencyKey]*serviceLatency
	_    [88]byte // 128B cache-line padding to prevent false sharing across cores (Apple Silicon / ARM64)
}

// edgeLatencyTracker keeps a lightweight 30-second sliding window of latency histograms and
// time-weighted average in-flight request counts per (service, environment), sharded across
// 32 independent locks for multi-core scalability with zero extra goroutines.
type edgeLatencyTracker struct {
	now func() time.Time

	routed atomic.Pointer[map[latencyKey]struct{}]
	shards [latencyShardCount]latencyShard
}

func newEdgeLatencyTracker(now func() time.Time) *edgeLatencyTracker {
	if now == nil {
		now = time.Now
	}
	tr := &edgeLatencyTracker{now: now}
	empty := map[latencyKey]struct{}{}
	tr.routed.Store(&empty)
	for i := range tr.shards {
		tr.shards[i].svcs = map[latencyKey]*serviceLatency{}
		// Publish an independent empty snapshot; aliasing svcs here would race
		// lock-free readers against the first sh.svcs[key] = sl write.
		tr.shards[i].publishLocked()
	}
	return tr
}

// publishLocked installs a fresh immutable copy of sh.svcs for lock-free lookups.
// Callers must hold sh.mu (or be constructing the shard before it is shared).
func (sh *latencyShard) publishLocked() {
	next := make(map[latencyKey]*serviceLatency, len(sh.svcs))
	maps.Copy(next, sh.svcs)
	sh.snap.Store(&next)
}

var (
	latencyShardSeed1 = maphash.MakeSeed()
	latencyShardSeed2 = maphash.MakeSeed()
)

func latencyShardIndex(serviceID, envID string) int {
	h := maphash.String(latencyShardSeed1, serviceID) ^ maphash.String(latencyShardSeed2, envID)
	return int(h & (latencyShardCount - 1))
}

// setRouted replaces the set of currently routed (service, environment) pairs so snapshot
// continues reporting an explicit zero in-flight observation for routed services when idle.
func (t *edgeLatencyTracker) setRouted(keys []latencyKey) {
	if t == nil {
		return
	}
	next := make(map[latencyKey]struct{}, min(len(keys), maxTrackedServices))
	for _, k := range keys {
		if k.serviceID == "" || k.envID == "" {
			continue
		}
		if len(next) >= maxTrackedServices {
			break
		}
		next[k] = struct{}{}
	}
	t.routed.Store(&next)
}

var latencyBucketBoundsNS = [24]int64{
	1e6, 2e6, 5e6, 10e6, 15e6, 25e6, 40e6, 60e6,
	80e6, 100e6, 150e6, 200e6, 300e6, 400e6, 500e6, 750e6,
	1000e6, 1500e6, 2000e6, 3000e6, 5000e6, 10000e6, 20000e6, 60000e6,
}

func latencyBucketIndex(d time.Duration) int {
	ns := int64(d)
	lo, hi := 0, len(latencyBucketBoundsNS)-1
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if ns <= latencyBucketBoundsNS[mid] {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// slotFor returns the slot for epoch, advancing the ring monotonically under sl.mu only on
// 5-second rollovers. An older goroutine can never roll a slot back to an earlier epoch.
func (sl *serviceLatency) slotFor(epoch int64) *latencySlot {
	idx := int(((epoch % latencySlotCount) + latencySlotCount) % latencySlotCount)
	if slot := sl.slots[idx].Load(); slot != nil {
		if slot.epoch == epoch {
			return slot
		}
		if slot.epoch > epoch {
			return nil
		}
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if slot := sl.slots[idx].Load(); slot != nil {
		if slot.epoch == epoch {
			return slot
		}
		if slot.epoch > epoch {
			return nil
		}
	}
	slot := &latencySlot{epoch: epoch}
	sl.slots[idx].Store(slot)
	return slot
}

func (sl *serviceLatency) loadSlot(epoch int64) *latencySlot {
	idx := int(((epoch % latencySlotCount) + latencySlotCount) % latencySlotCount)
	if slot := sl.slots[idx].Load(); slot != nil && slot.epoch == epoch {
		return slot
	}
	return nil
}

// begin marks a proxied request starting for (serviceID, envID) and returns a finish callback
// that records its latency and decrements in-flight concurrency.
func (t *edgeLatencyTracker) begin(serviceID, envID string) func() {
	return t.track(serviceID, envID).finish
}

// latencyRequest is one tracked request. Its methods run on the request's goroutine; a nil
// one (not tracked) does nothing. Kept to 40 bytes (48-byte Go size class).
type latencyRequest struct {
	t          *edgeLatencyTracker
	sl         *serviceLatency
	startSlot  *latencySlot
	startNS    int64
	startOffUS uint32
	sampled    bool
}

// track is begin for a request that may turn out to be a stream (WebSocket, event stream):
// responded, called when the response headers arrive, records the latency then, so finish only
// ends the in-flight count. A stream lives as long as the visitor stays, and its lifetime as a
// latency sample would scale the service up on P95.
func (t *edgeLatencyTracker) track(serviceID, envID string) *latencyRequest {
	return t.trackInto(nil, serviceID, envID)
}

// trackInto populates dst (typically embedded in a pooled reqState) instead of heap-allocating
// a latencyRequest on every proxied request.
func (t *edgeLatencyTracker) trackInto(dst *latencyRequest, serviceID, envID string) *latencyRequest {
	if t == nil || serviceID == "" || envID == "" {
		return nil
	}
	start := t.now()
	startNS := start.UnixNano()
	key := latencyKey{serviceID: serviceID, envID: envID}
	sh := &t.shards[latencyShardIndex(serviceID, envID)]

	// Lock-free map lookup via copy-on-write shard snapshot; only take the shard write lock
	// the first time a (serviceID, envID) is seen.
	var sl *serviceLatency
	var startSlot *latencySlot
	var startOffUS int64
	startEpoch := start.Unix() / latencySlotSeconds
	startOffUS = (startNS - startEpoch*latencySlotSeconds*int64(time.Second)) / 1000
	if startOffUS < 0 {
		startOffUS = 0
	} else if startOffUS > maxSlotOffsetUS {
		startOffUS = maxSlotOffsetUS
	}
	packedDelta := (int64(1) << activeCountShift) | startOffUS
	for {
		if snap := sh.snap.Load(); snap != nil {
			sl = (*snap)[key]
		}
		if sl == nil {
			sh.mu.Lock()
			sl = sh.svcs[key]
			if sl == nil {
				if len(sh.svcs) >= maxTrackedServicesPerShard {
					sh.pruneLocked(start)
				}
				if len(sh.svcs) >= maxTrackedServicesPerShard {
					sh.mu.Unlock()
					return nil
				}
				sl = &serviceLatency{}
				sl.lastActiveNS.Store(startNS)
				sh.svcs[key] = sl
				sh.publishLocked()
			}
			sh.mu.Unlock()
		}

		// Register in the start slot BEFORE publishing inFlight so snapshot()'s
		// min(inFlightBefore, inFlightAfter) bracket can never mistake a just-started request
		// for one that has been in flight across the entire 30s window.
		startSlot = sl.slotFor(startEpoch)
		if startSlot != nil {
			startSlot.activePacked.Add(packedDelta)
		}
		// Dekker handshake with pruneLocked: increment inFlight before checking pruned.
		sl.inFlight.Add(1)
		if sl.pruned.Load() {
			sl.inFlight.Add(-1)
			if startSlot != nil {
				startSlot.activePacked.Add(-packedDelta)
			}
			sl = nil
			continue
		}
		if startNS-sl.lastActiveNS.Load() >= int64(time.Second) {
			sl.lastActiveNS.Store(startNS)
		}
		break
	}

	if dst == nil {
		dst = &latencyRequest{}
	}
	dst.t = t
	dst.sl = sl
	dst.startSlot = startSlot
	dst.startNS = startNS
	dst.startOffUS = uint32(startOffUS)
	dst.sampled = false
	return dst
}

func (lr *latencyRequest) responded() {
	if lr != nil && !lr.sampled {
		lr.record(false)
	}
}

func (lr *latencyRequest) finish() {
	if lr != nil && lr.sl != nil {
		lr.record(true)
		lr.sl = nil
		lr.startSlot = nil
	}
}

func (lr *latencyRequest) record(done bool) {
	end := lr.t.now()
	endNS := end.UnixNano()
	endEpoch := end.Unix() / latencySlotSeconds
	sl := lr.sl
	var endSlot *latencySlot
	if lr.startSlot != nil && lr.startSlot.epoch == endEpoch {
		endSlot = lr.startSlot
	} else {
		endSlot = sl.slotFor(endEpoch)
	}
	if !lr.sampled {
		lr.sampled = true
		if endSlot != nil {
			dur := time.Duration(max(endNS-lr.startNS, 0))
			endSlot.buckets[latencyBucketIndex(dur)].Add(1)
		}
	}
	if done {
		// Decrement inFlight BEFORE releasing activePacked so snapshot()'s
		// min(inFlightBefore, inFlightAfter) bracket never overcounts olderActive.
		sl.inFlight.Add(-1)
		if lr.startSlot != nil {
			lr.startSlot.activePacked.Add(-((int64(1) << activeCountShift) | int64(lr.startOffUS)))
		}
		// Attribute exact completed request-seconds to each overlapped 5s slot in the window.
		startNS := lr.startNS
		if endNS > startNS {
			if lr.startSlot != nil && lr.startSlot.epoch == endEpoch {
				endSlot.completedAreaNS.Add(endNS - startNS)
			} else {
				const slotDurNS = latencySlotSeconds * int64(time.Second)
				winStartNS := (endEpoch - latencySlotCount + 1) * slotDurNS
				fromNS := max(startNS, winStartNS)
				if fromNS < endNS {
					fromEpoch := fromNS / slotDurNS
					if fromNS < 0 && fromNS%slotDurNS != 0 {
						fromEpoch--
					}
					if fromEpoch == endEpoch {
						if endSlot != nil {
							endSlot.completedAreaNS.Add(endNS - fromNS)
						}
					} else {
						for ep := fromEpoch; ep <= endEpoch; ep++ {
							s0 := max(fromNS, ep*slotDurNS)
							s1 := min(endNS, (ep+1)*slotDurNS)
							if s1 > s0 {
								if slot := sl.slotFor(ep); slot != nil {
									slot.completedAreaNS.Add(s1 - s0)
								}
							}
						}
					}
				}
			}
		}
	}
	if endNS-sl.lastActiveNS.Load() >= int64(time.Second) {
		sl.lastActiveNS.Store(endNS)
	}
}

func (sh *latencyShard) pruneLocked(now time.Time) {
	nowNS := now.UnixNano()
	ttlNS := int64(serviceIdleTTL)
	removed := false
	for k, sl := range sh.svcs {
		if sl.inFlight.Load() != 0 || nowNS-sl.lastActiveNS.Load() <= ttlNS {
			continue
		}
		sl.mu.Lock()
		idle := false
		if sl.inFlight.Load() == 0 && nowNS-sl.lastActiveNS.Load() > ttlNS {
			sl.pruned.Store(true)
			if sl.inFlight.Load() == 0 {
				idle = true
			} else {
				sl.pruned.Store(false)
			}
		}
		sl.mu.Unlock()
		if idle {
			delete(sh.svcs, k)
			removed = true
		}
	}
	if removed {
		sh.publishLocked()
	}
}

// snapshot returns the 30-second sliding-window latency histograms and average in-flight
// counts for every active service on this edge.
func (t *edgeLatencyTracker) snapshot() (metrics []*agentpb.EdgeServiceLatency, windowSec int64, atUnix int64, bounds []int32) {
	if t == nil {
		return nil, latencyWindowSeconds, 0, nil
	}
	now := t.now()
	nowNS := now.UnixNano()
	nowEpoch := now.Unix() / latencySlotSeconds
	minEpoch := nowEpoch - latencySlotCount + 1
	// Actual elapsed duration covered by slots [minEpoch..nowEpoch] up to now (25..30s),
	// eliminating the 5s slot-rollover sawtooth bias on steady concurrency.
	const slotDurNS = latencySlotSeconds * int64(time.Second)
	windowStartNS := minEpoch * slotDurNS
	elapsedNS := nowNS - windowStartNS
	if elapsedNS < int64(time.Second) {
		elapsedNS = int64(time.Second)
	}
	elapsed := float64(elapsedNS) / float64(time.Second)

	var routed map[latencyKey]struct{}
	if rp := t.routed.Load(); rp != nil {
		routed = *rp
	}
	out := make([]*agentpb.EdgeServiceLatency, 0, len(routed)+16)
	emitted := make(map[latencyKey]struct{}, len(routed)+16)

	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		sh.pruneLocked(now)
		for k, sl := range sh.svcs {
			// Bracket slot reads with inFlightBefore/inFlightAfter: any request present in
			// min(inFlightBefore, inFlightAfter) completed track()'s activeInSlot.Add(1)
			// before step 1 and has not yet executed finish()'s activeInSlot.Add(-1) before
			// step 3, eliminating tearing between total in-flight count and per-slot active sums.
			inFlightBefore := max(sl.inFlight.Load(), 0)
			var sum [24]uint64
			var count uint64
			var totalAreaNS int64
			var inWindowActive int64
			for ep := minEpoch; ep <= nowEpoch; ep++ {
				slot := sl.loadSlot(ep)
				if slot == nil {
					continue
				}
				for b := range sum {
					v := slot.buckets[b].Load()
					sum[b] += v
					count += v
				}
				if ca := slot.completedAreaNS.Load(); ca > 0 {
					totalAreaNS += ca
				}
				if packed := slot.activePacked.Load(); packed > 0 {
					act := packed >> activeCountShift
					if act > 0 {
						inWindowActive += act
						epStartNS := ep * slotDurNS
						spanNS := max(nowNS-epStartNS, 0)
						startSumNS := (packed & activeSumMask) * 1000
						actAreaNS := act*spanNS - startSumNS
						if actAreaNS > 0 {
							totalAreaNS += min(actAreaNS, act*spanNS)
						}
					}
				}
			}
			inFlightAfter := max(sl.inFlight.Load(), 0)
			olderActive := max(min(inFlightBefore, inFlightAfter)-inWindowActive, 0)
			totalAreaNS += olderActive * elapsedNS

			curInFlight := inFlightAfter
			area := float64(totalAreaNS) / float64(time.Second)
			_, isRouted := routed[k]
			if count == 0 && area == 0 && curInFlight == 0 && !isRouted {
				continue
			}
			avgInFlight := area / elapsed
			if curInFlight > 0 && avgInFlight == 0 {
				avgInFlight = float64(curInFlight) / elapsed
			}
			var buckets []uint64
			if count > 0 {
				buckets = make([]uint64, len(sum))
				copy(buckets, sum[:])
			}
			emitted[k] = struct{}{}
			out = append(out, &agentpb.EdgeServiceLatency{
				ServiceId:       k.serviceID,
				EnvironmentId:   k.envID,
				LatencyBuckets:  buckets,
				SampleCount:     count,
				AvgInFlight:     avgInFlight,
				CurrentInFlight: curInFlight,
			})
		}
		sh.mu.Unlock()
	}
	// Retain an explicit zero in-flight observation for routed idle services so autoscalers
	// distinguish idle routed services from services without edge metrics and can scale down.
	for k := range routed {
		if _, ok := emitted[k]; ok {
			continue
		}
		out = append(out, &agentpb.EdgeServiceLatency{
			ServiceId:       k.serviceID,
			EnvironmentId:   k.envID,
			SampleCount:     0,
			AvgInFlight:     0,
			CurrentInFlight: 0,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServiceId != out[j].ServiceId {
			return out[i].ServiceId < out[j].ServiceId
		}
		return out[i].EnvironmentId < out[j].EnvironmentId
	})
	b := make([]int32, len(LatencyBucketBoundsMS))
	copy(b, LatencyBucketBoundsMS[:])
	return out, latencyWindowSeconds, now.Unix(), b
}

// ApproxP95MS estimates the 95th-percentile latency (in ms) from a histogram whose bucket
// upper bounds are bounds. Returns (0, false) when the histogram is empty.
func ApproxP95MS(buckets []uint64, bounds []int32) (float64, bool) {
	if len(buckets) == 0 || len(bounds) == 0 {
		return 0, false
	}
	n := min(len(buckets), len(bounds))
	var total uint64
	for i := 0; i < n; i++ {
		total += buckets[i]
	}
	if total == 0 {
		return 0, false
	}
	target := 0.95 * float64(total)
	var cum uint64
	prevBound := 0.0
	for i := 0; i < n; i++ {
		c := buckets[i]
		upper := float64(bounds[i])
		if float64(cum+c) >= target && c > 0 {
			frac := (target - float64(cum)) / float64(c)
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			return prevBound + frac*(upper-prevBound), true
		}
		cum += c
		prevBound = upper
	}
	return float64(bounds[n-1]), true
}

// writeMetrics appends the edge's own counters to the node-local metrics page, after the
// cache's (cache.go writeMetrics, which sets the headers).
func (s *Server) writeMetrics(w io.Writer) {
	refused := s.AnalyticsEventsRefused()
	fmt.Fprintln(w, "# HELP edge_analytics_events_refused_total Analytics beacons refused because forwarding was at its limit.")
	fmt.Fprintln(w, "# TYPE edge_analytics_events_refused_total counter")
	fmt.Fprintf(w, "edge_analytics_events_refused_total{limit=\"host\"} %d\nedge_analytics_events_refused_total{limit=\"edge\"} %d\n", refused.Host, refused.Edge)
	s.detect.writeMetrics(w)
	s.gateways.writeMetrics(w)
	wq := s.WAFQueue()
	fmt.Fprintln(w, "# HELP edge_waf_in_flight Requests currently executing inside the WAF engine.")
	fmt.Fprintln(w, "# TYPE edge_waf_in_flight gauge")
	fmt.Fprintf(w, "edge_waf_in_flight %d\n", wq.InFlight)
	fmt.Fprintln(w, "# HELP edge_waf_capacity Maximum concurrent WAF request inspections admitted to the engine.")
	fmt.Fprintln(w, "# TYPE edge_waf_capacity gauge")
	fmt.Fprintf(w, "edge_waf_capacity %d\n", wq.Capacity)
	fmt.Fprintln(w, "# HELP edge_waf_queued Requests waiting for a WAF inspection slot.")
	fmt.Fprintln(w, "# TYPE edge_waf_queued gauge")
	fmt.Fprintf(w, "edge_waf_queued %d\n", wq.Queued)
	fmt.Fprintln(w, "# HELP edge_waf_queue_rejected_total Requests that could not acquire a WAF inspection slot (followed their failure policy).")
	fmt.Fprintln(w, "# TYPE edge_waf_queue_rejected_total counter")
	fmt.Fprintf(w, "edge_waf_queue_rejected_total{reason=\"full\"} %d\nedge_waf_queue_rejected_total{reason=\"timeout\"} %d\nedge_waf_queue_rejected_total{reason=\"buffering\"} %d\nedge_waf_queue_rejected_total{reason=\"canceled\"} %d\n", wq.RejectedFull, wq.RejectedTimeout, wq.RejectedBuffering, wq.RejectedCanceled)
	s.wafHealth.writeMetrics(w)
	wr := s.WAFResponse()
	fmt.Fprintln(w, "# HELP edge_waf_response_transactions Requests awaiting WAF response inspection.")
	fmt.Fprintln(w, "# TYPE edge_waf_response_transactions gauge")
	fmt.Fprintf(w, "edge_waf_response_transactions %d\n", wr.Held)
	fmt.Fprintln(w, "# HELP edge_waf_response_capacity Requests that may await WAF response inspection at once.")
	fmt.Fprintln(w, "# TYPE edge_waf_response_capacity gauge")
	fmt.Fprintf(w, "edge_waf_response_capacity %d\n", wr.Capacity)
	fmt.Fprintln(w, "# HELP edge_waf_response_overflow_total Requests beyond that capacity: refused (fail-closed) or forwarded without response inspection (fail-open).")
	fmt.Fprintln(w, "# TYPE edge_waf_response_overflow_total counter")
	fmt.Fprintf(w, "edge_waf_response_overflow_total %d\n", wr.Overflow)
	fmt.Fprintln(w, "# HELP edge_waf_rate_keys Clients the rate limiter of custom WAF rules is counting.")
	fmt.Fprintln(w, "# TYPE edge_waf_rate_keys gauge")
	fmt.Fprintf(w, "edge_waf_rate_keys %d\n", s.wafRate.Keys())
	fmt.Fprintln(w, "# HELP edge_waf_rate_overflow_total Requests whose client the rate limiter had no room to count (let through).")
	fmt.Fprintln(w, "# TYPE edge_waf_rate_overflow_total counter")
	fmt.Fprintf(w, "edge_waf_rate_overflow_total %d\n", s.wafRate.Overflow())
	es := s.OTelEdgeSpanStats()
	fmt.Fprintln(w, "# HELP edge_otel_spans_emitted_total Berth Edge root spans admitted for emission to berth-otel.")
	fmt.Fprintln(w, "# TYPE edge_otel_spans_emitted_total counter")
	fmt.Fprintf(w, "edge_otel_spans_emitted_total %d\n", es.Emitted)
	fmt.Fprintln(w, "# HELP edge_otel_spans_dropped_total Berth Edge root spans dropped by edge rate or concurrency limits.")
	fmt.Fprintln(w, "# TYPE edge_otel_spans_dropped_total counter")
	fmt.Fprintf(w, "edge_otel_spans_dropped_total{reason=\"rate_limit\"} %d\nedge_otel_spans_dropped_total{reason=\"in_flight\"} %d\n", es.DroppedRateLimit, es.DroppedInFlight)
	ps := s.PoWMetrics()
	fmt.Fprintln(w, "# HELP edge_pow_challenges_issued_total Attack Mode PoW browser challenges served.")
	fmt.Fprintln(w, "# TYPE edge_pow_challenges_issued_total counter")
	fmt.Fprintf(w, "edge_pow_challenges_issued_total %d\n", ps.Issued)
	fmt.Fprintln(w, "# HELP edge_pow_challenges_passed_total Attack Mode PoW solutions verified and cleared.")
	fmt.Fprintln(w, "# TYPE edge_pow_challenges_passed_total counter")
	fmt.Fprintf(w, "edge_pow_challenges_passed_total %d\n", ps.Passed)
	fmt.Fprintln(w, "# HELP edge_pow_challenges_failed_total Attack Mode PoW verifications rejected.")
	fmt.Fprintln(w, "# TYPE edge_pow_challenges_failed_total counter")
	fmt.Fprintf(w, "edge_pow_challenges_failed_total %d\n", ps.Failed)
	fmt.Fprintln(w, "# HELP edge_pow_blocked_non_browser_total Non-browser requests blocked by Attack Mode PoW.")
	fmt.Fprintln(w, "# TYPE edge_pow_blocked_non_browser_total counter")
	fmt.Fprintf(w, "edge_pow_blocked_non_browser_total %d\n", ps.BlockedNonBrowser)
	fmt.Fprintln(w, "# HELP edge_pow_auto_triggered_total Times Attack Mode PoW auto-engaged due to host RPS spike.")
	fmt.Fprintln(w, "# TYPE edge_pow_auto_triggered_total counter")
	fmt.Fprintf(w, "edge_pow_auto_triggered_total %d\n", ps.AutoTriggered)
}

// writeMetrics exports attack detection. By signal and level only: a client, a host or a project
// in a label would let an attacker choose how many series there are.
func (d *detector) writeMetrics(w io.Writer) {
	metric := func(name, kind, help string) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	}
	metric("edge_detection_signals_total", "counter", "Requests that gave an attack detection signal.")
	for i, spec := range detSpecs[:detRoutes] {
		fmt.Fprintf(w, "edge_detection_signals_total{signal=%q} %d\n", spec.Kind, d.signals[i].Load())
	}
	metric("edge_detection_levels_total", "counter", "Clients that reached a detection level; mode observe refuses nothing.")
	for i, mode := range [...]string{core.WAFDetectEnforce, core.WAFDetectObserve} {
		for _, level := range [...]string{core.WAFLevelObserve, core.WAFLevelLimit, core.WAFLevelBan} {
			fmt.Fprintf(w, "edge_detection_levels_total{mode=%q,level=%q} %d\n", mode, level, d.levels[i][core.WAFLevelRank(level)].Load())
		}
	}
	metric("edge_detection_refused_total", "counter", "Requests refused by attack detection.")
	fmt.Fprintf(w, "edge_detection_refused_total{action=\"limit\"} %d\nedge_detection_refused_total{action=\"ban\"} %d\n", d.limited.Load(), d.refused.Load())
	metric("edge_ip_blocks", "gauge", "Entries of the IP block list this node holds.")
	fmt.Fprintf(w, "edge_ip_blocks %d\n", d.bans.blocks.n.Load())
	metric("edge_ip_blocks_refused_total", "counter", "Requests refused by the IP block list.")
	fmt.Fprintf(w, "edge_ip_blocks_refused_total %d\n", d.blocked.Load())
	metric("edge_detection_clients", "gauge", "Clients attack detection keeps a record of.")
	fmt.Fprintf(w, "edge_detection_clients %d\n", d.tracked())
	metric("edge_detection_bans", "gauge", "Temporary bans this node holds.")
	fmt.Fprintf(w, "edge_detection_bans %d\n", d.bans.n.Load())
	metric("edge_detection_dropped_total", "counter", "What did not fit: client records, bans and reports.")
	fmt.Fprintf(w, "edge_detection_dropped_total{what=\"client\"} %d\nedge_detection_dropped_total{what=\"ban\"} %d\nedge_detection_dropped_total{what=\"report\"} %d\nedge_detection_dropped_total{what=\"event\"} %d\n", d.overflow.Load(), d.bans.full.Load(), d.reports.dropped.Load(), d.events.dropped.Load())
	metric("edge_detection_app_events_total", "counter", "Security events applications reported, by what became of them; refused counts requests.")
	for i, result := range appEventResults {
		fmt.Fprintf(w, "edge_detection_app_events_total{result=%q} %d\n", result, d.events.results[i].Load())
	}
}
