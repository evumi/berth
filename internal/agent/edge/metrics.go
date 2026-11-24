package edge

import (
	"fmt"
	"io"
)

// writeMetrics appends the edge's own counters to the node-local metrics page, after the
// cache's (cache.go writeMetrics, which sets the headers).
func (s *Server) writeMetrics(w io.Writer) {
	refused := s.AnalyticsEventsRefused()
	fmt.Fprintln(w, "# HELP edge_analytics_events_refused_total Analytics beacons refused because forwarding was at its limit.")
	fmt.Fprintln(w, "# TYPE edge_analytics_events_refused_total counter")
	fmt.Fprintf(w, "edge_analytics_events_refused_total{limit=\"host\"} %d\nedge_analytics_events_refused_total{limit=\"edge\"} %d\n", refused.Host, refused.Edge)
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
}
