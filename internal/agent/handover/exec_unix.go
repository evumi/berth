//go:build unix

package handover

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Supported: this platform can hand sockets to the next process.
const Supported = true

// adopt takes ownership of an inherited listening socket and marks it close-on-exec again, so it
// is never leaked to a helper process.
func adopt(fd uintptr, name string) *os.File { return adoptSocket(fd, name, false) }

// adoptSocket takes ownership of an inherited TCP or UDP socket. Only a listening TCP socket is
// accepted unless bundle is set: connected TCP sockets and UDP sockets travel only in bundles
// (Stash), never under a listener name.
func adoptSocket(fd uintptr, name string, bundle bool) *os.File {
	if _, err := unix.FcntlInt(fd, unix.F_GETFD, 0); err != nil {
		return nil
	}
	// Malformed environment data must never adopt and close an unrelated file or pipe.
	kind, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		return nil
	}
	switch {
	case kind == unix.SOCK_STREAM:
		if !bundle {
			if on, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || on == 0 {
				return nil
			}
		}
	case kind == unix.SOCK_DGRAM && bundle:
	default:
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

// sysExec replaces the process (tests swap it).
var sysExec = syscall.Exec

func execWith(exe string, fds []uintptr, env []string) error {
	// Hold off forks while the descriptors are inheritable: a helper process started from another
	// goroutine in between would inherit them (os/exec takes ForkLock for reading).
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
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
	return sysExec(exe, os.Args, env)
}
