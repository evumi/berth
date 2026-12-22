package netfwd

import (
	"crypto/tls"
	"net"
	"net/netip"
	"testing"
	"time"
)

// Connections that never start a handshake must not keep other clients, of this port or of
// another tenant's, from completing one.
func TestTLSSilentClientsDoNotHoldHandshakeSlots(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast, MaxHandshakes: 1})
	defer f.Close()
	idle, busy := freeAddr(t), freeAddr(t)
	c, k, pool := testCert(t, "one")
	route := func(key string, l netip.AddrPort, pg bool) RouteSpec {
		return RouteSpec{Key: key, Listen: l, Backends: []netip.AddrPort{m0.addr()},
			TLS: &TLSSpec{CertPEM: c, KeyPEM: k, HandshakeTimeout: 30 * time.Second, Postgres: pg}}
	}
	if err := f.Apply([]RouteSpec{route("a", idle, true), route("b", busy, false)}); err != nil {
		t.Fatal(err)
	}
	// One says nothing; one stops halfway through its first TLS record.
	for _, hello := range [][]byte{nil, {0x16, 0x03, 0x01, 0x00, 0xff, 0x01}} {
		s, err := net.Dial("tcp", idle.String())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := s.Write(hello); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		tc, err := dialTLS(busy, pool, 0)
		if err == nil {
			err = echo(t, tc, "in")
			tc.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the handshake waited behind clients that never sent theirs")
	}
}

// A resumed session skips the certificate but not the key exchange.
func TestTLSResumedHandshakeTakesASlot(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast, MaxHandshakes: 1})
	defer f.Close()
	l := freeAddr(t)
	c, k, pool := testCert(t, "one")
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{m0.addr()}, TLS: &TLSSpec{CertPEM: c, KeyPEM: k}}}); err != nil {
		t.Fatal(err)
	}
	cfg := &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", ClientSessionCache: tls.NewLRUClientSessionCache(1)}
	dial := func() *tls.Conn {
		t.Helper()
		tc, err := tls.Dial("tcp", l.String(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tc.Close() })
		if err := echo(t, tc, "in"); err != nil { // reads the session ticket along the way
			t.Fatal(err)
		}
		return tc
	}
	dial()
	f.handshakes <- struct{}{}
	free := time.AfterFunc(150*time.Millisecond, func() { <-f.handshakes })
	defer free.Stop()
	start := time.Now()
	resumed := dial()
	if !resumed.ConnectionState().DidResume {
		t.Fatal("the second session was not resumed")
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Fatalf("the resumed handshake did not wait for a slot (%v)", waited)
	}
	waitFor(t, "the slots to come back", time.Second, func() bool { return len(f.handshakes) == 0 })
}
