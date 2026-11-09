package configsrv

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
)

// poolValkey answers AUTH, PING and SET with +OK/+PONG over either loopback TCP (a closed
// peer shows up as EOF on read, as in production) or net.Pipe (a closed peer fails the
// write). The test can close the server side of any connection to mimic a proxy idle timeout.
type poolValkey struct {
	t     *testing.T
	ln    net.Listener
	pipe  bool
	mu    sync.Mutex
	srv   []net.Conn // server ends, by dial order
	cmds  []string   // "<conn index> <command>"
	hang  bool       // close instead of answering SET (the server died mid-request)
	dials int
}

func newPoolValkey(t *testing.T, pipe bool) *poolValkey {
	f := &poolValkey{t: t, pipe: pipe}
	if pipe {
		return f
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.ln = ln
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *poolValkey) dial(ctx context.Context, _ string) (*valkey.Conn, error) {
	var cli, srv net.Conn
	if f.pipe {
		cli, srv = net.Pipe()
	} else {
		var err error
		if cli, err = net.Dial("tcp", f.ln.Addr().String()); err != nil {
			return nil, err
		}
		if srv, err = f.ln.Accept(); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	i := len(f.srv)
	f.srv = append(f.srv, srv)
	f.dials++
	f.mu.Unlock()
	f.t.Cleanup(func() { srv.Close(); cli.Close() })
	go f.serve(i, srv)
	return valkey.NewConn(ctx, cli), nil
}

func (f *poolValkey) serve(i int, c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "*") {
			return
		}
		n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
		var args []string
		for range n {
			l, err := r.ReadString('\n')
			if err != nil {
				return
			}
			size, _ := strconv.Atoi(strings.TrimSpace(l[1:]))
			buf := make([]byte, size+2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return
			}
			args = append(args, string(buf[:size]))
		}
		f.mu.Lock()
		f.cmds = append(f.cmds, strconv.Itoa(i)+" "+args[0])
		hang := f.hang
		f.mu.Unlock()
		reply := "+OK\r\n"
		switch args[0] {
		case "PING":
			reply = "+PONG\r\n"
		case "SET":
			if hang {
				return
			}
		}
		if _, err := io.WriteString(c, reply); err != nil {
			return
		}
	}
}

func (f *poolValkey) closeServer(i int) {
	f.mu.Lock()
	c := f.srv[i]
	f.mu.Unlock()
	_ = c.Close()
}

func (f *poolValkey) log() (dials int, cmds []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials, append([]string(nil), f.cmds...)
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newPoolExec(f *poolValkey, clk *fakeClock) envExec {
	s := &Server{}
	s.vpool.dial = f.dial
	s.vpool.now = clk.now
	return envExec{s, &qEntry{backend: "10.0.0.1:6379", user: "u", password: "p"}}
}

func setCmd() [][]byte { return valkey.Args("SET", "k", "v") }

func TestPoolReuseAfterIdle(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pipe       bool
		idle       time.Duration
		serverGone bool // the proxy closed the connection while it sat idle
		wantDials  int
		wantCmds   []string // after the first exchange (AUTH, SET on conn 0)
	}{
		{name: "fresh enough: reused without a PING", idle: time.Second, wantDials: 1,
			wantCmds: []string{"0 SET"}},
		{name: "idle: PING, then reused", idle: 30 * time.Second, wantDials: 1,
			wantCmds: []string{"0 PING", "0 SET"}},
		{name: "idle and closed by the server: redialed", idle: 30 * time.Second, serverGone: true, wantDials: 2,
			wantCmds: []string{"1 AUTH", "1 SET"}},
		{name: "idle and closed, net.Pipe: redialed", pipe: true, idle: 30 * time.Second, serverGone: true, wantDials: 2,
			wantCmds: []string{"1 AUTH", "1 SET"}},
		{name: "past the max idle: closed without a PING", idle: 6 * time.Minute, wantDials: 2,
			wantCmds: []string{"1 AUTH", "1 SET"}},
		{name: "closed but recently used, net.Pipe: the unsent request is retried", pipe: true, idle: time.Second, serverGone: true, wantDials: 2,
			wantCmds: []string{"1 AUTH", "1 SET"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPoolValkey(t, tc.pipe)
			clk := &fakeClock{t: time.Unix(1e9, 0)}
			x := newPoolExec(f, clk)
			ctx := context.Background()
			if _, err := x.Exec(ctx, setCmd()); err != nil {
				t.Fatal(err)
			}
			if tc.serverGone {
				f.closeServer(0)
				time.Sleep(10 * time.Millisecond) // let the FIN reach the client socket
			}
			clk.add(tc.idle)
			r, err := x.Exec(ctx, setCmd())
			if err != nil {
				t.Fatalf("second exec: %v", err)
			}
			if string(r[0].GetStr()) != "OK" {
				t.Fatalf("reply %+v", r[0])
			}
			dials, cmds := f.log()
			if dials != tc.wantDials {
				t.Fatalf("dials %d, want %d", dials, tc.wantDials)
			}
			if got := strings.Join(cmds[2:], ","); got != strings.Join(tc.wantCmds, ",") {
				t.Fatalf("commands %s, want %s", got, strings.Join(tc.wantCmds, ","))
			}
		})
	}
}

