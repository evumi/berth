//go:build linux

package netfwd

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/handover"
)

// stream sends a sequence of 8-byte counters on c and checks the sequence c receives, so any
// byte lost, repeated or reordered on the way is an error.
type stream struct {
	c          *net.TCPConn
	sent, recv atomic.Uint64 // frames
	eof        atomic.Bool   // the peer's FIN arrived
	err        atomic.Value  // error
	stopWrite  chan struct{}
	wrote      chan struct{} // closed when the writer stopped
	read       chan struct{} // closed when the reader stopped
}

func newStream(c *net.TCPConn, write bool) *stream {
	s := &stream{c: c, stopWrite: make(chan struct{}), wrote: make(chan struct{}), read: make(chan struct{})}
	go s.reader()
	if write {
		go s.writer()
	} else {
		close(s.wrote)
	}
	return s
}

func (s *stream) fail(err error) {
	s.err.CompareAndSwap(nil, err)
}

func (s *stream) Err() error {
	if e, ok := s.err.Load().(error); ok {
		return e
	}
	return nil
}

func (s *stream) writer() {
	defer close(s.wrote)
	buf := make([]byte, 8*512)
	var n uint64
	for {
		select {
		case <-s.stopWrite:
			return
		default:
		}
		for i := 0; i < 512; i++ {
			binary.BigEndian.PutUint64(buf[i*8:], n+uint64(i))
		}
		if _, err := s.c.Write(buf); err != nil {
			s.fail(fmt.Errorf("write: %w", err))
			return
		}
		n += 512
		s.sent.Store(n)
		time.Sleep(time.Millisecond)
	}
}

func (s *stream) reader() {
	defer close(s.read)
	r := bufio.NewReaderSize(s.c, 64<<10)
	var frame [8]byte
	var want uint64
	for {
		if _, err := io.ReadFull(r, frame[:]); err != nil {
			if errors.Is(err, io.EOF) {
				s.eof.Store(true)
				return
			}
			s.fail(fmt.Errorf("read after %d frames: %w", want, err))
			return
		}
		if got := binary.BigEndian.Uint64(frame[:]); got != want {
			s.fail(fmt.Errorf("frame %d carries %d", want, got))
			return
		}
		want++
		s.recv.Store(want)
	}
}

// finish stops writing and half-closes: the peer drains and sees EOF.
func (s *stream) finish() {
	close(s.stopWrite)
	<-s.wrote
	_ = s.c.CloseWrite()
}

// streamBackend runs a stream on every connection it accepts.
type streamBackend struct {
	ln    net.Listener
	conns chan *stream
}

