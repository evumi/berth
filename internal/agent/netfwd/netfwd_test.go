package netfwd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRedis speaks enough RESP for the probes and for clients: AUTH, ROLE, PING, ECHO and
// SUBSCRIBE (which just blocks). Its role can be switched at run time.
type fakeRedis struct {
	ln       net.Listener
	role     atomic.Value // string
	link     atomic.Value // string: a replica's replication link state in ROLE ("connected")
	pass     string
	mu       sync.Mutex
	clients  map[net.Conn]bool
	accepted atomic.Int64
}

func newFakeRedis(t *testing.T, role, pass string) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRedis{ln: ln, pass: pass, clients: map[net.Conn]bool{}}
	f.role.Store(role)
	f.link.Store("connected")
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.accepted.Add(1)
			f.mu.Lock()
			f.clients[c] = true
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { f.close() })
	return f
}

func (f *fakeRedis) addr() netip.AddrPort { return netip.MustParseAddrPort(f.ln.Addr().String()) }

func (f *fakeRedis) close() {
	_ = f.ln.Close()
	f.mu.Lock()
	for c := range f.clients {
		_ = c.Close()
	}
	f.mu.Unlock()
}

// open counts client connections still open on the server side (probes included).
func (f *fakeRedis) open() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.clients)
}

func (f *fakeRedis) serve(c net.Conn) {
	defer func() {
		f.mu.Lock()
		delete(f.clients, c)
		f.mu.Unlock()
		_ = c.Close()
	}()
	r := bufio.NewReader(c)
	authed := f.pass == ""
	for {
		args, err := readCommand(r)
		if err != nil {
			return
		}
		cmd := strings.ToUpper(args[0])
		var out string
		switch {
		case cmd == "AUTH":
			if args[len(args)-1] == f.pass {
				authed, out = true, "+OK\r\n"
			} else {
				out = "-WRONGPASS invalid username-password pair\r\n"
			}
		case !authed:
			out = "-NOAUTH Authentication required.\r\n"
		case cmd == "ROLE":
			role := f.role.Load().(string)
			if role == "master" {
				out = fmt.Sprintf("*3\r\n$%d\r\n%s\r\n:0\r\n*0\r\n", len(role), role)
			} else {
				link := f.link.Load().(string)
				out = fmt.Sprintf("*5\r\n$%d\r\n%s\r\n$9\r\n127.0.0.1\r\n:6379\r\n$%d\r\n%s\r\n:0\r\n", len(role), role, len(link), link)
			}
		case cmd == "PING":
			out = "+PONG\r\n"
		case cmd == "ECHO" && len(args) == 2:
			out = fmt.Sprintf("$%d\r\n%s\r\n", len(args[1]), args[1])
		case cmd == "SUBSCRIBE":
			out = "*3\r\n$9\r\nsubscribe\r\n$1\r\nc\r\n:1\r\n"
		default:
			out = "-ERR unknown\r\n"
		}
		if _, err := io.WriteString(c, out); err != nil {
			return
		}
	}
}

func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || line[0] != '*' {
		return nil, errors.New("bad command")
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || n < 1 {
		return nil, errors.New("bad count")
	}
	out := make([]string, 0, n)
	for range n {
		h, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		l, err := strconv.Atoi(strings.TrimSpace(h[1:]))
		if err != nil {
			return nil, err
		}
		b := make([]byte, l+2)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		out = append(out, string(b[:l]))
	}
	return out, nil
}

func encode(args ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return b.String()
}

func freeAddr(t *testing.T) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := netip.MustParseAddrPort(ln.Addr().String())
	_ = ln.Close()
	return a
}

var fast = Timing{ProbeInterval: 20 * time.Millisecond, ProbeTimeout: 500 * time.Millisecond, Hold: 600 * time.Millisecond,
	DialTimeout: 500 * time.Millisecond, FinTimeout: 300 * time.Millisecond}

