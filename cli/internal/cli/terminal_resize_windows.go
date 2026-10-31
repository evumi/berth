package cli

import "time"

// Windows consoles do not deliver SIGWINCH; poll only while a terminal session is open.
func watchTerminalResize(notify func()) func() {
	ticker := time.NewTicker(250 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ticker.C:
				notify()
			case <-done:
				return
			}
		}
	}()
	return func() { ticker.Stop(); close(done) }
}
