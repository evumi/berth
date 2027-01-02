package edge

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
)

// What the inspections of this node took and why some had no verdict, by service, for the last
// hour. Counts only: no address, path, header or body ever gets here.

type healthKey struct{ org, env, service string }

type healthScope struct {
	slots [core.WAFHealthSlots]core.WAFHealth
	ids   [core.WAFHealthSlots]int64 // the slot's number since the epoch
}

type wafHealth struct {
	mu     sync.Mutex
	scopes map[healthKey]*healthScope
	// Totals of the node since the edge started, for /_berth/metrics.
	total      core.WAFHealth
	waitSum    float64
	runSum     float64
	totalSum   float64
	overflowed atomic.Uint64
}

// wafSample is one request's inspection.
type wafSample struct {
	outcome string
	body    int
	// passed and refused: what the failure policy did with a request that was not inspected.
	passed, refused  bool
	wait, run, total time.Duration
	timed, ran       bool // wait and total, and run, were measured
	source           string
	gateway          uint8 // reqState.gatewayResult
}

func healthSlot(now time.Time) int64 { return now.Unix() / (core.WAFHealthSlotMinutes * 60) }

func (h *wafHealth) add(k healthKey, x wafSample, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.count(&h.total, x)
	if x.timed {
		h.waitSum += x.wait.Seconds()
		h.totalSum += x.total.Seconds()
	}
	if x.ran {
		h.runSum += x.run.Seconds()
	}
	slot := healthSlot(now)
	sc := h.scopes[k]
	if sc == nil {
		if len(h.scopes) >= core.WAFMaxHealthScopes {
			h.sweep(slot)
		}
		if len(h.scopes) >= core.WAFMaxHealthScopes {
			h.overflowed.Add(1)
			return
		}
		if h.scopes == nil {
			h.scopes = map[healthKey]*healthScope{}
		}
		sc = &healthScope{}
		h.scopes[k] = sc
	}
	i := slot % core.WAFHealthSlots
	if sc.ids[i] != slot {
		sc.ids[i], sc.slots[i] = slot, core.WAFHealth{}
	}
	h.count(&sc.slots[i], x)
}

func (h *wafHealth) count(to *core.WAFHealth, x wafSample) {
	inc := func(m *map[string]uint64, k string) {
		if k == "" {
			return
		}
		if *m == nil {
			*m = map[string]uint64{}
		}
		(*m)[k]++
	}
	to.Requests++
	inc(&to.Outcomes, x.outcome)
	inc(&to.Sources, x.source)
	if x.gateway > 0 {
		inc(&to.Gateway, gatewayResultNames[x.gateway-1])
	}
	if x.passed {
		to.Open++
	}
	if x.refused {
		to.Closed++
	}
	b := core.WAFBodyBucket(x.body)
	to.Bodies[b]++
	if core.WAFOutcomeTimeout(x.outcome) {
		to.BodyTimeouts[b]++
	}
	if x.timed {
		to.Wait.Add(float64(x.wait) / 1e6)
		to.Total.Add(float64(x.total) / 1e6)
	}
	if x.ran {
		to.Run.Add(float64(x.run) / 1e6)
	}
}

// sweep forgets services without a request in the last hour.
func (h *wafHealth) sweep(slot int64) {
	for k, sc := range h.scopes {
		if slices.Max(sc.ids[:]) <= slot-core.WAFHealthSlots {
			delete(h.scopes, k)
		}
	}
}

// WAFHealth is the last hour by service, the busiest first and no more than
// core.WAFMaxReportedHealthRows.
func (s *Server) WAFHealth() []core.WAFHealthRow {
	h, slot := &s.wafHealth, healthSlot(s.cfg.Now())
	h.mu.Lock()
	h.sweep(slot)
	out := make([]core.WAFHealthRow, 0, len(h.scopes))
	for k, sc := range h.scopes {
		row := core.WAFHealthRow{OrgID: k.org, EnvironmentID: k.env, ServiceID: k.service}
		for i := range sc.slots {
			if sc.ids[i] > slot-core.WAFHealthSlots {
				row.Merge(sc.slots[i])
			}
		}
		out = append(out, row)
	}
	h.mu.Unlock()
	slices.SortFunc(out, func(a, b core.WAFHealthRow) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), cmp.Compare(a.ServiceID, b.ServiceID), cmp.Compare(a.EnvironmentID, b.EnvironmentID))
	})
	return out[:min(len(out), core.WAFMaxReportedHealthRows)]
}

// writeMetrics writes the node's totals. Services are not labels here: their number has no bound
// a scraper would like. They are in the panel.
func (h *wafHealth) writeMetrics(w io.Writer) {
	h.mu.Lock()
	var t core.WAFHealth
	t.Merge(h.total)
	waits, runs, totals := h.waitSum, h.runSum, h.totalSum
	h.mu.Unlock()
	fmt.Fprintln(w, "# HELP edge_waf_outcomes_total Requests by what became of their WAF inspection.")
	fmt.Fprintln(w, "# TYPE edge_waf_outcomes_total counter")
	for _, o := range core.WAFOutcomes() {
		fmt.Fprintf(w, "edge_waf_outcomes_total{outcome=%q} %d\n", o, t.Outcomes[o])
	}
	fmt.Fprintln(w, "# HELP edge_waf_uninspected_total Requests without a verdict, by what their failure policy did.")
	fmt.Fprintln(w, "# TYPE edge_waf_uninspected_total counter")
	fmt.Fprintf(w, "edge_waf_uninspected_total{result=\"passed\"} %d\nedge_waf_uninspected_total{result=\"refused\"} %d\n", t.Open, t.Closed)
	for _, x := range []struct {
		name, help string
		l          core.WAFLatency
		sum        float64
	}{{"wait", "Time a request waited for a place in the WAF engine.", t.Wait, waits}, {"run", "Time the WAF rules took.", t.Run, runs},
		{"inspect", "Time of the whole inspection, also of those given up.", t.Total, totals}} {
		name := "edge_waf_" + x.name + "_seconds"
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, x.help, name)
		var n uint64
		for i, le := range core.WAFLatencyBoundsMS {
			n += uint64(x.l[i])
			fmt.Fprintf(w, "%s_bucket{le=\"%g\"} %d\n", name, le/1000, n)
		}
		n += uint64(x.l[len(x.l)-1])
		fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n%s_sum %g\n%s_count %d\n", name, n, name, x.sum, name, n)
	}
	fmt.Fprintln(w, "# HELP edge_waf_bodies_total Requests by the size of their inspected body, and those of them whose inspection timed out.")
	fmt.Fprintln(w, "# TYPE edge_waf_bodies_total counter")
	for i := range t.Bodies {
		le := "+Inf"
		if i < len(core.WAFBodyBounds) {
			le = fmt.Sprint(core.WAFBodyBounds[i])
		}
		fmt.Fprintf(w, "edge_waf_bodies_total{size_le=%q,timeout=\"false\"} %d\nedge_waf_bodies_total{size_le=%q,timeout=\"true\"} %d\n", le, t.Bodies[i]-t.BodyTimeouts[i], le, t.BodyTimeouts[i])
	}
	fmt.Fprintln(w, "# HELP edge_waf_health_overflow_total Requests of services beyond those this node keeps apart.")
	fmt.Fprintln(w, "# TYPE edge_waf_health_overflow_total counter")
	fmt.Fprintf(w, "edge_waf_health_overflow_total %d\n", h.overflowed.Load())
}
