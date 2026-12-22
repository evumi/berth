package dbexternal

import (
	"errors"
	"net"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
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

// A wildcard bind (Docker's userland proxy) takes traffic aimed at the edge even while
// the edge is restarting. On Linux it also prevents the edge from coming back up.
func TestWildcardBindBlocksLoopbackListen(t *testing.T) {
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	addr := "127.0.0.1:" + strconv.Itoa(port)
	client, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := l.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if conn.RemoteAddr().String() != client.LocalAddr().String() {
		t.Fatalf("wildcard accepted %v, want %v", conn.RemoteAddr(), client.LocalAddr())
	}

	// BSD sockets can allow a more specific bind with SO_REUSEADDR, which Go sets.
	l2, err := net.Listen("tcp4", addr)
	if err == nil {
		l2.Close()
		if runtime.GOOS == "linux" {
			t.Fatal("loopback listen succeeded next to a wildcard bind")
		}
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("unexpected loopback listen error: %v", err)
	}
}
