//go:build linux

package otelplugin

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

const otelCgroupPIDsMax = 64

var cgroupRoot = "/sys/fs/cgroup"

var cgroupWarnOnce sync.Once

func cgroupWarn(reason string) {
	cgroupWarnOnce.Do(func() {
		log.Printf("otel: %s; resource containment falls back to RLIMITs and RSS sampling only", reason)
	})
}

func otelCgroup(memoryLimitMB int32) (fd int, cleanup func(), ok bool) {
	noop := func() {}
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		cgroupWarn(fmt.Sprintf("cgroup v2 not available at %s (%v)", cgroupRoot, err))
		return -1, noop, false
	}
	dir := filepath.Join(cgroupRoot, "berth-otel")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		cgroupWarn(fmt.Sprintf("cannot create cgroup %s: %v", dir, err))
		return -1, noop, false
	}
	if err := os.WriteFile(filepath.Join(dir, "pids.max"), []byte(strconv.Itoa(otelCgroupPIDsMax)), 0o644); err != nil {
		cgroupWarn(fmt.Sprintf("cannot set cgroup pids.max: %v", err))
		return -1, noop, false
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(strconv.FormatInt(int64(memoryLimitMB)<<20, 10)), 0o644); err != nil {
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

func isolatedCommand(root string, listenFile, egressFile *os.File, d *agentpb.SetOtelPlugin) (*exec.Cmd, func(), error) {
	noop := func() {}
	if os.Geteuid() != 0 {
		return nil, noop, errors.New("OTel plugin requires a root agent for isolation")
	}
	if err := os.Chmod(root, 0o755); err != nil {
		return nil, noop, errors.New("prepare OTel runtime root")
	}
	args := []string{"serve", "--listen-fd", "3"}
	extra := []*os.File{listenFile}
	if egressFile != nil {
		args = append(args, "--egress-fd", "4")
		extra = append(extra, egressFile)
	}
	cmd := exec.Command("/berth-otel", args...)
	cmd.Dir = "/"
	cmd.Env = []string{
		"GOMAXPROCS=" + strconv.Itoa(int(d.GetCpuLimit())),
		"GOMEMLIMIT=" + strconv.Itoa(int(d.GetMemoryLimitMb())) + "MiB",
		"GODEBUG=madvdontneed=1",
	}
	cmd.ExtraFiles = extra
	attr := &syscall.SysProcAttr{
		Chroot:     root,
		Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}},
		Cloneflags: syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWNS,
		Pdeathsig:  syscall.SIGKILL,
		Setpgid:    true,
	}
	cleanup := noop
	if fd, c, ok := otelCgroup(d.GetMemoryLimitMb()); ok {
		attr.UseCgroupFD = true
		attr.CgroupFD = fd
		cleanup = c
	}
	cmd.SysProcAttr = attr
	// Untrusted OTLP data must never escape via plugin diagnostics.
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd, cleanup, nil
}
