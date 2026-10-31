//go:build unix

package handover

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Supported: this platform can hand sockets to the next process.
const Supported = true

// adopt takes ownership of an inherited descriptor and marks it close-on-exec again, so it is
// never leaked to a helper process.
func adopt(fd uintptr, name string) *os.File {
	if _, err := unix.FcntlInt(fd, unix.F_GETFD, 0); err != nil {
		return nil
	}
	// Malformed environment data must never adopt and close an unrelated file or pipe.
	kind, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || kind != unix.SOCK_STREAM {
		return nil
	}
	addr, err := unix.Getsockname(int(fd))
	if err != nil {
		return nil
	}
	switch addr.(type) {
	case *unix.SockaddrInet4, *unix.SockaddrInet6:
	default:
		return nil
	}
	syscall.CloseOnExec(int(fd))
	return os.NewFile(fd, name)
}

func execWith(exe string, fds []uintptr, env []string) error {
	// Restore every flag even when clearing a later descriptor fails.
	defer func() {
		for _, fd := range fds {
			syscall.CloseOnExec(int(fd))
		}
	}()
	for _, fd := range fds {
		if _, err := unix.FcntlInt(fd, unix.F_SETFD, 0); err != nil {
			return err
		}
	}
	return syscall.Exec(exe, os.Args, env)
}
