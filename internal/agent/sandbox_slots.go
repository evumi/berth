package agent

import (
	"context"
	"sync"
)

// opLimiter bounds concurrent sandbox operations at three levels: on the node, per organization
// and per sandbox. A slot can be held for as long as someone's client is slow, so the
// organization level is what keeps one tenant with several sandboxes from holding every slot of
// the node. Slots are taken from the narrowest level up: whoever waits for a wider level holds
// back only their own sandbox or organization.
type opLimiter struct {
	node            chan struct{}
	perOrg, perSbox int

	mu    sync.Mutex
	keyed map[string]*opSlots
}

type opSlots struct {
	sem  chan struct{}
	refs int
}

func newOpLimiter(node, perOrg, perSandbox int) *opLimiter {
	return &opLimiter{node: make(chan struct{}, node), perOrg: perOrg, perSbox: perSandbox, keyed: map[string]*opSlots{}}
}

// acquire waits for a slot at every level until ctx ends. An empty id skips its level.
func (l *opLimiter) acquire(ctx context.Context, orgID, sandboxID string) (func(), error) {
	releaseSandbox, err := l.take(ctx, "sbx:", sandboxID, l.perSbox)
	if err != nil {
		return nil, err
	}
	releaseOrg, err := l.take(ctx, "org:", orgID, l.perOrg)
	if err != nil {
		releaseSandbox()
		return nil, err
	}
	select {
	case l.node <- struct{}{}:
	case <-ctx.Done():
		releaseOrg()
		releaseSandbox()
		return nil, ctx.Err()
	}
	return func() {
		<-l.node
		releaseOrg()
		releaseSandbox()
	}, nil
}

func (l *opLimiter) take(ctx context.Context, kind, id string, limit int) (func(), error) {
	if id == "" {
		return func() {}, nil
	}
	key := kind + id
	l.mu.Lock()
	s := l.keyed[key]
	if s == nil {
		s = &opSlots{sem: make(chan struct{}, limit)}
		l.keyed[key] = s
	}
	s.refs++
	l.mu.Unlock()
	unref := func() {
		l.mu.Lock()
		if s.refs--; s.refs == 0 {
			delete(l.keyed, key)
		}
		l.mu.Unlock()
	}
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem; unref() }, nil
	case <-ctx.Done():
		unref()
		return nil, ctx.Err()
	}
}
