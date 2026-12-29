package build

import (
	"context"
	"fmt"
	"sync"
	"time"
)

func (b *Builder) acquireBuildSlot(ctx context.Context, out *lineWriter) (func(), error) {
	return acquireSlot(ctx, b.slots, out, "waiting for another build on this node (build concurrency limit)", "build slot")
}

// acquireSourceSlot admits a build to cloning and planning. A holder may wait for a build slot;
// a build slot holder never waits for a source slot, so the two cannot deadlock.
func (b *Builder) acquireSourceSlot(ctx context.Context, out *lineWriter) (func(), error) {
	return acquireSlot(ctx, b.sources, out, "waiting for queued builds on this node before cloning", "source slot")
}

// acquireSlot takes a place in slots. The returned release is safe to call more than once.
func acquireSlot(ctx context.Context, slots chan struct{}, out *lineWriter, waiting, what string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}
	// Production builders are made by New. Bare Builders in validation-only tests have no slots.
	if slots == nil {
		return func() {}, nil
	}
	select {
	case slots <- struct{}{}:
	default:
		started := time.Now()
		out.Line(waiting)
		stop := waitNotice(ctx, out, "waiting for a "+what+" on this node", 15*time.Second)
		select {
		case slots <- struct{}{}:
			stop()
			out.Line(fmt.Sprintf("%s acquired after %s", what, elapsed(time.Since(started))))
		case <-ctx.Done():
			stop()
			return nil, fmt.Errorf("waiting for a %s: %w", what, context.Cause(ctx))
		}
	}
	if err := ctx.Err(); err != nil {
		<-slots
		return nil, context.Cause(ctx)
	}
	var once sync.Once
	return func() { once.Do(func() { <-slots }) }, nil
}
