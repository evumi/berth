package core

import "slices"

// What becomes of a request's inspection. WAFOutcomePartial apart, everything but WAFOutcomeOK
// means the request had none and followed its failure policy, unless its client was gone.
const (
	WAFOutcomeOK           = "ok"
	WAFOutcomePartial      = "partial"         // its body is longer than the limit: nothing wrong with the part that was read
	WAFOutcomeCanceled     = "client_canceled" // the client went away: nobody's fault, and no timeout
	WAFOutcomeBufferFull   = "buffer_full"     // too many bodies being received at once
	WAFOutcomeBodyTimeout  = "body_timeout"    // the client did not send its body in time
	WAFOutcomeQueueFull    = "queue_full"      // too many requests waiting for the engine
	WAFOutcomeQueueTimeout = "queue_timeout"   // the budget ended in that queue
	WAFOutcomeEngineWait   = "engine_wait"     // ... waiting inside the engine, behind abandoned inspections
	WAFOutcomeEngineRun    = "engine_run"      // ... while the rules ran
	WAFOutcomeReload       = "reload"          // ... while the engine compiled new rules
	WAFOutcomeRPC          = "rpc"             // the engine's process did not answer
	WAFOutcomeProfile      = "profile"         // the engine has no rule set for the host
	WAFOutcomeError        = "engine_error"    // the engine refused the request
	WAFOutcomeNoEngine     = "no_engine"       // none is installed on the node
)

var wafOutcomes = []string{WAFOutcomeOK, WAFOutcomePartial, WAFOutcomeCanceled, WAFOutcomeBufferFull, WAFOutcomeBodyTimeout, WAFOutcomeQueueFull, WAFOutcomeQueueTimeout,
	WAFOutcomeEngineWait, WAFOutcomeEngineRun, WAFOutcomeReload, WAFOutcomeRPC, WAFOutcomeProfile, WAFOutcomeError, WAFOutcomeNoEngine}

// WAFOutcomes lists them in the order they are shown.
func WAFOutcomes() []string { return slices.Clone(wafOutcomes) }

// WAFOutcomeTimeout reports whether the inspection's own budget ended.
func WAFOutcomeTimeout(o string) bool {
	return o == WAFOutcomeQueueTimeout || o == WAFOutcomeEngineWait || o == WAFOutcomeEngineRun || o == WAFOutcomeReload
}

const (
	WAFHealthSlots       = 12 // of WAFHealthSlotMinutes each: an hour
	WAFHealthSlotMinutes = 5
	// WAFMaxHealthScopes is how many services a node keeps apart; the busiest are reported.
	WAFMaxHealthScopes       = 200
	WAFMaxReportedHealthRows = 50
)

// WAFLatencyBoundsMS are the upper bounds of the latency buckets; one more bucket is above them.
var WAFLatencyBoundsMS = [...]float64{1, 2, 5, 10, 20, 30, 50, 75, 100, 150, 250, 500, 1000, 2500}

// WAFLatency counts inspections by duration.
type WAFLatency [len(WAFLatencyBoundsMS) + 1]uint32

func (l *WAFLatency) Add(ms float64) {
	for i, b := range WAFLatencyBoundsMS {
		if ms <= b {
			l[i]++
			return
		}
	}
	l[len(l)-1]++
}

func (l *WAFLatency) Merge(o WAFLatency) {
	for i := range l {
		l[i] += o[i]
	}
}

// Quantile estimates a quantile in milliseconds, linearly inside its bucket; -1 without data. What
// is above the last bound is reported as that bound.
func (l WAFLatency) Quantile(q float64) float64 {
	var total uint64
	for _, n := range l {
		total += uint64(n)
	}
	if total == 0 {
		return -1
	}
	want, seen := q*float64(total), 0.0
	for i, n := range l {
		if n == 0 {
			continue
		}
		if seen+float64(n) >= want {
			if i == len(WAFLatencyBoundsMS) {
				return WAFLatencyBoundsMS[i-1]
			}
			lo := 0.0
			if i > 0 {
				lo = WAFLatencyBoundsMS[i-1]
			}
			return lo + (WAFLatencyBoundsMS[i]-lo)*(want-seen)/float64(n)
		}
		seen += float64(n)
	}
	return WAFLatencyBoundsMS[len(WAFLatencyBoundsMS)-1]
}

// WAFBodyBounds are the upper bounds of the body size buckets in bytes: none, 1, 4, 16 and 64 KiB,
// and one more above.
var WAFBodyBounds = [...]int{0, 1 << 10, 4 << 10, 16 << 10, 64 << 10}

// WAFBodyBucket is the bucket of a body of n inspected bytes.
func WAFBodyBucket(n int) int {
	for i, b := range WAFBodyBounds {
		if n <= b {
			return i
		}
	}
	return len(WAFBodyBounds)
}

// WAFHealth is the last hour of inspections. It holds counts only: nothing of a request.
type WAFHealth struct {
	Requests uint64 `json:"requests"`
	// Outcomes counts requests by what became of their inspection.
	Outcomes map[string]uint64 `json:"outcomes"`
	// Open and Closed are the uninspected requests that were let through and refused.
	Open   uint64 `json:"failed_open"`
	Closed uint64 `json:"failed_closed"`
	// Wait is the time for a place (edge and engine), Run what the rules took, Total both and the
	// way there, also of inspections that were given up.
	Wait  WAFLatency `json:"wait"`
	Run   WAFLatency `json:"run"`
	Total WAFLatency `json:"total"`
	// Bodies and BodyTimeouts count by WAFBodyBucket.
	Bodies       [len(WAFBodyBounds) + 1]uint64 `json:"bodies"`
	BodyTimeouts [len(WAFBodyBounds) + 1]uint64 `json:"body_timeouts"`
	// Sources counts where the client's address came from, and Gateway what became of signatures.
	Sources map[string]uint64 `json:"sources,omitempty"`
	Gateway map[string]uint64 `json:"gateway,omitempty"`
}

