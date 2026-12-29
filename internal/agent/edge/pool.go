package edge

import (
	"context"
	"errors"
	"io"
	"math/bits"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
)

// passiveDown is how long a backend that refused a connection is skipped.
const passiveDown = 10 * time.Second

const maxRingSlots = 4096

// backendHealth is an immutable snapshot of a backend's active/passive health state published
// atomically via backend.health so lock-free readers never observe a torn (unhealthy, slow,
// downUntil) combination. A nil pointer denotes the common healthy state.
type backendHealth struct {
	unhealthy   bool
	slow        bool
	downUntilNS int64 // UnixNano; 0 = zero time
}

type backend struct {
	node, region string
	nodeTag      string // precomputed errorpage.NodeTag(node) (or "unknown")
	addr         string // host:port
	weight       int

	// load is shared by the pools that replace each other (inherit).
	load *load

	// Atomic consistent snapshot of health state for lock-free pickGeo. Updated under pool.mu
	// alongside the fields below so active health checks and inherit stay serialized.
	health atomic.Pointer[backendHealth]

	unhealthy bool      // out of the pool: HealthFailures active checks failed in a row (pool.mu)
	downUntil time.Time // passive: a dial failed (pool.mu)
	fails     int       // consecutive failed active checks, at most HealthFailures (pool.mu)
	streak    int       // consecutive failed active checks, drives the retry backoff (pool.mu)
	reason    string    // why the last active check failed: "connect", "timeout", "status" (pool.mu)
	slow      bool      // every failed check of the current streak timed out: the app answers slowly (pool.mu)
	nextCheck time.Time // zero: due now (pool.mu)
	checking  bool      // an active check is in flight (pool.mu)
}

func (b *backend) syncHealthAtomics() {
	if !b.unhealthy && !b.slow && b.downUntil.IsZero() {
		b.health.Store(nil)
		return
	}
	var du int64
	if !b.downUntil.IsZero() {
		du = b.downUntil.UnixNano()
	}
	b.health.Store(&backendHealth{
		unhealthy:   b.unhealthy,
		slow:        b.slow,
		downUntilNS: du,
	})
}

func (b *backend) eligible(nowNS int64, failOpen bool) bool {
	h := b.health.Load()
	if h == nil {
		return !failOpen
	}
	if h.downUntilNS != 0 && nowNS < h.downUntilNS {
		return false
	}
	if failOpen {
		return h.unhealthy && h.slow
	}
	return !h.unhealthy
}

// backendRing is an immutable GCD-reduced smooth weighted round-robin ring over a subset of
// backends (all, one region, or one node). Selection advances rr atomically with 0 mutexes.
type backendRing struct {
	backends     []*backend
	slots        []*backend
	rr           atomic.Uint64
	fallback     atomic.Uint64 // turns taken over from an unavailable slot
	lessBusyNext atomic.Uint64
}

func gcdInt(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	if a <= 0 {
		return 1
	}
	return a
}

func buildBackendRing(bs []*backend) *backendRing {
	if len(bs) == 0 {
		return &backendRing{}
	}
	if len(bs) == 1 {
		return &backendRing{backends: bs, slots: bs}
	}
	g := bs[0].weight
	for _, b := range bs[1:] {
		g = gcdInt(g, b.weight)
	}
	if g <= 0 {
		g = 1
	}
	rw := make([]int, len(bs))
	total := 0
	for i, b := range bs {
		w := b.weight / g
		if w <= 0 {
			w = 1
		}
		rw[i] = w
		total += w
	}
	if total > maxRingSlots {
		scaledTotal := 0
		for i, w := range rw {
			sw := max(1, w*maxRingSlots/total)
			rw[i] = sw
			scaledTotal += sw
		}
		total = scaledTotal
	}
	slots := make([]*backend, 0, total)
	cur := make([]int, len(bs))
	for range total {
		bestIdx := 0
		for i := range bs {
			cur[i] += rw[i]
			if cur[i] > cur[bestIdx] {
				bestIdx = i
			}
		}
		cur[bestIdx] -= total
		slots = append(slots, bs[bestIdx])
	}
	return &backendRing{backends: bs, slots: slots}
}

