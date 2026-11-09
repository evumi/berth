//go:build linux

package dataplane

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

func peerUID(raw syscall.RawConn) (int, error) {
	var cred *unix.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return -1, err
	}
	if serr != nil {
		return -1, serr
	}
	return int(cred.Uid), nil
}

// recvmsg reads one byte with its control data. The descriptors arrive close-on-exec
// atomically (MSG_CMSG_CLOEXEC): a process forked meanwhile (spawn mode starts the dataplane
// from the agent; the dataplane re-executes itself on an upgrade) never inherits a listener or
// session it would then keep open. The connection's deadline applies.
func recvmsg(c *net.UnixConn, b, oob []byte) (n, oobn, flags int, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, 0, 0, err
	}
	var serr error
	rerr := raw.Read(func(fd uintptr) bool {
		n, oobn, flags, _, serr = unix.Recvmsg(int(fd), b, oob, unix.MSG_CMSG_CLOEXEC)
		return serr != unix.EAGAIN && serr != unix.EINTR
	})
	if rerr != nil {
		return 0, 0, 0, rerr
	}
	return n, oobn, flags, serr
}
