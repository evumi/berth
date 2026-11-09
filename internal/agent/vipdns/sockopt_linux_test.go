//go:build linux

package vipdns

import (
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func devices(t *testing.T, s *Server, ap netip.AddrPort) (udp, tcp string) {
	t.Helper()
	s.mu.Lock()
	l := s.listeners[ap]
	s.mu.Unlock()
	if l == nil {
		t.Fatalf("no listener on %s", ap)
	}
	read := func(c any) string {
		raw, err := c.(syscall.Conn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		d, err := boundDevice(raw)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	return read(l.pc), read(l.tl)
}

// Both sockets of a gateway's listener are bound to the network's bridge, so the names are
// answered only to that bridge even when no firewall rule is in place.
func TestListenersBoundToTheBridge(t *testing.T) {
	port := freePort(t)
	gw := netip.MustParseAddr("127.0.0.1")
	ap := netip.AddrPortFrom(gw, uint16(port))
	s := New(Config{Port: port, Log: quietLog()})
	defer s.Close()
	names := map[string]netip.Addr{"redis": netip.MustParseAddr("10.1.0.5")}
	if err := s.Apply(map[string]Network{"envnet": {Gateways: []netip.Addr{gw}, Device: "lo", Names: names}}); err != nil {
		t.Fatal(err)
	}
	if u, tc := devices(t, s, ap); u != "lo" || tc != "lo" {
		t.Fatalf("bound to %q/%q, want lo", u, tc)
	}
	if r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(aQuery("redis"), ap.String()); err != nil || answerIP(t, r) != "10.1.0.5" {
		t.Fatalf("query on the bridge: %v", err)
	}
}

// A listener bound to another interface does not answer what arrives elsewhere.
func TestListenerOnAnotherDeviceIgnoresQueries(t *testing.T) {
	var other string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback == 0 {
			other = i.Name
			break
		}
	}
	if other == "" {
		t.Skip("no interface besides loopback")
	}
	port := freePort(t)
	gw := netip.MustParseAddr("127.0.0.1")
	s := New(Config{Port: port, Log: quietLog()})
	defer s.Close()
	if err := s.Apply(map[string]Network{"envnet": {Gateways: []netip.Addr{gw}, Device: other, Names: map[string]netip.Addr{"redis": netip.MustParseAddr("10.1.0.5")}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&dns.Client{Net: "tcp", Timeout: time.Second}).Exchange(aQuery("redis"), netip.AddrPortFrom(gw, uint16(port)).String()); err == nil {
		t.Fatalf("a query from lo was answered by a listener bound to %s", other)
	}
}

// Sockets restored from a process that did not bind them get bound by the next Apply, in
// place; the binding survives a handoff.
func TestRestoredListenerRebound(t *testing.T) {
	port := freePort(t)
	gw := netip.MustParseAddr("127.0.0.1")
	ap := netip.AddrPortFrom(gw, uint16(port))
	names := map[string]netip.Addr{"redis": netip.MustParseAddr("10.1.0.5")}
	old := New(Config{Port: port, Log: quietLog()})
	if err := old.Apply(map[string]Network{"envnet": {Gateways: []netip.Addr{gw}, Names: names}}); err != nil {
		t.Fatal(err)
	}
	files, state, err := old.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Restore(Config{Port: port, Log: quietLog()}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := devices(t, s, ap); u != "" {
		t.Fatalf("restored unbound socket reads %q", u)
	}
	if err := s.Apply(map[string]Network{"envnet": {Gateways: []netip.Addr{gw}, Device: "lo", Names: names}}); err != nil {
		t.Fatal(err)
	}
	if u, tc := devices(t, s, ap); u != "lo" || tc != "lo" {
		t.Fatalf("after Apply bound to %q/%q, want lo", u, tc)
	}
	files, state, err = s.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Restore(Config{Port: port, Log: quietLog()}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.mu.Lock()
	dev := s2.listeners[ap].device
	s2.mu.Unlock()
	if u, tc := devices(t, s2, ap); u != "lo" || tc != "lo" || dev != "lo" {
		t.Fatalf("after a handoff: sockets %q/%q, recorded %q", u, tc, dev)
	}
	if r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(aQuery("redis"), ap.String()); err != nil || answerIP(t, r) != "10.1.0.5" {
		t.Fatalf("query after the handoff: %v", err)
	}
}
