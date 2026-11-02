//go:build linux

package moeplugin

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"github.com/evumi/berth/internal/agentpb"
)

func isolatedCommand(root string, listener *os.File, d *agentpb.SetMoePlugin) (*exec.Cmd, error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("Moe requires a root agent for isolation")
	}
	// The numeric identity needs no passwd entry. A private PID/network/IPC namespace and
	// minimal root-owned chroot prevent it sharing the host's 'nobody' resources.
	if err := os.Chmod(root, 0755); err != nil {
		return nil, errors.New("prepare Moe root")
	}
	cmd := exec.Command("/berth-moe", "serve", "--listen-fd", "3")
	cmd.Dir = "/"
	cmd.Env = []string{"GOMAXPROCS=" + strconv.Itoa(int(d.CpuLimit)), "GOMEMLIMIT=" + strconv.Itoa(int(d.MemoryLimitMb)) + "MiB", "GODEBUG=madvdontneed=1"}
	cmd.ExtraFiles = []*os.File{listener}
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: root, Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}, Cloneflags: syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWNS, Pdeathsig: syscall.SIGKILL, Setpgid: true}
	// Untrusted request data must never escape via engine diagnostics.
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd, nil
}
