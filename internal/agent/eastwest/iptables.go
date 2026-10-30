package eastwest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/agent/docker"
)

// Chains the agent owns. They are rewritten as a whole on every apply (iptables-restore
// --noflush: declaring a chain flushes it, other chains are left alone), so a rule can never be
// left behind half-updated.
const (
	ChainForward = "BERTH-ISOLATION"       // jumped to from DOCKER-USER (forwarded traffic)
	ChainInput   = "BERTH-ISOLATION-INPUT" // jumped to from INPUT (traffic to the host itself)
	chainFwd     = "BERTH-ISO-FWD"
	chainIn      = "BERTH-ISO-IN"
)

// BridgePrefix names the Linux bridges of networks the agent creates (docker.EnsureNetwork sets
// com.docker.network.bridge.name), so one wildcard rule covers networks created after the last
// rewrite too. Bridges of older berth-* networks are listed one by one.
const BridgePrefix = docker.BridgePrefix

// Default address ranges no container on a Berth bridge may open connections to.
var (
	// The tailnet: Tailscale's CGNAT range and its IPv6 ULA prefix.
	DefaultMeshRanges = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}
	// Link-local, where cloud metadata services (credentials!) live, and the metadata endpoints
	// outside it: Azure's WireServer (168.63.129.16, VM agent and extension config) and AWS's
	// IPv6 instance metadata (fd00:ec2::254). DNS to them (Azure's resolver is the WireServer,
	// AWS's IPv6 one fd00:ec2::253) stays allowed by the DNS rule in front of the drops.
	linkLocal = []netip.Prefix{netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("168.63.129.16/32"), netip.MustParsePrefix("fd00:ec2::254/128")}
)

// Ports containers may still open on the host's own addresses: DNS (Docker's embedded resolver
// forwards from the container's namespace, and the host may be the upstream) and the public
// ingress ports, which are reachable from the internet anyway (a service calling another
// service's public hostname on an ingress node hairpins there).
var (
	hostUDPPorts = []int{53}
	hostTCPPorts = []int{53, 80, 443}
)

// ProxyRule lets one proxy container reach its backends.
type ProxyRule struct {
	Bridge   string     // interface of the proxy's network
	IP       netip.Addr // the proxy container's address on it
	Backends []netip.AddrPort
}

// RuleInput is everything the rules depend on.
type RuleInput struct {
	Bridges    []string       // bridges of berth-* networks not covered by BridgePrefix
	HostAddrs  []netip.Addr   // this host's own addresses
	MeshRanges []netip.Prefix // default DefaultMeshRanges
	// BackendRanges are LAN ranges holding the nodes' backend addresses when the nodes are not
	// on the mesh; every node publishes container ports there.
	BackendRanges []netip.Prefix
	Proxies       []ProxyRule
	// External are database external ports and their allowlists (external.go).
	External []ExternalRule
	// ConfigPort and ConfigGateways: the one host port a container may reach, TCP to its own
	// bridge's gateway address (the agent's project config listener). 0: none.
	ConfigPort     int
	ConfigGateways []BridgeAddr
	// KVPort: the project KV proxy on the same gateways (configsrv/kv.go). 0: none.
	KVPort int
	// GatewayPorts are the shared preview database gateways (configsrv/dbgateway.go): one
	// port on one bridge's gateway each, never a range and never another bridge's gateway.
	GatewayPorts []BridgePort
}

// BridgePort is a TCP port of the host on one bridge's address.
type BridgePort struct {
	Bridge string
	Addr   netip.Addr
	Port   int
}

// BridgeAddr is an address of the host on one bridge.
type BridgeAddr struct {
	Bridge string
	Addr   netip.Addr
}

var ifaceRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

