// Package dbexternal holds the rules of database external access (ARCHITECTURE "Database
// external access"): which host ports a database may take, how allowlists are parsed, and how
// a port is reserved on a node so that no two databases ever share one.
//
// The API validates and stores the setting; the orchestrator reserves the port on the node it
// places the database on and sends RunContainer.external_ports; the agent publishes the port and
// enforces the allowlist.
package dbexternal

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/netip"
	"slices"
	"sort"
	"strconv"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Port ranges.
const (
	MinPort = 1024
	MaxPort = 65535
	// AutoMin..AutoMax is where "auto" picks a port: below Docker's ephemeral range (where the
	// agent publishes backend ports) and away from common service ports.
	AutoMin = 20000
	AutoMax = 29999
	// EphemeralMin..EphemeralMax is Docker's (Linux's) ephemeral range, used for the
	// backend-address publishes and allowed between nodes by the mesh ACL; never external.
	EphemeralMin = 32768
	EphemeralMax = 60999
	// MaxCIDRs bounds an allowlist.
	MaxCIDRs = 50
)

// reserved are host ports the platform itself uses on some node: SSH, the ingress, the panel
// (HTTP 7000, gRPC 7001), Headscale (8085) and its STUN (3478), the tailnet (41641), Traefik's
// API/metrics (8082, 8083 as install.sh sets them; 18082, 18083 the agent's defaults), the
// agent's edge proxy for protected hostnames (8090 as install.sh sets it, 18090 the agent's
// default), the agent's project config listener (7300), KV proxy (7301), KV read endpoint (7302), OTel gRPC listener (7303), and the development setup (18080, 18081,
// 18443). An external port is bound on every
// address, so one of these would take over the platform's loopback listener (the edge's, which
// Traefik sends other tenants' traffic to). The agent refuses its own configured ports and any
// port a host process listens on as well.
var reserved = map[int]bool{22: true, 80: true, 443: true, 3478: true, 7000: true, 7001: true, 7300: true, 7301: true, 7302: true, 7303: true, 8082: true, 8083: true, 8085: true,
	8090: true, 18080: true, 18081: true, 18082: true, 18083: true, 18090: true, 18091: true, 18443: true, 41641: true}

// Reserved lists the fixed reserved ports, sorted (docs and tests).
func Reserved() []int {
	out := make([]int, 0, len(reserved))
	for p := range reserved {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

// Errors. ErrPortTaken wraps core.ErrConflict, the others core.ErrInvalid.
var (
	ErrPortRange    = fmt.Errorf("port must be 0 (auto) or between %d and %d: %w", MinPort, MaxPort, core.ErrInvalid)
	ErrPortReserved = fmt.Errorf("port is reserved by the platform: %w", core.ErrInvalid)
	ErrPortTaken    = fmt.Errorf("port is already used by another database on this node: %w", core.ErrConflict)
	ErrNoFreePort   = fmt.Errorf("no free port is left in %d-%d on this node: %w", AutoMin, AutoMax, core.ErrConflict)
)

// Policy is the per-panel part of the rules.
type Policy struct {
	// Extra are more reserved ports (the panel's own --http/--grpc ports).
	Extra []int
	// More, when set, adds ports that can change at run time (the registry's).
	More func() []int
	// Draining, when set, gives the ports of ingress listeners on a node that were deselected
	// and are still closing (their rows are gone, the listener is not): another database must
	// not be given one until the listener has closed. Listeners of exceptServiceID are skipped.
	Draining func(nodeID, exceptServiceID string) []int
}

// Allowed reports whether a database may take p as its external port.
func (p Policy) Allowed(port int) error {
	if port < MinPort || port > MaxPort {
		return ErrPortRange
	}
	if reserved[port] || (port >= EphemeralMin && port <= EphemeralMax) {
		return ErrPortReserved
	}
	// The shared preview database gateways listen on each preview bridge's gateway at these
	// ports; an external port bound on every address would take them over.
	if port >= store.PreviewGatewayPortFirst && port < store.PreviewGatewayPortFirst+store.PreviewGatewayPorts {
		return ErrPortReserved
	}
	if contains(p.Extra, port) || (p.More != nil && contains(p.More(), port)) {
		return ErrPortReserved
	}
	return nil
}

// CIDRError names the offending allowlist entry.
type CIDRError struct {
	Index int
	Msg   string
}

func (e *CIDRError) Error() string { return fmt.Sprintf("allow_cidrs[%d]: %s", e.Index, e.Msg) }

// ParseCIDRs normalizes an allowlist: IPv4 or IPv6 prefixes or single addresses (which become
// /32 or /128), host bits cleared, duplicates removed, sorted. openToAll is true when the list
// is empty (every address may connect) or contains 0.0.0.0/0 or ::/0, which are only ever
// accepted when sent explicitly.
func ParseCIDRs(in []string) (out []string, openToAll bool, err error) {
	if len(in) > MaxCIDRs {
		return nil, false, &CIDRError{Index: MaxCIDRs, Msg: fmt.Sprintf("at most %d entries", MaxCIDRs)}
	}
	seen := map[netip.Prefix]bool{}
	var ps []netip.Prefix
	for i, s := range in {
		p, perr := parseOne(s)
		if perr != nil {
			return nil, false, &CIDRError{Index: i, Msg: perr.Error()}
		}
		if p.Bits() == 0 {
			openToAll = true
		}
		if !seen[p] {
			seen[p] = true
			ps = append(ps, p)
		}
	}
	sort.Slice(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		if a.Addr().Is4() != b.Addr().Is4() {
			return a.Addr().Is4()
		}
		if a.Addr() != b.Addr() {
			return a.Addr().Less(b.Addr())
		}
		return a.Bits() < b.Bits()
	})
	out = make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.String()
	}
	return out, openToAll || len(out) == 0, nil
}

