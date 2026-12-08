package outbound

import (
	"net"
	"net/netip"
	"slices"
	"strconv"
	"syscall"
)

// nonPublicPrefixes are the ranges a probe of a user-chosen URL must never reach: private,
// shared (CGNAT and the node mesh), loopback, link-local (cloud metadata), documentation,
// benchmarking, multicast and reserved space, plus IPv6 transition ranges that embed an IPv4
// address the panel cannot vet (NAT64, 6to4, Teredo). Stricter than DenyPrivate.
var nonPublicPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "168.63.129.16/32", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "::ffff:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
		"2002::/16", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// NonPublic reports whether ip is anything but a globally routable unicast address.
func NonPublic(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() {
		return true
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// PublicGuard refuses connections to non-public addresses (NonPublic) and to the panel host's
// own addresses. Its Control runs on every dial after DNS resolution, so neither a redirect
// nor a name that rebinds between two dials can reach an internal address.
type PublicGuard struct {
	// LocalAddrs lists the panel host's addresses (nil: the interfaces' addresses, read per
	// dial).
	LocalAddrs func() []netip.Addr
	// LocalPorts are ports allowed on the panel host's own public addresses: the ingress (80,
	// 443) serves the same answers to the internet, so a service on the control node can be
	// monitored, while every other listener of the host stays out of reach.
	LocalPorts []int
}

// Allowed reports whether a connection to ip:port may be made.
func (g PublicGuard) Allowed(ip netip.Addr, port int) bool {
	if NonPublic(ip) {
		return false
	}
	ip = ip.Unmap().WithZone("")
	local := g.LocalAddrs
	if local == nil {
		local = HostAddrs
	}
	for _, l := range local() {
		if l.Unmap().WithZone("") == ip {
			return slices.Contains(g.LocalPorts, port)
		}
	}
	return true
}

// Control is a net.Dialer.Control hook.
func (g PublicGuard) Control(_, address string, _ syscall.RawConn) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return ErrPrivateAddress
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ErrPrivateAddress
	}
	p, err := strconv.Atoi(port)
	if err != nil || !g.Allowed(ip, p) {
		return ErrPrivateAddress
	}
	return nil
}

// HostAddrs lists the panel host's interface addresses.
func HostAddrs() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr())
		}
	}
	return out
}
