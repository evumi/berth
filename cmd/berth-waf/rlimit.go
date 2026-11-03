package main

import (
	"strconv"
	"strings"
)

// addressSpaceLimitBytes derives a generous RLIMIT_AS ceiling from the configured memory budget
// (goMemLimitEnv is GOMEMLIMIT, e.g. "256MiB", set by the agent from the platform's
// MemoryLimitMb). This is a backstop against unbounded growth, not a memory budget: compiling
// the CRS ruleset alone needs on the order of 2 GiB of virtual address space before a single
// request is processed, far more than the platform's default 256 MiB memory budget — deriving
// this tightly from that budget (a small multiple, say) would make the plugin fail to start
// under the default configuration. A fixed floor comfortably covers that fixed overhead; a cap
// keeps a very large configured budget from turning this into an effectively unlimited rlimit.
// Actual resident-memory containment comes from GOMEMLIMIT and, when the agent could set one
// up, the cgroup's memory.max — both of which bound resident memory, not virtual address space.
func addressSpaceLimitBytes(goMemLimitEnv string) uint64 {
	const defaultMB, floorMiB, capMiB = 256, 4096, 16384
	mb := defaultMB
	if n, err := strconv.Atoi(strings.TrimSuffix(goMemLimitEnv, "MiB")); err == nil && n > 0 {
		mb = n
	}
	limit := mb + floorMiB
	if limit > capMiB {
		limit = capMiB
	}
	return uint64(limit) << 20
}