// Render builds the iptables-restore document for one family (4 or 6). It is deterministic.
//
// Forwarded traffic (DOCKER-USER, so after Docker's DNAT of published ports; destinations are
// matched on the conntrack original destination for that reason):
//
//	into a Berth bridge from another interface, new and not DNAT'd (direct routing) → DROP
//	from a Berth bridge, established/related     → continue (Docker decides)
//	proxy IP on its bridge → one of its backends → continue
//	→ mesh range                                 → DROP
//	DNS (original destination port 53)           → continue
//	→ a LAN backend range (off-mesh nodes)       → DROP
//	→ a host address, link-local or cloud metadata → DROP
//	anything else (the internet)                 → continue
//
// Traffic to the host itself (INPUT) from a Berth bridge: established/related, then DNS and
// 80/443 on non-mesh addresses; everything else is dropped (dockerd's API, SSH, the panel,
// the agent's metrics, the bridge gateway).
//
// The BERTH-EXTERNAL chains (external.go) filter the sources of database external ports.
func Render(in RuleInput, family int) ([]byte, error) {
	if family != 4 && family != 6 {
		return nil, fmt.Errorf("family %d", family)
	}
	is4 := family == 4
	mesh := in.MeshRanges
	if mesh == nil {
		mesh = DefaultMeshRanges
	}
	bridges := []string{BridgePrefix + "+"}
	seen := map[string]bool{bridges[0]: true}
	extra := append([]string(nil), in.Bridges...)
	sort.Strings(extra)
	for _, b := range extra {
		if !ifaceRE.MatchString(b) {
			return nil, fmt.Errorf("bridge name %q", b)
		}
		if strings.HasPrefix(b, BridgePrefix) || seen[b] {
			continue
		}
		seen[b] = true
		bridges = append(bridges, b)
	}
	fam := func(p netip.Prefix) bool { return p.Addr().Is4() == is4 }
	hostPfx := func(a netip.Addr) string {
		if a.Is4() {
			return a.String() + "/32"
		}
		return a.String() + "/128"
	}

	var b bytes.Buffer
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("*filter")
	for _, c := range []string{ChainForward, ChainInput, chainFwd, chainIn, ChainExternal, ChainExternalInput} {
		w(":%s - [0:0]", c)
	}
	// Into a Berth bridge from anywhere else, a new connection must be one Docker DNAT'd (a
	// published port: backend addresses, external ports, which BERTH-EXTERNAL filters). A host
	// on the node's network that routes a container subnet via the node and dials a container
	// address directly would otherwise reach it (Docker < 28 does not block that), past every
	// allowlist. Traffic within the bridge, replies and published ports are unaffected; the
	// host's own processes (Traefik, the edge) reach backends through OUTPUT, not here.
	for _, br := range bridges {
		w("-A %s -o %s ! -i %s -m conntrack --ctstate NEW -m conntrack ! --ctstate DNAT -j DROP", ChainForward, br, br)
	}
	for _, br := range bridges {
		w("-A %s -i %s -j %s", ChainForward, br, chainFwd)
	}
	for _, br := range bridges {
		w("-A %s -i %s -j %s", ChainInput, br, chainIn)
	}

	// forwarded
	w("-A %s -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN", chainFwd)
	proxies := append([]ProxyRule(nil), in.Proxies...)
	sort.Slice(proxies, func(i, j int) bool { return proxies[i].IP.Less(proxies[j].IP) })
	for _, p := range proxies {
		if !p.IP.IsValid() || p.IP.Is4() != is4 {
			continue
		}
		if !ifaceRE.MatchString(p.Bridge) {
			return nil, fmt.Errorf("bridge name %q", p.Bridge)
		}
		bes := append([]netip.AddrPort(nil), p.Backends...)
		sort.Slice(bes, func(i, j int) bool { return addrPortLess(bes[i], bes[j]) })
		for _, be := range bes {
			if be.Addr().Is4() != is4 {
				continue
			}
			w("-A %s -i %s -s %s -p tcp -m conntrack --ctorigdst %s --ctorigdstport %d -j RETURN",
				chainFwd, p.Bridge, hostPfx(p.IP), hostPfx(be.Addr()), be.Port())
		}
	}
	for _, m := range mesh {
		if fam(m) {
			w("-A %s -m conntrack --ctorigdst %s -j DROP", chainFwd, m.Masked())
		}
	}
	// DNS on the original destination port: --dport sees the port after Docker's DNAT, so a
	// published port that maps to a container's port 53 would pass the drops below.
	for _, p := range hostUDPPorts {
		w("-A %s -p udp -m conntrack --ctorigdstport %d -j RETURN", chainFwd, p)
	}
	w("-A %s -p tcp -m conntrack --ctorigdstport 53 -j RETURN", chainFwd) // DNS over TCP
	backends := append([]netip.Prefix(nil), in.BackendRanges...)
	sort.Slice(backends, func(i, j int) bool { return backends[i].String() < backends[j].String() })
	for _, r := range backends {
		if r.IsValid() && fam(r) {
			w("-A %s -m conntrack --ctorigdst %s -j DROP", chainFwd, r.Masked())
		}
	}
	hosts := append([]netip.Addr(nil), in.HostAddrs...)
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].Less(hosts[j]) })
	var prev netip.Addr
	for _, h := range hosts {
		h = h.Unmap().WithZone("")
		if h.Is4() != is4 || h.IsLoopback() || h.IsLinkLocalUnicast() || h == prev {
			continue
		}
		prev = h
		w("-A %s -m conntrack --ctorigdst %s -j DROP", chainFwd, hostPfx(h))
	}
	for _, l := range linkLocal {
		if fam(l) {
			w("-A %s -m conntrack --ctorigdst %s -j DROP", chainFwd, l)
		}
	}

	// to the host itself
	w("-A %s -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN", chainIn)
	// Project config: a container reaches the agent's listener on its own bridge's gateway, and
	// only there (another bridge's gateway is a host address like any other: dropped below).
	var gwPorts []int
	for _, p := range []int{in.ConfigPort, in.KVPort} {
		if p > 0 && p < 65536 && (len(gwPorts) == 0 || gwPorts[0] != p) {
			gwPorts = append(gwPorts, p)
		}
	}
	if len(gwPorts) > 0 {
		gws := append([]BridgeAddr(nil), in.ConfigGateways...)
		sort.Slice(gws, func(i, j int) bool {
			if gws[i].Bridge != gws[j].Bridge {
				return gws[i].Bridge < gws[j].Bridge
			}
			return gws[i].Addr.Less(gws[j].Addr)
		})
		for _, g := range gws {
			a := g.Addr.Unmap().WithZone("")
			if !a.IsValid() || a.Is4() != is4 || a.IsLinkLocalUnicast() {
				continue
			}
			if !ifaceRE.MatchString(g.Bridge) {
				return nil, fmt.Errorf("bridge name %q", g.Bridge)
			}
			for _, p := range gwPorts {
				w("-A %s -i %s -d %s -p tcp --dport %d -j RETURN", chainIn, g.Bridge, hostPfx(a), p)
			}
		}
	}
	gps := append([]BridgePort(nil), in.GatewayPorts...)
	sort.Slice(gps, func(i, j int) bool {
		if gps[i].Bridge != gps[j].Bridge {
			return gps[i].Bridge < gps[j].Bridge
		}
		if gps[i].Addr != gps[j].Addr {
			return gps[i].Addr.Less(gps[j].Addr)
		}
		return gps[i].Port < gps[j].Port
	})
	for i, g := range gps {
		a := g.Addr.Unmap().WithZone("")
		if !a.IsValid() || a.Is4() != is4 || a.IsLinkLocalUnicast() || g.Port <= 0 || g.Port > 65535 {
			continue
		}
		if i > 0 && gps[i-1] == g {
			continue
		}
		if !ifaceRE.MatchString(g.Bridge) {
			return nil, fmt.Errorf("bridge name %q", g.Bridge)
		}
		w("-A %s -i %s -d %s -p tcp --dport %d -j RETURN", chainIn, g.Bridge, hostPfx(a), g.Port)
	}
	if !is4 {
		// neighbour discovery and router solicitation on the bridge
		w("-A %s -p ipv6-icmp -j RETURN", chainIn)
	}
	for _, m := range mesh {
		if fam(m) {
			w("-A %s -d %s -j DROP", chainIn, m.Masked())
		}
	}
	for _, p := range hostUDPPorts {
		w("-A %s -p udp --dport %d -j RETURN", chainIn, p)
	}
	ports := make([]string, len(hostTCPPorts))
	for i, p := range hostTCPPorts {
		ports[i] = fmt.Sprint(p)
	}
	w("-A %s -p tcp -m multiport --dports %s -j RETURN", chainIn, strings.Join(ports, ","))
	w("-A %s -j DROP", chainIn)

	// database external ports
	if err := renderExternal(w, in.External, is4); err != nil {
		return nil, err
	}
	w("COMMIT")
	return b.Bytes(), nil
}

