//go:build unix

package netfwd

import "syscall"

// fdLimit is the soft descriptor limit (Go raises it to the hard limit at start-up).
func fdLimit() int {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil || rl.Cur > 1<<30 {
		return 1 << 30
	}
	return int(rl.Cur)
}
