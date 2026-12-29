package edge

import (
	"fmt"
	"math"
	"testing"
	"time"
)

// With replicas down, the rest share the traffic by weight, whichever ones are down.
func TestPoolSpreadsEvenlyWithReplicasDown(t *testing.T) {
	for _, tc := range []struct {
		weights []int
		down    []int
	}{
		{[]int{1, 1, 1}, []int{0}},
		{[]int{1, 1, 1, 1}, []int{0, 1}},
		{[]int{1, 1, 1, 1}, []int{0, 2}},
		{[]int{100, 100, 100, 100}, []int{0, 2}},
		{[]int{1, 1, 1, 1, 1, 1}, []int{0, 3}},
		{[]int{1, 1, 1, 1, 1, 1}, []int{0, 2, 4}},
		{[]int{1, 1, 1, 1, 1, 1, 1, 1}, []int{0, 2, 4, 6}},
		{[]int{90, 90, 10}, []int{0}},
		{[]int{95, 95, 95, 5}, []int{0}},
		{[]int{3, 2, 1}, []int{1}},
	} {
		t.Run(fmt.Sprint(tc.weights, "down", tc.down), func(t *testing.T) {
			var bs []*backend
			for i, w := range tc.weights {
				bs = append(bs, &backend{addr: fmt.Sprintf("192.0.2.%d:80", i+1), weight: w})
			}
			p := newPool(bs, "/health")
			for _, i := range tc.down {
				p.setHealthy(bs[i], false)
			}
			total := 0
			for _, b := range bs {
				if !b.unhealthy {
					total += b.weight
				}
			}
			const picks = 12000
			got := map[*backend]int{}
			run, longest, last := 0, 0, (*backend)(nil)
			for range picks {
				b := p.pick(time.Unix(1e9, 0), nil)
				got[b]++
				if b != last {
					run, last = 0, b
				}
				run++
				if b.weight*2 <= total {
					longest = max(longest, run)
				}
			}
			for _, b := range bs {
				want := 0.0
				if !b.unhealthy {
					want = picks * float64(b.weight) / float64(total)
				}
				if math.Abs(float64(got[b])-want) > want*0.05 {
					t.Errorf("%s (weight %d) got %d of %d picks, want about %.0f", b.addr, b.weight, got[b], picks, want)
				}
			}
			if longest > 5 {
				t.Errorf("one replica got %d requests in a row", longest)
			}
		})
	}
}
