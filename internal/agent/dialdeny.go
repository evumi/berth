package agent

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netguard"
)

// Host-side dials (git clones, S3 uploads) with --allow-private-dials may reach the LAN and the
// mesh, but never other tenants' containers: the node's Docker bridge subnets (Berth networks,
// buildkitd networks, docker0) and the published-port range on the mesh and on the LAN backend
// ranges, where every node publishes container ports, are refused whatever the policy.

// defaultPublishedPorts is Docker's ephemeral range (net.ipv4.ip_local_port_range default),
// which the mesh ACL opens between nodes.
var defaultPublishedPorts = [2]uint16{32768, 60999}

type networkLister interface {
	NetworkList(ctx context.Context, opts client.NetworkListOptions) (client.NetworkListResult, error)
}

// NewDialDenyList returns the deny list for host-side dials, loaded from the local Docker
// daemon on demand. cfg supplies the backend address and --backend-cidr.
func NewDialDenyList(cfg Config) (*netguard.DenyList, error) {
	cli, err := cfg.Engine.NewClient()
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return newDialDenyList(cli, cfg.BackendIP, cfg.BackendCIDR, localPortRange), nil
}

func newDialDenyList(nl networkLister, backendIP, backendCIDR string, ports func() [2]uint16) *netguard.DenyList {
	return &netguard.DenyList{Load: func(ctx context.Context) ([]netguard.Rule, error) {
		return dialDenyRules(ctx, nl, backendIP, backendCIDR, ports())
	}}
}

func dialDenyRules(ctx context.Context, nl networkLister, backendIP, backendCIDR string, ports [2]uint16) ([]netguard.Rule, error) {
	res, err := nl.NetworkList(ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("driver", "bridge")})
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	var rules []netguard.Rule
	for _, n := range res.Items {
		br := n.Options[docker.BridgeNameOption]
		if !engineDefaultNetwork(n.Name, br) && !strings.HasPrefix(n.Name, "berth-") &&
			!strings.HasPrefix(br, docker.BridgePrefix) && !strings.HasPrefix(br, docker.SandboxBridgePrefix) {
			continue
		}
		for _, c := range n.IPAM.Config {
			if c.Subnet.IsValid() {
				rules = append(rules, netguard.Rule{Prefix: c.Subnet.Masked()})
			}
		}
	}
	published := append([]netip.Prefix(nil), eastwest.DefaultMeshRanges...)
	if lan, _, err := backendRanges(backendIP, backendCIDR, hostPrefixes); err == nil {
		published = append(published, lan...)
	}
	for _, p := range published {
		rules = append(rules, netguard.Rule{Prefix: p, MinPort: ports[0], MaxPort: ports[1]})
	}
	return rules, nil
}

var (
	v4CompatPrefix   = netip.MustParsePrefix("::/96")
	nat64WellKnown   = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalPrefix = netip.MustParsePrefix("64:ff9b:1::/48")
	sixTo4Prefix     = netip.MustParsePrefix("2002::/16")

	sandboxDeniedV4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("168.63.129.16/32"), // Azure WireServer
		netip.MustParsePrefix("169.254.0.0/16"),   // link-local / cloud IMDS
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
	}
	sandboxDeniedV6Prefixes = []netip.Prefix{
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("fec0::/10"),
		netip.MustParsePrefix("fd00:ec2::254/128"),
		netip.MustParsePrefix("ff00::/8"),
	}
)

// extractEmbeddedIPv4 extracts the embedded IPv4 address from IPv4-mapped (::ffff:0:0/96),
// IPv4-compatible (::/96), NAT64 (64:ff9b::/96, 64:ff9b:1::/48), and 6to4 (2002::/16) IPv6
// addresses so denied IPv4 ranges (WireServer, link-local, loopback, RFC1918, CGNAT) cannot be
// bypassed via IPv6 transition encodings (H7).
func extractEmbeddedIPv4(ip netip.Addr) (netip.Addr, bool) {
	if !ip.IsValid() {
		return netip.Addr{}, false
	}
	ip = ip.WithZone("")
	if ip.Is4In6() {
		return ip.Unmap(), true
	}
	if !ip.Is6() {
		return netip.Addr{}, false
	}
	b := ip.As16()
	switch {
	case v4CompatPrefix.Contains(ip), nat64WellKnown.Contains(ip), nat64LocalPrefix.Contains(ip):
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	case sixTo4Prefix.Contains(ip):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	}
	return netip.Addr{}, false
}

// isDeniedSandboxAddr reports whether ip (or its embedded IPv4 address for transition prefixes)
// falls into any non-public, link-local, loopback, RFC1918, CGNAT, or cloud metadata range.
func isDeniedSandboxAddr(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	if v4, ok := extractEmbeddedIPv4(ip); ok {
		if isDeniedSandboxV4(v4) {
			return true
		}
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is4() {
		return isDeniedSandboxV4(ip)
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	for _, p := range sandboxDeniedV6Prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func isDeniedSandboxV4(ip netip.Addr) bool {
	if !ip.IsValid() || !ip.Is4() {
		return true
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	for _, p := range sandboxDeniedV4Prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// engineDefaultNetwork reports whether a network is an engine's default bridge (Docker's
// "bridge" on docker0, Podman's "podman" on podman0). Both are denied whichever engine the
// node runs: a node being migrated can have both.
func engineDefaultNetwork(name, bridge string) bool {
	for _, k := range []engine.Kind{engine.Docker, engine.Podman} {
		if n, br := k.DefaultNetwork(); name == n || bridge == br {
			return true
		}
	}
	return false
}

// localPortRange is the range Docker allocates published ports from, widened to the default
// so a node with a custom range still covers peers that kept it.
func localPortRange() [2]uint16 {
	r := defaultPublishedPorts
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return r
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return r
	}
	lo, err1 := strconv.ParseUint(f[0], 10, 16)
	hi, err2 := strconv.ParseUint(f[1], 10, 16)
	if err1 != nil || err2 != nil || lo == 0 || lo > hi {
		return r
	}
	r[0] = min(r[0], uint16(lo))
	r[1] = max(r[1], uint16(hi))
	return r
}
