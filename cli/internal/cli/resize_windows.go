package cli

import (
	"context"
	"time"
)

// watchResize polls: Windows consoles have no resize signal.
func watchResize(ctx context.Context, fn func()) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}
