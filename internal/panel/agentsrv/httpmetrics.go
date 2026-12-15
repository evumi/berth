package agentsrv

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type httpBaseline struct {
	at       time.Time
	received time.Time
	started  float64
	routers  map[string]map[int32]int64
	// rate is the application request rate between the previous baseline and this one
	// (HTTPRate); hasRate false until two consecutive scrapes of one Traefik lifetime exist.
	rate    float64
	hasRate bool
}

// HTTPRate is a node's application request rate from its last two heartbeat scrapes
// (docs/EDGE-OVERVIEW.md): requests per second over domain routers, measured at At.
type HTTPRate struct {
	RequestsPerSecond float64   `json:"requests_per_second"`
	At                time.Time `json:"at"`
}

// HTTPRate of a node; false when fewer than two consecutive scrapes are known or the last
// one is older than a minute (the baseline is dropped then).
func (m *metricsAgg) HTTPRate(node string, now time.Time) (HTTPRate, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.httpPrev[node]
	if !ok || !p.hasRate || now.Sub(p.received) > time.Minute {
		return HTTPRate{}, false
	}
	return HTTPRate{RequestsPerSecond: p.rate, At: p.received.UTC()}, true
}

type httpKey struct {
	node, router string
	minute       int64
}

// No long-gap interpolation: a failed scrape, restart, or >30s gap establishes a
// new baseline. Otherwise missed traffic would look like a current QPS spike.
func (m *metricsAgg) addHTTP(node string, received time.Time, hb *agentpb.Heartbeat) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.httpPrev == nil {
		m.httpPrev = map[string]httpBaseline{}
		m.httpBuckets = map[httpKey]*store.HTTPMetric{}
	}
	if hb.GetRouterHttpAtUnixNano() == 0 {
		m.dropHTTP(node)
		return
	}
	at := time.Unix(0, hb.GetRouterHttpAtUnixNano())
	if at.Before(received.Add(-time.Minute)) || at.After(received.Add(time.Minute)) {
		m.dropHTTP(node)
		return
	}
	prev, have := m.httpPrev[node]
	if have && !at.After(prev.at) {
		return
	}
	next := httpBaseline{at: at, received: received, started: hb.GetTraefikStartedAt(), routers: map[string]map[int32]int64{}}
	series := 0
	for _, r := range hb.GetRouterHttp() {
		if len(next.routers) >= 20000 || len(r.GetRouter()) > 512 {
			m.dropHTTP(node)
			return
		}
		if domainForHTTPRouter(r.GetRouter()) == "" {
			continue
		}
		counts := map[int32]int64{}
		for code, count := range r.GetStatusCounts() {
			series++
			if code < 100 || code > 599 || count < 0 || series > 100000 {
				m.dropHTTP(node)
				return
			}
			counts[code] = count
		}
		if len(counts) > 0 {
			next.routers[r.GetRouter()] = counts
		}
	}
	m.httpPrev[node] = next
	seconds := at.Sub(prev.at).Seconds()
	arrivalGap := received.Sub(prev.received)
	if !have || seconds <= 0 || seconds > 30 || arrivalGap <= 0 || arrivalGap > 30*time.Second || next.started != prev.started {
		delete(m.httpRates, node) // a new baseline: the old interval is not current
		return
	}
	m.setDomainRates(node, received, seconds, prev, next)
	var total int64
	for router, counts := range next.routers {
		old, ok := prev.routers[router]
		if !ok {
			continue
		}
		for code, count := range counts {
			if count >= old[code] {
				total += count - old[code]
			}
		}
	}
	next.rate, next.hasRate = float64(total)/seconds, true
	m.httpPrev[node] = next
	// Source clocks determine counter rates, but only the panel clock determines storage
	// buckets. Otherwise an accepted slow node can recreate and overwrite a flushed minute.
	minute := received.Add(-time.Nanosecond).Unix() / 60
	if minute < m.httpClosedBefore {
		return
	}
	for router, counts := range next.routers {
		old, ok := prev.routers[router]
		if !ok {
			continue
		}
		reset := false
		for code, count := range old {
			if counts[code] < count {
				reset = true
				break
			}
		}
		if reset {
			continue
		}
		// Assign an interval ending exactly on the minute to the completed minute.
		k := httpKey{node, router, minute}
		p := m.httpBuckets[k]
		if p == nil {
			p = &store.HTTPMetric{NodeID: node, Router: router, At: time.Unix(k.minute*60, 0).UTC(), Statuses: map[int]int64{}}
			m.httpBuckets[k] = p
		}
		p.Seconds = min(p.Seconds+seconds, 120)
		p.LastSample = received.UTC()
		for code, count := range counts {
			p.Statuses[int(code)] += count - old[code]
		}
	}
}

