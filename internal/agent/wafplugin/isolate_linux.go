//go:build linux

package wafplugin

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"

	"github.com/evumi/berth/internal/agentpb"
)

// wafCgroupPIDsMax bounds the number of tasks (processes+threads) the cgroup allows, mirroring
// the RLIMIT_NPROC the plugin applies to itself (see cmd/berth-waf). Keeping the two aligned
// means the cgroup is not a materially tighter or looser ceiling than the self-applied rlimit.
const wafCgroupPIDsMax = 64

// cgroupRoot is the unified (v2) cgroup mount point. A var, not a const, so tests can point it
// at a temporary directory without a real cgroupfs or root.
var cgroupRoot = "/sys/fs/cgroup"

var cgroupWarnOnce sync.Once

func cgroupWarn(reason string) {
	cgroupWarnOnce.Do(func() {
		log.Printf("waf: %s; resource containment falls back to RLIMITs and RSS sampling only", reason)
	})
}

// wafCgroup creates (or reuses) a leaf cgroup for the WAF plugin under cgroupRoot and applies
// memory.max/pids.max, only when cgroup v2 (the unified hierarchy) is actually available and
// writable — this agent may run on a host without it (no root-only requirement here beyond what
// creating/writing the directory itself needs). It returns an open FD to the cgroup directory
// (for SysProcAttr.UseCgroupFD/CgroupFD) and a cleanup to close it once Start has been called,
// or ok=false when a cgroup could not be set up; isolation then simply does not include one,
// exactly as before this existed. This never blocks the plugin from starting over a missing or
// unwritable cgroupfs; it only logs once.
func wafCgroup(memoryLimitMB int32) (fd int, cleanup func(), ok bool) {
	noop := func() {}
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		cgroupWarn(fmt.Sprintf("cgroup v2 not available at %s (%v)", cgroupRoot, err))
		return -1, noop, false
	}
	dir := filepath.Join(cgroupRoot, "berth-waf")
	if err := os.MkdirAll(dir, 0700); err != nil {
		cgroupWarn(fmt.Sprintf("cannot create cgroup %s: %v", dir, err))
		return -1, noop, false
	}
	if err := os.WriteFile(filepath.Join(dir, "pids.max"), []byte(strconv.Itoa(wafCgroupPIDsMax)), 0644); err != nil {
		cgroupWarn(fmt.Sprintf("cannot set cgroup pids.max: %v", err))
		return -1, noop, false
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(strconv.FormatInt(int64(memoryLimitMB)<<20, 10)), 0644); err != nil {
		cgroupWarn(fmt.Sprintf("cannot set cgroup memory.max: %v", err))
		return -1, noop, false
	}
	f, err := os.Open(dir)
	if err != nil {
		cgroupWarn(fmt.Sprintf("cannot open cgroup %s: %v", dir, err))
		return -1, noop, false
	}
	return int(f.Fd()), func() { _ = f.Close() }, true
}

// isolatedCommand builds the sandboxed child process command. The returned cleanup must be
// called once Start has been attempted (success or failure) — it only releases the cgroup
// directory FD (wafCgroup), mirroring how the caller already closes the listener file.
func isolatedCommand(root string, listener *os.File, d *agentpb.SetWAFPlugin) (*exec.Cmd, func(), error) {
	noop := func() {}
	if os.Geteuid() != 0 {
		return nil, noop, errors.New("WAF requires a root agent for isolation")
	}
	// The numeric identity needs no passwd entry. A private PID/network/IPC namespace and
	// minimal root-owned chroot prevent it sharing the host's 'nobody' resources.
	if err := os.Chmod(root, 0755); err != nil {
		return nil, noop, errors.New("prepare WAF root")
	}
	cmd := exec.Command("/berth-waf", "serve", "--listen-fd", "3")
	cmd.Dir = "/"
	cmd.Env = []string{"GOMAXPROCS=" + strconv.Itoa(int(d.CpuLimit)), "GOMEMLIMIT=" + strconv.Itoa(int(d.MemoryLimitMb)) + "MiB", "GODEBUG=madvdontneed=1",
		// An inspection makes megabytes of garbage next to a live heap of some fifty: collecting half as
		// often saves a tenth of its CPU. GOMEMLIMIT still bounds the process.
		"GOGC=200"}
	cmd.ExtraFiles = []*os.File{listener}
	attr := &syscall.SysProcAttr{Chroot: root, Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}, Cloneflags: syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWNS, Pdeathsig: syscall.SIGKILL, Setpgid: true}
	cleanup := noop
	if fd, c, ok := wafCgroup(d.MemoryLimitMb); ok {
		attr.UseCgroupFD = true
		attr.CgroupFD = fd
		cleanup = c
	}
	cmd.SysProcAttr = attr
	// Untrusted request data must never escape via engine diagnostics.
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd, cleanup, nil
}
