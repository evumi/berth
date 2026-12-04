package agent

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agent/engine"
)

// NotRootIsolation is the reason reported when the agent cannot program iptables.
const NotRootIsolation = "the agent does not run as root, so it cannot program iptables: containers on this node are not kept off mesh and host addresses"

// NotRootExternal is the reason database external ports are not filtered by their allowlist.
const NotRootExternal = "the agent does not run as root, so it cannot program iptables: database external ports accept connections from every address"

// newEnvProxies builds the east-west manager on the local Docker daemon. Isolation needs root;
// without it the proxies still run and the node reports the missing isolation (Hello,
// Heartbeat) instead of failing. The agent forwarder (forwarder.go) needs root too; without it
// every environment stays on HAProxy envproxies.
func newEnvProxies(ctx context.Context, cfg Config, otelGRPCPort int) (*eastwest.Manager, func(), error) {
	cli, err := cfg.Engine.NewClient()
	if err != nil {
		return nil, nil, fmt.Errorf("docker client: %w", err)
	}
	kind := cfg.Engine.EngineKind()
	ranges, partial, err := backendRanges(cfg.BackendIP, cfg.BackendCIDR, hostPrefixes)
	if err != nil {
		_ = cli.Close()
		return nil, nil, err
	}
	ecfg := eastwest.Config{
		Docker:            eastwest.DockerAPI{Client: cli, Engine: kind},
		External:          eastwest.DockerAPI{Client: cli, Engine: kind},
		ExternalStateFile: filepath.Join(cfg.DataDir, "external-allowlist.json"),
		StateFile:         filepath.Join(cfg.DataDir, "envproxies-state.json"),
		Log:               cfg.Logger.With("component", "eastwest"),
		BackendRanges:     ranges,
		Partial:           partial,
	}
	if cfg.ConfigPort > 0 {
		ecfg.ConfigPort = cfg.ConfigPort // containers may reach their own gateway's config listener
		if cfg.KVPort > 0 {
			ecfg.KVPort = cfg.KVPort // and its KV proxy
			if cfg.KVReadPort > 0 {
				ecfg.KVReadPort = cfg.KVReadPort // and the KV read endpoint
			}
		}
		if otelGRPCPort > 0 {
			ecfg.OtelGRPCPort = otelGRPCPort // and its OTLP/gRPC bridge listener
		}
	}
	if os.Geteuid() == 0 {
		table, hook := kind.FirewallHook()
		ecfg.Isolator = &eastwest.Isolator{Exec: eastwest.HostExec{}, Table: table, Hook: hook}
	} else {
		ecfg.IsolationOff = NotRootIsolation
		ecfg.ExternalOff = NotRootExternal
		cfg.Logger.Warn("container network isolation is NOT enforced: " + NotRootIsolation)
	}
	fwd, closeFwd, why, err := newForwarder(ctx, cfg)
	if err != nil {
		_ = cli.Close()
		return nil, nil, err
	}
	if fwd != nil {
		ecfg.Forward = fwd
		ecfg.Containers = eastwest.DockerAPI{Client: cli, Engine: kind}
		cfg.Logger.Info("agent forwarder on: east-west traffic through virtual IPs, HAProxy envproxies only for legacy containers")
	} else {
		cfg.Logger.Warn("agent forwarder off: east-west traffic stays on HAProxy envproxies", "reason", why)
		if !kind.EmbeddedDNS() {
			// Podman with the forwarder off (--forwarder off is refused by the ingress dataplane
			// too; not root, a --vip-range conflict or a dataplane that cannot serve are not):
			// the dataplane can still serve database ingress listeners.
			ing, closeIng, iwhy := newIngressDataplane(ctx, cfg)
			if ing != nil {
				ecfg.Ingress = ing
				if ctl := dpCtl.Load(); ctl != nil {
					ecfg.PublicTCP = ctl.client.PublicTCP()
				}
				closeFwd = closeIng
				cfg.Logger.Info("database ingress listeners served by the dataplane (the forwarder is off on this node)")
			} else {
				cfg.Logger.Warn("database ingress listeners are not available on this node", "reason", iwhy)
			}
		}
	}
	forwarderOff.Store(&why)
	m := eastwest.New(ecfg)
	// C3: seed all surviving allowlist sandboxes' IPv4 and IPv6 addresses BEFORE m.Init(ctx)
	// writes BERTH-SBX-FWD/IN so surviving containers start fail-closed across agent restarts.
	if allowlistBoxes, lerr := docker.ListAllowlistSandboxes(ctx, cli, kind == engine.Podman); lerr == nil {
		for _, s := range allowlistBoxes {
			if len(s.IPs) > 0 {
				m.SeedSandboxBlockedFwdIPs(s.SandboxID, s.IPs)
			}
		}
	} else {
		cfg.Logger.Warn("failed to seed allowlist sandbox firewall rules at startup", "err", lerr)
	}
	m.Init(ctx)
	return m, func() {
		if closeFwd != nil {
			closeFwd()
		}
		_ = cli.Close()
	}, nil
}

