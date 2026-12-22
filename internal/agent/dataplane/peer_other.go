//go:build !linux

package dataplane

import "net"

func recvmsg(c *net.UnixConn, b, oob []byte) (n, oobn, flags int, err error) {
	n, oobn, flags, _, err = c.ReadMsgUnix(b, oob)
	return n, oobn, flags, err
}
