package netfwd

import (
	"net"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"
)

// restoredKeylessTLS returns a forwarder restored from a handoff that carried a TLS route:
// the route waits for its key, which the agent sends later.
func restoredKeylessTLS(t *testing.T) *Forwarder {
	t.Helper()
	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast})
	c, k, _ := testCert(t, "one")
	spec := RouteSpec{Key: "k", Listen: freeAddr(t), Backends: []netip.AddrPort{m0.addr()}, TLS: &TLSSpec{CertPEM: c, KeyPEM: k}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	files, state, err := f.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	g, err := Restore(Config{Timing: fast}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// A second upgrade before the agent re-sent the key must not hang the handoff (the old
// process would hold the listeners forever).
func TestHandoffOfRestoredTLSRouteWithoutKey(t *testing.T) {
	g := restoredKeylessTLS(t)
	done := make(chan struct{})
	go func() {
		files, _, _ := g.Handoff()
		for _, f := range files {
			_ = f.Close()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Handoff hangs on a restored TLS route that has no certificate yet")
	}
}

// Removing such a route ends its accept loop.
func TestRemovedRestoredTLSRouteWithoutKeyStopsServing(t *testing.T) {
	g := restoredKeylessTLS(t)
	defer g.Close()
	if err := g.Apply(nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		if !strings.Contains(string(buf[:n]), "(*tlsState).wait") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("serve goroutine still waits for a certificate after its route was removed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A connection held for a Redis master ends when its route is removed, instead of looping
// on the stopped tracker until the hold runs out.
func TestHeldRedisConnectionEndsWithRoute(t *testing.T) {
	r1 := newFakeRedis(t, "slave", "")
	r2 := newFakeRedis(t, "slave", "")
	tm := fast
	tm.Hold = 5 * time.Second
	f := New(Config{Timing: tm})
	defer f.Close()
	l := freeAddr(t)
	if err := f.Apply([]RouteSpec{{Key: "r", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{r1.addr(), r2.addr()}}}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // the probes answer "slave": no master
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(100 * time.Millisecond)
	if err := f.Apply(nil); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("held connection answered")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("held connection still open 1 s after its route was removed (the hold is 5 s)")
	}
}
