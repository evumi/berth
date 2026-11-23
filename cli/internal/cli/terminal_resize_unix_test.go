//go:build !windows

package cli

import "testing"

// A session that fails (no shell) restores the terminal on its error path and again when its
// deferred restore runs; the second stop used to panic with "close of closed channel".
func TestWatchTerminalResizeStopTwice(t *testing.T) {
	stop := watchTerminalResize(func() {})
	stop()
	stop()
}
