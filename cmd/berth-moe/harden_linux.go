//go:build linux

package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// harden self-applies defense-in-depth resource limits and NoNewPrivs before the plugin starts
// executing untrusted tenant JavaScript, matching cmd/berth-waf.
func harden() {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		fmt.Fprintln(os.Stderr, "moe: PR_SET_NO_NEW_PRIVS failed:", err)
	}
	for _, rl := range []struct {
		name string
		res  int
		n    uint64
	}{
		{"RLIMIT_NOFILE", unix.RLIMIT_NOFILE, 1024},
		{"RLIMIT_NPROC", unix.RLIMIT_NPROC, 1024},
		{"RLIMIT_AS", unix.RLIMIT_AS, addressSpaceLimitBytes(os.Getenv("GOMEMLIMIT"))},
	} {
		if err := unix.Setrlimit(rl.res, &unix.Rlimit{Cur: rl.n, Max: rl.n}); err != nil {
			fmt.Fprintf(os.Stderr, "moe: %s failed: %v\n", rl.name, err)
		}
	}
}