// Executor runs a binary with an argv slice (never a shell) and optional stdin.
type Executor interface {
	Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
}

// HostExec runs binaries on this host.
type HostExec struct{}

func (HostExec) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// Isolator programs the chains for both families.
type Isolator struct {
	Exec Executor
}

// ErrNoDockerUser means Docker's DOCKER-USER chain does not exist (dockerd with
// --iptables=false, or Docker not started yet).
var ErrNoDockerUser = errors.New("Docker's DOCKER-USER chain is missing (is dockerd managing iptables?)")

// Apply writes the chains and makes sure DOCKER-USER and INPUT jump to them. IPv4 must succeed;
// IPv6 errors are returned separately (they only matter when a Berth network has IPv6).
func (i *Isolator) Apply(ctx context.Context, in RuleInput) (v6err error, err error) {
	if err := i.family(ctx, in, 4); err != nil {
		return nil, err
	}
	return i.family(ctx, in, 6), nil
}

func (i *Isolator) family(ctx context.Context, in RuleInput, fam int) error {
	ipt, restore := "iptables", "iptables-restore"
	if fam == 6 {
		ipt, restore = "ip6tables", "ip6tables-restore"
	}
	doc, err := Render(in, fam)
	if err != nil {
		return err
	}
	if _, err := i.Exec.Run(ctx, nil, ipt, "-w", "5", "-n", "-L", "DOCKER-USER"); err != nil {
		if fam == 4 {
			return fmt.Errorf("%w: %v", ErrNoDockerUser, err)
		}
		return err
	}
	if _, err := i.Exec.Run(ctx, doc, restore, "-w", "5", "--noflush"); err != nil {
		return err
	}
	for _, j := range [][2]string{{"DOCKER-USER", ChainForward}, {"INPUT", ChainInput}, {"DOCKER-USER", ChainExternal}, {"INPUT", ChainExternalInput}} {
		if _, err := i.Exec.Run(ctx, nil, ipt, "-w", "5", "-C", j[0], "-j", j[1]); err == nil {
			continue
		}
		if _, err := i.Exec.Run(ctx, nil, ipt, "-w", "5", "-I", j[0], "1", "-j", j[1]); err != nil {
			return err
		}
	}
	return nil
}
