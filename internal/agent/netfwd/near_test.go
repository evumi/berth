package netfwd

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

func dialEcho(t *testing.T, l netip.AddrPort, n int) {
	t.Helper()
	for i := range n {
		c, err := net.Dial("tcp", l.String())
		if err != nil {
			t.Fatal(err)
		}
		if err := echo(t, c, "hi"); err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		_ = c.Close()
	}
}

// Backends in the client's region are dialled first, round robin among them; the others get
// nothing while one of them answers.
func TestNearBackendsFirst(t *testing.T) {
	near1, near2 := newFakeRedis(t, "master", ""), newFakeRedis(t, "master", "")
	far1, far2, far3 := newFakeRedis(t, "master", ""), newFakeRedis(t, "master", ""), newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	// The far backends sort first, as the panel's address order can put them: a round-robin
	// start taken over all five would give the first near backend four connections in five.
	spec := RouteSpec{Key: "e|svc|5432", Listen: l,
		Backends: []netip.AddrPort{far1.addr(), far2.addr(), far3.addr(), near1.addr(), near2.addr()},
		Near:     []netip.AddrPort{near1.addr(), near2.addr()}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	const n = 20
	dialEcho(t, l, n)
	if got := far1.accepted.Load() + far2.accepted.Load() + far3.accepted.Load(); got != 0 {
		t.Fatalf("the far backends took %d connections while the near ones were up", got)
	}
	a, b := near1.accepted.Load(), near2.accepted.Load()
	if a+b != n || a < n/2-1 || a > n/2+1 {
		t.Fatalf("round robin among the near backends: %d, %d of %d", a, b, n)
	}
}

// With every near backend down the far one serves, without trying the near ones again while
// they are marked down; the failure shows in the dial errors.
func TestNearBackendsFailOverToFar(t *testing.T) {
	far := newFakeRedis(t, "master", "")
	dead1, dead2 := freeAddr(t), freeAddr(t)
	tm := fast
	tm.DownFor = time.Minute
	f := New(Config{Timing: tm})
	defer f.Close()
	l := freeAddr(t)
	spec := RouteSpec{Key: "e|svc|5432", Listen: l, Backends: []netip.AddrPort{dead1, dead2, far.addr()}, Near: []netip.AddrPort{dead1, dead2}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	dialEcho(t, l, 6)
	if far.accepted.Load() != 6 {
		t.Fatalf("far accepted %d of 6 connections", far.accepted.Load())
	}
	if st := f.Stats(); len(st) != 1 || st[0].DialErrors != 2 {
		t.Fatalf("the near backends are tried once each and then skipped while down: %+v", st)
	}
}

// A near backend that was down and is tried again once its mark expires is preferred again.
func TestNearBackendReturnsAfterDownTime(t *testing.T) {
	far := newFakeRedis(t, "master", "")
	near := newFakeRedis(t, "master", "")
	nearAddr := near.addr()
	near.close() // down now
	tm := fast
	tm.DownFor = 100 * time.Millisecond
	f := New(Config{Timing: tm})
	defer f.Close()
	l := freeAddr(t)
	spec := RouteSpec{Key: "e|svc|5432", Listen: l, Backends: []netip.AddrPort{nearAddr, far.addr()}, Near: []netip.AddrPort{nearAddr}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	dialEcho(t, l, 1)
	if far.accepted.Load() != 1 {
		t.Fatalf("far accepted %d", far.accepted.Load())
	}
	// The near backend comes back on the same address.
	ln, err := net.Listen("tcp", nearAddr.String())
	if err != nil {
		t.Skipf("address taken: %v", err)
	}
	back := &fakeRedis{ln: ln, role: near.role, clients: map[net.Conn]bool{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			back.accepted.Add(1)
			back.mu.Lock()
			back.clients[c] = true
			back.mu.Unlock()
			go back.serve(c)
		}
	}()
	defer back.close()
	time.Sleep(150 * time.Millisecond)
	dialEcho(t, l, 4)
	if back.accepted.Load() != 4 {
		t.Fatalf("the recovered near backend took %d of 4 connections", back.accepted.Load())
	}
}