func isSkippedBackend(b *backend, skip map[*backend]bool, skipped []*backend) bool {
	if len(skip) > 0 && skip[b] {
		return true
	}
	for _, s := range skipped {
		if s == b {
			return true
		}
	}
	return false
}

func (r *backendRing) pick(nowNS int64, skip map[*backend]bool, skipped []*backend, failOpen bool) *backend {
	if r == nil || len(r.slots) == 0 {
		return nil
	}
	if len(r.backends) == 1 {
		b := r.backends[0]
		if !isSkippedBackend(b, skip, skipped) && b.eligible(nowNS, failOpen) {
			return b
		}
		return nil
	}
	nSlots := uint64(len(r.slots))
	// Advance rr ONCE per pick (never in a fallback loop) so contention stays strictly O(1).
	pos := r.rr.Add(1) - 1
	b := r.slots[pos%nSlots]
	if !isSkippedBackend(b, skip, skipped) && b.eligible(nowNS, failOpen) {
		return r.lessBusyFast(nowNS, b, skip, skipped, failOpen)
	}
	// Fallback when the selected slot is unhealthy or skipped: select among surviving eligible
	// backends proportionally by weight in O(len(backends)).
	totalWeight := 0
	for _, cand := range r.backends {
		if !isSkippedBackend(cand, skip, skipped) && cand.eligible(nowNS, failOpen) {
			totalWeight += cand.weight
		}
	}
	if totalWeight == 0 {
		return nil
	}
	// These turns have a counter of their own: pos only takes the values of the unavailable slots
	// here, and reusing it sent some survivors more than their share. Multiplying by 2^64/phi
	// spreads consecutive turns evenly over the weights, so no survivor gets them in a run.
	hi, _ := bits.Mul64((r.fallback.Add(1)-1)*0x9E3779B97F4A7C15, uint64(totalWeight))
	target := int(hi)
	acc := 0
	var picked *backend
	for _, cand := range r.backends {
		if isSkippedBackend(cand, skip, skipped) || !cand.eligible(nowNS, failOpen) {
			continue
		}
		picked = cand
		acc += cand.weight
		if target < acc {
			break
		}
	}
	if picked == nil {
		return nil
	}
	return r.lessBusyFast(nowNS, picked, skip, skipped, failOpen)
}

// lessBusyFast implements commit #35's busy-aware handoff without locks or closures:
// only backends of the same weight in the same ring compete, and a backend with < busyMargin
// active requests always keeps its own turn in O(1).
func (r *backendRing) lessBusyFast(nowNS int64, picked *backend, skip map[*backend]bool, skipped []*backend, failOpen bool) *backend {
	pickedActive := picked.load.active.Load()
	if pickedActive < busyMargin {
		return picked
	}
	best, least := picked, pickedActive-busyMargin
	bestAt := -1
	nBackends := len(r.backends)
	start := int(r.lessBusyNext.Load() % uint64(nBackends))
	for i := range nBackends {
		at := start + i
		if at >= nBackends {
			at -= nBackends
		}
		b := r.backends[at]
		if b == picked || b.weight != picked.weight || isSkippedBackend(b, skip, skipped) || !b.eligible(nowNS, failOpen) {
			continue
		}
		// A clock that went back must not extend the pause.
		if last := b.load.failed.Load(); last != 0 && nowNS >= last && nowNS-last < int64(failedPause) {
			continue
		}
		if n := b.load.active.Load(); n <= least {
			best, least, bestAt = b, n-1, at
		}
	}
	if bestAt >= 0 {
		r.lessBusyNext.Store(uint64(bestAt + 1))
	}
	return best
}

// load is what the edge knows of how busy a backend is.
type load struct {
	// active counts the requests this edge has open on the backend, until the response body
	// ends. Upgraded connections and event streams count only until they are established: they
	// are mostly idle, and a replica that joins without any would get every other request.
	active atomic.Int64
	// failed is when the backend last answered 5xx or dropped a connection (Unix nanoseconds, 0
	// for never). A broken replica fails fastest, so by open requests alone it would look like
	// the best one.
	failed atomic.Int64
}