func newStreamBackend(t *testing.T) *streamBackend {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &streamBackend{ln: ln, conns: make(chan *stream, 64)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b.conns <- newStream(c.(*net.TCPConn), true)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return b
}

func (b *streamBackend) addr() netip.AddrPort { return netip.MustParseAddrPort(b.ln.Addr().String()) }

func (b *streamBackend) next(t *testing.T) *stream {
	t.Helper()
	select {
	case s := <-b.conns:
		t.Cleanup(func() { _ = s.c.Close() })
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("backend accepted nothing")
		return nil
	}
}

// pair is a client stream through the forwarder and the backend's end of it.
type pair struct{ client, server *stream }

func dialPair(t *testing.T, addr netip.AddrPort, b *streamBackend) pair {
	t.Helper()
	c, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	cs := newStream(c.(*net.TCPConn), true)
	return pair{client: cs, server: b.next(t)}
}

func progress(t *testing.T, what string, p pair) {
	t.Helper()
	c0, s0 := p.client.recv.Load(), p.server.recv.Load()
	waitFor(t, what+" moving again", 10*time.Second, func() bool {
		return p.client.recv.Load() > c0+1000 && p.server.recv.Load() > s0+1000 || p.client.Err() != nil || p.server.Err() != nil
	})
	checkPair(t, what, p)
}

func checkPair(t *testing.T, what string, p pair) {
	t.Helper()
	if err := p.client.Err(); err != nil {
		t.Fatalf("%s, client side: %v", what, err)
	}
	if err := p.server.Err(); err != nil {
		t.Fatalf("%s, server side: %v", what, err)
	}
}

// drain ends both directions and checks every frame arrived exactly once.
func drain(t *testing.T, what string, p pair) {
	t.Helper()
	p.client.finish()
	p.server.finish()
	for _, s := range []*stream{p.client, p.server} {
		select {
		case <-s.read:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: stream did not end", what)
		}
	}
	checkPair(t, what, p)
	if p.server.recv.Load() != p.client.sent.Load() || p.client.recv.Load() != p.server.sent.Load() {
		t.Fatalf("%s: client sent %d, server got %d; server sent %d, client got %d", what,
			p.client.sent.Load(), p.server.recv.Load(), p.server.sent.Load(), p.client.recv.Load())
	}
	if !p.client.eof.Load() || !p.server.eof.Load() {
		t.Fatalf("%s: FIN not passed on", what)
	}
}

func TestHandoffRestoreInProcess(t *testing.T) {
	backend := newStreamBackend(t)
	m0 := newFakeRedis(t, "slave", "pw")
	m1 := newFakeRedis(t, "master", "pw")
	la, lr := freeAddr(t), freeAddr(t)
	redisSpec := RouteSpec{Key: "e|redis|6379", Listen: lr, Redis: &RedisSpec{Members: []netip.AddrPort{m0.addr(), m1.addr()}, User: "probe", Password: "pw", Primary: m0.addr()}}
	specs := []RouteSpec{{Key: "e|svc|80", Env: "e", Listen: la, Backends: []netip.AddrPort{backend.addr()}}, redisSpec}
	f := New(Config{Timing: fast})
	if err := f.Apply(specs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "redis master", 2*time.Second, func() bool { return f.Stats()[0].Master == m1.addr().String() })

	var pairs []pair
	for i := 0; i < 4; i++ {
		pairs = append(pairs, dialPair(t, la, backend))
	}
	// A client that finished sending: its FIN reached the backend, which keeps sending.
	half := dialPair(t, la, backend)
	half.client.finish()
	waitFor(t, "FIN at the backend", 5*time.Second, func() bool { return half.server.eof.Load() })
	rc, err := net.Dial("tcp", lr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	auth(t, rc, "pw")
	if err := echo(t, rc, "before"); err != nil {
		t.Fatal(err)
	}
	for _, p := range pairs {
		progress(t, "before handoff", p)
	}

	files, state, err := f.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(state), `"pw"`) || strings.Contains(string(state), "probe") {
		t.Fatalf("credentials in the handoff state: %s", state)
	}
	if !strings.Contains(string(state), `"up_done":true`) {
		t.Fatalf("half-close state not handed over: %s", state)
	}
	if want := 2 + 2*6; len(files) != want {
		t.Fatalf("handed over %d files, want %d", len(files), want)
	}
	f.Close() // the old object is gone; its sockets live on in files
	if err := f.Apply(specs); err == nil {
		t.Fatal("a handed-off forwarder still applies routes")
	}

	// Arrives while nobody accepts: it waits in the listen queue.
	late, err := net.Dial("tcp", la.String())
	if err != nil {
		t.Fatalf("dial during the handoff: %v", err)
	}
	defer late.Close()
	lateStream := newStream(late.(*net.TCPConn), true)
	time.Sleep(100 * time.Millisecond)

	g, err := Restore(Config{Timing: fast}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	// No credentials yet, so the probes cannot ask ROLE: the master in use before stands, not
	// the recorded primary.
	for i := 0; i < 10; i++ {
		st := g.Stats()
		if len(st) != 2 || st[0].Master != m1.addr().String() {
			t.Fatalf("restored redis route: %+v", st)
		}
		time.Sleep(fast.ProbeInterval)
	}
	if st := g.Stats(); st[1].Active != 6 {
		t.Fatalf("restored sessions: %+v", st)
	}
	latePair := pair{client: lateStream, server: backend.next(t)}
	for _, p := range append(pairs, latePair) {
		progress(t, "after restore", p)
	}
	h0 := half.client.recv.Load()
	waitFor(t, "half-closed session moving", 5*time.Second, func() bool { return half.client.recv.Load() > h0+1000 })
	if half.server.recv.Load() != half.client.sent.Load() || half.client.Err() != nil || half.server.Err() != nil {
		t.Fatalf("half-closed session: %v %v", half.client.Err(), half.server.Err())
	}
	if err := echo(t, rc, "after"); err != nil {
		t.Fatalf("redis session after restore: %v", err)
	}
	before := m1.accepted.Load()
	rc2, err := net.Dial("tcp", lr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rc2.Close()
	auth(t, rc2, "pw")
	if m1.accepted.Load() == before {
		t.Fatal("a new redis connection did not reach the master in use before")
	}
	// The panel pushes the routes (with credentials) again: nothing is disturbed.
	if err := g.Apply(specs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "probes answer", 2*time.Second, func() bool { return g.Stats()[0].MasterKnown && g.Stats()[0].Master == m1.addr().String() })
	if err := echo(t, rc, "applied"); err != nil {
		t.Fatal(err)
	}
	for i, p := range append(pairs, latePair) {
		drain(t, fmt.Sprintf("session %d", i), p)
	}
	half.server.finish()
	select {
	case <-half.client.read:
	case <-time.After(5 * time.Second):
		t.Fatal("half-closed session did not end")
	}
	if half.client.recv.Load() != half.server.sent.Load() || !half.client.eof.Load() || half.client.Err() != nil {
		t.Fatalf("half-closed session: sent %d got %d err %v", half.server.sent.Load(), half.client.recv.Load(), half.client.Err())
	}
}

// The seed stands in until the member settles it, and its sessions go when it is not the master.
func TestRestoredRedisSeedDemoted(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	m1 := newFakeRedis(t, "master", "")
	lr := freeAddr(t)
	spec := RouteSpec{Key: "r", Listen: lr, Redis: &RedisSpec{Members: []netip.AddrPort{m0.addr(), m1.addr()}, Primary: m0.addr()}}
	f := New(Config{Timing: fast})
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	// Both members answer "master"; the first in order wins once both have answered.
	waitFor(t, "probes", 2*time.Second, func() bool { return m0.accepted.Load() > 0 && m1.accepted.Load() > 0 })
	time.Sleep(5 * fast.ProbeInterval)
	waitFor(t, "master", 2*time.Second, func() bool { return f.Stats()[0].Master == m0.addr().String() })
	c, err := net.Dial("tcp", lr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := echo(t, c, "x"); err != nil {
		t.Fatal(err)
	}
	files, state, err := f.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(state), `"member":"`+m0.addr().String()+`"`) {
		t.Fatalf("redis session not handed over: %s", state)
	}
	// A failover while the agent restarts.
	m0.role.Store("slave")
	g, err := Restore(Config{Timing: fast}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the session on the demoted member survived")
	}
	waitFor(t, "new master", 2*time.Second, func() bool { return g.Stats()[0].Master == m1.addr().String() })
}

func TestRestoreDropsUnknownRoutesAndBadState(t *testing.T) {
	backend := newStreamBackend(t)
	la := freeAddr(t)
	f := New(Config{Timing: fast})
	if err := f.Apply([]RouteSpec{{Key: "a", Listen: la, Backends: []netip.AddrPort{backend.addr()}}}); err != nil {
		t.Fatal(err)
	}
	p := dialPair(t, la, backend)
	progress(t, "before", p)
	files, state, err := f.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	// The route is gone from the state: its listener and session are closed, not leaked.
	state = []byte(strings.Replace(string(state), `"route":"a"`, `"route":"gone"`, 1))
	g, err := Restore(Config{Timing: fast}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	select {
	case <-p.client.read:
	case <-time.After(5 * time.Second):
		t.Fatal("orphaned session still open")
	}
	for _, fl := range files {
		if _, err := fl.Stat(); err == nil {
			t.Fatal("restore left a file open")
		}
	}
	if g2, err := Restore(Config{}, nil, []byte("{")); err == nil || g2 == nil {
		t.Fatal("malformed state accepted")
	} else {
		g2.Close()
	}
}

// The real thing: the forwarder runs in a child process that re-executes itself through
// handover.Exec; the client and the backend, here, never notice.
func TestHandoffAcrossExec(t *testing.T) {
	switch os.Getenv("BERTH_NETFWD_EXEC_PHASE") {
	case "old":
		execOld(t)
		return
	case "new":
		execNew(t)
		return
	}
	backend := newStreamBackend(t)
	la := freeAddr(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHandoffAcrossExec$", "-test.timeout=60s", "-test.v")
	cmd.Env = append(os.Environ(), "BERTH_NETFWD_EXEC_PHASE=old", "BERTH_NETFWD_LISTEN="+la.String(), "BERTH_NETFWD_BACKEND="+backend.addr().String())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var outMu sync.Mutex
	var out strings.Builder
	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			outMu.Lock()
			out.WriteString(sc.Text() + "\n")
			outMu.Unlock()
			lines <- sc.Text()
		}
		close(lines)
	}()
	expect := func(word string) {
		t.Helper()
		timeout := time.After(20 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					outMu.Lock()
					defer outMu.Unlock()
					t.Fatalf("child ended before %s:\n%s\n%s", word, out.String(), stderr.String())
				}
				if strings.TrimSpace(l) == word {
					return
				}
			case <-timeout:
				t.Fatalf("no %s from the child", word)
			}
		}
	}
	expect("READY")
	pairs := []pair{dialPair(t, la, backend), dialPair(t, la, backend)}
	half := dialPair(t, la, backend)
	half.client.finish()
	waitFor(t, "FIN at the backend", 5*time.Second, func() bool { return half.server.eof.Load() })
	for _, p := range pairs {
		progress(t, "before exec", p)
	}
	if _, err := io.WriteString(stdin, "handoff\n"); err != nil {
		t.Fatal(err)
	}
	expect("RESTORED")
	late := dialPair(t, la, backend)
	for _, p := range append(pairs, late) {
		progress(t, "after exec", p)
	}
	h0 := half.client.recv.Load()
	waitFor(t, "half-closed session moving", 5*time.Second, func() bool { return half.client.recv.Load() > h0+1000 })
	for i, p := range append(pairs, late) {
		drain(t, fmt.Sprintf("session %d", i), p)
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		outMu.Lock()
		defer outMu.Unlock()
		t.Fatalf("child: %v\n%s\n%s", err, out.String(), stderr.String())
	}
}

func execOld(t *testing.T) {
	la := netip.MustParseAddrPort(os.Getenv("BERTH_NETFWD_LISTEN"))
	be := netip.MustParseAddrPort(os.Getenv("BERTH_NETFWD_BACKEND"))
	f := New(Config{Timing: fast})
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: la, Backends: []netip.AddrPort{be}}}); err != nil {
		t.Fatal(err)
	}
	fmt.Println("READY")
	if line, _ := bufio.NewReader(os.Stdin).ReadString('\n'); line != "handoff\n" {
		t.Fatalf("stdin: %q", line)
	}
	files, state, err := f.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	if err := handover.Stash("netfwd", files, state); err != nil {
		t.Fatal(err)
	}
	_ = os.Setenv("BERTH_NETFWD_EXEC_PHASE", "new")
	exe, _ := os.Executable()
	t.Fatal(handover.Exec(exe))
}