// backendRanges picks the LAN range user containers may not reach when nodes talk over the
// LAN instead of the mesh: every node publishes container ports on its backend address, and
// only the mesh range is dropped by default. cidr (--backend-cidr) is a comma-separated list,
// or "off". Without it, a private backend address implies the prefix of the host interface
// that carries it (the /24 or /64 when no interface has it); a loopback or mesh backend needs
// nothing; a public one cannot be guessed, which makes isolation partial. So does a private
// prefix narrower than the network such addresses usually come in (a /24 subnet of a cloud
// VPC in 10/8 or 172.16/12, whose other subnets hold other nodes): the subnet is dropped, but
// only --backend-cidr can say what the rest of the VPC is.
func backendRanges(backendIP, cidr string, ifaces func() ([]netip.Prefix, error)) ([]netip.Prefix, string, error) {
	switch strings.TrimSpace(cidr) {
	case "off":
		return nil, "", nil
	case "":
	default:
		var out []netip.Prefix
		for c := range strings.SplitSeq(cidr, ",") {
			p, err := netip.ParsePrefix(strings.TrimSpace(c))
			if err != nil {
				return nil, "", fmt.Errorf("--backend-cidr %q: %w", c, err)
			}
			out = append(out, p.Masked())
		}
		return out, "", nil
	}
	ip, err := netip.ParseAddr(backendIP)
	if err != nil {
		return nil, "the backend address is unknown, so other nodes' published ports are not blocked (set --backend-cidr)", nil
	}
	ip = ip.Unmap()
	for _, m := range eastwest.DefaultMeshRanges {
		if m.Contains(ip) {
			return nil, "", nil
		}
	}
	if ip.IsLoopback() {
		return nil, "", nil
	}
	if !ip.IsPrivate() {
		return nil, "the backend address " + ip.String() + " is not on the mesh or a private LAN, so other nodes' published ports are not blocked (set --backend-cidr)", nil
	}
	var p netip.Prefix
	if ifaces != nil {
		if ps, err := ifaces(); err == nil {
			for _, c := range ps {
				if c.Addr().Unmap() == ip && (!p.IsValid() || c.Bits() < p.Bits()) {
					p = netip.PrefixFrom(ip, c.Bits()).Masked()
				}
			}
		}
	}
	guessed := !p.IsValid()
	if guessed {
		bits := 24
		if ip.Is6() {
			bits = 64
		}
		p, _ = ip.Prefix(bits)
	}
	if wide := likelyNetworkBits(ip); p.Bits() > wide {
		how := "its interface's"
		if guessed {
			how = "a guessed"
		}
		return []netip.Prefix{p}, fmt.Sprintf("other nodes' published ports are blocked only in %s range %s, and nodes in the rest of the private network (a cloud VPC) are reachable: set --backend-cidr to the VPC range", how, p), nil
	}
	return []netip.Prefix{p}, "", nil
}

// likelyNetworkBits is the prefix length the whole private network around ip usually has: a
// cloud VPC in 10/8 or 172.16/12 is a /16 split into subnets, a 192.168 LAN is one /24, and an
// IPv6 VPC is a /56 (ULA site prefixes are /48).
func likelyNetworkBits(ip netip.Addr) int {
	switch {
	case ip.Is6():
		return 56
	case netip.MustParsePrefix("192.168.0.0/16").Contains(ip):
		return 24
	default:
		return 16
	}
}

// hostPrefixes lists the host's interface addresses with their prefix lengths.
func hostPrefixes() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		if !ok {
			continue
		}
		ones, _ := n.Mask.Size()
		if ip.Is4In6() {
			ip = ip.Unmap()
			if ones >= 96 {
				ones -= 96
			}
		}
		out = append(out, netip.PrefixFrom(ip, ones))
	}
	return out, nil
}