// pool is one host's backends: lock-free GCD-weighted smooth round robin (canary weights)
// with busy-aware load handoff over the healthy backends. When none is healthy the edge
// returns the platform availability page.
type pool struct {
	health   string
	host     string // Host of the active check; "" sends the backend address
	mu       sync.Mutex
	timeout  time.Duration // active check timeout (pool.mu)
	backends []*backend

	// Immutable precomputed rings built once in newPool for lock-free pickGeo.
	allRing     *backendRing
	regionRings map[string]*backendRing
	nodeRings   map[string]*backendRing

	lastReason string // reason of the latest failure, active or passive (pool.mu)
	// out links the pool to the outage tracker (set by Apply; nil in unit tests). outOpen is
	// true while an outage of the host is open, so the request path only takes the tracker lock
	// then.
	out     atomic.Pointer[outageRef]
	outOpen atomic.Bool
}

// The service's health timeout bounds one active check. Zero is an older panel.
const (
	defaultHealthTimeout = 2 * time.Second
	maxHealthTimeout     = 60 * time.Second
)

func healthTimeout(seconds int32) time.Duration {
	if seconds <= 0 {
		return defaultHealthTimeout
	}
	return min(time.Duration(seconds)*time.Second, maxHealthTimeout)
}

func newPool(bs []*backend, healthPath string) *pool {
	var byRegion map[string][]*backend
	var byNode map[string][]*backend
	for _, b := range bs {
		if b.load == nil {
			b.load = new(load)
		}
		if b.weight <= 0 {
			b.weight = 1
		}
		if b.nodeTag == "" && b.node != "" {
			b.nodeTag = errorpage.NodeTag(b.node)
		}
		b.syncHealthAtomics()
		if b.region != "" {
			if byRegion == nil {
				byRegion = map[string][]*backend{}
			}
			byRegion[b.region] = append(byRegion[b.region], b)
		}
		if b.node != "" {
			if byNode == nil {
				byNode = map[string][]*backend{}
			}
			byNode[b.node] = append(byNode[b.node], b)
		}
	}
	var regionRings map[string]*backendRing
	if len(byRegion) > 0 {
		regionRings = make(map[string]*backendRing, len(byRegion))
		for k, v := range byRegion {
			regionRings[k] = buildBackendRing(v)
		}
	}
	var nodeRings map[string]*backendRing
	if len(byNode) > 0 {
		nodeRings = make(map[string]*backendRing, len(byNode))
		for k, v := range byNode {
			nodeRings[k] = buildBackendRing(v)
		}
	}
	return &pool{
		backends:    bs,
		health:      healthPath,
		allRing:     buildBackendRing(bs),
		regionRings: regionRings,
		nodeRings:   nodeRings,
	}
}

// same reports whether the pool already has exactly these backends, so Apply keeps its
// health state across tables.
func (p *pool) same(bs []*backend, healthPath, host string) bool {
	if p.health != healthPath || p.host != host || len(p.backends) != len(bs) {
		return false
	}
	for i := range bs {
		if p.backends[i].addr != bs[i].addr || p.backends[i].weight != bs[i].weight || p.backends[i].node != bs[i].node || p.backends[i].region != bs[i].region {
			return false
		}
	}
	return true
}

// pick chooses a backend, skipping ones in skip.
func (p *pool) pick(now time.Time, skip map[*backend]bool) *backend {
	return p.pickGeoFast(now.UnixNano(), skip, nil, nil)
}

func (p *pool) pickGeo(now time.Time, skip map[*backend]bool, geo *geoChoice) *backend {
	return p.pickGeoFast(now.UnixNano(), skip, nil, geo)
}

