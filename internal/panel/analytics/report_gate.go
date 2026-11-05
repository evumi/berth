package analytics

import (
	"slices"
	"sync"
	"time"
)

const (
	reportOrgConcurrency = 16
	reportUserPerMinute  = 240
	reportWindow         = time.Minute
)

// reportGate bounds Report calls: at most reportOrgConcurrency in flight per organization and
// reportUserPerMinute per user in any window. A call over either bound fails at once instead of
// queueing, so one busy organization cannot hold request goroutines.
type reportGate struct {
	mu       sync.Mutex
	now      func() time.Time
	inflight map[string]int
	hits     map[string][]time.Time
}

func newReportGate(now func() time.Time) *reportGate {
	return &reportGate{now: now, inflight: map[string]int{}, hits: map[string][]time.Time{}}
}

// admit reserves a slot for one report call. The returned func releases the organization slot.
func (g *reportGate) admit(orgID, userID string) (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	recent := slices.DeleteFunc(g.hits[userID], func(t time.Time) bool {
		return !now.Before(t.Add(reportWindow))
	})
	if len(recent) == 0 {
		delete(g.hits, userID)
	} else {
		g.hits[userID] = recent
	}
	if len(recent) >= reportUserPerMinute || g.inflight[orgID] >= reportOrgConcurrency {
		return nil, ErrRateLimited
	}
	g.hits[userID] = append(g.hits[userID], now)
	g.inflight[orgID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.inflight[orgID]--; g.inflight[orgID] == 0 {
				delete(g.inflight, orgID)
			}
		})
	}, nil
}
