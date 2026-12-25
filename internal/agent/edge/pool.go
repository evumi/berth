package edge

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
)

// passiveDown is how long a backend that refused a connection is skipped.
const passiveDown = 10 * time.Second

type backend struct {
	node, region string
	addr         string // host:port
	weight       int

	// load is shared by the pools that replace each other (inherit).
	load *load

	cur       int       // smooth weighted round robin state (pool.mu)
	downUntil time.Time // passive: a dial failed (pool.mu)
	unhealthy bool      // out of the pool: HealthFailures active checks failed in a row (pool.mu)
	fails     int       // consecutive failed active checks, at most HealthFailures (pool.mu)
	streak    int       // consecutive failed active checks, drives the retry backoff (pool.mu)
	reason    string    // why the last active check failed: "connect", "timeout", "status" (pool.mu)
	slow      bool      // every failed check of the current streak timed out: the app answers slowly (pool.mu)
	nextCheck time.Time // zero: due now (pool.mu)
	checking  bool      // an active check is in flight (pool.mu)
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

// pool is one host's backends: smooth weighted round robin (canary weights) over the healthy
// ones. When none is healthy the edge returns the platform availability page.
type pool struct {
	health   string
	host     string // Host of the active check; "" sends the backend address
	mu       sync.Mutex
	timeout  time.Duration // active check timeout (pool.mu)
	backends []*backend
	next     int // where lessBusy starts looking, so equally idle backends take turns (pool.mu)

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
	for _, b := range bs {
		if b.load == nil {
			b.load = new(load)
		}
	}
	return &pool{backends: bs, health: healthPath}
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
	return p.pickGeo(now, skip, nil)
}

func (p *pool) pickGeo(now time.Time, skip map[*backend]bool, geo *geoChoice) *backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	choose := func(ok func(*backend) bool) *backend {
		var best *backend
		total := 0
		for _, b := range p.backends {
			if skip[b] || !ok(b) {
				continue
			}
			b.cur += b.weight
			total += b.weight
			if best == nil || b.cur > best.cur {
				best = b
			}
		}
		if best == nil {
			return nil
		}
		// The turn is spent even when a less busy backend takes the request: a backend that was
		// slow for a while must not get all the turns it missed at once.
		best.cur -= total
		return p.lessBusy(now, best, func(b *backend) bool { return !skip[b] && ok(b) })
	}
	healthy := func(b *backend) bool { return !b.unhealthy && !now.Before(b.downUntil) }
	// failOpen: a backend taken out only because its checks timed out. A slow answer is a busy
	// app (a module install, a heavy page), and the app answering slowly itself is better than
	// the platform's not-ready page. A backend that answered "not ready" (status), refused the
	// connection or failed a real dial stays out: the app said so, or nothing is there.
	failOpen := func(b *backend) bool { return b.unhealthy && b.slow && !now.Before(b.downUntil) }
	if b := p.pickPrimaryLocked(choose, healthy, geo); b != nil {
		return b
	}
	return p.pickPrimaryLocked(choose, failOpen, geo)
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
// The caller holds p.mu.
func (p *pool) lessBusy(now time.Time, picked *backend, ok func(*backend) bool) *backend {
	best, least := picked, picked.load.active.Load()-busyMargin
	nowNS, start := now.UnixNano(), p.next
	for i := range p.backends {
		at := (start + i) % len(p.backends)
		b := p.backends[at]
		if b == picked || b.weight != picked.weight || !ok(b) {
			continue
		}
		// A clock that went back must not extend the pause.
		if last := b.load.failed.Load(); last != 0 && nowNS >= last && nowNS-last < int64(failedPause) {
			continue
		}
		if n := b.load.active.Load(); n <= least {
			best, least, p.next = b, n-1, at+1
		}
	}
	return best
}

// pickPrimaryLocked is the pick among backends that pass ok, in geo order.
func (p *pool) pickPrimaryLocked(choose func(func(*backend) bool) *backend, healthy func(*backend) bool, geo *geoChoice) *backend {
	if geo != nil {
		for _, region := range geo.regions {
			if b := choose(func(b *backend) bool { return b.region == region && healthy(b) }); b != nil {
				return b
			}
		}
		if geo.localNode != "" {
			if b := choose(func(b *backend) bool { return b.node == geo.localNode && healthy(b) }); b != nil {
				return b
			}
		}
		if geo.defaultNode != "" {
			if b := choose(func(b *backend) bool { return b.node == geo.defaultNode && healthy(b) }); b != nil {
				return b
			}
		}
		return choose(healthy)
	}
	if b := choose(healthy); b != nil {
		return b
	}
	return nil
}

func (p *pool) markDown(b *backend, until time.Time) {
	p.mu.Lock()
	b.downUntil, p.lastReason = until, "connect"
	p.mu.Unlock()
}

func (p *pool) setHealthy(b *backend, ok bool) {
	p.mu.Lock()
	b.unhealthy, b.fails = !ok, 0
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
	base http.RoundTripper
	now  func() time.Time
}

func (t *poolTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p, _ := req.Context().Value(poolKey{}).(*pool)
	if p == nil || len(p.backends) == 0 {
		return nil, errNoBackend
	}
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	timing, _ := req.Context().Value(upstreamTimingKey{}).(*upstreamTiming)
	geo, _ := req.Context().Value(geoChoiceKey{}).(*geoChoice)
	start := t.now()
	var tried map[*backend]bool
	var lastErr error
	maxAttempts := 3
	if len(p.backends) == 1 {
		maxAttempts = 1
	}
	for attempt := range maxAttempts {
		now := start
		if attempt > 0 {
			now = t.now()
		}
		b := p.pickGeo(now, tried, geo)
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
		resp, err := t.base.RoundTrip(out)
		if err == nil {
			if resp.StatusCode >= 500 {
				b.load.failed.Store(t.now().UnixNano())
			}
			if isStream(resp) {
				b.load.active.Add(-1)
			} else {
				resp.Body = &countedBody{ReadCloser: resp.Body, active: &b.load.active}
			}
			timing.record(b.node, t.now().Sub(start))
			p.reached(t.now())
			return resp, nil
		}
		b.load.active.Add(-1)
		lastErr = err
		if !isDialError(err) {
			// The backend accepted the connection and dropped it. Not its fault: a client that
			// left, and a keep-alive connection that ended as it was reused.
			if req.Context().Err() == nil && !isServerClosedIdleError(err) {
				b.load.failed.Store(t.now().UnixNano())
			}
			// Not evidence either way for an outage: on a lossy link a connection is made
			// now and then and the request still dies on it.
			return nil, err
		}
		p.markDown(b, t.now().Add(passiveDown))
		if !replayable || attempt+1 >= maxAttempts {
			break
		}
		if tried == nil {
			tried = make(map[*backend]bool, maxAttempts)
		}
		tried[b] = true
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
