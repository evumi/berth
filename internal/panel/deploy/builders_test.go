package deploy

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// leastBusy places like the scheduler does between equal nodes.
type leastBusy struct {
	Placer
	ids []string
	err error
}

func (p leastBusy) BuildNode(_ context.Context, opts scheduler.BuildOpts) (core.Node, error) {
	if p.err != nil {
		return core.Node{}, p.err
	}
	best := p.ids[0]
	for _, id := range p.ids {
		if opts.InFlight[id] < opts.InFlight[best] {
			best = id
		}
	}
	return core.Node{ID: best}, nil
}

func TestBuildsStartedTogetherSpreadOverNodes(t *testing.T) {
	var b builds
	p := leastBusy{ids: []string{"n1", "n2", "n3"}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	got := map[string]int{}
	var done []func()
	for range 6 {
		wg.Go(func() {
			n, release, err := b.pick(context.Background(), p, scheduler.BuildOpts{})
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			got[n.ID]++
			done = append(done, release)
		})
	}
	wg.Wait()
	if got["n1"] != 2 || got["n2"] != 2 || got["n3"] != 2 {
		t.Fatalf("six builds over three idle nodes: %v", got)
	}
	pinned := b.add("n1")
	if b.node["n1"] != 3 {
		t.Fatalf("a pinned build is not counted: %v", b.node)
	}
	pinned()
	pinned() // releasing twice counts once
	for _, f := range done {
		f()
	}
	if len(b.node) != 0 {
		t.Fatalf("counts left after every build ended: %v", b.node)
	}
	if _, release, err := b.pick(context.Background(), leastBusy{err: errors.New("no node")}, scheduler.BuildOpts{}); err == nil {
		t.Fatal("want the placer's error")
	} else {
		release()
	}
	if len(b.node) != 0 {
		t.Fatalf("a failed choice was counted: %v", b.node)
	}
}
