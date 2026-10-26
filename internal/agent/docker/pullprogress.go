package docker

import (
	"context"
	"fmt"

	"github.com/moby/moby/client"
)

// PullEvent is one message of Docker's pull progress stream.
type PullEvent struct {
	ID      string // layer id; empty for whole-image messages (Digest, Status)
	Status  string // "Downloading", "Pull complete", "Already exists", "Digest: sha256:...", ...
	Current int64  // bytes so far (Downloading / Extracting)
	Total   int64  // layer size when known
}

type pullProgressKey struct{}

// WithPullProgress makes pulls done with ctx report every progress message to fn. Without it a
// pull only waits for the end.
func WithPullProgress(ctx context.Context, fn func(PullEvent)) context.Context {
	return context.WithValue(ctx, pullProgressKey{}, fn)
}

// PullProgress returns the sink set by WithPullProgress, or nil.
func PullProgress(ctx context.Context) func(PullEvent) {
	fn, _ := ctx.Value(pullProgressKey{}).(func(PullEvent))
	return fn
}

// pullMessages forwards a pull's progress messages to fn until the pull ends.
func pullMessages(ctx context.Context, resp client.ImagePullResponse, image string, fn func(PullEvent)) error {
	for jm, err := range resp.JSONMessages(ctx) {
		if err != nil {
			return fmt.Errorf("pull %s: %w", image, err)
		}
		if jm.Error != nil {
			return fmt.Errorf("pull %s: %s", image, jm.Error.Message)
		}
		ev := PullEvent{ID: jm.ID, Status: jm.Status}
		if jm.Progress != nil {
			ev.Current, ev.Total = jm.Progress.Current, jm.Progress.Total
		}
		fn(ev)
	}
	return nil
}
