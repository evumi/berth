//go:build linux

package configsrv

import (
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Both legs get keepalive 30 s/10 s/3, TCP_USER_TIMEOUT 60 s and TCP_NODELAY.
func TestTuneTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			time.Sleep(time.Second)
		}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tuneTCP(c)
	rc, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	_ = rc.Control(func(fd uintptr) {
		for name, o := range map[string][2]int{
			"keepalive": {unix.SOL_SOCKET, unix.SO_KEEPALIVE},
			"idle":      {unix.IPPROTO_TCP, unix.TCP_KEEPIDLE},
			"intvl":     {unix.IPPROTO_TCP, unix.TCP_KEEPINTVL},
			"cnt":       {unix.IPPROTO_TCP, unix.TCP_KEEPCNT},
			"user":      {unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT},
			"nodelay":   {unix.IPPROTO_TCP, unix.TCP_NODELAY},
		} {
			v, err := unix.GetsockoptInt(int(fd), o[0], o[1])
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			got[name] = v
		}
	})
	want := map[string]int{"keepalive": 1, "idle": 30, "intvl": 10, "cnt": 3, "user": 60000, "nodelay": 1}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %d, want %d", k, got[k], v)
		}
	}
}