func execNew(t *testing.T) {
	files, state, ok := handover.Take("netfwd")
	if !ok {
		t.Fatal("nothing handed over")
	}
	g, err := Restore(Config{Timing: fast}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	handover.CloseUnused()
	fmt.Println("RESTORED")
	_, _ = io.Copy(io.Discard, os.Stdin) // until the parent is done
}

// A session whose client stopped reading cannot pause (bytes are stuck in the copy): Handoff
// closes it after HandoffWait and still passes the others on.
func TestHandoffClosesStuckSessions(t *testing.T) {
	backend := newStreamBackend(t)
	la := freeAddr(t)
	tm := fast
	tm.HandoffWait = 300 * time.Millisecond
	f := New(Config{Timing: tm})
	if err := f.Apply([]RouteSpec{{Key: "a", Listen: la, Backends: []netip.AddrPort{backend.addr()}}}); err != nil {
		t.Fatal(err)
	}
	var stuck []*stream
	for i := 0; i < 2; i++ {
		c, err := net.Dial("tcp", la.String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.(*net.TCPConn).SetReadBuffer(4096) // and never read
		stuck = append(stuck, backend.next(t))
	}
	for _, s := range stuck {
		waitFor(t, "backend blocked", 20*time.Second, func() bool {
			n := s.sent.Load()
			time.Sleep(200 * time.Millisecond)
			return s.sent.Load() == n
		})
	}
	ok := dialPair(t, la, backend)
	progress(t, "healthy", ok)
	start := time.Now()
	files, state, err := f.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("handoff took %s", d)
	}
	if n := strings.Count(string(state), `"client"`); n != 1 {
		t.Fatalf("handed over %d sessions, want 1: %s", n, state)
	}
	g, err := Restore(Config{Timing: tm}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	progress(t, "after restore", ok)
	drain(t, "healthy", ok)
}
