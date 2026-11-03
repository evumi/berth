package agentsrv

import (
	"context"
	"errors"
	"maps"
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
		delete(m.httpPrev, node)
		return
	}
	at := time.Unix(0, hb.GetRouterHttpAtUnixNano())
	if at.Before(received.Add(-time.Minute)) || at.After(received.Add(time.Minute)) {
		delete(m.httpPrev, node)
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
			delete(m.httpPrev, node)
			return
		}
		if domainForHTTPRouter(r.GetRouter()) == "" {
			continue
		}
		counts := map[int32]int64{}
		for code, count := range r.GetStatusCounts() {
			series++
			if code < 100 || code > 599 || count < 0 || series > 100000 {
				delete(m.httpPrev, node)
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
		return
	}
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
		p.Seconds += seconds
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
			delete(m.httpPrev, node)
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
	// service's batch. Each scoped write remains atomic and independently retryable.
	for t, ps := range byTarget {
		if err := m.st.Org(t.org).PutHTTPMetrics(ctx, ps); err != nil && !errors.Is(err, core.ErrNotFound) {
			m.retryHTTP(keys[t], now)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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
