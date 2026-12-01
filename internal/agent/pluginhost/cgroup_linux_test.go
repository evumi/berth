//go:build linux

package pluginhost

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestPluginCgroupSkippedWhenUnavailable(t *testing.T) {
	orig := cgroupRoot
	defer func() { cgroupRoot = orig }()
	cgroupRoot = filepath.Join(t.TempDir(), "missing")

	fd, cleanup, ok := pluginCgroup("otel", DefaultCgroupPIDsMax, 256)
	defer cleanup()
	if ok || fd != -1 {
		t.Fatal("missing unified cgroup hierarchy must be skipped")
	}
}

func TestPluginCgroupAppliesLimitsWhenWritable(t *testing.T) {
	orig := cgroupRoot
	defer func() { cgroupRoot = orig }()
	cgroupRoot = t.TempDir()
	if err := os.WriteFile(filepath.Join(cgroupRoot, "cgroup.controllers"), []byte("memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fd, cleanup, ok := pluginCgroup("otel", 64, 512)
	defer cleanup()
	if !ok || fd < 0 {
		t.Fatal("cgroup should be set up when unified hierarchy is writable")
	}
	dir := filepath.Join(cgroupRoot, "berth-otel")
	if pids, err := os.ReadFile(filepath.Join(dir, "pids.max")); err != nil || string(pids) != "64" {
		t.Fatalf("pids.max = %q, err=%v", pids, err)
	}
	if mem, err := os.ReadFile(filepath.Join(dir, "memory.max")); err != nil || string(mem) != strconv.FormatInt(512<<20, 10) {
		t.Fatalf("memory.max = %q, err=%v", mem, err)
	}

	// Reusing an existing leaf cgroup on restart succeeds.
	fd2, cleanup2, ok2 := pluginCgroup("otel", 64, 256)
	defer cleanup2()
	if !ok2 || fd2 < 0 {
		t.Fatal("reusing existing cgroup should succeed")
	}
}
