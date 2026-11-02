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
	unhealthy bool      // active check failed (pool.mu)
}

// pool is one host's backends: smooth weighted round robin (canary weights) over the healthy
// ones, all of them when none is healthy (a check can be wrong; a 502 is no better).
type pool struct {
	health   string
	mu       sync.Mutex
	backends []*backend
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
	return choose(func(*backend) bool { return true })
}

func (p *pool) markDown(b *backend, until time.Time) {
	p.mu.Lock()
	b.downUntil = until
	p.mu.Unlock()
}

func (p *pool) setHealthy(b *backend, ok bool) {
	p.mu.Lock()
	b.unhealthy = !ok
	p.mu.Unlock()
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

// healthLoop checks every backend of hosts with a health path.
func (s *Server) healthLoop(ctx context.Context) {
	t := time.NewTicker(s.cfg.HealthInterval)
	defer t.Stop()
	client := &http.Client{Transport: s.tr, Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		pools := make([]*pool, 0, len(s.pools))
		for _, p := range s.pools {
			if p.health != "" {
				pools = append(pools, p)
			}
		}
		s.mu.Unlock()
		// Concurrently, bounded: one slow backend (2 s timeout) must not delay every other check.
		sem := make(chan struct{}, s.cfg.HealthConcurrency)
		var wg sync.WaitGroup
		for _, p := range pools {
			for _, b := range p.backends {
				sem <- struct{}{}
				wg.Add(1)
				go func(p *pool, b *backend) {
					defer func() { <-sem; wg.Done() }()
					p.setHealthy(b, check(ctx, client, b.addr, p.health))
				}(p, b)
			}
		}
		wg.Wait()
	}
}

func check(ctx context.Context, c *http.Client, addr, path string) bool {
	if path == "" || path[0] != '/' {
		path = "/" + path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return false
	}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}
