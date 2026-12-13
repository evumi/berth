//go:build unix

package duckquery

import (
	"os/exec"
	"syscall"
)

func configureIsolatedCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Kill the entire process group so no DuckDB worker threads outlive timeout/cancel.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
