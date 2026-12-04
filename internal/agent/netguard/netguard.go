// Package netguard decides which addresses the agent host itself may dial on behalf of a tenant
// (git clones, backup uploads). The checks run in the dialer's Control hook, on the address
// actually being connected to, so DNS rebinding and redirects cannot get around them.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

// ErrNotAllowed is the only thing a refused dial says about the address.
var ErrNotAllowed = errors.New("address not allowed")

// Policy is the set of addresses a dial may reach. The zero value allows only public unicast
// addresses that are not this host's own.
type Policy struct {
	// AllowPrivate also allows RFC 1918, CGNAT (the 100.64/10 mesh) and IPv6 ULA addresses,
	// for self-hosted forges and S3 endpoints on the LAN or mesh. Loopback, link-local,
	// metadata addresses and the host's own addresses stay refused.
	AllowPrivate bool
	// AllowLocal allows everything, including loopback and the host itself. Tests only.
	AllowLocal bool
	// HostAddrs lists this host's addresses. Nil: the interface addresses.
	HostAddrs func() ([]netip.Addr, error)
	// Deny lists addresses refused even with AllowPrivate: the node's Docker bridge subnets
	// (other orgs' containers) and the published-port range on the mesh and LAN backend
	// ranges (other nodes' containers); the agent supplies a DenyList. An error means
	// the list is not known yet: private addresses are then refused as if AllowPrivate were off.
	Deny func() ([]Rule, error)
}

// Rule refuses Prefix on every port, or only on MinPort..MaxPort when MaxPort is set.
type Rule struct {
	Prefix           netip.Prefix
	MinPort, MaxPort uint16
}

func (r Rule) refuses(ip netip.Addr, port int) bool {
	if !r.Prefix.Contains(ip) {
		return false
	}
	if r.MaxPort == 0 {
		return true
	}
	// port < 0: unknown (Check); the dial is checked again with its port.
	return port >= int(r.MinPort) && port <= int(r.MaxPort)
}

// DenyList is a Deny source that loads its rules on demand: a dial uses rules at most MaxAge
// old, so a network created a moment ago is already refused. When a load fails, rules loaded
// within the last minute stay in force; older or none make Rules fail (private refused).
type DenyList struct {
	Load   func(ctx context.Context) ([]Rule, error)
	MaxAge time.Duration // default 2 s

	mu    sync.Mutex
	rules []Rule
	at    time.Time
	now   func() time.Time // tests
}

const denyListStale = time.Minute

// Rules implements Policy.Deny.
func (d *DenyList) Rules() ([]Rule, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now
	if d.now != nil {
		now = d.now
	}
	maxAge := d.MaxAge
	if maxAge <= 0 {
		maxAge = 2 * time.Second
	}
	t := now()
	if !d.at.IsZero() && t.Sub(d.at) < maxAge {
		return d.rules, nil
	}
	if d.Load == nil {
		return nil, errors.New("netguard: deny list has no loader")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rules, err := d.Load(ctx)
	if err != nil {
		if !d.at.IsZero() && t.Sub(d.at) < denyListStale {
			return d.rules, nil
		}
		return nil, fmt.Errorf("netguard: deny list: %w", err)
	}
	d.rules, d.at = rules, t
	return rules, nil
}

var (
	// always refused (besides loopback, link-local, multicast and unspecified)
	reserved = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("168.63.129.16/32"),   // Azure WireServer (metadata/VM agent)
		netip.MustParsePrefix("192.0.0.0/24"),       // IETF protocol assignments
		netip.MustParsePrefix("198.18.0.0/15"),      // benchmarking
		netip.MustParsePrefix("240.0.0.0/4"),        // reserved, broadcast
		netip.MustParsePrefix("100::/64"),           // discard
		netip.MustParsePrefix("64:ff9b:1::/48"),     // RFC 8215 local-use NAT64
		netip.MustParsePrefix("2001:db8::/32"),      // documentation
		netip.MustParsePrefix("fec0::/10"),          // site-local (deprecated)
		netip.MustParsePrefix("::/96"),              // IPv4-compatible
		netip.MustParsePrefix("2001:10::/28"),       // ORCHID
		netip.MustParsePrefix("100.100.100.200/32"), // Alibaba Cloud metadata (inside CGNAT)
		netip.MustParsePrefix("fd00:ec2::254/128"),  // AWS IMDS over IPv6 (inside ULA)
	}
	// refused unless AllowPrivate
	private = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("100.64.0.0/10"), // CGNAT, the Tailscale/Headscale mesh
		netip.MustParsePrefix("fc00::/7"),      // ULA, incl. the mesh's fd7a:115c:a1e0::/48
	}
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local = netip.MustParsePrefix("64:ff9b:1::/48")
	sixTo4     = netip.MustParsePrefix("2002::/16")
)

// Check reports whether ip may be dialled (port-ranged Deny rules need CheckAddrPort).
func (p Policy) Check(ip netip.Addr) error { return p.check(ip, -1) }

// CheckAddrPort reports whether ap may be dialled.
func (p Policy) CheckAddrPort(ap netip.AddrPort) error { return p.check(ap.Addr(), int(ap.Port())) }

func (p Policy) check(ip netip.Addr, port int) error {
	if p.AllowLocal {
		return nil
	}
	if !ip.IsValid() {
		return ErrNotAllowed
	}
	ip = ip.Unmap().WithZone("")
	if err := p.checkOne(ip, port); err != nil {
		return err
	}
	// IPv6 forms that carry an IPv4 address the host may route to
	if ip.Is6() {
		b := ip.As16()
		if nat64.Contains(ip) || nat64Local.Contains(ip) {
			return p.checkOne(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), port)
		}
		if sixTo4.Contains(ip) {
			return p.checkOne(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), port)
		}
	}
	return nil
}

func (p Policy) checkOne(ip netip.Addr, port int) error {
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return ErrNotAllowed
	}
	for _, r := range reserved {
		if r.Contains(ip) {
			return ErrNotAllowed
		}
	}
	allowPrivate := p.AllowPrivate
	if p.Deny != nil {
		rules, err := p.Deny()
		if err != nil {
			allowPrivate = false
		}
		for _, r := range rules {
			if r.refuses(ip, port) {
				return ErrNotAllowed
			}
		}
	}
	if !allowPrivate {
		for _, r := range private {
			if r.Contains(ip) {
				return ErrNotAllowed
			}
		}
	}
	hosts := p.HostAddrs
	if hosts == nil {
		hosts = interfaceAddrs
	}
	own, err := hosts()
	if err != nil {
		return ErrNotAllowed // cannot tell; fail closed
	}
	for _, h := range own {
		if h.Unmap().WithZone("") == ip {
			return ErrNotAllowed
		}
	}
	return nil
}

// Control is a net.Dialer.ControlContext hook enforcing p.
func (p Policy) Control(_ context.Context, _ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return ErrNotAllowed
	}
	return p.CheckAddrPort(ap)
}

// Sanitize replaces an error caused by a refused dial with ErrNotAllowed alone, so the message
// does not echo the resolved address; other errors pass through.
func Sanitize(err error) error {
	if err != nil && errors.Is(err, ErrNotAllowed) {
		return ErrNotAllowed
	}
	return err
}

func interfaceAddrs() ([]netip.Addr, error) {
	as, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(as))
	for _, a := range as {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr())
		}
	}
	return out, nil
}