func (p *pool) pickGeoFast(nowNS int64, skip map[*backend]bool, skipped []*backend, geo *geoChoice) *backend {
	if len(p.backends) == 0 {
		return nil
	}
	if b := p.pickPrimaryLockFree(nowNS, skip, skipped, geo, false); b != nil {
		return b
	}
	// failOpen: a backend taken out only because its checks timed out. A slow answer is a busy
	// app (a module install, a heavy page), and the app answering slowly itself is better than
	// the platform's not-ready page. A backend that answered "not ready" (status), refused the
	// connection or failed a real dial stays out: the app said so, or nothing is there.
	return p.pickPrimaryLockFree(nowNS, skip, skipped, geo, true)
}

func (p *pool) pickPrimaryLockFree(nowNS int64, skip map[*backend]bool, skipped []*backend, geo *geoChoice, failOpen bool) *backend {
	if geo != nil {
		for _, region := range geo.regions {
			if r := p.regionRings[region]; r != nil {
				if b := r.pick(nowNS, skip, skipped, failOpen); b != nil {
					return b
				}
			}
		}
		if geo.localNode != "" {
			if r := p.nodeRings[geo.localNode]; r != nil {
				if b := r.pick(nowNS, skip, skipped, failOpen); b != nil {
					return b
				}
			}
		}
		if geo.defaultNode != "" {
			if r := p.nodeRings[geo.defaultNode]; r != nil {
				if b := r.pick(nowNS, skip, skipped, failOpen); b != nil {
					return b
				}
			}
		}
	}
	return p.allRing.pick(nowNS, skip, skipped, failOpen)
}

// busyMargin is how many more open requests than the least busy backend one may have before its
// turn goes to that one. Below it plain round robin spreads better than chasing small numbers.
const busyMargin = 2

// failedPause is how long a backend that failed a request gets only its own turns. A later success
// does not end it: a half-broken replica answers some requests. The 503 of a Worker at its
// WORKER_MAX_CONCURRENCY counts too: with several processes one can refuse while the container has
// few requests open, and it must not attract more. If every backend failed lately, all of them
// keep their own turns, which is plain round robin.
const failedPause = 10 * time.Second

// lessBusy returns the backend that takes picked's turn. Only backends of the same weight are
// compared: the weights split traffic between versions (canary). Versions with equal weights
// cannot be told apart here, so load does shift an even split.
func (p *pool) lessBusy(now time.Time, picked *backend, ok func(*backend) bool) *backend {
	if len(p.backends) == 0 {
		return picked
	}
	best, least := picked, picked.load.active.Load()-busyMargin
	bestAt := -1
	nowNS := now.UnixNano()
	nBackends := len(p.backends)
	start := int(p.allRing.lessBusyNext.Load() % uint64(nBackends))
	for i := range nBackends {
		at := (start + i) % nBackends
		b := p.backends[at]
		if b == picked || b.weight != picked.weight || !ok(b) {
			continue
		}
		// A clock that went back must not extend the pause.
		if last := b.load.failed.Load(); last != 0 && nowNS >= last && nowNS-last < int64(failedPause) {
			continue
		}
		if n := b.load.active.Load(); n <= least {
			best, least, bestAt = b, n-1, at
		}
	}
	if bestAt >= 0 {
		p.allRing.lessBusyNext.Store(uint64(bestAt + 1))
	}
	return best
}

func (p *pool) markDown(b *backend, until time.Time) {
	p.mu.Lock()
	b.downUntil, p.lastReason = until, "connect"
	b.syncHealthAtomics()
	p.mu.Unlock()
}

func (p *pool) setHealthy(b *backend, ok bool) {
	p.mu.Lock()
	b.unhealthy, b.fails = !ok, 0
	b.syncHealthAtomics()
	p.mu.Unlock()
}

func (p *pool) setTimeout(d time.Duration) {
	p.mu.Lock()
	p.timeout = d
	p.mu.Unlock()
}

// inherit keeps what is known about the backends old already had. A deployment replaces the
// pool, and a backend that was failing must not take traffic again just because another one
// joined. New backends start in the pool (the deployment checked them) and are checked first.
func (p *pool) inherit(old *pool) {
	sameCheck := p.health == old.health && p.host == old.host
	old.mu.Lock()
	defer old.mu.Unlock()
	for _, b := range p.backends {
		for _, o := range old.backends {
			if o.addr != b.addr {
				continue
			}
			b.load = o.load // its requests stay open across the change
			if sameCheck {
				b.unhealthy, b.fails, b.downUntil = o.unhealthy, o.fails, o.downUntil
				b.streak, b.reason, b.slow = o.streak, o.reason, o.slow
				b.syncHealthAtomics()
			}
			break
		}
	}
}

