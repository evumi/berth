//go:build linux

package moeplugin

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

const moeCgroupPIDsMax = 64

var cgroupRoot = "/sys/fs/cgroup"

var cgroupWarnOnce sync.Once

func cgroupWarn(reason string) {
	cgroupWarnOnce.Do(func() {
		log.Printf("moe: %s; resource containment falls back to RLIMITs and RSS sampling only", reason)
	})
}

func moeCgroup(memoryLimitMB int32) (fd int, cleanup func(), ok bool) {
	noop := func() {}
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		cgroupWarn(fmt.Sprintf("cgroup v2 not available at %s (%v)", cgroupRoot, err))
		return -1, noop, false
	}
	dir := filepath.Join(cgroupRoot, "berth-moe")
	if err := os.MkdirAll(dir, 0700); err != nil {
		cgroupWarn(fmt.Sprintf("cannot create cgroup %s: %v", dir, err))
		return -1, noop, false
	}
	if err := os.WriteFile(filepath.Join(dir, "pids.max"), []byte(strconv.Itoa(moeCgroupPIDsMax)), 0644); err != nil {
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

func isolatedCommand(root string, listener *os.File, d *agentpb.SetMoePlugin) (*exec.Cmd, func(), error) {
	noop := func() {}
	if os.Geteuid() != 0 {
		return nil, noop, errors.New("Moe requires a root agent for isolation")
	}
	// The numeric identity needs no passwd entry. A private PID/network/IPC namespace and
	// minimal root-owned chroot prevent it sharing the host's 'nobody' resources.
	if err := os.Chmod(root, 0755); err != nil {
		return nil, noop, errors.New("prepare Moe root")
	}
	cmd := exec.Command("/berth-moe", "serve", "--listen-fd", "3")
	cmd.Dir = "/"
	cmd.Env = []string{"GOMAXPROCS=" + strconv.Itoa(int(d.CpuLimit)), "GOMEMLIMIT=" + strconv.Itoa(int(d.MemoryLimitMb)) + "MiB", "GODEBUG=madvdontneed=1"}
	cmd.ExtraFiles = []*os.File{listener}
	attr := &syscall.SysProcAttr{Chroot: root, Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}, Cloneflags: syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWNS, Pdeathsig: syscall.SIGKILL, Setpgid: true}
	cleanup := noop
	if fd, c, ok := moeCgroup(d.MemoryLimitMb); ok {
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
