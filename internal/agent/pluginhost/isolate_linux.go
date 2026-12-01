//go:build linux

package pluginhost

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
)

// cgroupRoot is the unified (v2) cgroup mount point. A var so tests can point it
// at a temporary directory without a real cgroupfs or root.
var cgroupRoot = "/sys/fs/cgroup"

var cgroupWarned sync.Map

func cgroupWarn(name, reason string) {
	if _, loaded := cgroupWarned.LoadOrStore(name, struct{}{}); !loaded {
		log.Printf("%s: %s; resource containment falls back to RLIMITs and RSS sampling only", name, reason)
	}
}

func pluginCgroup(name string, pidsMax int, memoryLimitMB int32) (fd int, cleanup func(), ok bool) {
	noop := func() {}
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		cgroupWarn(name, fmt.Sprintf("cgroup v2 not available at %s (%v)", cgroupRoot, err))
		return -1, noop, false
	}
	dir := filepath.Join(cgroupRoot, "berth-"+name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		cgroupWarn(name, fmt.Sprintf("cannot create cgroup %s: %v", dir, err))
		return -1, noop, false
	}
	if err := os.WriteFile(filepath.Join(dir, "pids.max"), []byte(strconv.Itoa(pidsMax)), 0o644); err != nil {
		cgroupWarn(name, fmt.Sprintf("cannot set cgroup pids.max: %v", err))
		return -1, noop, false
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(strconv.FormatInt(int64(memoryLimitMB)<<20, 10)), 0o644); err != nil {
		cgroupWarn(name, fmt.Sprintf("cannot set cgroup memory.max: %v", err))
		return -1, noop, false
	}
	f, err := os.Open(dir)
	if err != nil {
		cgroupWarn(name, fmt.Sprintf("cannot open cgroup %s: %v", dir, err))
		return -1, noop, false
	}
	return int(f.Fd()), func() { _ = f.Close() }, true
}

// BuildIsolatedCommand constructs an isolated *exec.Cmd for spec using Linux
// chroot, nobody (65534:65534), full net/pid/ipc/mnt namespaces, Pdeathsig
// SIGKILL, and cgroup v2 memory/pid containment when available. The returned
// cleanup must be called after cmd.Start (on success or failure).
func BuildIsolatedCommand(spec IsolatedSpec) (*exec.Cmd, func(), error) {
	noop := func() {}
	s, err := spec.normalized()
	if err != nil {
		return nil, noop, err
	}
	if os.Geteuid() != 0 {
		return nil, noop, fmt.Errorf("%s requires a root agent for isolation", s.Name)
	}
	// The numeric identity needs no passwd entry. A private PID/network/IPC/mount
	// namespace and minimal root-owned chroot prevent sharing the host's nobody resources.
	if err := os.Chmod(s.Root, 0o755); err != nil {
		return nil, noop, fmt.Errorf("prepare %s root: %w", s.Name, err)
	}
	cmd := exec.Command(s.Binary, s.commandArgs()...)
	cmd.Dir = "/"
	cmd.Env = s.commandEnv()
	cmd.ExtraFiles = s.extraFiles()
	attr := &syscall.SysProcAttr{
		Chroot: s.Root,
		Credential: &syscall.Credential{
			Uid:    65534,
			Gid:    65534,
			Groups: []uint32{},
		},
		Cloneflags: syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWNS,
		Pdeathsig:  syscall.SIGKILL,
		Setpgid:    true,
	}
	cleanup := noop
	if fd, c, ok := pluginCgroup(s.Name, s.PIDsMax, s.MemoryLimitMB); ok {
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
