package edge

import (
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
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

type latencySlot struct {
	epoch        int64 // unix / latencySlotSeconds
	buckets      [24]uint64
	count        uint64
	inFlightArea float64 // request-seconds integrated inside this slot
}

type serviceLatency struct {
	mu         sync.Mutex
	slots      [latencySlotCount]latencySlot
	inFlight   int64
	lastUpdate time.Time
	lastActive time.Time
	pruned     bool
	_          [64]byte // pad to avoid false sharing between adjacent services on 128B cache lines
}

type latencyShard struct {
	mu   sync.RWMutex
	svcs map[latencyKey]*serviceLatency
	_    [96]byte // 128B cache-line padding to prevent false sharing across cores (Apple Silicon / ARM64)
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
	}
	return tr
}

func latencyShardIndex(serviceID, envID string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(serviceID); i++ {
		h ^= uint32(serviceID[i])
		h *= 16777619
	}
	h ^= 0
	h *= 16777619
	for i := 0; i < len(envID); i++ {
		h ^= uint32(envID[i])
		h *= 16777619
	}
	// Mix high bits down so sequential suffixes like svc_0..svc_7 spread across distinct shards.
	h ^= h >> 16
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

// integrate adds current inFlight * elapsed into the appropriate 5-second slot(s). Caller holds mu.
func (sl *serviceLatency) integrate(now time.Time) {
	if sl.lastUpdate.IsZero() {
		sl.lastUpdate = now
		return
	}
	if !now.After(sl.lastUpdate) {
		return
	}
	from := sl.lastUpdate
	sl.lastUpdate = now
	if sl.inFlight <= 0 {
		return
	}
	// Cap integration horizon to the sliding window so a clock jump cannot skew averages.
	if now.Sub(from) > latencyWindowSeconds*time.Second {
		from = now.Add(-latencyWindowSeconds * time.Second)
	}
	cur := from
	for cur.Before(now) {
		ep := cur.Unix() / latencySlotSeconds
		nextBoundary := time.Unix((ep+1)*latencySlotSeconds, 0)
		end := now
		if nextBoundary.Before(end) {
			end = nextBoundary
		}
		dt := end.Sub(cur).Seconds()
		slot := sl.slotFor(ep)
		slot.inFlightArea += float64(sl.inFlight) * dt
		cur = end
	}
}

func (sl *serviceLatency) slotFor(epoch int64) *latencySlot {
	idx := int(((epoch % latencySlotCount) + latencySlotCount) % latencySlotCount)
	slot := &sl.slots[idx]
	if slot.epoch != epoch {
		*slot = latencySlot{epoch: epoch}
	}
	return slot
}

// begin marks a proxied request starting for (serviceID, envID) and returns a finish callback
// that records its latency and decrements in-flight concurrency.
func (t *edgeLatencyTracker) begin(serviceID, envID string) func() {
	return t.track(serviceID, envID).finish
}

// latencyRequest is one tracked request. Its methods run on the request's goroutine; a nil
// one (not tracked) does nothing.
type latencyRequest struct {
	t       *edgeLatencyTracker
	sl      *serviceLatency
	start   time.Time
	sampled bool
}

// track is begin for a request that may turn out to be a stream (WebSocket, event stream):
// responded, called when the response headers arrive, records the latency then, so finish only
// ends the in-flight count. A stream lives as long as the visitor stays, and its lifetime as a
// latency sample would scale the service up on P95.
func (t *edgeLatencyTracker) track(serviceID, envID string) *latencyRequest {
	if t == nil || serviceID == "" || envID == "" {
		return nil
	}
	start := t.now()
	key := latencyKey{serviceID: serviceID, envID: envID}
	sh := &t.shards[latencyShardIndex(serviceID, envID)]

	// Lock-free-for-readers lookup of the per-service tracker; only take the shard write lock
	// the first time a (serviceID, envID) is seen. Lock ordering is always sh.mu -> sl.mu.
	var sl *serviceLatency
	for {
		sh.mu.RLock()
		sl = sh.svcs[key]
		sh.mu.RUnlock()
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
				sl = &serviceLatency{lastUpdate: start, lastActive: start, inFlight: 1}
				sh.svcs[key] = sl
				sh.mu.Unlock()
				break
			}
			sh.mu.Unlock()
		}

		sl.mu.Lock()
		if sl.pruned {
			sl.mu.Unlock()
			continue
		}
		sl.integrate(start)
		sl.inFlight++
		sl.lastActive = start
		sl.mu.Unlock()
		break
	}

	return &latencyRequest{t: t, sl: sl, start: start}
}

func (lr *latencyRequest) responded() {
	if lr != nil && !lr.sampled {
		lr.record(false)
	}
}

func (lr *latencyRequest) finish() {
	if lr != nil {
		lr.record(true)
	}
}

func (lr *latencyRequest) record(done bool) {
	end := lr.t.now()
	bidx := latencyBucketIndex(max(end.Sub(lr.start), 0))
	sl := lr.sl
	sl.mu.Lock()
	defer sl.mu.Unlock()
	sl.integrate(end)
	if done && sl.inFlight > 0 {
		sl.inFlight--
	}
	if !lr.sampled {
		lr.sampled = true
		slot := sl.slotFor(end.Unix() / latencySlotSeconds)
		slot.buckets[bidx]++
		slot.count++
	}
	sl.lastActive = end
}

func (sh *latencyShard) pruneLocked(now time.Time) {
	for k, sl := range sh.svcs {
		sl.mu.Lock()
		idle := sl.inFlight == 0 && now.Sub(sl.lastActive) > serviceIdleTTL
		if idle {
			sl.pruned = true
		}
		sl.mu.Unlock()
		if idle {
			delete(sh.svcs, k)
		}
	}
}

// snapshot returns the 30-second sliding-window latency histograms and average in-flight
// counts for every active service on this edge.
func (t *edgeLatencyTracker) snapshot() (metrics []*agentpb.EdgeServiceLatency, windowSec int64, atUnix int64, bounds []int32) {
	if t == nil {
		return nil, latencyWindowSeconds, 0, nil
	}
	now := t.now()
	nowEpoch := now.Unix() / latencySlotSeconds
	minEpoch := nowEpoch - latencySlotCount + 1
	// Actual elapsed duration covered by slots [minEpoch..nowEpoch] up to now (25..30s),
	// eliminating the 5s slot-rollover sawtooth bias on steady concurrency.
	elapsed := now.Sub(time.Unix(minEpoch*latencySlotSeconds, 0)).Seconds()
	if elapsed < 1 {
		elapsed = 1
	}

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
			sl.mu.Lock()
			sl.integrate(now)
			var sum [24]uint64
			var count uint64
			var area float64
			for si := range sl.slots {
				slot := &sl.slots[si]
				if slot.epoch < minEpoch || slot.epoch > nowEpoch {
					continue
				}
				for b := range sum {
					sum[b] += slot.buckets[b]
				}
				count += slot.count
				area += slot.inFlightArea
			}
			curInFlight := sl.inFlight
			sl.mu.Unlock()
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
	fmt.Fprintf(w, "edge_waf_queue_rejected_total{reason=\"full\"} %d\nedge_waf_queue_rejected_total{reason=\"timeout\"} %d\nedge_waf_queue_rejected_total{reason=\"buffering\"} %d\n", wq.RejectedFull, wq.RejectedTimeout, wq.RejectedBuffering)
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
