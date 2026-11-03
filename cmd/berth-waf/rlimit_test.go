package main

import "testing"

func TestAddressSpaceLimitBytes(t *testing.T) {
	for _, tt := range []struct {
		name string
		env  string
		want uint64
	}{
		// Minimum platform MemoryMB (64): the floor dominates. Measured empirically that
		// compiling the CRS ruleset alone needs roughly 2 GiB of virtual address space before a
		// single request is processed, so this must clear that with real margin.
		{"platform minimum", "64MiB", (64 + 4096) << 20},
		// Default platform MemoryMB (256).
		{"platform default", "256MiB", (256 + 4096) << 20},
		// A large configured budget is still floor+configured, not yet capped.
		{"large budget under cap", "8000MiB", (8000 + 4096) << 20},
		// An even larger configured budget is capped, so this never becomes an unbounded rlimit.
		{"capped at ceiling", "20000MiB", 16384 << 20},
		// Malformed/missing GOMEMLIMIT falls back to the platform default rather than zero
		// (which would make every later cap meaningless).
		{"missing env", "", (256 + 4096) << 20},
		{"malformed env", "not-a-number", (256 + 4096) << 20},
		{"zero MiB", "0MiB", (256 + 4096) << 20},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := addressSpaceLimitBytes(tt.env); got != tt.want {
				t.Fatalf("addressSpaceLimitBytes(%q) = %d, want %d", tt.env, got, tt.want)
			}
		})
	}
}