func parseOne(s string) (netip.Prefix, error) {
	if s == "" {
		return netip.Prefix{}, errors.New("empty entry")
	}
	if len(s) > 64 {
		return netip.Prefix{}, errors.New("not an IP address or CIDR range")
	}
	var p netip.Prefix
	if a, err := netip.ParseAddr(s); err == nil {
		if a.Zone() != "" {
			return netip.Prefix{}, errors.New("zones are not allowed")
		}
		p = netip.PrefixFrom(a, a.BitLen())
	} else if p, err = netip.ParsePrefix(s); err != nil {
		return netip.Prefix{}, errors.New("not an IP address or CIDR range (e.g. 203.0.113.0/24 or 2001:db8::/32)")
	}
	if p.Addr().Zone() != "" {
		return netip.Prefix{}, errors.New("zones are not allowed")
	}
	if p.Addr().Is4In6() {
		bits := p.Bits() - 96
		if bits < 0 {
			return netip.Prefix{}, errors.New("IPv4-mapped prefix shorter than ::ffff:0:0/96")
		}
		p = netip.PrefixFrom(p.Addr().Unmap(), bits)
	}
	return p.Masked(), nil
}

// OpenToAll reports whether a stored allowlist lets every address in.
func OpenToAll(cidrs []string) bool {
	if len(cidrs) == 0 {
		return true
	}
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil && p.Bits() == 0 {
			return true
		}
	}
	return false
}

// Assign stores a with a host port, reserving it on a.NodeID ("" = not placed yet: nothing is
// reserved, the port is checked again on the node the database is placed on). With RequestedPort set that port is used or ErrPortTaken;
// with 0 (auto) the current port is kept when it is still free, else a free one in
// AutoMin..AutoMax is picked. A disabled a is stored as is (its port is no longer reserved).
func Assign(ctx context.Context, st store.Store, orgID string, a *store.ExternalAccess, pol Policy) error {
	os := st.Org(orgID)
	if !a.Enabled {
		return os.SetExternalAccess(ctx, a)
	}
	own, err := nodePorts(ctx, st, a.NodeID)
	if err != nil {
		return err
	}
	// In multi-ingress mode the same port is also listened on at every ingress node.
	ingressUsed, err := ingressPorts(ctx, st, os, a, pol)
	if err != nil {
		return err
	}
	own = append(own, ingressUsed...)
	draining, err := drainingPorts(ctx, os, a, pol)
	if err != nil {
		return err
	}
	if a.RequestedPort != 0 {
		if err := pol.Allowed(a.RequestedPort); err != nil {
			return err
		}
		if contains(own, a.RequestedPort) {
			return ErrPortReserved
		}
		if contains(draining, a.RequestedPort) {
			return ErrPortTaken
		}
		used, err := st.System().ExternalPortsInUse(ctx, a.NodeID, a.ServiceID)
		if err != nil {
			return err
		}
		if contains(used, a.RequestedPort) {
			return ErrPortTaken
		}
		a.Port = a.RequestedPort
		if err := os.SetExternalAccess(ctx, a); err != nil {
			if errors.Is(err, core.ErrConflict) {
				return ErrPortTaken
			}
			return err
		}
		return nil
	}
	// Auto: a concurrent assignment can take the same port between the read and the write;
	// the unique index refuses the loser, which picks again.
	for attempt := range 8 {
		used, err := st.System().ExternalPortsInUse(ctx, a.NodeID, a.ServiceID)
		if err != nil {
			return err
		}
		used = append(append(used, own...), draining...)
		if attempt > 0 || a.Port == 0 || contains(used, a.Port) || pol.Allowed(a.Port) != nil || a.Port < AutoMin || a.Port > AutoMax {
			p, ok := pick(a.ServiceID, used, pol, attempt)
			if !ok {
				return ErrNoFreePort
			}
			a.Port = p
		}
		err = os.SetExternalAccess(ctx, a)
		if err == nil {
			return nil
		}
		if !errors.Is(err, core.ErrConflict) {
			return err
		}
	}
	return ErrNoFreePort
}

