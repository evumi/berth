//go:build !linux

package dataplane

import (
	"errors"
	"net"
	"syscall"
)

func peerUID(syscall.RawConn) (int, error) { return -1, errors.New("peer credentials are Linux only") }

func recvmsg(c *net.UnixConn, b, oob []byte) (n, oobn, flags int, err error) {
	n, oobn, flags, _, err = c.ReadMsgUnix(b, oob)
	return n, oobn, flags, err
}
