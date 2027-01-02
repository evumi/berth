package edge

import (
	"hash/maphash"
	"math/bits"
	"sync/atomic"
	"time"
)

// wafCost is how long inspections have been taking on this node, by the size of all that is
// inspected (headers and address as well: a 16 KB query costs 80 times a plain GET). Under load
// it tells which waiting requests can still be inspected in the time they have left. Organizations
// do not share an average (but for the few whose hashes meet): the heavy requests of one must not
// make those of another look too slow to inspect.
type wafCost struct {
	took [64][12]atomic.Int64 // nanoseconds, a moving average; by size: up to 1 KiB, 2 KiB, 4 KiB, ...
}

var wafCostSeed = maphash.MakeSeed()

func (c *wafCost) of(org string, size int) *atomic.Int64 {
	o := &c.took[maphash.String(wafCostSeed, org)%uint64(len(c.took))]
	return &o[min(bits.Len(uint(max(size-1, 0)>>10)), len(o)-1)]
}

// add notes an inspection. Lost updates of concurrent requests do not matter.
func (c *wafCost) add(org string, size int, took time.Duration) {
	a := c.of(org, size)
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
func (c *wafCost) fits(org string, size int, waited, budget time.Duration) bool {
	took := time.Duration(c.of(org, size).Load())
	return waited < wafCostWait || budget-waited >= took+took/4
}
