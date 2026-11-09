package configsrv

import (
	"io"
	"net"
	"time"
)

// Both legs of the database gateway and the KV proxy carry long-lived idle connections
// (SUBSCRIBE, BLPOP k 0, pooled clients), so nothing on the path has an idle deadline. Instead a
// peer that vanished without a FIN is found by TCP: keepalive after 30 s idle, every 10 s, 3
// probes, and TCP_USER_TIMEOUT 60 s for unacknowledged data. The other leg is then closed.
const (
	tcpKeepAliveIdle     = 30 * time.Second
	tcpKeepAliveInterval = 10 * time.Second
	tcpKeepAliveCount    = 3
	tcpUserTimeout       = 60 * time.Second
)

var tcpKeepAlive = net.KeepAliveConfig{Enable: true, Idle: tcpKeepAliveIdle, Interval: tcpKeepAliveInterval, Count: tcpKeepAliveCount}

// tuneTCP sets keepalive, TCP_USER_TIMEOUT and TCP_NODELAY on a proxied leg (best effort; a
// connection that is not TCP, as in some tests, is left alone).
func tuneTCP(c net.Conn) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tc.SetKeepAliveConfig(tcpKeepAlive)
	_ = tc.SetNoDelay(true)
	if rc, err := tc.SyscallConn(); err == nil {
		_ = setUserTimeout(rc, tcpUserTimeout)
	}
}

// pipe copies both ways until either side ends; the caller closes both. Kept on the concrete
// connection types so io.Copy between two *net.TCPConn splices in the kernel.
func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = copyConn(b, a); done <- struct{}{} }()
	go func() { _, _ = copyConn(a, b); done <- struct{}{} }()
	<-done
}

// copyConn is io.Copy with the TCP fast path made explicit: (*net.TCPConn).ReadFrom splices
// from another *net.TCPConn.
func copyConn(dst, src net.Conn) (int64, error) {
	if d, ok := dst.(*net.TCPConn); ok {
		if s, ok := src.(*net.TCPConn); ok {
			return d.ReadFrom(s)
		}
	}
	return io.Copy(dst, src)
}
