package agent

import (
	"context"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// resultCache makes commands idempotent by request_id: a repeated id gets the first execution's
// result (waiting for it if it is still running) for ttl after it finished.
type resultCache struct {
	ttl time.Duration
	now func() time.Time

	mu sync.Mutex
	m  map[string]*cacheEntry
}

type cacheEntry struct {
	done     chan struct{}
	res      *agentpb.CommandResult
	finished time.Time
}

func newResultCache(ttl time.Duration) *resultCache {
	return &resultCache{ttl: ttl, now: time.Now, m: map[string]*cacheEntry{}}
}

// begin returns the entry for id and whether the caller owns (must execute) it.
func (c *resultCache) begin(id string) (*cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[id]; ok {
		select {
		case <-e.done:
			if c.now().Sub(e.finished) < c.ttl {
				return e, false
			}
		default:
			return e, false
		}
	}
	e := &cacheEntry{done: make(chan struct{})}
	c.m[id] = e
	return e, true
}

// finish stores the result; keep=false drops the entry so a retry executes again (used when the
// command was cut short by a disconnect or shutdown rather than finishing).
func (c *resultCache) finish(id string, e *cacheEntry, res *agentpb.CommandResult, keep bool) {
	c.mu.Lock()
	e.res = res
	e.finished = c.now()
	if !keep && c.m[id] == e {
		delete(c.m, id)
	}
	c.mu.Unlock()
	close(e.done)
}

func (e *cacheEntry) wait(ctx context.Context) (*agentpb.CommandResult, bool) {
	select {
	case <-e.done:
		return e.res, true
	case <-ctx.Done():
		return nil, false
	}
}

func (c *resultCache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for id, e := range c.m {
		select {
		case <-e.done:
			if now.Sub(e.finished) >= c.ttl {
				delete(c.m, id)
			}
		default:
		}
	}
}

func (c *resultCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}