// ingressPorts are the ports other services (or the node itself) hold on the service's
// multi-ingress nodes: the one port must be free on every one of them.
func ingressPorts(ctx context.Context, st store.Store, os store.OrgStore, a *store.ExternalAccess, pol Policy) ([]int, error) {
	if !a.MultiIngress {
		return nil, nil
	}
	nodes, err := os.ExternalIngressNodes(ctx, a.ServiceID)
	if err != nil {
		return nil, err
	}
	var out []int
	for _, n := range nodes {
		// The database's own node never serves as its ingress (dbingress skips it), so its
		// stale row in the list must not reserve anything there.
		if n == a.NodeID {
			continue
		}
		used, err := st.System().ExternalPortsInUse(ctx, n, a.ServiceID)
		if err != nil {
			return nil, err
		}
		np, err := nodePorts(ctx, st, n)
		if err != nil {
			return nil, err
		}
		out = append(append(out, used...), np...)
	}
	return out, nil
}

// drainingPorts are the ports of deselected ingress listeners still closing on the database's
// node and (in multi-ingress mode) on its ingress nodes.
func drainingPorts(ctx context.Context, os store.OrgStore, a *store.ExternalAccess, pol Policy) ([]int, error) {
	if pol.Draining == nil {
		return nil, nil
	}
	var nodes []string
	if a.NodeID != "" {
		nodes = append(nodes, a.NodeID)
	}
	if a.MultiIngress {
		ing, err := os.ExternalIngressNodes(ctx, a.ServiceID)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, ing...)
	}
	var out []int
	for _, n := range nodes {
		out = append(out, pol.Draining(n, a.ServiceID)...)
	}
	return out, nil
}

// nodePorts are the ports of the node's own listeners that its agent reported (the edge
// proxy's, which may differ from the defaults in the fixed list).
func nodePorts(ctx context.Context, st store.Store, nodeID string) ([]int, error) {
	if nodeID == "" {
		return nil, nil
	}
	n, err := st.System().Node(ctx, nodeID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if n.EdgePort > 0 {
		return []int{n.EdgePort}, nil
	}
	return nil, nil
}

// pick returns a free port in AutoMin..AutoMax, starting at a point derived from the service
// id (so concurrent picks for different databases rarely collide) plus attempt.
func pick(serviceID string, used []int, pol Policy, attempt int) (int, bool) {
	taken := map[int]bool{}
	for _, p := range used {
		taken[p] = true
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(serviceID))
	span := AutoMax - AutoMin + 1
	start := (int(h.Sum32()%uint32(span)) + attempt*97) % span
	for i := range span {
		p := AutoMin + (start+i)%span
		if !taken[p] && pol.Allowed(p) == nil {
			return p, true
		}
	}
	return 0, false
}

func contains(xs []int, v int) bool {
	return slices.Contains(xs, v)
}

// RunPorts is what RunContainer.external_ports carries for a database whose external access is
// enabled and assigned; nil otherwise.
func RunPorts(a *store.ExternalAccess, containerPort int) []*agentpb.ExternalPort {
	if a == nil || !a.Enabled || a.Port == 0 || containerPort <= 0 {
		return nil
	}
	return []*agentpb.ExternalPort{{
		ContainerPort: int32(containerPort), HostPort: int32(a.Port), AllowCidrs: append([]string(nil), a.AllowCIDRs...),
	}}
}

// ErrPlatformHostUnavailable is PlatformHost's error when any input is empty: the base domain
// is not configured, the org has no slug yet, or the service has no DNS label yet.
var ErrPlatformHostUnavailable = fmt.Errorf("a platform base domain, organization slug and database DNS label are all required: %w", core.ErrInvalid)

// PlatformHost is the stable hostname a database gets under the platform's shared wildcard
// certificate (docs/DNS-PROVIDERS-AND-DB-TLS.md §4.1): <org slug>-<DNS label>.db.<base domain>.
// Unlike the self-signed per-node host, it never depends on node placement. All three inputs
// are required - ErrPlatformHostUnavailable otherwise - so a caller cannot end up building a
// hostname with an empty label (api/external.go and deploy/external_tls.go each had their own
// copy of this, one silently returning "" instead of erroring on a missing input).
func PlatformHost(baseDomain, orgSlug, dnsLabel string) (string, error) {
	if baseDomain == "" || orgSlug == "" || dnsLabel == "" {
		return "", ErrPlatformHostUnavailable
	}
	return orgSlug + "-" + dnsLabel + ".db." + baseDomain, nil
}

// PortOf parses the port of a host:port address ("" or no port: 0).
func PortOf(addr string) int {
	ap, err := netip.ParseAddrPort(addr)
	if err == nil {
		return int(ap.Port())
	}
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			n, err := strconv.Atoi(addr[i+1:])
			if err == nil {
				return n
			}
			return 0
		}
	}
	return 0
}