// claim reserves b for one active check when it is due and none is in flight.
func (p *pool) claim(b *backend, now time.Time) (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b.checking || now.Before(b.nextCheck) {
		return 0, false
	}
	b.checking = true
	d := p.timeout
	if d <= 0 {
		d = defaultHealthTimeout
	}
	return d, true
}

func (p *pool) release(b *backend) {
	p.mu.Lock()
	b.checking = false
	p.mu.Unlock()
}

// record applies one active check under a single lock. One failed check (a slow answer, a
// restart, a planned writer handoff) does not take a backend out: it is checked again after
// retry, and leaves after failures consecutive failures. It returns on the first success. When
// every backend is out the edge still answers 503: an instance that reports not ready may not
// be allowed to serve (it lost its writer role), so the edge never sends traffic to one anyway.
func (p *pool) record(b *backend, ok bool, reason string, failures int, now time.Time, interval, retry time.Duration) (was, is bool, fails int) {
	was, is, fails = p.recordLocked(b, ok, reason, failures, now, interval, retry)
	// After the pool lock is released: the tracker takes its own lock first, then the pool's.
	if ok {
		p.reached(now)
	} else if !is {
		p.out.Load().down(p, now, false)
	}
	return was, is, fails
}

func (p *pool) recordLocked(b *backend, ok bool, reason string, failures int, now time.Time, interval, retry time.Duration) (was, is bool, fails int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	was = !b.unhealthy
	b.checking = false
	if ok {
		b.unhealthy, b.fails, b.streak, b.reason, b.slow, b.nextCheck = false, 0, 0, "", false, now.Add(interval)
	} else {
		b.reason, p.lastReason = reason, reason
		// Fail open needs the whole streak to be timeouts: one "not ready" answer (or a refused or
		// unreachable dial) that took the backend out must not be forgotten by a later slow check.
		if reason != "timeout" {
			b.slow = false
		} else if b.streak == 0 {
			b.slow = true
		}
		if b.fails < failures {
			b.fails++
		}
		b.streak = min(b.streak+1, 30)
		b.unhealthy, b.nextCheck = b.fails >= failures, now.Add(retryBackoff(retry, interval, b.streak))
	}
	b.syncHealthAtomics()
	return was, !b.unhealthy, b.fails
}

// retryBackoff is the wait before the next check of a backend that has failed streak checks in
// a row: retry, then twice that, and so on, never longer than the normal interval. A backend
// that stays down is not probed every second (it fills the app's access log and, behind a
// busy app, adds load), and one that is only slow is still confirmed within a few seconds.
func retryBackoff(retry, interval time.Duration, streak int) time.Duration {
	d := retry
	for i := 1; i < streak && d < interval; i++ {
		d *= 2
	}
	return min(d, max(interval, retry))
}

type poolKey struct{}

// poolTransport sends a request to a backend of the request's pool. A connection refused
// before anything was sent moves on to the next backend.
type poolTransport struct {
	srv  *Server // when non-nil, reads srv.tr and srv.cfg.Now dynamically
	base http.RoundTripper
	now  func() time.Time
}

