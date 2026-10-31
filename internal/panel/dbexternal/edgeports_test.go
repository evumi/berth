package dbexternal

import (
	"net"
	"strconv"
	"testing"
)

// The agent's edge proxy listens on 127.0.0.1:18090 (agent default) or
// 127.0.0.1:8090 (install.sh) on every ingress node. A database external port binds the same
// port on 0.0.0.0/::, which conflicts with that listener (and with Traefik's API/metrics
// listeners). The policy refuses all of them.
func TestPlatformLoopbackPortsReserved(t *testing.T) {
	var p Policy
	for _, port := range []int{8090, 18090, 18091, 8082, 8083, 18082, 18083} {
		if err := p.Allowed(port); err == nil {
			t.Errorf("Allowed(%d) = nil: a tenant database can take a platform loopback port", port)
		}
	}
}

// Proves the conflict: a wildcard bind of the port (what Docker's userland proxy does for an
// external port) makes the edge's later loopback listen fail, and vice versa.
func TestWildcardBindBlocksLoopbackListen(t *testing.T) {
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	l2, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
	if err == nil {
		l2.Close()
		t.Fatal("loopback listen succeeded next to a wildcard bind")
	}
	t.Logf("edge listen after a wildcard bind of %d: %v", port, err)
}
