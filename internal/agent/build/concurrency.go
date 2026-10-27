package build

import (
	"context"
	"fmt"
	"sync"
	"time"
)

func (b *Builder) acquireBuildSlot(ctx context.Context, out *lineWriter) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}
	// Production builders are made by New. Bare Builders in validation-only tests have no slots.
	if b.slots == nil {
		return func() {}, nil
	}
	select {
	case b.slots <- struct{}{}:
	default:
		started := time.Now()
		out.Line("waiting for another build on this node (build concurrency limit)")
		stop := waitNotice(ctx, out, "waiting for a build slot on this node", 15*time.Second)
		select {
		case b.slots <- struct{}{}:
			stop()
			out.Line(fmt.Sprintf("build slot acquired after %s", elapsed(time.Since(started))))
		case <-ctx.Done():
			stop()
			return nil, fmt.Errorf("waiting for a build slot: %w", context.Cause(ctx))
		}
	}
	if err := ctx.Err(); err != nil {
		<-b.slots
		return nil, context.Cause(ctx)
	}
	var once sync.Once
	return func() { once.Do(func() { <-b.slots }) }, nil
}
