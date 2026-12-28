package outbound

import (
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// nonPublicPrefixes are partitioned by address family for fast lookup.
var (
	nonPublicV4 = func() []netip.Prefix {
		var out []netip.Prefix
		for _, s := range []string{
			"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "168.63.129.16/32", "169.254.0.0/16", "172.16.0.0/12",
			"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
			"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		} {
			out = append(out, netip.MustParsePrefix(s))
		}
		return out
	}()
	nonPublicV6 = func() []netip.Prefix {
		var out []netip.Prefix
		for _, s := range []string{
			"::/128", "::1/128", "::ffff:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
			"2002::/16", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
		} {
			out = append(out, netip.MustParsePrefix(s))
		}
		return out
	}()
)

// NonPublic reports whether ip is anything but a globally routable unicast address.
func NonPublic(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() {
		return true
	}
	if ip.Is4() {
		b := ip.As4()
		switch b[0] {
		case 0, 10, 127:
			return true
		case 100:
			if b[1]&0xc0 == 64 {
				return true
			}
		case 169:
			if b[1] == 254 {
				return true
			}
		case 172:
			if b[1]&0xf0 == 16 {
				return true
			}
		case 192:
			if b[1] == 168 || (b[1] == 0 && (b[2] == 0 || b[2] == 2)) || (b[1] == 88 && b[2] == 99) {
				return true
			}
		case 198:
			if b[1]&0xfe == 18 || (b[1] == 51 && b[2] == 100) {
				return true
			}
		case 203:
			if b[1] == 0 && b[2] == 113 {
				return true
			}
		case 168:
			if b[1] == 63 && b[2] == 129 && b[3] == 16 {
				return true
			}
		default:
			if b[0] >= 224 {
				return true
			}
		}
		return false
	}
	for _, p := range nonPublicV6 {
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
	// LocalAddrs lists the panel host's addresses (nil: cached interface addresses).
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

const hostAddrsTTL = 15 * time.Second

type hostAddrSnap struct {
	addrs []netip.Addr
	exp   int64 // UnixNano
}

var (
	hostAddrsCache atomic.Pointer[hostAddrSnap]
	hostAddrsMu    sync.Mutex
)

// HostAddrs lists the panel host's interface addresses, cached briefly to avoid netlink/getifaddrs
// syscalls on every outbound TCP dial while remaining fresh across network reconfigurations.
func HostAddrs() []netip.Addr {
	now := time.Now().UnixNano()
	if s := hostAddrsCache.Load(); s != nil && now < s.exp {
		return s.addrs
	}
	hostAddrsMu.Lock()
	defer hostAddrsMu.Unlock()
	if s := hostAddrsCache.Load(); s != nil && now < s.exp {
		return s.addrs
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		if s := hostAddrsCache.Load(); s != nil {
			return s.addrs
		}
		return nil
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr().Unmap().WithZone(""))
		}
	}
	hostAddrsCache.Store(&hostAddrSnap{addrs: out, exp: time.Now().Add(hostAddrsTTL).UnixNano()})
	return out
}
