package deploy

import (
	"context"
	"maps"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// builds counts the builds this panel has under way on each node. An agent runs one build at a
// time by default, and a node's reported free memory lags behind the builds it was just given:
// by memory alone, builds started together all queued on one node while the others were idle.
type builds struct {
	mu   sync.Mutex
	node map[string]int
}

// pick chooses a build node and counts the build there in one step, so that deployments that
// start together see each other. Call the returned function when the build is over.
func (b *builds) pick(ctx context.Context, p Placer, opts scheduler.BuildOpts) (core.Node, func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	opts.InFlight = maps.Clone(b.node)
	node, err := p.BuildNode(ctx, opts)
	if err != nil {
		return node, func() {}, err
	}
	return node, b.addLocked(node.ID), nil
}

// add counts a build on a node something else decided (volumes pin it).
func (b *builds) add(nodeID string) func() {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.addLocked(nodeID)
}

func (b *builds) addLocked(nodeID string) func() {
	if b.node == nil {
		b.node = map[string]int{}
	}
	b.node[nodeID]++
	return sync.OnceFunc(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.node[nodeID]--; b.node[nodeID] <= 0 {
			delete(b.node, nodeID)
		}
	})
}
