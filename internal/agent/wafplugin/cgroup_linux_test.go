//go:build linux

package wafplugin

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// These exercise wafCgroup's own file-writing logic directly, pointing cgroupRoot at a plain
// temporary directory: no real cgroup v2 mount or root is needed to verify this part (the
// kernel-side CLONE_INTO_CGROUP wiring itself, which does need a real cgroupfs and root, is
// covered by the root-only TestIsolationRuntime).

func TestWAFCgroupSkippedWhenUnavailable(t *testing.T) {
	orig := cgroupRoot
	defer func() { cgroupRoot = orig }()
	cgroupRoot = filepath.Join(t.TempDir(), "does-not-exist")

	fd, cleanup, ok := wafCgroup(256)
	defer cleanup()
	if ok || fd != -1 {
		t.Fatal("a missing unified cgroup hierarchy must be skipped, not fabricated")
	}
}

func TestWAFCgroupAppliesLimitsWhenWritable(t *testing.T) {
	orig := cgroupRoot
	defer func() { cgroupRoot = orig }()
	cgroupRoot = t.TempDir()
	if err := os.WriteFile(filepath.Join(cgroupRoot, "cgroup.controllers"), []byte("memory pids\n"), 0644); err != nil {
		t.Fatal(err)
	}

	fd, cleanup, ok := wafCgroup(512)
	defer cleanup()
	if !ok || fd < 0 {
		t.Fatal("cgroup should be set up when the unified hierarchy is writable")
	}
	dir := filepath.Join(cgroupRoot, "berth-waf")
	if pids, err := os.ReadFile(filepath.Join(dir, "pids.max")); err != nil || string(pids) != strconv.Itoa(wafCgroupPIDsMax) {
		t.Fatalf("pids.max = %q, err=%v", pids, err)
	}
	if mem, err := os.ReadFile(filepath.Join(dir, "memory.max")); err != nil || string(mem) != strconv.FormatInt(512<<20, 10) {
		t.Fatalf("memory.max = %q, err=%v", mem, err)
	}

	// A restart reuses the same leaf cgroup; it must not fail just because it already exists.
	fd2, cleanup2, ok2 := wafCgroup(512)
	defer cleanup2()
	if !ok2 || fd2 < 0 {
		t.Fatal("reusing an existing cgroup directory should succeed")
	}
}