func TestPoolNoRetry(t *testing.T) {
	t.Run("the server may have run the request", func(t *testing.T) {
		// Read failed after the write went out: never retried, the SET is not idempotent.
		f := newPoolValkey(t, false)
		clk := &fakeClock{t: time.Unix(1e9, 0)}
		x := newPoolExec(f, clk)
		ctx := context.Background()
		if _, err := x.Exec(ctx, setCmd()); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.hang = true
		f.mu.Unlock()
		if _, err := x.Exec(ctx, setCmd()); err == nil {
			t.Fatal("want an error")
		}
		if dials, cmds := f.log(); dials != 1 || len(cmds) != 3 {
			t.Fatalf("dials %d, commands %v", dials, cmds)
		}
	})
	t.Run("a fresh connection is never retried", func(t *testing.T) {
		f := newPoolValkey(t, true)
		x := newPoolExec(f, &fakeClock{})
		x.s.vpool.dial = func(ctx context.Context, addr string) (*valkey.Conn, error) {
			c, err := f.dial(ctx, addr)
			if err == nil {
				f.closeServer(len(f.srv) - 1)
			}
			return c, err
		}
		if _, err := x.Exec(context.Background(), setCmd()); err == nil {
			t.Fatal("want an error")
		}
		if dials, _ := f.log(); dials != 1 {
			t.Fatalf("dials %d", dials)
		}
	})
}

func TestPoolIdleCapAndDrop(t *testing.T) {
	f := newPoolValkey(t, false)
	clk := &fakeClock{t: time.Unix(1e9, 0)}
	p := &pool{dial: f.dial, now: clk.now}
	ctx := context.Background()
	var conns []*valkey.Conn
	for range poolIdle + 2 {
		c, reused, err := p.get(ctx, "b", "u", "p")
		if err != nil || reused {
			t.Fatalf("get: %v reused=%t", err, reused)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		p.put("b", "u", c)
	}
	p.put("b", "other", conns[0]) // another user is pooled separately
	if n := len(p.idle["b|u"]); n != poolIdle {
		t.Fatalf("idle %d, want %d", n, poolIdle)
	}
	// The connections over the cap were closed.
	for _, c := range conns[poolIdle:] {
		if _, err := c.Do([]byte("PING")); err == nil {
			t.Fatal("a connection over the cap is still open")
		}
	}

	p.drop(func(k string) bool { return k == "b|other" })
	if _, ok := p.idle["b|u"]; ok {
		t.Fatal("dropped key still pooled")
	}
	if len(p.idle["b|other"]) != 1 {
		t.Fatal("kept key lost its connection")
	}
	for _, c := range conns[1:poolIdle] {
		if _, err := c.Do([]byte("PING")); err == nil {
			t.Fatal("a dropped connection is still open")
		}
	}
	if _, reused, err := p.get(ctx, "b", "u", "p"); err != nil || reused {
		t.Fatalf("get after drop: %v reused=%t", err, reused)
	}
}
