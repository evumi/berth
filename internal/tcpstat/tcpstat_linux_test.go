//go:build linux

package tcpstat

import (
	"net"
	"testing"
)

func TestReadLoopback(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer lis.Close()
	acc := make(chan net.Conn, 1)
	go func() {
		c, err := lis.Accept()
		if err != nil {
			close(acc)
			return
		}
		acc <- c
	}()
	c, err := net.Dial("tcp", lis.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := <-acc
	if s == nil {
		t.Fatal("accept failed")
	}
	defer s.Close()
	if _, err := c.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	for _, conn := range []net.Conn{c, s} {
		i, err := Read(conn)
		if err != nil {
			t.Fatal(err)
		}
		if i.State != "established" || i.RTT < 0 || i.RTT > 1e9 {
			t.Errorf("info = %+v", i)
		}
	}
	if _, err := Read(fakeConn{}); err == nil {
		t.Error("a non-TCP conn must fail")
	}
}
