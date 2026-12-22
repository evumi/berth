// Package autoscale moves the replica count of services that ask for it (core.Autoscale)
// between their bounds, from load measured over the last seconds: container CPU and memory
// from agent heartbeats and request rates from the ingress. It decides; the orchestrator's
// in-place scale (deploy.QueueScale) carries the change out.
package autoscale

import (
	"fmt"
	"math"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Timing. Scale-ups are quick and scale-downs slow on purpose: a missing replica drops
// requests, a spare one only costs until the next look.
const (
	// Tolerance: a metric within this share of its target changes nothing.
	Tolerance = 0.10
	// UpCooldown lets the instances of the last scale-up show in the measurements first.
	UpCooldown = 30 * time.Second
	// DownWindow: a scale-down follows the highest demand seen in this window.
	DownWindow = 5 * time.Minute
	// DownCooldown is the least time between two scale-downs.
	DownCooldown = time.Minute
	// MinCoverage is the share of serving instances that must have reported for CPU and
	// memory to count at all.
	MinCoverage = 0.6
	// MinP95Requests is how many requests the ingress must have seen (in its 30 s window) for
	// their P95 to add replicas. Among fewer, one slow request is the P95.
	MinP95Requests = 20
)

// Load is what was measured for one service in one environment.
type Load struct {
	// CPUPercent and MemoryPercent: average use of the instances' limits. Have* is false
	// when too few instances reported or the limit is not set.
	CPUPercent, MemoryPercent float64
	HaveCPU, HaveMemory       bool
	// Complete: every serving instance reported. A scale-down needs it: an instance that
	// does not report may be the busy one.
	Complete bool
	// QPS: requests per second of the whole service at the ingress.
	QPS     float64
	HaveQPS bool
	// P95LatencyMS: approximate 95th-percentile HTTP request latency from the ingress edge.
	P95LatencyMS float64
	HaveP95      bool
	// InFlight: average concurrent in-flight HTTP requests across all replicas at the edge.
	InFlight     float64
	HaveInFlight bool
}

type demand struct {
	at time.Time
	n  int
}

// State is what the controller remembers of one target between looks. It lives in memory:
// after a panel restart it is rebuilt, and nothing scales down until a whole DownWindow was
// watched again.
type State struct {
	since            time.Time
	lastUp, lastDown time.Time
	demands          []demand
}

// Scaled records that a decision was carried out.
func (s *State) Scaled(now time.Time, up bool) {
	if up {
		s.lastUp = now
	} else {
		s.lastDown = now
	}
}

// Decision is the replica count to run now. Target equals current when nothing changes.
type Decision struct {
	Target int
	// Reason says which measurement decided, for the scale event ("" when nothing changes).
	Reason string
	// Demand is what the load asks for before the bounds apply (0 when unknown): above the
	// spec's Max it means the service is at its limit and still short.
	Demand int
}

// Decide applies spec to a service that runs current serving instances.
func Decide(spec core.Autoscale, current int, load Load, st *State, now time.Time) Decision {
	if st.since.IsZero() {
		st.since = now
	}
	hold := Decision{Target: current}
	if current < spec.Min || current > spec.Max {
		// The bounds were edited, or something else changed the count.
		return Decision{Target: spec.Clamp(current), Reason: fmt.Sprintf("the replica count %d is outside the configured range %d-%d", current, spec.Min, spec.Max)}
	}

	type reading struct {
		want   int
		reason string
	}
	var known []reading
	configured := 0
	percent := func(target int, have bool, value float64, name string) {
		if target <= 0 {
			return
		}
		configured++
		if !have {
			return
		}
		want := current
		if ratio := value / float64(target); math.Abs(ratio-1) > Tolerance {
			want = int(math.Ceil(float64(current) * ratio))
		}
		known = append(known, reading{want, fmt.Sprintf("%s %.0f%% of the limit (target %d%%)", name, value, target)})
	}
	percent(spec.CPUPercent, load.HaveCPU, load.CPUPercent, "CPU")
	percent(spec.MemoryPercent, load.HaveMemory, load.MemoryPercent, "memory")
	if spec.QPSPerReplica > 0 {
		configured++
		if load.HaveQPS {
			per := load.QPS / float64(current)
			want := current
			if math.Abs(per/float64(spec.QPSPerReplica)-1) > Tolerance {
				want = int(math.Ceil(load.QPS / float64(spec.QPSPerReplica)))
			}
			known = append(known, reading{want, fmt.Sprintf("%.1f requests/s per replica (target %d)", per, spec.QPSPerReplica)})
		}
	}
	if spec.P95LatencyMS > 0 {
		configured++
		if load.HaveP95 {
			ratio := load.P95LatencyMS / float64(spec.P95LatencyMS)
			want := current
			if math.Abs(ratio-1) > Tolerance {
				want = int(math.Ceil(float64(current) * ratio))
			}
			known = append(known, reading{want, fmt.Sprintf("P95 latency %.0fms (target %dms)", load.P95LatencyMS, spec.P95LatencyMS)})
		}
	}
	if spec.InFlightPerReplica > 0 {
		configured++
		if load.HaveInFlight {
			per := load.InFlight / float64(current)
			want := current
			if math.Abs(per/spec.InFlightPerReplica-1) > Tolerance {
				want = int(math.Ceil(load.InFlight / spec.InFlightPerReplica))
			}
			known = append(known, reading{want, fmt.Sprintf("%.1f in-flight requests per replica (target %.1f)", per, spec.InFlightPerReplica)})
		}
	}
	if len(known) == 0 {
		return hold // nothing measured: never act on missing data
	}
	top := known[0]
	for _, r := range known[1:] {
		if r.want > top.want {
			top = r
		}
	}
	top.want = max(top.want, 1)
	hold.Demand = top.want

	cut := now.Add(-DownWindow)
	keep := st.demands[:0]
	for _, d := range st.demands {
		if d.at.After(cut) {
			keep = append(keep, d)
		}
	}
	st.demands = append(keep, demand{now, top.want})

	want := spec.Clamp(top.want)
	switch {
	case want > current:
		if now.Sub(st.lastUp) < UpCooldown {
			return hold
		}
		// At most double per step: the measurement behind a bigger jump is seconds old.
		return Decision{Target: min(want, max(current*2, current+1)), Reason: top.reason, Demand: top.want}
	case want < current:
		// Every configured signal must be known and every instance must have reported;
		// otherwise the part that is missing could be the part that is busy.
		if len(known) < configured || (spec.CPUPercent > 0 || spec.MemoryPercent > 0) && !load.Complete {
			return hold
		}
		if now.Sub(st.since) < DownWindow || now.Sub(st.lastDown) < DownCooldown || now.Sub(st.lastUp) < DownCooldown {
			return hold
		}
		peak := 0
		for _, d := range st.demands {
			peak = max(peak, d.n)
		}
		if peak = spec.Clamp(peak); peak >= current {
			return hold
		}
		// A quarter per step, so a wrong reading costs little.
		return Decision{Target: max(peak, current-max(1, current/4)), Reason: fmt.Sprintf("load stayed low for %s: %s", DownWindow, top.reason), Demand: top.want}
	}
	return hold
}
