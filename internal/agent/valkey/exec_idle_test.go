package valkey

import (
	"bufio"
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// idleServer answers AUTH and one command per connection, then does after to the connection.
// gone reports connections the client closed.
func idleServer(t *testing.T, after func(net.Conn)) (addr string, commands *atomic.Int32, gone chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	commands, gone = &atomic.Int32{}, make(chan struct{}, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					cmd, err := readCommand(r)
					if err != nil || len(cmd) == 0 {
						gone <- struct{}{}
						return
					}
					if cmd[0] == "AUTH" {
						_, _ = io.WriteString(c, "+OK\r\n")
						continue
					}
					commands.Add(1)
					_, _ = io.WriteString(c, "+PONG\r\n")
					after(c)
				}
			}()
		}
	}()
	return ln.Addr().String(), commands, gone
}

func TestPooledConnectionTheServerGaveUpIsReplaced(t *testing.T) {
	for name, after := range map[string]func(net.Conn){
		"closed": func(c net.Conn) { _ = c.Close() },
		"stray reply": func(c net.Conn) {
			time.Sleep(20 * time.Millisecond)
			_, _ = io.WriteString(c, "-ERR shutting down\r\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			addr, commands, _ := idleServer(t, after)
			r := &Runner{Docker: &fakeInspector{resp: inspectForAddr(addr, "pw")}}
			t.Cleanup(r.Close)
			for i := range 3 {
				res, err := r.Exec(context.Background(), pingReq("c1", "INCR"))
				if err != nil || string(res.GetReplies()[0].GetStr()) != "PONG" {
					t.Fatalf("request %d: %v %v", i, res, err)
				}
				time.Sleep(60 * time.Millisecond) // the server's last words arrive
			}
			if n := commands.Load(); n != 3 {
				t.Fatalf("the server ran %d commands, want 3", n)
			}
		})
	}
}

func TestIdleConnectionsAreClosedWithoutAnotherRequest(t *testing.T) {
	addr, _, gone := idleServer(t, func(net.Conn) {})
	r := &Runner{Docker: &fakeInspector{resp: inspectForAddr(addr, "pw")}, idleTTL: 40 * time.Millisecond}
	t.Cleanup(r.Close)
	exec := func() {
		t.Helper()
		if _, err := r.Exec(context.Background(), pingReq("c1", "PING")); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(what string) {
		t.Helper()
		select {
		case <-gone:
		case <-time.After(5 * time.Second):
			t.Fatalf("the connection stayed open %s", what)
		}
	}
	exec()
	wait("after its idle time")
	r.mu.Lock()
	r.idleTTL = time.Hour
	r.mu.Unlock()
	r.Close()
	exec()
	wait("although the runner is closed")
}
