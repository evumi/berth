package core

import (
	"context"
	"errors"
)

// ErrVolumeStalled ends a volume transfer between nodes that moved no data for the stall
// limit. A transfer has no total time limit: a large volume takes as long as it takes.
var ErrVolumeStalled = errors.New("the volume transfer stalled")

type volumeProgressKey struct{}

// WithVolumeProgress asks whoever copies a volume under ctx to report the bytes of the
// volume's archive that reached the destination so far. fn is called in order, from the
// copying call's own goroutine, and never after that call has returned. The total is not
// known before the copy ends: the archive is streamed, not measured first.
func WithVolumeProgress(ctx context.Context, fn func(copiedBytes int64)) context.Context {
	return context.WithValue(ctx, volumeProgressKey{}, fn)
}

// VolumeProgress is the callback set by WithVolumeProgress, nil when there is none.
func VolumeProgress(ctx context.Context) func(copiedBytes int64) {
	fn, _ := ctx.Value(volumeProgressKey{}).(func(int64))
	return fn
}
