//go:build linux

package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// harden self-applies defense-in-depth resource limits and NoNewPrivs before the plugin starts
// serving untrusted input. It never fails startup: a constrained environment (no
// CAP_SYS_RESOURCE to lower limits further, an odd container runtime) should not take an
// otherwise-working WAF down over a hardening step, so every call here is best-effort and only
// logged on failure, never fatal. The agent's own isolation (chroot, namespaces, non-root
// identity) still applies regardless of what happens here.
func harden() {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		fmt.Fprintln(os.Stderr, "waf: PR_SET_NO_NEW_PRIVS failed:", err)
	}
	for _, rl := range []struct {
		name string
		res  int
		n    uint64
	}{
		{"RLIMIT_NOFILE", unix.RLIMIT_NOFILE, 1024},
		// Per real UID host-wide, and UID 65534 is shared with every container that runs as
		// "nobody" without user-namespace remapping, so this is only a backstop against a fork
		// bomb; the cgroup pids.max (64) is the real per-plugin cap when cgroup v2 is available.
		{"RLIMIT_NPROC", unix.RLIMIT_NPROC, 1024},
		{"RLIMIT_AS", unix.RLIMIT_AS, addressSpaceLimitBytes(os.Getenv("GOMEMLIMIT"))},
	} {
		if err := unix.Setrlimit(rl.res, &unix.Rlimit{Cur: rl.n, Max: rl.n}); err != nil {
			fmt.Fprintf(os.Stderr, "waf: %s failed: %v\n", rl.name, err)
		}
	}
}
