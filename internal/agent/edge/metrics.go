package edge

import (
	"fmt"
	"io"
	"sort"
	"sync"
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
	latencyWindowSeconds = 30
	latencySlotSeconds   = 5
	latencySlotCount     = latencyWindowSeconds / latencySlotSeconds // 6 × 5s = 30s
	maxTrackedServices   = 2048
	serviceIdleTTL       = 2 * time.Minute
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
	slots      [latencySlotCount]latencySlot
	inFlight   int64
	lastUpdate time.Time
	lastActive time.Time
}

// edgeLatencyTracker keeps a lightweight 30-second sliding window of latency histograms and
// time-weighted average in-flight request counts per (service, environment), with zero extra
// goroutines and bounded cardinality.
type edgeLatencyTracker struct {
	now func() time.Time

	mu     sync.Mutex
	svcs   map[latencyKey]*serviceLatency
	routed map[latencyKey]struct{}
}

func newEdgeLatencyTracker(now func() time.Time) *edgeLatencyTracker {
	if now == nil {
		now = time.Now
	}
	return &edgeLatencyTracker{
		now:    now,
		svcs:   map[latencyKey]*serviceLatency{},
		routed: map[latencyKey]struct{}{},
	}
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
	t.mu.Lock()
	t.routed = next
	t.mu.Unlock()
}

func latencyBucketIndex(d time.Duration) int {
	ms := float64(d) / float64(time.Millisecond)
	for i, bound := range LatencyBucketBoundsMS {
		if ms <= float64(bound) {
			return i
		}
	}
	return len(LatencyBucketBoundsMS) - 1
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
	if t == nil || serviceID == "" || envID == "" {
		return func() {}
	}
	start := t.now()
	key := latencyKey{serviceID: serviceID, envID: envID}

	t.mu.Lock()
	sl := t.svcs[key]
	if sl == nil {
		if len(t.svcs) >= maxTrackedServices {
			t.pruneLocked(start)
		}
		if len(t.svcs) >= maxTrackedServices {
			t.mu.Unlock()
			return func() {}
		}
		sl = &serviceLatency{lastUpdate: start, lastActive: start}
		t.svcs[key] = sl
	}
	sl.integrate(start)
	sl.inFlight++
	sl.lastActive = start
	t.mu.Unlock()

	return func() {
		end := t.now()
		dur := end.Sub(start)
		if dur < 0 {
			dur = 0
		}
		bidx := latencyBucketIndex(dur)
		t.mu.Lock()
		if cur := t.svcs[key]; cur == sl {
			sl.integrate(end)
			if sl.inFlight > 0 {
				sl.inFlight--
			}
			slot := sl.slotFor(end.Unix() / latencySlotSeconds)
			slot.buckets[bidx]++
			slot.count++
			sl.lastActive = end
		}
		t.mu.Unlock()
	}
}

func (t *edgeLatencyTracker) pruneLocked(now time.Time) {
	for k, sl := range t.svcs {
		if sl.inFlight == 0 && now.Sub(sl.lastActive) > serviceIdleTTL {
			delete(t.svcs, k)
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

	t.mu.Lock()
	defer t.mu.Unlock()

	t.pruneLocked(now)
	out := make([]*agentpb.EdgeServiceLatency, 0, len(t.svcs)+len(t.routed))
	emitted := make(map[latencyKey]struct{}, len(t.svcs))
	for k, sl := range t.svcs {
		sl.integrate(now)
		var sum [24]uint64
		var count uint64
		var area float64
		for i := range sl.slots {
			slot := &sl.slots[i]
			if slot.epoch < minEpoch || slot.epoch > nowEpoch {
				continue
			}
			for b := range sum {
				sum[b] += slot.buckets[b]
			}
			count += slot.count
			area += slot.inFlightArea
		}
		_, isRouted := t.routed[k]
		if count == 0 && area == 0 && sl.inFlight == 0 && !isRouted {
			continue
		}
		avgInFlight := area / elapsed
		if sl.inFlight > 0 && avgInFlight == 0 {
			avgInFlight = float64(sl.inFlight) / elapsed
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
			CurrentInFlight: sl.inFlight,
		})
	}
	// Retain an explicit zero in-flight observation for routed idle services so autoscalers
	// distinguish idle routed services from services without edge metrics and can scale down.
	for k := range t.routed {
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
	fmt.Fprintf(w, "edge_waf_queue_rejected_total{reason=\"full\"} %d\nedge_waf_queue_rejected_total{reason=\"timeout\"} %d\n", wq.RejectedFull, wq.RejectedTimeout)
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
}
