package edge

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func TestWAFCost(t *testing.T) {
	const ms = time.Millisecond
	var c wafCost
	if !c.fits("a", 3000, 100*ms, 110*ms) {
		t.Fatal("refused with nothing known")
	}
	for range 50 {
		c.add("a", 3000, 40*ms)
	}
	if !c.fits("a", 3000, 50*ms, 110*ms) || !c.fits("a", 3000, 0, 20*ms) || !c.fits("a", 300, 100*ms, 110*ms) || !c.fits("b", 3000, 100*ms, 110*ms) {
		t.Fatal("refused what fits, what did not wait, another size or another organization")
	}
	if c.fits("a", 3000, 65*ms, 110*ms) {
		t.Fatal("started what cannot finish")
	}
	c.add("a", 5<<20, ms) // larger than any limit
}

// An engine with one CPU and more work than it can do: it must go on finishing inspections. It
// used to start requests whose time was nearly over, so all of its CPU went into lost ones.
func TestOverloadedEngineKeepsFinishing(t *testing.T) {
	const run = 40 * time.Millisecond // the budget of the 3 KB below is 110 ms
	cpu := make(chan struct{}, 1)
	var wasted atomic.Int64
	f := &scriptedWAF{inspect: func(ctx context.Context) (wafwire.Verdict, error) {
		cpu <- struct{}{}
		defer func() { <-cpu }()
		time.Sleep(run) // Coraza does not stop when its caller is gone
		if ctx.Err() != nil {
			wasted.Add(1)
			return wafwire.Verdict{}, ctx.Err()
		}
		return wafwire.Verdict{Action: "allow"}, nil
	}}
	srv, host, _ := wafHost(t, f, "closed")
	body := strings.Repeat("x", 3000)
	end := time.Now().Add(3 * time.Second)
	var n atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { // no two requests alike: the edge would remember the verdict
			for time.Now().Before(end) {
				if !srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("POST", "http://example.com/?n="+strconv.FormatInt(n.Add(1), 10), strings.NewReader(body)), host, "r") {
					time.Sleep(5 * time.Millisecond)
				}
			}
		})
	}
	wg.Wait()
	done := srv.WAFHealth()[0].Outcomes[core.WAFOutcomeOK]
	t.Logf("%d finished, %d wasted", done, wasted.Load())
	if done < 45 || wasted.Load() > int64(done)/4 { // 75 is all there is
		t.Fatalf("%d finished, %d wasted", done, wasted.Load())
	}
}
