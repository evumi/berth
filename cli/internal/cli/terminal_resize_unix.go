//go:build !windows

package cli

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

func watchTerminalResize(notify func()) func() {
	signals := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(signals, syscall.SIGWINCH)
	go func() {
		for {
			select {
			case <-signals:
				notify()
			case <-done:
				return
			}
		}
	}()
	// Idempotent: a failed session restores the terminal before its deferred restore runs.
	var once sync.Once
	return func() { once.Do(func() { signal.Stop(signals); close(done) }) }
}
