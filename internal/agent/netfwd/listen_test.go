package netfwd

import (
	"net"
	"net/netip"
	"strconv"
	"testing"
)

// The external port's [::] listener must not name the IPv6 family: with no IPv6 in the kernel
// that socket cannot be created. Without an address Go picks dual stack, or IPv4.
func TestListenAddrIPv6WildcardIsFamilyFree(t *testing.T) {
	for in, want := range map[string]string{
		"[::]:6380":       ":6380",
		"0.0.0.0:6380":    "0.0.0.0:6380",
		"198.18.0.5:6379": "198.18.0.5:6379",
		"[fd00::1]:6379":  "[fd00::1]:6379",
	} {
		if got := listenAddr(netip.MustParseAddrPort(in)); got != want {
			t.Errorf("listenAddr(%s) = %q, want %q", in, got, want)
		}
	}
	// And it is still the wildcard: reachable over IPv4 (and IPv6 where the host has it).
	f := New(Config{Timing: fast})
	defer f.Close()
	ln, err := f.listen(RouteSpec{Key: "x", Listen: netip.AddrPortFrom(netip.IPv6Unspecified(), 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	c, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("IPv4 to the wildcard listener: %v", err)
	}
	_ = c.Close()
	if !listensOn(ln, netip.AddrPortFrom(netip.IPv6Unspecified(), uint16(port))) {
		t.Fatal("listensOn rejects the wildcard listener (a handoff would drop it)")
	}
}
