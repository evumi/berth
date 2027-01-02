package edge

import (
	"math/bits"
	"sync/atomic"
	"time"
)

// wafCost is how long inspections have been taking on this node, by body size. Under load it
// tells which waiting requests can still be inspected in the time they have left.
type wafCost struct {
	took [12]atomic.Int64 // nanoseconds, a moving average; by size: none, up to 1 KiB, 2 KiB, 4 KiB, ...
}

func (c *wafCost) of(body int) *atomic.Int64 {
	if body == 0 {
		return &c.took[0]
	}
	return &c.took[min(1+bits.Len(uint((body-1)>>10)), len(c.took)-1)]
}

// add notes an inspection. Lost updates of concurrent requests do not matter.
func (c *wafCost) add(body int, took time.Duration) {
	a := c.of(body)
	old := a.Load()
	if old == 0 {
		old = int64(took)
	}
	a.Store(old + (int64(took)-old)/8)
}

// wafCostWait is the wait below which a request is always inspected: the engine has room, so
// trying costs nobody anything, and the average learns from it.
const wafCostWait = 5 * time.Millisecond

// fits reports whether a request that has waited can be inspected in the rest of its budget, with a
// quarter to spare: one that just misses costs as much as one that succeeds. It cannot keep
// requests out for good: once those waiting are refused, the next one to arrive does not wait.
func (c *wafCost) fits(body int, waited, budget time.Duration) bool {
	took := time.Duration(c.of(body).Load())
	return waited < wafCostWait || budget-waited >= took+took/4
}
