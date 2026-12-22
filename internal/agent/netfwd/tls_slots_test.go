package netfwd

import (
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
