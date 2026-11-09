package netfwd

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"
)

// A session whose registration is refused (the master changed between the dial and the
// registration, as with every failover and reconnecting clients) must leave nothing behind: a
// later Handoff must not wait for a session that never ran.
func TestRefusedRegistrationDoesNotHangHandoff(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	other := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast})
	l := freeAddr(t)
	spec := RouteSpec{Key: "e|r|6379", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{m0.addr()}, Primary: m0.addr()}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "master", 2*time.Second, func() bool { return f.Stats()[0].MasterKnown })
	f.mu.Lock()
	r := f.routes[spec.Key]
	f.mu.Unlock()
	// A session sent to a member that is not the master any more.
	cc, err := net.Dial("tcp", other.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	sc, err := net.Dial("tcp", other.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(cc.(*net.TCPConn), sc.(*net.TCPConn), &member{addr: other.addr()})
	if r.register(s) {
		t.Fatal("registered a session of a member that is not the master")
	}
	s.close() // what handle and resume do with a refused session
	r.mu.Lock()
	n := len(r.sessions)
	r.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d sessions left after a refused registration", n)
	}
	done := make(chan struct{})
	go func() {
		files, _, err := f.Handoff()
		if err != nil {
			t.Error(err)
		}
		for _, fl := range files {
			fl.Close()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Handoff hangs on a session that never ran")
	}
}

// Two members report master (the panel reordered them, or an old primary came back still
// claiming it): when the chosen master changes, the previous one's sessions are closed, so no
// client keeps writing to it while new ones go to the other.
func TestChosenMasterChangeClosesPreviousSessions(t *testing.T) {
	a := newFakeRedis(t, "master", "")
	b := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	spec := RouteSpec{Key: "e|r|6379", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{a.addr(), b.addr()}, Primary: a.addr()}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	rt := f.routes[spec.Key].redis.rt
	f.mu.Unlock()
	// Both have answered master (not just the recorded primary standing in), so the session
	// below goes to a whatever a probe under load does next.
	waitFor(t, "both masters", 5*time.Second, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.members[a.addr()].master && rt.members[b.addr()].master
	})
	if m, _ := rt.Peek(); m != a.addr() {
		t.Fatalf("master %v, want %v", m, a.addr())
	}
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := echo(t, c, "on-a"); err != nil {
		t.Fatal(err)
	}
	spec.Redis = &RedisSpec{Members: []netip.AddrPort{b.addr(), a.addr()}, Primary: b.addr()}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "master b", 2*time.Second, func() bool { return f.Stats()[0].Master == b.addr().String() })
	if err := echo(t, c, "still-on-a"); err == nil {
		t.Fatal("a session stayed on the previous master after the chosen one changed")
	}
}

// The recorded primary stands in while its probe cannot authenticate; once another member
// answers master, the stand-in's sessions are closed even though its own probe never settles.
func TestStandInWithAuthErrorsClosedWhenAnotherIsMaster(t *testing.T) {
	a := newFakeRedis(t, "master", "other-password") // the probe cannot log in here
	b := newFakeRedis(t, "slave", "pw")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	spec := RouteSpec{Key: "e|r|6379", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{a.addr(), b.addr()}, Primary: a.addr(), User: "u", Password: "pw"}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	auth(t, c, "other-password")
	if err := echo(t, c, "on-stand-in"); err != nil {
		t.Fatal(err)
	}
	b.role.Store("master")
	waitFor(t, "master b", 2*time.Second, func() bool { return f.Stats()[0].Master == b.addr().String() })
	if err := echo(t, c, "still-on-stand-in"); err == nil {
		t.Fatal("the stand-in's session survived another member becoming the master")
	}
}

// Stats only reads: it does not mark the recorded primary as a stand-in (whose sessions would
// then be closed when it answers otherwise).
func TestStatsDoesNotTouchTracker(t *testing.T) {
	dead := freeAddr(t)
	f := New(Config{Timing: fast})
	defer f.Close()
	spec := RouteSpec{Key: "e|r|6379", Listen: freeAddr(t), Redis: &RedisSpec{Members: []netip.AddrPort{dead}, Primary: dead}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	if st := f.Stats(); len(st) != 1 || !st[0].MasterKnown {
		t.Fatalf("stats %+v", st)
	}
	f.mu.Lock()
	rt := f.routes[spec.Key].redis.rt
	f.mu.Unlock()
	rt.mu.Lock()
	si := rt.members[dead].standIn
	rt.mu.Unlock()
	if si {
		t.Fatal("Stats marked the recorded primary as a stand-in")
	}
}

// A master whose dial fails at once (connection refused) is not redialled in a busy loop while
// a new connection waits for one.
func TestNoBusyRedial(t *testing.T) {
	dead := freeAddr(t) // nothing listens: refused at once
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	spec := RouteSpec{Key: "e|r|6379", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{dead}, Primary: dead}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	b := make([]byte, 1)
	_, _ = c.Read(b) // closed after Hold (600 ms)
	if n := f.Stats()[0].DialErrors; n > 20 {
		t.Fatalf("%d dials within the hold: a busy loop", n)
	}
}

// The recorded primary stands in at start; another member that also claims master answers its
// probe first. The primary is first in the panel's order, so once it answers master it is the
// choice: the sessions it stood in for must not be closed by the other member's earlier answer.
func TestStandInFirstInOrderNotClosedByEarlierAnswerOfLaterMaster(t *testing.T) {
	a := newFakeRedis(t, "master", "")
	b := newFakeRedis(t, "master", "")
	release := make(chan struct{})
	var lost []netip.AddrPort
	var mu sync.Mutex
	rt := NewRedisTracker(TrackerConfig{Timing: fast,
		Dial: func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
			if addr == a.addr() {
				select { // the primary's first probe is slow
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr.String())
		},
		Lost: func(x netip.AddrPort) { mu.Lock(); lost = append(lost, x); mu.Unlock() },
	}, RedisSpec{Members: []netip.AddrPort{a.addr(), b.addr()}, Primary: a.addr()})
	defer rt.Stop()
	if m, ok := rt.Master(); !ok || m != a.addr() {
		t.Fatalf("stand-in %v %v", m, ok)
	}
	waitFor(t, "b probed", 2*time.Second, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.members[b.addr()].master
	})
	if m, _ := rt.Master(); m != a.addr() {
		t.Fatalf("master %v while the primary's first probe is in flight, want %v", m, a.addr())
	}
	close(release)
	waitFor(t, "a probed", 2*time.Second, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.members[a.addr()].master
	})
	time.Sleep(3 * fast.ProbeInterval)
	if m, _ := rt.Master(); m != a.addr() {
		t.Fatalf("master %v, want %v", m, a.addr())
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(lost, a.addr()) {
		t.Fatalf("the primary's sessions were closed: lost %v", lost)
	}
}