func echo(t *testing.T, c net.Conn, msg string) error {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, encode("ECHO", msg)); err != nil {
		return err
	}
	r := bufio.NewReader(c)
	h, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.HasPrefix(h, "$") {
		return fmt.Errorf("reply %q", h)
	}
	b := make([]byte, len(msg)+2)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	if string(b[:len(msg)]) != msg {
		return fmt.Errorf("echo %q", b)
	}
	return nil
}

func auth(t *testing.T, c net.Conn, pass string) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, encode("AUTH", pass)); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 5)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "+OK\r\n" {
		t.Fatalf("auth: %q %v", b, err)
	}
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOrdinaryRouteRoundRobinAndRetry(t *testing.T) {
	a := newFakeRedis(t, "master", "")
	b := newFakeRedis(t, "master", "")
	dead := freeAddr(t)
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	if err := f.Apply([]RouteSpec{{Key: "e|svc|6379", Listen: l, Backends: []netip.AddrPort{dead, a.addr(), b.addr()}}}); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		c, err := net.Dial("tcp", l.String())
		if err != nil {
			t.Fatal(err)
		}
		if err := echo(t, c, "hi"); err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		_ = c.Close()
	}
	if a.accepted.Load() == 0 || b.accepted.Load() == 0 {
		t.Fatalf("round robin: a=%d b=%d", a.accepted.Load(), b.accepted.Load())
	}
	st := f.Stats()
	if len(st) != 1 || st[0].DialErrors == 0 {
		t.Fatalf("the dead backend was never tried: %+v", st)
	}
}

func TestRedisRouteFollowsMaster(t *testing.T) {
	m0 := newFakeRedis(t, "slave", "pw")
	m1 := newFakeRedis(t, "master", "pw")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	spec := RouteSpec{Key: "e|redis|6379", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{m0.addr(), m1.addr()}, User: "berth-probe", Password: "pw", Primary: m0.addr()}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "master known", 2*time.Second, func() bool { st := f.Stats(); return st[0].Master == m1.addr().String() })
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	auth(t, c, "pw")
	if err := echo(t, c, "x"); err != nil {
		t.Fatal(err)
	}
	// m1 is demoted and m0 promoted (FAILOVER): the session on m1 is closed within a few probes
	// and a new connection lands on m0.
	start := time.Now()
	m1.role.Store("slave")
	m0.role.Store("master")
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the session on the demoted member is still open")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("demotion took %s to close the session", d)
	}
	before := m0.accepted.Load()
	c2, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	auth(t, c2, "pw")
	if err := echo(t, c2, "y"); err != nil {
		t.Fatal(err)
	}
	if m0.accepted.Load() == before {
		t.Fatal("the new connection did not reach the new master")
	}
}

func TestRedisRouteHoldsThenRefuses(t *testing.T) {
	m0 := newFakeRedis(t, "slave", "")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{m0.addr()}}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first probe", time.Second, func() bool { return m0.accepted.Load() > 0 })
	time.Sleep(50 * time.Millisecond)
	// No master: held for Hold, then closed.
	start := time.Now()
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected the connection to be closed")
	}
	if d := time.Since(start); d < fast.Hold-50*time.Millisecond || d > fast.Hold+time.Second {
		t.Fatalf("held for %s, want about %s", d, fast.Hold)
	}
	// A master appearing during the hold takes the waiting connection.
	c2, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	time.Sleep(100 * time.Millisecond)
	m0.role.Store("master")
	if err := echo(t, c2, "late"); err != nil {
		t.Fatalf("held connection: %v", err)
	}
}

func TestRedisPrimaryHintBeforeFirstAnswer(t *testing.T) {
	m0 := newFakeRedis(t, "master", "right")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	// Wrong credentials: no probe ever answers about the role, so the recorded primary is used.
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{m0.addr()}, User: "u", Password: "wrong", Primary: m0.addr()}}}); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// The client authenticates itself; the forwarder does not parse it.
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, encode("AUTH", "right")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || line != "+OK\r\n" {
		t.Fatalf("auth through the forwarder: %q %v", line, err)
	}
}