func domainForHTTPRouter(router string) string {
	name, provider, ok := strings.Cut(router, "@")
	if !ok || provider != "file" {
		return ""
	}
	for _, prefix := range []string{"dom-", "wake-", "notready-"} {
		if id, ok := strings.CutPrefix(name, prefix); ok {
			// Non-edge public routes have a separate GET/HEAD retry router.
			if prefix == "dom-" {
				id = strings.TrimSuffix(id, "-read")
			}
			return id
		}
	}
	return ""
}

func (m *metricsAgg) flushHTTP(ctx context.Context, now time.Time, all bool) error {
	m.mu.Lock()
	closedBefore := now.Add(-20*time.Second).Unix() / 60
	if all {
		closedBefore = now.Unix()/60 + 1
	}
	m.httpClosedBefore = max(m.httpClosedBefore, closedBefore)
	ready := map[httpKey]*store.HTTPMetric{}
	for k, p := range m.httpBuckets {
		// Wait one heartbeat past the boundary for a scrape that finishes on it.
		if all || k.minute < now.Add(-20*time.Second).Unix()/60 {
			ready[k] = p
			delete(m.httpBuckets, k)
		}
	}
	for node, p := range m.httpPrev {
		if now.Sub(p.received) > time.Minute {
			m.dropHTTP(node)
		}
	}
	for node, r := range m.httpRates {
		if now.Sub(r.at) > time.Minute {
			delete(m.httpRates, node)
		}
	}
	for node, nl := range m.edgeLatency {
		if now.Sub(nl.at) > time.Minute {
			delete(m.edgeLatency, node)
		}
	}
	m.mu.Unlock()
	if len(ready) == 0 {
		return nil
	}
	domains, err := m.st.System().AllDomains(ctx)
	if err != nil {
		m.retryHTTP(ready, now)
		return err
	}
	nodes, err := m.st.System().ListNodes(ctx)
	if err != nil {
		m.retryHTTP(ready, now)
		return err
	}
	ingress := map[string]bool{}
	for _, n := range nodes {
		ingress[n.ID] = n.Ingress
	}
	byID := map[string]core.Domain{}
	for _, d := range domains {
		byID[d.ID] = d
	}
	type target struct{ org, service, environment string }
	byTarget := map[target][]store.HTTPMetric{}
	keys := map[target]map[httpKey]*store.HTTPMetric{}
	for k, p := range ready {
		d, ok := byID[domainForHTTPRouter(k.router)]
		if !ok || !ingress[k.node] {
			continue
		}
		p.ServiceID, p.EnvironmentID = d.ServiceID, d.EnvironmentID
		t := target{d.OrgID, d.ServiceID, d.EnvironmentID}
		byTarget[t] = append(byTarget[t], *p)
		if keys[t] == nil {
			keys[t] = map[httpKey]*store.HTTPMetric{}
		}
		keys[t][k] = p
	}
	var errs []error
	// A service deleted after the domain snapshot may lose its own samples, never another
	// service's batch. With telemetryStore enabled, validate each (service, environment) once
	// with cached lookups and persist all valid metrics for an org in one transaction.
	ts := m.telemetryStore()
	if ts != nil {
		byOrg := map[string][]target{}
		for t := range byTarget {
			byOrg[t.org] = append(byOrg[t.org], t)
		}
		type svcLookup struct {
			svc *core.Service
			err error
		}
		type envLookup struct {
			env *core.Environment
			err error
		}
		for orgID, targets := range byOrg {
			slug, oerr := m.orgSlug(ctx, orgID)
			if oerr != nil {
				if !errors.Is(oerr, core.ErrNotFound) {
					errs = append(errs, oerr)
					for _, t := range targets {
						m.retryHTTP(keys[t], now)
					}
				}
				continue
			}
			os := m.st.Org(orgID)
			svcCache := make(map[string]svcLookup, len(targets))
			envCache := make(map[string]envLookup, len(targets))
			var orgMetrics []store.HTTPMetric
			var orgTargets []target
			targetValid := make(map[target][]store.HTTPMetric, len(targets))
			targetKeys := make(map[target]map[httpKey]*store.HTTPMetric, len(targets))
			orgKeys := map[httpKey]*store.HTTPMetric{}

			for _, t := range targets {
				sl, ok := svcCache[t.service]
				if !ok {
					svc, serr := os.Service(ctx, t.service)
					sl = svcLookup{svc: svc, err: serr}
					svcCache[t.service] = sl
				}
				el, ok := envCache[t.environment]
				if !ok {
					env, eerr := os.Environment(ctx, t.environment)
					el = envLookup{env: env, err: eerr}
					envCache[t.environment] = el
				}
				var verr error
				switch {
				case sl.err != nil:
					verr = sl.err
				case el.err != nil:
					verr = el.err
				case sl.svc.ProjectID != el.env.ProjectID:
					verr = core.ErrNotFound
				}
				if verr != nil {
					if !errors.Is(verr, core.ErrNotFound) {
						m.retryHTTP(keys[t], now)
						errs = append(errs, verr)
					}
					continue
				}
				validPts, validKeys := filterValidHTTPTarget(keys[t])
				if len(validPts) == 0 {
					continue
				}
				targetValid[t] = validPts
				targetKeys[t] = validKeys
				orgTargets = append(orgTargets, t)
				orgMetrics = append(orgMetrics, validPts...)
				for k, p := range validKeys {
					orgKeys[k] = p
				}
			}
			if len(orgMetrics) == 0 {
				continue
			}
			if err := ts.PutHTTPMetrics(ctx, orgID, slug, orgMetrics); err != nil && !errors.Is(err, core.ErrNotFound) {
				if errors.Is(err, core.ErrInvalid) {
					// Isolate invalid target batches instead of retrying healthy sibling services for 5m.
					for _, t := range orgTargets {
						if perr := ts.PutHTTPMetrics(ctx, orgID, slug, targetValid[t]); perr != nil &&
							!errors.Is(perr, core.ErrNotFound) && !errors.Is(perr, core.ErrInvalid) {
							m.retryHTTP(targetKeys[t], now)
							errs = append(errs, perr)
						}
					}
					continue
				}
				m.retryHTTP(orgKeys, now)
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	for t := range byTarget {
		validPts, validKeys := filterValidHTTPTarget(keys[t])
		if len(validPts) == 0 {
			continue
		}
		if err := m.st.Org(t.org).PutHTTPMetrics(ctx, validPts); err != nil &&
			!errors.Is(err, core.ErrNotFound) && !errors.Is(err, core.ErrInvalid) {
			m.retryHTTP(validKeys, now)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func sanitizeHTTPMetric(p store.HTTPMetric) (store.HTTPMetric, bool) {
	if math.IsNaN(p.Seconds) || math.IsInf(p.Seconds, 0) || p.Seconds <= 0 || len(p.Statuses) > 500 {
		return store.HTTPMetric{}, false
	}
	if p.Seconds < 1 {
		p.Seconds = 1
	} else if p.Seconds > 120 {
		p.Seconds = 120
	}
	for code, count := range p.Statuses {
		if code < 100 || code > 599 || count < 0 {
			return store.HTTPMetric{}, false
		}
	}
	return p, true
}

func filterValidHTTPTarget(src map[httpKey]*store.HTTPMetric) ([]store.HTTPMetric, map[httpKey]*store.HTTPMetric) {
	pts := make([]store.HTTPMetric, 0, len(src))
	validKeys := make(map[httpKey]*store.HTTPMetric, len(src))
	for k, p := range src {
		if clean, ok := sanitizeHTTPMetric(*p); ok {
			pts = append(pts, clean)
			cp := clean
			validKeys[k] = &cp
		}
	}
	return pts, validKeys
}

func (m *metricsAgg) retryHTTP(ready map[httpKey]*store.HTTPMetric, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, p := range ready {
		if now.Sub(p.At) < 5*time.Minute {
			if _, exists := m.httpBuckets[k]; !exists {
				copy := *p
				copy.Statuses = maps.Clone(p.Statuses)
				m.httpBuckets[k] = &copy
			}
		}
	}
}

// domainRate is a node's latest scrape interval: requests per second per domain.
type domainRate struct {
	at        time.Time // received
	perDomain map[string]float64
}

func (m *metricsAgg) dropHTTP(node string) {
	delete(m.httpPrev, node)
	delete(m.httpRates, node)
	delete(m.edgeLatency, node)
}

// setDomainRates stores the per-domain rate of the interval prev..next. wake- and notready-
// routers are placeholder pages, not application traffic; a router whose counters went
// backwards is skipped. Caller holds m.mu.
func (m *metricsAgg) setDomainRates(node string, received time.Time, seconds float64, prev, next httpBaseline) {
	per := map[string]float64{}
	for router, counts := range next.routers {
		name, _, _ := strings.Cut(router, "@")
		if !strings.HasPrefix(name, "dom-") {
			continue
		}
		old, ok := prev.routers[router]
		if !ok {
			continue
		}
		var delta int64
		reset := false
		for code, count := range old {
			if counts[code] < count {
				reset = true
				break
			}
		}
		if reset {
			continue
		}
		for code, count := range counts {
			delta += count - old[code]
		}
		per[domainForHTTPRouter(router)] += float64(delta) / seconds
	}
	if m.httpRates == nil {
		m.httpRates = map[string]domainRate{}
	}
	m.httpRates[node] = domainRate{at: received, perDomain: per}
}

// DomainRates returns requests per second per domain id, summed over the nodes whose last
// scrape interval ended no more than maxAge before now. ok is false when no node has such an
// interval (the caller must treat that as "unknown", never as zero traffic). A domain with no
// requests in the interval is present with 0 only if at least one fresh node knows its router.
// Unlike flushHTTP this does not filter by the node's ingress flag (that needs a store read):
// the caller sums what every reporting node measured; non-ingress nodes report no dom-
// routers in practice.
func (m *metricsAgg) DomainRates(now time.Time, maxAge time.Duration) (map[string]float64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]float64{}
	ok := false
	for _, r := range m.httpRates {
		if now.Sub(r.at) > maxAge {
			continue
		}
		ok = true
		for d, v := range r.perDomain {
			out[d] += v
		}
	}
	return out, ok
}

const (
	usageWindow     = 90 * time.Second
	usageMaxSamples = 32
)

type usageSample struct {
	at                 time.Time
	node               string
	cpuMilli, memoryMB int
}

// InstanceUsage is an instance's average use over a recent window.
type InstanceUsage struct {
	NodeID   string  // the node that reported it
	CPUMilli float64 // average over the window
	MemoryMB float64
	Samples  int
	Last     time.Time // newest sample
}

// addUsage remembers one container sample. Caller holds m.mu.
func (m *metricsAgg) addUsage(node string, at time.Time, c *agentpb.ContainerStats) {
	if m.usage == nil {
		m.usage = map[string][]usageSample{}
	}
	id := c.GetInstanceId()
	s := append(m.usage[id], usageSample{at, node, int(c.GetCpuMilli()), int(c.GetMemoryMb())})
	if len(s) > usageMaxSamples {
		s = append(s[:0], s[len(s)-usageMaxSamples:]...)
	}
	m.usage[id] = s
}

// pruneUsage drops samples older than the window before at. Caller holds m.mu.
func (m *metricsAgg) pruneUsage(at time.Time) {
	cut := at.Add(-usageWindow)
	for id, ss := range m.usage {
		keep := ss[:0]
		for _, s := range ss {
			if !s.at.Before(cut) {
				keep = append(keep, s)
			}
		}
		if len(keep) == 0 {
			delete(m.usage, id)
		} else {
			m.usage[id] = keep
		}
	}
}

// RecentUsage returns, for each of the given instance ids, the average of its samples newer
// than now-window. Instances without a sample in the window are absent. Only samples reported
// by the node named in want[instanceID] are used (a node reports only its own containers, so
// one node can never supply another tenant's numbers); an empty want value accepts any node.
func (m *metricsAgg) RecentUsage(want map[string]string, now time.Time, window time.Duration) map[string]InstanceUsage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]InstanceUsage{}
	for id, node := range want {
		var u InstanceUsage
		var cpu, mem float64
		for _, s := range m.usage[id] {
			if !s.at.After(now.Add(-window)) || (node != "" && s.node != node) {
				continue
			}
			cpu += float64(s.cpuMilli)
			mem += float64(s.memoryMB)
			u.Samples++
			if s.at.After(u.Last) {
				u.Last, u.NodeID = s.at, s.node
			}
		}
		if u.Samples == 0 {
			continue
		}
		u.CPUMilli, u.MemoryMB = cpu/float64(u.Samples), mem/float64(u.Samples)
		out[id] = u
	}
	return out
}

// EdgeServiceLoad is the aggregated 30s latency and in-flight load of one (service, environment)
// across all fresh ingress nodes reporting edge latency metrics.
type EdgeServiceLoad struct {
	P95LatencyMS float64
	HaveP95      bool
	AvgInFlight  float64
	HaveInFlight bool
	SampleCount  uint64
}

type edgeSvcSnapshot struct {
	buckets     []uint64
	sampleCount uint64
	avgInFlight float64
}

type nodeEdgeLatency struct {
	at       time.Time
	bounds   []int32
	services map[[2]string]edgeSvcSnapshot
}

var defaultLatencyBoundsMS = []int32{
	1, 2, 5, 10, 15, 25, 40, 60,
	80, 100, 150, 200, 300, 400, 500, 750,
	1000, 1500, 2000, 3000, 5000, 10000, 20000, 60000,
}

func validLatencyBounds(bounds []int32) bool {
	if len(bounds) == 0 || len(bounds) > 64 {
		return false
	}
	for i, b := range bounds {
		if b <= 0 || (i > 0 && b <= bounds[i-1]) {
			return false
		}
	}
	return true
}

func (m *metricsAgg) addEdgeLatency(node string, received time.Time, st *agentpb.EdgeStatus) {
	if st == nil || st.GetMetricsAtUnix() == 0 {
		return
	}
	bounds := st.GetLatencyBucketBoundsMs()
	if len(bounds) == 0 {
		bounds = defaultLatencyBoundsMS
	}
	if !validLatencyBounds(bounds) {
		return
	}
	svcs := make(map[[2]string]edgeSvcSnapshot, len(st.GetServiceMetrics()))
	for _, sm := range st.GetServiceMetrics() {
		if len(svcs) >= 4096 {
			break
		}
		if sm.GetServiceId() == "" || sm.GetEnvironmentId() == "" {
			continue
		}
		b := append([]uint64(nil), sm.GetLatencyBuckets()...)
		if len(b) > len(bounds) {
			b = b[:len(bounds)]
		}
		avg := sm.GetAvgInFlight()
		if math.IsNaN(avg) || math.IsInf(avg, 0) || avg < 0 {
			avg = 0
		}
		svcs[[2]string{sm.GetServiceId(), sm.GetEnvironmentId()}] = edgeSvcSnapshot{
			buckets:     b,
			sampleCount: sm.GetSampleCount(),
			avgInFlight: avg,
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.edgeLatency == nil {
		m.edgeLatency = map[string]nodeEdgeLatency{}
	}
	m.edgeLatency[node] = nodeEdgeLatency{
		at:       received,
		bounds:   append([]int32(nil), bounds...),
		services: svcs,
	}
}

// EdgeLoad combines per-service 30s latency histograms and in-flight concurrency across every
// ingress node whose last edge latency snapshot arrived within maxAge of now.
func (m *metricsAgg) EdgeLoad(now time.Time, maxAge time.Duration) (map[[2]string]EdgeServiceLoad, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	type combined struct {
		buckets     []uint64
		bounds      []int32
		sampleCount uint64
		avgInFlight float64
	}
	acc := map[[2]string]*combined{}
	haveFresh := false
	// Deterministic merge order: prefer nodes reporting canonical defaultLatencyBoundsMS, then sort
	// by node ID so mixed-version bucket boundaries never flip-flop across autoscaler ticks.
	nodes := make([]string, 0, len(m.edgeLatency))
	for node, nl := range m.edgeLatency {
		if now.Sub(nl.at) <= maxAge {
			nodes = append(nodes, node)
		}
	}
	slices.SortFunc(nodes, func(a, b string) int {
		aDef := slices.Equal(m.edgeLatency[a].bounds, defaultLatencyBoundsMS)
		bDef := slices.Equal(m.edgeLatency[b].bounds, defaultLatencyBoundsMS)
		if aDef != bDef {
			if aDef {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	for _, node := range nodes {
		nl := m.edgeLatency[node]
		haveFresh = true
		for k, s := range nl.services {
			c := acc[k]
			if c == nil {
				c = &combined{buckets: make([]uint64, len(nl.bounds)), bounds: nl.bounds}
				acc[k] = c
			}
			// Only merge histograms when nodes agree on bucket boundaries; always sum in-flight.
			if slices.Equal(c.bounds, nl.bounds) {
				for i := 0; i < len(s.buckets) && i < len(c.buckets); i++ {
					c.buckets[i] += s.buckets[i]
				}
				c.sampleCount += s.sampleCount
			}
			c.avgInFlight += s.avgInFlight
		}
	}
	if !haveFresh {
		return nil, false
	}
	out := make(map[[2]string]EdgeServiceLoad, len(acc))
	for k, c := range acc {
		p95, haveP95 := approxP95MS(c.buckets, c.bounds)
		out[k] = EdgeServiceLoad{
			P95LatencyMS: p95,
			HaveP95:      haveP95,
			AvgInFlight:  c.avgInFlight,
			HaveInFlight: true,
			SampleCount:  c.sampleCount,
		}
	}
	return out, true
}

func approxP95MS(buckets []uint64, bounds []int32) (float64, bool) {
	n := min(len(buckets), len(bounds))
	if n == 0 {
		return 0, false
	}
	var total uint64
	for i := 0; i < n; i++ {
		total += buckets[i]
	}
	if total == 0 {
		return 0, false
	}
	target := 0.95 * float64(total)
	var cum uint64
	prev := 0.0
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
			return prev + frac*(upper-prev), true
		}
		cum += c
		prev = upper
	}
	return float64(bounds[n-1]), true
}