func (t *poolTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	nowFn := t.now
	if t.srv != nil {
		base = t.srv.tr
		nowFn = t.srv.cfg.Now
	}
	var p *pool
	var timing *upstreamTiming
	var geo *geoChoice
	if st := reqStateOf(req); st != nil && st.pool != nil {
		p = st.pool
		timing = &st.timing
		geo = st.geo
	} else {
		p, _ = req.Context().Value(poolKey{}).(*pool)
		timing, _ = req.Context().Value(upstreamTimingKey{}).(*upstreamTiming)
		geo, _ = req.Context().Value(geoChoiceKey{}).(*geoChoice)
	}
	if p == nil || len(p.backends) == 0 {
		return nil, errNoBackend
	}
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	start := nowFn()
	var triedBuf [3]*backend
	var tried []*backend
	var lastErr error
	maxAttempts := 3
	if len(p.backends) == 1 {
		maxAttempts = 1
	}
	for attempt := range maxAttempts {
		now := start
		if attempt > 0 {
			now = nowFn()
		}
		b := p.pickGeoFast(now.UnixNano(), nil, tried, geo)
		if b == nil {
			break
		}
		out := req
		if attempt > 0 {
			out = req.Clone(req.Context())
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				out.Body = body
			}
		}
		out.URL.Scheme = "http"
		out.URL.Host = b.addr
		b.load.active.Add(1)
		resp, err := base.RoundTrip(out)
		if err == nil {
			if resp.Request == nil {
				resp.Request = out
			}
			doneAt := nowFn()
			if resp.StatusCode >= 500 {
				b.load.failed.Store(doneAt.UnixNano())
			}
			if isStream(resp) {
				b.load.active.Add(-1)
			} else {
				resp.Body = &countedBody{ReadCloser: resp.Body, active: &b.load.active}
			}
			timing.recordTag(b.nodeTag, doneAt.Sub(start))
			p.reached(doneAt)
			return resp, nil
		}
		b.load.active.Add(-1)
		lastErr = err
		if !isDialError(err) {
			// The backend accepted the connection and dropped it. Not its fault: a client that
			// left, and a keep-alive connection that ended as it was reused.
			if req.Context().Err() == nil && !isServerClosedIdleError(err) {
				b.load.failed.Store(nowFn().UnixNano())
			}
			// Not evidence either way for an outage: on a lossy link a connection is made
			// now and then and the request still dies on it.
			return nil, err
		}
		p.markDown(b, nowFn().Add(passiveDown))
		if !replayable || attempt+1 >= maxAttempts {
			break
		}
		tried = append(triedBuf[:len(tried)], b)
	}
	if lastErr == nil {
		lastErr = errNoBackend
	}
	return nil, lastErr
}

// countedBody ends the backend's open request when the body is closed, which ReverseProxy always
// does.
type countedBody struct {
	io.ReadCloser
	active *atomic.Int64
	once   sync.Once
}

func (c *countedBody) Close() error {
	c.once.Do(func() { c.active.Add(-1) })
	return c.ReadCloser.Close()
}

// reached ends an open outage: a backend answered a proxied request.
func (p *pool) reached(now time.Time) {
	if p.outOpen.Load() {
		p.out.Load().up(now)
	}
}

var errNoBackend = errors.New("no backend")

