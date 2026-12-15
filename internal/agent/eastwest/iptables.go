package eastwest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/evumi/berth/internal/agent/docker"
)

// Chains the agent owns. They are rewritten as a whole on every apply (iptables-restore
// --noflush: declaring a chain flushes it, other chains are left alone), so a rule can never be
// left behind half-updated.
const (
	ChainForward = "BERTH-ISOLATION"       // jumped to from the engine's hook, DOCKER-USER or FORWARD (forwarded traffic)
	ChainInput   = "BERTH-ISOLATION-INPUT" // jumped to from INPUT (traffic to the host itself)
	// ChainVIPNAT (nat table, jumped to first from PREROUTING) moves a forwarder route's
	// service port to the port its listener binds (VIPPortMin..VIPPortMax).
	ChainVIPNAT     = "BERTH-VIP-DNAT"
	chainFwd        = "BERTH-ISO-FWD"
	chainIn         = "BERTH-ISO-IN"
	ChainSandboxFwd = "BERTH-SBX-FWD"
	ChainSandboxIn  = "BERTH-SBX-IN"
)

// BridgePrefix names the Linux bridges of networks the agent creates (docker.EnsureNetwork sets
// com.docker.network.bridge.name), so one wildcard rule covers networks created after the last
// rewrite too. Bridges of older berth-* networks are listed one by one.
const BridgePrefix = docker.BridgePrefix

// Sandbox bridge/network constants; isolated sandboxes use dedicated BERTH-SBX-* chains.
const (
	SandboxBridgePrefix = docker.SandboxBridgePrefix
	SandboxNetworkName  = docker.SandboxNetworkName
	SandboxBridgeName   = docker.SandboxBridgeName
)

// sandboxDropPrefixes lists all non-public address ranges dropped by BERTH-SBX-FWD on --ctorigdst.
var sandboxDropPrefixes = []netip.Prefix{
	// IPv4 non-public / private / CGNAT / link-local / metadata / loopback / reserved / multicast
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// IPv6 loopback / transition / discard / ULA / link-local / site-local / mesh / AWS IMDSv6 / multicast
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
	netip.MustParsePrefix("ff00::/8"),
}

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
	// KVReadPort: the KV read endpoint (configsrv/kvread.go), same gateways, same rule. 0: none.
	KVReadPort int
	// OtelGRPCPort: the optional OTLP/gRPC listener on the same gateways (configsrv/otel.go). 0: none.
	OtelGRPCPort int
	// GatewayPorts are the shared preview database gateways (configsrv/dbgateway.go): one
	// port on one bridge's gateway each, never a range and never another bridge's gateway.
	GatewayPorts []BridgePort
	// VIPRoutes are the agent forwarder's listeners: TCP to VIP:port from the route's own
	// bridge. Every other packet to VIPRange from a Berth bridge is dropped. Zero range: the
	// forwarder is off and no VIP rule is written.
	VIPRoutes []BridgePort
	VIPRange  netip.Prefix
	// VIPNAT writes ChainVIPNAT (the nat table is available: Isolator.NATAvailable). Routes
	// whose Listen differs from Port need it.
	VIPNAT bool
	// DNSGateways are where the agent's DNS answers forwarder names: port 53 on a gateway is
	// open to its own bridge only, so a container cannot ask another environment's gateway
	// for that environment's names.
	DNSGateways []BridgeAddr
	// SandboxProxyPort and SandboxGateway open TCP on the bsx-egress bridge gateway when
	// the P1b egress allowlist proxy is active. 0: closed.
	SandboxProxyPort int
	SandboxGateway   netip.Addr
	// SandboxProxies opens per-bridge allowlist proxy listeners (covering both Docker's
	// bsx-egress and Podman's per-sandbox bsx-<short8> bridges).
	SandboxProxies []BridgePort
	// SandboxBlockedFwdIPs are allowlist-mode sandbox container IPs (IPv4 and IPv6) on bsx-+
	// whose direct forwarded traffic and host DNS are dropped so they can only exit through
	// the allowlist proxy.
	SandboxBlockedFwdIPs []netip.Addr
}

// BridgePort is a TCP port of the host on one bridge's address.
type BridgePort struct {
	Bridge string
	Addr   netip.Addr
	Port   int
	// Listen (forwarder routes only) is the port the listener binds when it differs from Port:
	// traffic from the bridge to Addr:Port is DNAT'd there (ChainVIPNAT). 0: Port itself.
	Listen int
}

