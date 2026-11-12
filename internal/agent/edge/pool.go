package edge

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// passiveDown is how long a backend that refused a connection is skipped.
const passiveDown = 10 * time.Second

type backend struct {
	node, region string
	addr         string // host:port
	weight       int

	cur       int       // smooth weighted round robin state (pool.mu)
	downUntil time.Time // passive: a dial failed (pool.mu)
	unhealthy bool      // out of the pool: HealthFailures active checks failed in a row (pool.mu)
	fails     int       // consecutive failed active checks (pool.mu)
	nextCheck time.Time // zero: due now (pool.mu)
	checking  bool      // an active check is in flight (pool.mu)
}

// pool is one host's backends: smooth weighted round robin (canary weights) over the healthy
// ones. When none is healthy the edge returns the platform availability page.
type pool struct {
	health   string
	mu       sync.Mutex
	timeout  time.Duration // active check timeout (pool.mu)
	backends []*backend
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

func newPool(bs []*backend, healthPath string) *pool { return &pool{backends: bs, health: healthPath} }

// same reports whether the pool already has exactly these backends, so Apply keeps its
// health state across tables.
func (p *pool) same(bs []*backend, healthPath string) bool {
	if p.health != healthPath || len(p.backends) != len(bs) {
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
		if best != nil {
			best.cur -= total
		}
		return best
	}
	healthy := func(b *backend) bool { return !b.unhealthy && !now.Before(b.downUntil) }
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
	b.downUntil = until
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
	if p.health != old.health {
		return
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	for _, b := range p.backends {
		for _, o := range old.backends {
			if o.addr == b.addr {
				b.unhealthy, b.fails, b.downUntil = o.unhealthy, o.fails, o.downUntil
				break
			}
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

// record applies one active check. One failed check (a slow answer, a restart, a planned
// writer handoff) does not take a backend out: it is checked again after retry, and leaves
// after failures consecutive failures. It returns on the first success. When every backend
// is out the edge still answers 503: an instance that reports not ready may not be allowed
// to serve (it lost its writer role), so the edge never sends traffic to one anyway.
func (p *pool) record(b *backend, ok bool, failures int, now time.Time, interval, retry time.Duration) (was, is bool, fails int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	was = !b.unhealthy
	b.checking = false
	if ok {
		b.unhealthy, b.fails, b.nextCheck = false, 0, now.Add(interval)
	} else {
		if b.fails < failures {
			b.fails++
		}
		b.unhealthy, b.nextCheck = b.fails >= failures, now.Add(retry)
	}
	return was, !b.unhealthy, b.fails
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
	start := t.now()
	tried := map[*backend]bool{}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		geo, _ := req.Context().Value(geoChoiceKey{}).(*geoChoice)
		b := p.pickGeo(t.now(), tried, geo)
		if b == nil {
			break
		}
		tried[b] = true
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
		resp, err := t.base.RoundTrip(out)
		if err == nil {
			timing.record(b.node, t.now().Sub(start))
			return resp, nil
		}
		lastErr = err
		if !isDialError(err) {
			return nil, err
		}
		p.markDown(b, t.now().Add(passiveDown))
		if !replayable {
			break
		}
	}
	if lastErr == nil {
		lastErr = errNoBackend
	}
	return nil, lastErr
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
					res := check(ctx, client, b.addr, p.health, timeout)
					if ctx.Err() != nil {
						p.release(b)
						return
					}
					was, is, fails := p.record(b, res.ok, s.cfg.HealthFailures, time.Now(), s.cfg.HealthInterval, s.cfg.HealthRetry)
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

func check(ctx context.Context, c *http.Client, addr, path string, timeout time.Duration) (res checkResult) {
	start := time.Now()
	defer func() { res.took = time.Since(start) }()
	if path == "" || path[0] != '/' {
		path = "/" + path
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return checkResult{reason: "connect"}
	}
	resp, err := c.Do(req)
	if err != nil {
		var ne net.Error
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