func TestRedisRouteUnreachableMasterClosesSessions(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{m0.addr()}}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "master", time.Second, func() bool { return f.Stats()[0].MasterKnown })
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := echo(t, c, "a"); err != nil {
		t.Fatal(err)
	}
	// Removing the member from the route (scale-down) closes its sessions.
	m1 := newFakeRedis(t, "slave", "")
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{m1.addr()}}}}); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("session on a removed master is still open")
	}
}

func TestHalfClose(t *testing.T) {
	// The backend reads until EOF, then answers and closes: a client that shuts down its write
	// side still gets the answer.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		b, _ := io.ReadAll(c)
		_, _ = c.Write([]byte("got " + string(b)))
		_ = c.Close()
	}()
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{netip.MustParseAddrPort(ln.Addr().String())}}}); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("data"))
	_ = c.(*net.TCPConn).CloseWrite()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	b, err := io.ReadAll(c)
	if err != nil || string(b) != "got data" {
		t.Fatalf("half-closed exchange: %q %v", b, err)
	}
}

func TestHalfCloseBounded(t *testing.T) {
	// After the server's FIN, a client that keeps its side open but silent is closed after
	// FinTimeout; an idle connection with both sides open is never closed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			srv <- c
		}
	}()
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{netip.MustParseAddrPort(ln.Addr().String())}}}); err != nil {
		t.Fatal(err)
	}
	idle, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	// Held to the end: an unreferenced conn can be finalized (closed) by the GC, which the idle
	// check below would read as the forwarder closing the session.
	idleSrv := <-srv
	defer idleSrv.Close()
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := <-srv
	_ = s.(*net.TCPConn).CloseWrite()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := c.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("FIN not passed on: %d %v", n, err)
	}
	// The forwarder ends the half-closed session after FinTimeout of silence.
	got := make(chan error, 1)
	go func() {
		_ = s.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err := s.Read(make([]byte, 1))
		got <- err
	}()
	select {
	case err := <-got:
		if err != io.EOF {
			t.Fatalf("server side: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("half-closed session never ended")
	}
	// The idle session, open on both sides, is untouched well past FinTimeout.
	time.Sleep(3 * fast.FinTimeout)
	_ = idle.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	var ne net.Error
	if _, err := idle.Read(make([]byte, 1)); !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("idle session was closed: %v", err)
	}
}

func TestSocketOptions(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	accepted := make(chan *net.TCPConn, 1)
	go func() {
		c, err := backend.Accept()
		if err == nil {
			accepted <- c.(*net.TCPConn)
		}
	}()
	tm := Timing{KeepAliveIdle: 7 * time.Second, KeepAliveInterval: 3 * time.Second, KeepAliveCount: 4, UserTimeout: 21 * time.Second}
	f := New(Config{Timing: tm})
	defer f.Close()
	// Both legs: the dialled one directly, the accepted one through a real route.
	out, err := f.dial(context.Background(), netip.MustParseAddrPort(backend.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	<-accepted
	checkSockopts(t, out, tm)

	var got *net.TCPConn
	var mu sync.Mutex
	l := freeAddr(t)
	f2 := New(Config{Timing: tm, Listen: func(s RouteSpec) (net.Listener, error) {
		ln, err := f.listen(s)
		if err != nil {
			return nil, err
		}
		return &spyListener{Listener: ln, got: func(c *net.TCPConn) { mu.Lock(); got = c; mu.Unlock() }}, nil
	}})
	defer f2.Close()
	if err := f2.Apply([]RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{netip.MustParseAddrPort(backend.Addr().String())}}}); err != nil {
		t.Fatal(err)
	}
	go func() {
		c, err := backend.Accept()
		if err == nil {
			accepted <- c.(*net.TCPConn)
		}
	}()
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	<-accepted
	mu.Lock()
	in := got
	mu.Unlock()
	if in == nil {
		t.Fatal("no accepted connection")
	}
	checkSockopts(t, in, tm)
}

type spyListener struct {
	net.Listener
	got func(*net.TCPConn)
}

func (l *spyListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		if tc, ok := c.(*net.TCPConn); ok {
			l.got(tc)
		}
	}
	return c, err
}