// listenPort is where r's listener is bound.
func (r BridgePort) listenPort() int {
	if r.Listen > 0 {
		return r.Listen
	}
	return r.Port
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
		if strings.HasPrefix(b, BridgePrefix) || strings.HasPrefix(b, SandboxBridgePrefix) || seen[b] {
			continue
		}
		seen[b] = true
		bridges = append(bridges, b)
	}
	sbxBr := SandboxBridgePrefix + "+"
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
	for _, c := range []string{ChainForward, ChainInput, chainFwd, chainIn, ChainSandboxFwd, ChainSandboxIn, ChainExternal, ChainExternalInput} {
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
	w("-A %s -o %s ! -i %s -m conntrack --ctstate NEW -m conntrack ! --ctstate DNAT -j DROP", ChainForward, sbxBr, sbxBr)
	for _, br := range bridges {
		w("-A %s -i %s -j %s", ChainForward, br, chainFwd)
	}
	w("-A %s -i %s -j %s", ChainForward, sbxBr, ChainSandboxFwd)
	for _, br := range bridges {
		w("-A %s -i %s -j %s", ChainInput, br, chainIn)
	}
	w("-A %s -i %s -j %s", ChainInput, sbxBr, ChainSandboxIn)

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
	// These and the gateway ports below are ACCEPT, not RETURN, for the reason renderForwarder
	// gives: ufw's INPUT policy dropped KV, queue, config and S3 gateway traffic on Docker nodes.
	var gwPorts []int
	for _, p := range []int{in.ConfigPort, in.KVPort, in.KVReadPort, in.OtelGRPCPort} {
		if p > 0 && p < 65536 && !slices.Contains(gwPorts, p) {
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
				w("-A %s -i %s -d %s -p tcp --dport %d -j ACCEPT", chainIn, g.Bridge, hostPfx(a), p)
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
		w("-A %s -i %s -d %s -p tcp --dport %d -j ACCEPT", chainIn, g.Bridge, hostPfx(a), g.Port)
	}
	if err := renderForwarder(w, in, is4); err != nil {
		return nil, err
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

	// sandbox forwarded egress: public unicast + public DNS only; no ICC, no tenant bridges, no private/host/mesh/metadata.
	// Allowlist sandboxes (SandboxBlockedFwdIPs) and all non-public/mesh/backend/VIP/host drops
	// precede any port-53 rule so neither allowlist DNS tunneling nor VPC/LAN/mesh DNS probing works.
	w("-A %s -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN", ChainSandboxFwd)
	w("-A %s -o %s -j DROP", ChainSandboxFwd, sbxBr)
	for _, br := range bridges {
		w("-A %s -o %s -j DROP", ChainSandboxFwd, br)
	}
	sbxBlocked := append([]netip.Addr(nil), in.SandboxBlockedFwdIPs...)
	sort.Slice(sbxBlocked, func(i, j int) bool { return sbxBlocked[i].Less(sbxBlocked[j]) })
	var blockedFam []netip.Addr
	var prevSbx netip.Addr
	for _, ip := range sbxBlocked {
		ip = ip.Unmap().WithZone("")
		if !ip.IsValid() || ip.Is4() != is4 || ip.IsLoopback() || ip == prevSbx {
			continue
		}
		prevSbx = ip
		blockedFam = append(blockedFam, ip)
		w("-A %s -i %s -s %s -j DROP", ChainSandboxFwd, sbxBr, hostPfx(ip))
	}
	seenSbxPfx := map[netip.Prefix]bool{}
	dropSbxPrefix := func(p netip.Prefix) {
		if !p.IsValid() || !fam(p) {
			return
		}
		m := p.Masked()
		if seenSbxPfx[m] {
			return
		}
		seenSbxPfx[m] = true
		w("-A %s -m conntrack --ctorigdst %s -j DROP", ChainSandboxFwd, m)
	}
	for _, p := range sandboxDropPrefixes {
		dropSbxPrefix(p)
	}
	for _, m := range mesh {
		dropSbxPrefix(m)
	}
	for _, r := range backends {
		dropSbxPrefix(r)
	}
	dropSbxPrefix(in.VIPRange)
	var prevSbxHost netip.Addr
	for _, h := range hosts {
		h = h.Unmap().WithZone("")
		if h.Is4() != is4 || h.IsLoopback() || h.IsLinkLocalUnicast() || h == prevSbxHost {
			continue
		}
		prevSbxHost = h
		w("-A %s -m conntrack --ctorigdst %s -j DROP", ChainSandboxFwd, hostPfx(h))
	}
	for _, p := range hostUDPPorts {
		w("-A %s -p udp -m conntrack --ctorigdstport %d -j RETURN", ChainSandboxFwd, p)
	}
	w("-A %s -p tcp -m conntrack --ctorigdstport 53 -j RETURN", ChainSandboxFwd)
	w("-A %s -j RETURN", ChainSandboxFwd)

	// sandbox traffic to the host itself: allowlist proxy (when active) + IPv6 ND + non-internal DNS 53 only.
	w("-A %s -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN", ChainSandboxIn)
	sbxProxies := append([]BridgePort(nil), in.SandboxProxies...)
	if in.SandboxProxyPort > 0 && in.SandboxProxyPort < 65536 && in.SandboxGateway.IsValid() {
		sbxProxies = append(sbxProxies, BridgePort{
			Bridge: SandboxBridgeName,
			Addr:   in.SandboxGateway,
			Port:   in.SandboxProxyPort,
		})
	}
	sortBridgePorts(sbxProxies)
	for i, sp := range sbxProxies {
		if i > 0 && sbxProxies[i-1] == sp {
			continue
		}
		if sp.Port <= 0 || sp.Port >= 65536 || !sp.Addr.IsValid() {
			continue
		}
		if !ifaceRE.MatchString(sp.Bridge) || !strings.HasPrefix(sp.Bridge, SandboxBridgePrefix) {
			return nil, fmt.Errorf("sandbox proxy bridge name %q", sp.Bridge)
		}
		gw := sp.Addr.Unmap().WithZone("")
		if gw.Is4() == is4 && !gw.IsLoopback() && !gw.IsLinkLocalUnicast() {
			w("-A %s -i %s -d %s -p tcp --dport %d -j ACCEPT", ChainSandboxIn, sp.Bridge, hostPfx(gw), sp.Port)
		}
	}
	if !is4 {
		w("-A %s -p ipv6-icmp -j RETURN", ChainSandboxIn)
	}
	// Block allowlist sandboxes from host DNS (or any other host port besides their allowlist proxy above).
	for _, ip := range blockedFam {
		w("-A %s -i %s -s %s -j DROP", ChainSandboxIn, sbxBr, hostPfx(ip))
	}
	// Sandboxes must never reach Berth internal vipdns, tenant bridge aardvark-dns, or mesh DNS.
	if in.VIPRange.IsValid() && fam(in.VIPRange) {
		w("-A %s -d %s -j DROP", ChainSandboxIn, in.VIPRange.Masked())
	}
	var internalDNS []netip.Addr
	for _, g := range in.DNSGateways {
		if strings.HasPrefix(g.Bridge, SandboxBridgePrefix) {
			continue
		}
		a := g.Addr.Unmap().WithZone("")
		if a.IsValid() && a.Is4() == is4 && !a.IsLoopback() && !a.IsLinkLocalUnicast() {
			internalDNS = append(internalDNS, a)
		}
	}
	sort.Slice(internalDNS, func(i, j int) bool { return internalDNS[i].Less(internalDNS[j]) })
	var prevDNS netip.Addr
	for _, a := range internalDNS {
		if a == prevDNS {
			continue
		}
		prevDNS = a
		w("-A %s -d %s -j DROP", ChainSandboxIn, hostPfx(a))
	}
	for _, m := range mesh {
		if fam(m) {
			w("-A %s -d %s -j DROP", ChainSandboxIn, m.Masked())
		}
	}
	for _, p := range hostUDPPorts {
		w("-A %s -p udp --dport %d -j RETURN", ChainSandboxIn, p)
	}
	w("-A %s -p tcp --dport 53 -j RETURN", ChainSandboxIn)
	w("-A %s -j DROP", ChainSandboxIn)

	// database external ports: include bsx-+ so BERTH-EXTERNAL-INPUT (at INPUT 1) always
	// returns sandbox traffic to BERTH-ISOLATION-INPUT -> BERTH-SBX-IN instead of ACCEPTing it.
	extBridges := append(append([]string(nil), bridges...), sbxBr)
	if err := renderExternal(w, in.External, extBridges, is4); err != nil {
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

type appliedRules struct {
	valid bool
	hash  [32]byte
}

// Isolator programs the chains for both families.
type Isolator struct {
	Exec Executor
	// Table and Hook are where the forwarded-traffic chains live and are jumped to from
	// (engine.Kind.FirewallHook). Empty: the filter table and Docker's DOCKER-USER. On Podman
	// they are the mangle table's FORWARD, which runs before every filter chain, so netavark's
	// accepts in filter FORWARD can never come first. The INPUT chains stay in filter.
	Table string
	Hook  string

	mu      sync.Mutex
	applied [2]appliedRules // 0: IPv4, 1: IPv6
}

// Invalidate clears the cached ruleset hashes so the next Apply unconditionally rewrites iptables.
func (i *Isolator) Invalidate() {
	i.mu.Lock()
	i.applied = [2]appliedRules{}
	i.mu.Unlock()
}

func (i *Isolator) hook() string {
	if i.Hook == "" {
		return "DOCKER-USER"
	}
	return i.Hook
}

// tableArgs selects the forward table for an iptables command; none for filter, the default.
func (i *Isolator) tableArgs() []string {
	if i.Table == "" || i.Table == "filter" {
		return nil
	}
	return []string{"-t", i.Table}
}

// ipt runs one iptables command (-w 5) against the forward table.
func (i *Isolator) ipt(ctx context.Context, bin string, table []string, args ...string) error {
	_, err := i.Exec.Run(ctx, nil, bin, append(append([]string{"-w", "5"}, table...), args...)...)
	return err
}

// ErrNoDockerUser means the engine's hook chain does not exist: Docker's DOCKER-USER (dockerd
// with --iptables=false, or Docker not started yet), or the filter table's FORWARD on Podman.
var ErrNoDockerUser = errors.New("the container engine's firewall hook chain is missing (Docker's DOCKER-USER: is dockerd managing iptables?)")

// Apply writes the chains and makes sure the hook (DOCKER-USER, or FORWARD) and INPUT jump to them. IPv4 must succeed;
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
	var nat []byte
	if fam == 4 {
		// The same restore: the nat table's chain is written with the filter chains.
		if nat, err = RenderNAT(in); err != nil {
			return err
		}
		doc = append(doc, nat...)
	}
	hook, fwd := i.hook(), i.tableArgs()
	if fwd != nil {
		if doc, err = moveChains(doc, i.Table, forwardChains...); err != nil {
			return err
		}
	}
	h := sha256.New()
	_, _ = h.Write([]byte(i.Table))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(hook))
	if nat != nil {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	_, _ = h.Write(doc)
	var sum [32]byte
	h.Sum(sum[:0])
	slot := 0
	if fam == 6 {
		slot = 1
	}
	i.mu.Lock()
	if i.applied[slot].valid && i.applied[slot].hash == sum {
		i.mu.Unlock()
		return nil
	}
	i.mu.Unlock()

	invalidate := func(err error) error {
		i.mu.Lock()
		i.applied[slot].valid = false
		i.mu.Unlock()
		return err
	}
	if err := i.ipt(ctx, ipt, fwd, "-n", "-L", hook); err != nil {
		if fam == 4 {
			return invalidate(fmt.Errorf("%w: %v", ErrNoDockerUser, err))
		}
		return invalidate(err)
	}
	if _, err := i.Exec.Run(ctx, doc, restore, "-w", "5", "--noflush"); err != nil {
		return invalidate(err)
	}
	for _, j := range []struct {
		table       []string
		from, chain string
	}{{fwd, hook, ChainForward}, {nil, "INPUT", ChainInput}, {fwd, hook, ChainExternal}, {nil, "INPUT", ChainExternalInput}} {
		if i.ipt(ctx, ipt, j.table, "-C", j.from, "-j", j.chain) == nil {
			continue
		}
		if err := i.ipt(ctx, ipt, j.table, "-I", j.from, "1", "-j", j.chain); err != nil {
			return invalidate(err)
		}
	}
	if nat != nil {
		// First in PREROUTING: ahead of Docker's DOCKER jump (appended), whose DNAT of a port
		// published on every address would otherwise take a VIP's traffic to that container.
		if _, err := i.Exec.Run(ctx, nil, ipt, "-w", "5", "-t", "nat", "-C", "PREROUTING", "-j", ChainVIPNAT); err != nil {
			if _, err := i.Exec.Run(ctx, nil, ipt, "-w", "5", "-t", "nat", "-I", "PREROUTING", "1", "-j", ChainVIPNAT); err != nil {
				return invalidate(fmt.Errorf("nat: %w", err))
			}
		}
	}
	i.mu.Lock()
	i.applied[slot] = appliedRules{valid: true, hash: sum}
	i.mu.Unlock()
	return nil
}

// forwardChains are the chains traversed by forwarded traffic: the two the hook jumps to and
// the helpers BERTH-ISOLATION jumps to.
var forwardChains = []string{ChainForward, chainFwd, ChainSandboxFwd, ChainExternal}

// moveChains takes the named chains out of the rendered filter table and appends them as a
// block of their own for table. The chains must stand alone: their rules end in a built-in
// verdict or jump within the set, and no rule left behind jumps to them, since a jump cannot cross tables.
func moveChains(doc []byte, table string, chains ...string) ([]byte, error) {
	const head = "*filter\n"
	text := string(doc)
	if !strings.HasPrefix(text, head) {
		return nil, errors.New("rendered rules do not start with the filter table")
	}
	end := strings.Index(text, "COMMIT\n")
	if end < 0 {
		return nil, errors.New("rendered filter table is not committed")
	}
	moved := map[string]bool{}
	for _, c := range chains {
		moved[c] = true
	}
	var keep, decl, rules []string
	for _, line := range strings.Split(strings.TrimSuffix(text[len(head):end], "\n"), "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) > 0 && strings.HasPrefix(f[0], ":") && moved[f[0][1:]]:
			decl = append(decl, line)
		case len(f) > 1 && f[0] == "-A" && moved[f[1]]:
			switch target := ruleTarget(f); {
			case target == "DROP", target == "RETURN", target == "ACCEPT", moved[target]:
			default:
				return nil, fmt.Errorf("rule of %s has target %q, which cannot move to the %s table", f[1], target, table)
			}
			rules = append(rules, line)
		default:
			if moved[ruleTarget(f)] {
				return nil, fmt.Errorf("a filter rule jumps to %s, which moves to the %s table", ruleTarget(f), table)
			}
			keep = append(keep, line)
		}
	}
	var b strings.Builder
	b.WriteString(head)
	for _, l := range keep {
		b.WriteString(l + "\n")
	}
	b.WriteString("COMMIT\n*" + table + "\n")
	for _, l := range append(decl, rules...) {
		b.WriteString(l + "\n")
	}
	b.WriteString("COMMIT\n")
	b.WriteString(text[end+len("COMMIT\n"):]) // the nat table, when there is one
	return []byte(b.String()), nil
}

// ruleTarget is the -j or -g target of a rule split into fields ("" when it has none).
func ruleTarget(f []string) string {
	for k := 0; k+1 < len(f); k++ {
		if f[k] == "-j" || f[k] == "-g" {
			return f[k+1]
		}
	}
	return ""
}

// validVIPRoutes drops duplicates and routes outside the range or with an invalid port; routes
// must be sorted.
func validVIPRoutes(routes []BridgePort, rng netip.Prefix) []BridgePort {
	var out []BridgePort
	for i, r := range routes {
		a := r.Addr.Unmap()
		l := r.listenPort()
		if !a.Is4() || !rng.Contains(a) || r.Port <= 0 || r.Port > 65535 || l <= 0 || l > 65535 || (i > 0 && routes[i-1] == r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func sortBridgePorts(routes []BridgePort) {
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Bridge != routes[j].Bridge {
			return routes[i].Bridge < routes[j].Bridge
		}
		if routes[i].Addr != routes[j].Addr {
			return routes[i].Addr.Less(routes[j].Addr)
		}
		if routes[i].Port != routes[j].Port {
			return routes[i].Port < routes[j].Port
		}
		return routes[i].Listen < routes[j].Listen
	})
}

// RenderNAT builds the iptables-restore document of the nat table (IPv4; VIPs are IPv4 only):
// ChainVIPNAT moves each forwarder route whose listener binds another port from VIP:port on its
// own bridge to VIP:listen port. nil when the forwarder is off (VIPRange unset) or VIPNAT is
// false.
//
// Why the listeners do not bind the service port itself: VIPs are local addresses of the host,
// and on Linux a listener on a specific address and one on the wildcard address of the same port
// exclude each other in either order. A service on port 443 would otherwise make Traefik's next
// start fail on its node (and 22 sshd's, 7001 the panel's), and a host listener or another
// tenant's external port on the wildcard would keep the route from listening at all.
func RenderNAT(in RuleInput) ([]byte, error) {
	if !in.VIPNAT || !in.VIPRange.IsValid() || !in.VIPRange.Addr().Is4() {
		return nil, nil
	}
	routes := append([]BridgePort(nil), in.VIPRoutes...)
	sortBridgePorts(routes)
	var b bytes.Buffer
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("*nat")
	w(":%s - [0:0]", ChainVIPNAT)
	for _, r := range validVIPRoutes(routes, in.VIPRange) {
		if !ifaceRE.MatchString(r.Bridge) {
			return nil, fmt.Errorf("bridge name %q", r.Bridge)
		}
		if l := r.listenPort(); l != r.Port {
			a := r.Addr.Unmap()
			w("-A %s -i %s -d %s/32 -p tcp --dport %d -j DNAT --to-destination %s:%d", ChainVIPNAT, r.Bridge, a, r.Port, a, l)
		}
	}
	w("COMMIT")
	return b.Bytes(), nil
}

// NATAvailable reports whether the nat table can be programmed (Docker manages iptables and the
// nat table exists): without it, forwarder listeners bind their service ports directly.
func (i *Isolator) NATAvailable(ctx context.Context) bool {
	if err := i.ipt(ctx, "iptables", i.tableArgs(), "-n", "-L", i.hook()); err != nil {
		return false
	}
	_, err := i.Exec.Run(ctx, nil, "iptables", "-w", "5", "-t", "nat", "-n", "-L", "PREROUTING")
	return err == nil
}

// renderForwarder writes the agent forwarder's INPUT rules, ahead of the generic DNS and 80/443
// exceptions: each listener from its own bridge only (accepted), the rest of the VIP range
// dropped, and DNS on a forwarder gateway from that gateway's bridge only (accepted).
func renderForwarder(w func(string, ...any), in RuleInput, is4 bool) error {
	if in.VIPRange.IsValid() && in.VIPRange.Addr().Is4() && is4 {
		routes := append([]BridgePort(nil), in.VIPRoutes...)
		sortBridgePorts(routes)
		for _, r := range validVIPRoutes(routes, in.VIPRange) {
			if !ifaceRE.MatchString(r.Bridge) {
				return fmt.Errorf("bridge name %q", r.Bridge)
			}
			// ACCEPT, not RETURN: a host firewall that drops bridge traffic to the host (ufw's
			// default) would otherwise drop every forwarded connection after this chain.
			if l := r.listenPort(); l != r.Port {
				// Only what ChainVIPNAT moved there: the listener's own port is not a service.
				w("-A %s -i %s -d %s/32 -p tcp --dport %d -m conntrack --ctorigdstport %d -j ACCEPT", chainIn, r.Bridge, r.Addr.Unmap(), l, r.Port)
				continue
			}
			w("-A %s -i %s -d %s/32 -p tcp --dport %d -j ACCEPT", chainIn, r.Bridge, r.Addr.Unmap(), r.Port)
		}
		w("-A %s -d %s -j DROP", chainIn, in.VIPRange.Masked())
	}
	gws := append([]BridgeAddr(nil), in.DNSGateways...)
	sort.Slice(gws, func(i, j int) bool {
		if gws[i].Addr != gws[j].Addr {
			return gws[i].Addr.Less(gws[j].Addr)
		}
		return gws[i].Bridge < gws[j].Bridge
	})
	for i, g := range gws {
		a := g.Addr.Unmap().WithZone("")
		if !a.IsValid() || a.Is4() != is4 || (i > 0 && gws[i-1] == g) {
			continue
		}
		if !ifaceRE.MatchString(g.Bridge) {
			return fmt.Errorf("bridge name %q", g.Bridge)
		}
		pfx := a.String() + "/32"
		if !is4 {
			pfx = a.String() + "/128"
		}
		for _, proto := range []string{"udp", "tcp"} {
			w("-A %s -i %s -d %s -p %s --dport 53 -j ACCEPT", chainIn, g.Bridge, pfx, proto)
			w("-A %s -d %s -p %s --dport 53 -j DROP", chainIn, pfx, proto)
		}
	}
	return nil
}