// Merge adds o.
func (h *WAFHealth) Merge(o WAFHealth) {
	add := func(to *map[string]uint64, from map[string]uint64) {
		for k, n := range from {
			if *to == nil {
				*to = map[string]uint64{}
			}
			(*to)[k] += n
		}
	}
	h.Requests += o.Requests
	h.Open += o.Open
	h.Closed += o.Closed
	add(&h.Outcomes, o.Outcomes)
	add(&h.Sources, o.Sources)
	add(&h.Gateway, o.Gateway)
	h.Wait.Merge(o.Wait)
	h.Run.Merge(o.Run)
	h.Total.Merge(o.Total)
	for i := range h.Bodies {
		h.Bodies[i] += o.Bodies[i]
		h.BodyTimeouts[i] += o.BodyTimeouts[i]
	}
}

// WAFHealthRow is one service's in a node's heartbeat.
type WAFHealthRow struct {
	OrgID         string `json:"org_id"`
	EnvironmentID string `json:"environment_id"`
	ServiceID     string `json:"service_id"`
	WAFHealth
}

// WAFEngineStats is what the engine's process says about itself. The totals are since it started.
type WAFEngineStats struct {
	Slots   int `json:"slots"`
	InUse   int `json:"in_use"`
	Waiting int `json:"waiting"`
	// Abandoned inspections go on for a caller that is gone: Coraza cannot be interrupted within
	// a phase, and the slot is held until it returns.
	Abandoned       int     `json:"abandoned"`
	AbandonedTotal  uint64  `json:"abandoned_total"`
	AbandonedMS     float64 `json:"abandoned_ms"` // how long they held their slots after that
	AbandonedMaxMS  float64 `json:"abandoned_max_ms"`
	Profiles        int     `json:"profiles"`
	Configuring     bool    `json:"configuring"`
	LastConfigureMS float64 `json:"last_configure_ms"`
	Goroutines      int     `json:"goroutines"`
	HeapBytes       uint64  `json:"heap_bytes"`
	GCCycles        uint32  `json:"gc_cycles"`
	GCPauseMS       float64 `json:"gc_pause_ms"`
	GCCPUPercent    float64 `json:"gc_cpu_percent"`
	CPUSeconds      float64 `json:"cpu_seconds"`
	// CPUPercent of one core over the last interval; filled in by the agent.
	CPUPercent float64 `json:"cpu_percent"`
}

// WAFQuantiles are in milliseconds; absent without a sample.
type WAFQuantiles struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
}

// Quantiles of l, or nil without a sample.
func (l WAFLatency) Quantiles() *WAFQuantiles {
	if l.Quantile(0.5) < 0 {
		return nil
	}
	return &WAFQuantiles{l.Quantile(0.5), l.Quantile(0.95), l.Quantile(0.99)}
}

// WAFBodyCount is a size bucket: bodies of up to LE bytes and more than the bucket before; LE is
// -1 in the last one, which has no end.
type WAFBodyCount struct {
	LE       int    `json:"le"`
	Requests uint64 `json:"requests"`
	Timeouts uint64 `json:"timeouts"`
}

// WAFHealthSummary is a WAFHealth as the API tells it.
type WAFHealthSummary struct {
	Requests     uint64            `json:"requests"`
	Timeouts     uint64            `json:"timeouts"`
	FailedOpen   uint64            `json:"failed_open"`
	FailedClosed uint64            `json:"failed_closed"`
	Outcomes     map[string]uint64 `json:"outcomes"`
	Wait         *WAFQuantiles     `json:"wait_ms,omitempty"`
	Run          *WAFQuantiles     `json:"run_ms,omitempty"`
	Total        *WAFQuantiles     `json:"total_ms,omitempty"`
	Bodies       []WAFBodyCount    `json:"bodies"`
	Sources      map[string]uint64 `json:"sources,omitempty"`
	Gateway      map[string]uint64 `json:"gateway,omitempty"`
}

func (h WAFHealth) Summary() WAFHealthSummary {
	out := WAFHealthSummary{Requests: h.Requests, FailedOpen: h.Open, FailedClosed: h.Closed, Outcomes: h.Outcomes, Wait: h.Wait.Quantiles(), Run: h.Run.Quantiles(),
		Total: h.Total.Quantiles(), Sources: h.Sources, Gateway: h.Gateway}
	if out.Outcomes == nil {
		out.Outcomes = map[string]uint64{}
	}
	for o, n := range h.Outcomes {
		if WAFOutcomeTimeout(o) {
			out.Timeouts += n
		}
	}
	for i, n := range h.Bodies {
		le := -1
		if i < len(WAFBodyBounds) {
			le = WAFBodyBounds[i]
		}
		out.Bodies = append(out.Bodies, WAFBodyCount{LE: le, Requests: n, Timeouts: h.BodyTimeouts[i]})
	}
	return out
}