func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// healthLoop checks every backend of hosts with a health path: every HealthInterval while it
// answers, every HealthRetry after a failed check until it answers again. Checks never wait
// for each other, so a backend that uses its whole timeout delays no other check.
func (s *Server) healthLoop(ctx context.Context) {
	t := time.NewTicker(s.cfg.HealthRetry)
	defer t.Stop()
	client := &http.Client{Transport: s.tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	sem := make(chan struct{}, s.cfg.HealthConcurrency)
	type hostPool struct {
		host string
		p    *pool
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		pools := make([]hostPool, 0, len(s.pools))
		for host, p := range s.pools {
			if p.health != "" {
				pools = append(pools, hostPool{host, p})
			}
		}
		s.mu.Unlock()
		now := time.Now()
	sweep:
		for _, hp := range pools {
			for _, b := range hp.p.backends {
				timeout, ok := hp.p.claim(b, now)
				if !ok {
					continue
				}
				select {
				case sem <- struct{}{}:
				default:
					// Every slot is busy: the rest stay due and go first on a later tick
					// (map order is random, so no host is starved).
					hp.p.release(b)
					break sweep
				}
				go func(host string, p *pool, b *backend) {
					defer func() { <-sem }()
					res := checkHost(ctx, client, b.addr, p.health, p.host, timeout)
					if ctx.Err() != nil {
						p.release(b)
						return
					}
					was, is, fails := p.record(b, res.ok, res.reason, s.cfg.HealthFailures, time.Now(), s.cfg.HealthInterval, s.cfg.HealthRetry)
					s.logCheck(host, b, res, timeout, was, is, fails)
				}(hp.host, hp.p, b)
			}
		}
	}
}

// logCheck records why a backend failed a check while that still explains a change: each
// failure up to the one that takes it out, and its return. A backend that stays out is quiet.
func (s *Server) logCheck(host string, b *backend, res checkResult, timeout time.Duration, was, is bool, fails int) {
	switch {
	case res.ok && !was:
		s.log.Info("edge: backend healthy again", "host", host, "backend", b.addr, "node", b.node)
	case res.ok || !was:
	case !is:
		s.log.Warn("edge: backend unhealthy, out of the pool", "host", host, "backend", b.addr, "node", b.node,
			"reason", res.reason, "status", res.status, "failures", fails, "timeout", timeout.String(), "took", res.took.Round(time.Millisecond).String())
	default:
		s.log.Info("edge: health check failed", "host", host, "backend", b.addr, "node", b.node,
			"reason", res.reason, "status", res.status, "failures", fails, "of", s.cfg.HealthFailures, "timeout", timeout.String(), "took", res.took.Round(time.Millisecond).String())
	}
}

// checkResult says why a check failed: "connect" (no connection or it broke), "timeout"
// (no answer within the service's health timeout) or "status" (the app answered not healthy).
// The reason never carries the error text or the response body.
type checkResult struct {
	ok     bool
	reason string
	status int
	took   time.Duration
}

func check(ctx context.Context, c *http.Client, addr, path string, timeout time.Duration) checkResult {
	return checkHost(ctx, c, addr, path, "", timeout)
}

// isHostMismatchStatus reports HTTP statuses that can mean the backend rejected an unexpected
// virtual-host Host header (never 5xx readiness/server failures).
func isHostMismatchStatus(code int) bool {
	return code == http.StatusBadRequest || code == http.StatusNotFound || code == http.StatusMisdirectedRequest
}

// checkHost is check with a Host: tried first, for apps that refuse any other name. Only when
// the app answers with a host-mismatch status (400/404/421) is the backend address tried as
// Host, like the agent's probe, so an app that was healthy without the name stays healthy
// without masking a 5xx readiness failure. If the fallback also fails (including a timeout),
// the first attempt's result is returned so fail-open never mistakes a status failure for a
// timeout. One timeout covers both attempts.
func checkHost(ctx context.Context, c *http.Client, addr, path, host string, timeout time.Duration) (res checkResult) {
	start := time.Now()
	defer func() { res.took = time.Since(start) }()
	if path == "" || path[0] != '/' {
		path = "/" + path
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if host != "" {
		r := checkOnce(ctx, c, addr, path, host)
		if r.ok || r.reason != "status" || !isHostMismatchStatus(r.status) {
			return r
		}
		if fb := checkOnce(ctx, c, addr, path, ""); fb.ok {
			return fb
		}
		return r
	}
	return checkOnce(ctx, c, addr, path, "")
}

func checkOnce(ctx context.Context, c *http.Client, addr, path, host string) checkResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return checkResult{reason: "connect"}
	}
	req.Header.Set("User-Agent", core.HealthUserAgent)
	if host != "" {
		req.Host = host
	}
	// Whether the check ever had a connection. The check's own deadline (the service's health
	// timeout, 2 s by default) is shorter than the dialer's, so a connect that gets no answer
	// ends as the context's deadline, not as a dial error, and looked like a slow app.
	var connected atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}))
	resp, err := c.Do(req)
	if err != nil {
		var ne net.Error
		// A connect that gets no answer is a node that is down, not a busy app.
		if isDialError(err) || !connected.Load() {
			return checkResult{reason: "connect"}
		}
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			return checkResult{reason: "timeout"}
		}
		return checkResult{reason: "connect"}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return checkResult{ok: true, status: resp.StatusCode}
	}
	return checkResult{reason: "status", status: resp.StatusCode}
}
