package eastwest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vip"
	"github.com/evumi/berth/internal/agent/vipdns"
	"github.com/evumi/berth/internal/agentpb"
)

// The agent forwarder (ARCHITECTURE §11 "Agent forwarder"): every (environment, alias) the panel
// lists gets a virtual IP on the agent's dummy interface, answered by the agent's DNS on the
// environment's bridge gateway, and a native TCP listener per port bound to that bridge. HAProxy
// envproxies keep running only for environments with legacy containers (created without the
// agent resolver), which still find other nodes' services through the proxies' network aliases.
//
// Where the engine's own DNS holds port 53 on the gateways (Forward.EngineDNS: Podman's
// aardvark-dns), the agent's DNS listens on a virtual IP per network instead; dnsListen says how
// queries get there.

// RouteApplier serves the forwarder's routes (*netfwd.Forwarder).
type RouteApplier interface {
	Apply(specs []netfwd.RouteSpec) error
}

// DNSApplier serves names on bridge gateways (*vipdns.Server).
type DNSApplier interface {
	Apply(nets map[string]vipdns.Network) error
}

// VIPAllocator hands out stable virtual IPs (*vip.Allocator).
type VIPAllocator interface {
	Get(key string) (netip.Addr, error)
	Retain(keys map[string]bool)
}

// Forward wires the agent forwarder into a Manager. Every field is required but External.
type Forward struct {
	Routes RouteApplier
	// External serves the TLS listeners of database external ports (RedisRoute.external) on
	// every host address; nil: none (the panel keeps a container for them).
	External RouteApplier
	// PublicTCP serves L4 passthrough TCP public ports (ApplyPublicTCPProxy) on every host
	// address; nil: none.
	PublicTCP RouteApplier
	DNS      DNSApplier
	Link     vip.Link
	Alloc    VIPAllocator
	Range    netip.Prefix
	// Local maps backends on this node to their containers' bridge addresses (also given to
	// netfwd.Config.Rewrite).
	Local *LocalBackends
	// Fallback lists the nameservers a container gets after its gateway, so public names
	// still resolve while the agent is down (vipdns.ContainerFallback).
	Fallback func() []netip.Addr
	// Options are the resolver options containers get instead of the host's (HostDNSOptions);
	// nil: the host's.
	Options func() []string
	// HostListeners lists the host's listening TCP sockets (ProcListeners), so a route's
	// listener port avoids a host service's wildcard port; nil: none known.
	HostListeners func() ([]netip.AddrPort, error)
	// IfIndex looks an interface's index up by name (0: not found); nil: the host's.
	IfIndex func(name string) int
	// EngineDNS: the engine's own DNS server holds port 53 on every bridge gateway (Podman's
	// aardvark-dns; engine.Kind.EmbeddedDNS is false), so the agent's DNS serves each network
	// on a virtual IP of its own (dnsListen). False: on the gateways (Docker).
	EngineDNS bool
	// LinkName is Link's interface name; empty: vip.DefaultLinkName.
	LinkName string
}

// dnsDevice is the interface the DNS listeners on a virtual IP are bound to: Link itself. The
// engine's DNS asks from the host, and for a socket's device binding a host process's packet
// to a local address arrives on the interface that has the address (not on lo: a socket bound
// there refuses it), while a container's arrives on its bridge.
func (f *Forward) dnsDevice() string {
	if f.LinkName != "" {
		return f.LinkName
	}
	return vip.DefaultLinkName
}

// dnsVIPKey is the allocator key of a network's DNS address. A service's key starts with its
// environment's id, which is never empty.
func dnsVIPKey(network string) string { return "|dns|" + network }

// dnsListen returns where the agent's DNS serves a network with the given IPv4 gateways: on
// them, bound to the bridge, where Docker's embedded resolver sends what it cannot answer.
//
// With EngineDNS it is one virtual IP per network, bound to the virtual IP interface. A container
// names it as its DNS server; aardvark-dns, the only resolver in the container's resolv.conf,
// answers the network's aliases itself and forwards every other query to the asking
// container's servers in order, from the host. The destination address tells the networks
// apart, the binding keeps every bridge and other host away from it, and the rules drop the
// whole virtual IP range from Berth bridges (renderForwarder), so a container cannot ask
// another environment's address, nor its own, directly. A valid address with an error means
// it is allocated but could not be added to the interface.
func (m *Manager) dnsListen(network string, gws []netip.Addr, bridge string) ([]netip.Addr, string, error) {
	f := m.cfg.Forward
	if !f.EngineDNS {
		return gws, bridge, nil
	}
	ip, err := f.Alloc.Get(dnsVIPKey(network))
	if err != nil {
		return nil, "", fmt.Errorf("forwarder: DNS address of %s: %w", network, err)
	}
	if err := f.Link.Add(ip); err != nil {
		return []netip.Addr{ip}, f.dnsDevice(), fmt.Errorf("forwarder: DNS address of %s: add %s: %w", network, ip, err)
	}
	return []netip.Addr{ip}, f.dnsDevice(), nil
}

func (f *Forward) ifIndex(name string) int {
	if f.IfIndex != nil {
		return f.IfIndex(name)
	}
	i, err := net.InterfaceByName(name)
	if err != nil {
		return 0
	}
	return i.Index
}

// ContainerSource lists Berth's containers (DockerAPI in production).
type ContainerSource interface {
	// BerthContainers lists containers labelled berth.managed=1, running or not.
	BerthContainers(ctx context.Context) ([]BerthContainer, error)
}

// BerthContainer is a managed container as Docker lists it.
type BerthContainer struct {
	ID       string
	Labels   map[string]string
	Running  bool
	Networks []string              // every network it is attached to
	IPs      map[string]netip.Addr // network -> IPv4 address
	Ports    []PortBinding         // published TCP ports
}

// PortBinding is one published TCP port.
type PortBinding struct {
	HostIP        netip.Addr
	HostPort      uint16
	ContainerPort uint16
}

// LocalBackends maps a published backend address (host IP:port) of a container on this node to
// the container's bridge address and port, so the forwarder skips the published port's NAT or
// docker-proxy hop. It is safe for concurrent use.
type LocalBackends struct {
	m atomic.Pointer[map[netip.AddrPort]netip.AddrPort]
	// OnChange, when set before use, gets every new map (the dataplane dials with it).
	OnChange func(map[netip.AddrPort]netip.AddrPort)
}

// NewLocalBackends starts empty: every backend is dialled as listed.
func NewLocalBackends() *LocalBackends {
	l := &LocalBackends{}
	l.m.Store(&map[netip.AddrPort]netip.AddrPort{})
	return l
}

// Rewrite returns where to dial a listed backend.
func (l *LocalBackends) Rewrite(ap netip.AddrPort) netip.AddrPort {
	if l == nil {
		return ap
	}
	if to, ok := (*l.m.Load())[ap]; ok {
		return to
	}
	return ap
}

// Invalidate drops every mapping: a container that stopped may free its port and bridge
// address for another one, and the listed address is always right.
func (l *LocalBackends) Invalidate() {
	l.store(map[netip.AddrPort]netip.AddrPort{})
}

func (l *LocalBackends) store(m map[netip.AddrPort]netip.AddrPort) {
	old := l.m.Swap(&m)
	if l.OnChange != nil && (old == nil || !maps.Equal(*old, m)) {
		l.OnChange(m)
	}
}

// Set rebuilds the mappings from running containers.
func (l *LocalBackends) Set(cs []BerthContainer) {
	out := map[netip.AddrPort]netip.AddrPort{}
	for _, c := range cs {
		if !c.Running {
			continue
		}
		ip := containerAddr(c)
		if !ip.IsValid() {
			continue
		}
		for _, p := range c.Ports {
			// An unspecified host address is a database external port, never a backend.
			if !p.HostIP.IsValid() || p.HostIP.IsUnspecified() || p.HostPort == 0 || p.ContainerPort == 0 {
				continue
			}
			out[netip.AddrPortFrom(p.HostIP.Unmap(), p.HostPort)] = netip.AddrPortFrom(ip, p.ContainerPort)
		}
	}
	l.store(out)
}

// containerAddr is a container's address on its environment network (berth.env), else on its
// only berth-* network.
func containerAddr(c BerthContainer) netip.Addr {
	if env := c.Labels[LabelEnv]; env != "" {
		if ip, ok := c.IPs[docker.NetworkPrefix+env]; ok {
			return ip
		}
	}
	var found netip.Addr
	n := 0
	for name, ip := range c.IPs {
		if strings.HasPrefix(name, docker.NetworkPrefix) {
			found = ip
			n++
		}
	}
	if n == 1 {
		return found
	}
	return netip.Addr{}
}

// legacyResolvers lists the environments with running Berth containers (instances and jobs)
// created without the agent resolver. System containers (envproxies, Traefik, helpers) and
// buildkitd are not user containers and never count.
func legacyResolvers(cs []BerthContainer) []*agentpb.LegacyResolverEnv {
	byEnv := map[string]*agentpb.LegacyResolverEnv{}
	for _, c := range cs {
		l := c.Labels
		if !c.Running || l[docker.LabelManaged] != "1" || l[LabelSystem] != "" || l["berth.buildkit"] != "" ||
			l[docker.LabelResolver] == docker.ResolverAgent || (l[docker.LabelInstance] == "" && l[docker.LabelJob] == "") {
			continue
		}
		for _, n := range c.Networks {
			env, ok := strings.CutPrefix(n, docker.NetworkPrefix)
			if !ok || !envIDRE.MatchString(env) {
				continue
			}
			e := byEnv[env]
			if e == nil {
				e = &agentpb.LegacyResolverEnv{EnvId: env}
				byEnv[env] = e
			}
			e.Containers++
			if id := l[docker.LabelInstance]; id != "" && !slices.Contains(e.InstanceIds, id) {
				e.InstanceIds = append(e.InstanceIds, id)
			} else if job := l[docker.LabelJob]; id == "" && job != "" && !slices.Contains(e.JobIds, job) {
				e.JobIds = append(e.JobIds, job)
			}
		}
	}
	out := make([]*agentpb.LegacyResolverEnv, 0, len(byEnv))
	for _, id := range sortedKeys(byEnv) {
		e := byEnv[id]
		sort.Strings(e.InstanceIds)
		sort.Strings(e.JobIds)
		out = append(out, e)
	}
	return out
}

// forwardState is the forwarder's part of the Manager.
type forwardState struct {
	// legacy is the environments with legacy containers, as the last reconcile saw them; nil:
	// unknown (every listed environment keeps its HAProxy proxies). Under Manager.mu.
	legacy map[string]bool
	// retireAt: environments without legacy containers whose proxies go at that time, so
	// clients that cached a proxy's address keep working briefly. Under Manager.mu.
	retireAt map[string]time.Time
	// vipRules are the listeners for the isolation rules; lastRoutes the routes last applied,
	// by key. Under Manager.mu.
	vipRules   []BridgePort
	lastRoutes map[string]netfwd.RouteSpec
	// nat: listeners bind ports of their own and ChainVIPNAT moves service ports there (once
	// true for this process; Isolator.NATAvailable). Under Manager.mu.
	nat bool
	// extRoutes and extRules are the database external TLS listeners of the applied set and
	// their allowlists; applyExternalLocked serves them once the rules are written. Under
	// Manager.mu.
	extRoutes []netfwd.RouteSpec
	extRules  []ExternalRule
	// extWithheld: external listeners not served because their allowlist is not enforced;
	// extServed: route keys the dataplane serves; extFiltered: by route key, the allowlist the
	// kernel's rules held when it was last applied with rules in place (under Manager.mu).
	extWithheld []string
	extServed   map[string]bool
	extFiltered map[string]string
	// extClosing: ports of served listeners the applied set dropped. Their rule becomes a DROP
	// until the listener has closed (rules go in before a listener opens and come out after it
	// closed); the next reconcile removes it. Under Manager.mu.
	extClosing []ExternalRule

	dnsMu     sync.Mutex
	dnsNets   map[string]vipdns.Network
	dnsFailed map[string]bool

	legacyMu   sync.Mutex
	legacyList []*agentpb.LegacyResolverEnv

	localGen atomic.Uint64
	localRun atomic.Bool
}

// Forwarder reports whether the agent forwarder runs (Hello.db_forwarder).
func (m *Manager) Forwarder() bool { return m.cfg.Forward != nil }

// observeLocked lists the managed containers: the local backend addresses and which
// environments still have legacy containers.
func (m *Manager) observeLocked(ctx context.Context) {
	if m.cfg.Containers == nil {
		m.fwd.legacy = nil
		return
	}
	gen := m.fwd.localGen.Load()
	cs, err := m.cfg.Containers.BerthContainers(ctx)
	if err != nil {
		m.cfg.Log.Warn("list containers for the forwarder", "err", err)
		m.fwd.legacy = nil
		return
	}
	// A container event since the listing dropped the map: this listing is older than that,
	// and the event's own rebuild follows.
	if m.cfg.Forward.Local != nil && m.fwd.localGen.Load() == gen {
		m.cfg.Forward.Local.Set(cs)
	}
	list := legacyResolvers(cs)
	m.fwd.legacy = map[string]bool{}
	for _, e := range list {
		m.fwd.legacy[e.GetEnvId()] = true
	}
	m.fwd.legacyMu.Lock()
	m.fwd.legacyList = list
	m.fwd.legacyMu.Unlock()
}

// haproxyRequestLocked is the part of the applied set HAProxy envproxies serve: environments
// with legacy containers, and those that lost their last one less than ReplaceGrace ago.
func (m *Manager) haproxyRequestLocked(existing []ProxyContainer) *agentpb.ApplyEnvProxies {
	if m.cfg.Forward == nil || m.fwd.legacy == nil {
		return m.req
	}
	have := map[string]bool{}
	for _, c := range existing {
		have[c.Labels[LabelEnv]] = true
	}
	listed := map[string]bool{}
	now := m.now()
	out := &agentpb.ApplyEnvProxies{Version: m.req.GetVersion()}
	for _, e := range m.req.GetEnvs() {
		id := e.GetEnvId()
		listed[id] = true
		if m.fwd.legacy[id] {
			delete(m.fwd.retireAt, id)
			out.Envs = append(out.Envs, e)
			continue
		}
		if !have[id] || m.cfg.ReplaceGrace <= 0 {
			delete(m.fwd.retireAt, id)
			continue
		}
		at, ok := m.fwd.retireAt[id]
		if !ok {
			at = now.Add(m.cfg.ReplaceGrace)
			m.fwd.retireAt[id] = at
			m.after(m.cfg.ReplaceGrace, m.reconcileLater)
			m.cfg.Log.Info("env proxy retiring: no legacy container left", "env", id)
		}
		if !now.Before(at) {
			delete(m.fwd.retireAt, id)
			continue
		}
		out.Envs = append(out.Envs, e)
	}
	for id := range m.fwd.retireAt {
		if !listed[id] {
			delete(m.fwd.retireAt, id)
		}
	}
	return out
}

// forwardLocked brings the virtual IPs, the routes and the DNS names in line with the applied
// set. Routes come up before a stale address is removed, so a listener never outlives it.
func (m *Manager) forwardLocked(nets []NetInfo) error {
	f := m.cfg.Forward
	svcs, err := PlanForward(m.req)
	if err != nil {
		return err // validated on Apply; only a hand-edited state file gets here
	}
	if err := f.Link.Ensure(); err != nil {
		return fmt.Errorf("forwarder: virtual IP interface: %w", err)
	}
	byName := netsByName(nets)
	var errs []error
	keys := map[string]bool{}
	want := map[netip.Addr]bool{}
	dns := map[string]vipdns.Network{}
	for _, n := range nets {
		if n.Sandbox {
			continue
		}
		gws := ipv4(n.Gateways)
		if len(gws) == 0 {
			continue
		}
		listen, dev, err := m.dnsListen(n.Name, gws, n.Bridge)
		if err != nil {
			errs = append(errs, err)
			if len(listen) == 0 {
				continue
			}
			// Allocated but not added: a listener already there keeps serving.
		}
		if f.EngineDNS {
			keys[dnsVIPKey(n.Name)] = true
			want[listen[0]] = true
		}
		dns[n.Name] = vipdns.Network{Gateways: listen, Device: dev, Names: map[string]netip.Addr{}}
	}
	var specs []netfwd.RouteSpec
	var rules []BridgePort
	var extRoutes []netfwd.RouteSpec
	var extRules []ExternalRule
	prevRoutes := m.fwd.lastRoutes
	ifIndex := map[string]int{} // bridge -> index, looked up once per pass
	prevRules := map[string]BridgePort{}
	for _, r := range m.fwd.vipRules {
		prevRules[r.Bridge+"|"+r.Addr.String()+"|"+strconv.Itoa(r.listenPort())] = r
	}
	// Listeners bind a port of their own and the service port is DNAT'd there (RenderNAT says
	// why), when the nat table can be programmed; otherwise the service port itself, as before.
	var ports *listenPorts
	if m.natReadyLocked() {
		var host []netip.AddrPort
		if f.HostListeners != nil {
			var err error
			if host, err = f.HostListeners(); err != nil {
				m.cfg.Log.Warn("forwarder: list host listeners", "err", err)
			}
		}
		ports = newListenPorts(host, prevRoutes)
	}
	for _, s := range svcs {
		for _, p := range s.Ports {
			if r := p.Redis; r != nil && r.External != nil {
				x := r.External
				extRoutes = append(extRoutes, netfwd.RouteSpec{
					Key: "ext|" + s.VIPKey() + "|" + strconv.Itoa(int(x.Port)), Env: s.Env,
					Listen: netip.AddrPortFrom(netip.IPv6Unspecified(), x.Port),
					Redis:  &netfwd.RedisSpec{Members: r.Members, User: r.User, Password: r.Password, Primary: r.Primary},
					TLS:    &netfwd.TLSSpec{CertPEM: x.CertPEM, KeyPEM: x.KeyPEM},
				})
				extRules = append(extRules, ExternalRule{Host: true, HostPort: x.Port, Allow: x.Allow, Closed: x.Closed})
			}
		}
		n, ok := byName[s.Network]
		if !ok || n.Bridge == "" {
			continue // the network is not on this node (yet)
		}
		key := s.VIPKey()
		keys[key] = true
		ip, err := f.Alloc.Get(key)
		if err != nil {
			errs = append(errs, fmt.Errorf("forwarder: %s: %w", key, err))
			continue
		}
		want[ip] = true
		if err := f.Link.Add(ip); err != nil {
			errs = append(errs, fmt.Errorf("forwarder: %s: add %s: %w", key, ip, err))
			// Keep what this service had (a transient netlink failure must not close its
			// listeners and sessions); a new one waits for the next reconcile.
			for _, p := range s.Ports {
				if old, ok := prevRoutes[s.RouteKey(p.Port)]; ok {
					specs = append(specs, old)
					if r, ok := prevRules[old.Device+"|"+old.Listen.Addr().String()+"|"+strconv.Itoa(int(old.Listen.Port()))]; ok {
						rules = append(rules, r)
					}
				}
			}
			continue
		}
		idx, ok := ifIndex[n.Bridge]
		if !ok {
			idx = f.ifIndex(n.Bridge)
			ifIndex[n.Bridge] = idx
		}
		for _, p := range s.Ports {
			listen := uint16(p.Port)
			if ports != nil {
				listen = ports.pick(s.RouteKey(p.Port), ip, uint16(p.Port))
			}
			spec := netfwd.RouteSpec{
				Key: s.RouteKey(p.Port), Env: s.Env, Listen: netip.AddrPortFrom(ip, listen),
				Device: n.Bridge, DeviceIndex: idx, Backends: p.Backends, Near: p.Near,
			}
			if r := p.Redis; r != nil {
				spec.Redis = &netfwd.RedisSpec{Members: r.Members, User: r.User, Password: r.Password, Primary: r.Primary, Reader: r.Reader}
			}
			specs = append(specs, spec)
			bp := BridgePort{Bridge: n.Bridge, Addr: ip, Port: p.Port}
			if int(listen) != p.Port {
				bp.Listen = int(listen)
			}
			rules = append(rules, bp)
		}
		if d, ok := dns[s.Network]; ok {
			for _, name := range s.Names {
				d.Names[name] = ip
			}
		}
	}
	extRoutes, extRules = m.ingressRoutesLocked(extRoutes, extRules)
	f.Alloc.Retain(keys)
	if err := f.Routes.Apply(specs); err != nil {
		errs = append(errs, err)
	}
	m.fwd.lastRoutes = map[string]netfwd.RouteSpec{}
	for _, sp := range specs {
		m.fwd.lastRoutes[sp.Key] = sp
	}
	m.fwd.vipRules = rules
	m.setExternalRoutesLocked(extRoutes, extRules, f.External != nil)
	if addrs, err := f.Link.Addrs(); err != nil {
		errs = append(errs, fmt.Errorf("forwarder: list virtual IPs: %w", err))
	} else {
		for _, a := range addrs {
			// The interface is the forwarder's alone: an address of a previous --vip-range goes
			// too.
			if !want[a] {
				if err := f.Link.Del(a); err != nil {
					errs = append(errs, fmt.Errorf("forwarder: remove %s: %w", a, err))
				}
			}
		}
	}
	if err := m.applyDNS(dns); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// setExternalRoutesLocked records the external TLS routes and rules of a pass (database external
// ports and ingress listeners) and the rules of listeners that just left, which stay as DROPs
// until their port is closed. serving is false when no dataplane serves external ports.
func (m *Manager) setExternalRoutesLocked(extRoutes []netfwd.RouteSpec, extRules []ExternalRule, serving bool) {
	if !serving {
		extRoutes, extRules = nil, nil
	}
	taken := map[uint16]bool{}
	for _, r := range extRules {
		taken[r.HostPort] = true
	}
	var closing []ExternalRule
	for _, sp := range m.fwd.extRoutes {
		p := sp.Listen.Port()
		if !m.fwd.extServed[sp.Key] || taken[p] || slices.ContainsFunc(extRoutes, func(n netfwd.RouteSpec) bool { return n.Key == sp.Key }) {
			continue
		}
		closing = append(closing, ExternalRule{Host: true, HostPort: p, Closed: true})
		taken[p] = true
	}
	m.fwd.extRoutes, m.fwd.extRules, m.fwd.extClosing = extRoutes, extRules, closing
}

// externalApplier is the dataplane's external TLS routes: the forwarder's, or on a node without
// the forwarder (Podman) the listener-only connection (Config.Ingress). Nil: none.
func (m *Manager) externalApplier() RouteApplier {
	if f := m.cfg.Forward; f != nil {
		return f.External
	}
	return m.cfg.Ingress
}

// ingressOnlyLocked is the forwarder pass of a node that serves database ingress listeners
// without the forwarder: no virtual IPs, routes or DNS, only the external TLS routes and the
// rules of their allowlists, which isolateLocked renders and applyExternalLocked opens after.
func (m *Manager) ingressOnlyLocked() {
	var routes []netfwd.RouteSpec
	var rules []ExternalRule
	routes, rules = m.ingressRoutesLocked(routes, rules)
	m.setExternalRoutesLocked(routes, rules, true)
}

// natReadyLocked reports whether route listeners bind ports of their own (fwd.nat), checking
// the nat table until it is available once.
func (m *Manager) natReadyLocked() bool {
	if m.fwd.nat || m.cfg.Isolator == nil {
		return m.fwd.nat
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	m.fwd.nat = m.cfg.Isolator.NATAvailable(ctx)
	return m.fwd.nat
}

// canonicalAllowKey returns an order- and duplicate-independent key for a
// port's allowlist, using canonical masked CIDR strings.
func canonicalAllowKey(allow []netip.Prefix) string {
	if len(allow) == 0 {
		return ""
	}
	ss := make([]string, len(allow))
	for i, p := range allow {
		ss[i] = p.Masked().String()
	}
	sort.Strings(ss)
	ss = slices.Compact(ss)
	return strings.Join(ss, ",")
}

// applyExternalLocked serves the external TLS listeners, after isolateLocked wrote their
// allowlists. A listener whose allowlist restricts its sources is not served while the rules are
// not enforced (ARCHITECTURE §14 "Enforcement failure"), except one the kernel already filters by
// this same list: a failed periodic rewrite changes nothing there. A closed one is never served.
func (m *Manager) applyExternalLocked() error {
	ext := m.externalApplier()
	if ext == nil {
		return nil
	}
	defer m.publishIngressStatusLocked()
	enforced, why, _ := m.ExternalAllowlist()
	var serve []netfwd.RouteSpec
	var withheld []string
	served, filtered := map[string]bool{}, map[string]string{}
	for i, sp := range m.fwd.extRoutes {
		r := m.fwd.extRules[i]
		if r.Closed {
			continue
		}
		allow := canonicalAllowKey(r.Allow)
		kept := m.fwd.extServed[sp.Key] && m.fwd.extFiltered[sp.Key] == allow
		if len(r.Allow) > 0 && !enforced && !kept {
			withheld = append(withheld, strconv.Itoa(int(r.HostPort)))
			continue
		}
		serve = append(serve, sp)
		served[sp.Key] = true
		if enforced || kept {
			filtered[sp.Key] = allow
		}
	}
	// isolateLocked already rewrote BERTH-EXTERNAL-INPUT when enforced is true: record what the
	// kernel actually filters now so a partial ext.Apply failure cannot leave a stale allowlist
	// cached and fail open if a subsequent rule rewrite fails.
	if enforced {
		m.fwd.extFiltered = filtered
	}
	m.fwd.extWithheld = withheld
	var werr error
	if len(withheld) > 0 {
		werr = fmt.Errorf("%w: external port(s) %s not served: %s", ErrAllowlistNotEnforced, strings.Join(withheld, ", "), why)
		if m.fwd.extServed == nil {
			// Just started: what the dataplane serves is not known here, and it may well serve
			// these ports with rules still in the kernel. Leave its external routes alone.
			return werr
		}
	}
	err := ext.Apply(serve)
	if err == nil {
		m.fwd.extServed, m.fwd.extFiltered = served, filtered
		if len(m.fwd.extClosing) > 0 {
			m.spawn(m.reconcileLater) // the closed listeners' DROP rules go now
		}
	}
	return errors.Join(err, werr)
}

func ipv4(as []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, a := range as {
		if a = a.Unmap(); a.Is4() {
			out = append(out, a)
		}
	}
	return out
}

// applyDNS replaces the DNS server's networks and records which could not listen.
func (m *Manager) applyDNS(nets map[string]vipdns.Network) error {
	m.fwd.dnsMu.Lock()
	defer m.fwd.dnsMu.Unlock()
	return m.applyDNSLocked(nets)
}

func (m *Manager) applyDNSLocked(nets map[string]vipdns.Network) error {
	err := m.cfg.Forward.DNS.Apply(nets)
	m.fwd.dnsNets = nets
	m.fwd.dnsFailed = map[string]bool{}
	if err != nil {
		// vipdns names the network of a listener it could not open.
		msg := err.Error()
		for name := range nets {
			if strings.Contains(msg, strconv.Quote(name)) {
				m.fwd.dnsFailed[name] = true
			}
		}
		return fmt.Errorf("forwarder DNS: %w", err)
	}
	return nil
}

// dnsGateways are the gateways the DNS server serves (for the isolation rules). With EngineDNS
// they are every gateway: the engine's DNS answers there, for its own bridge only as well.
func (m *Manager) dnsGateways(nets []NetInfo) []BridgeAddr {
	var out []BridgeAddr
	if m.cfg.Forward.EngineDNS {
		for _, n := range nets {
			if n.Sandbox {
				continue
			}
			for _, g := range ipv4(n.Gateways) {
				out = append(out, BridgeAddr{Bridge: n.Bridge, Addr: g})
			}
		}
		return out
	}
	m.fwd.dnsMu.Lock()
	defer m.fwd.dnsMu.Unlock()
	for _, n := range nets {
		if n.Sandbox {
			continue
		}
		d, ok := m.fwd.dnsNets[n.Name]
		if !ok || m.fwd.dnsFailed[n.Name] {
			continue
		}
		for _, g := range d.Gateways {
			out = append(out, BridgeAddr{Bridge: n.Bridge, Addr: g})
		}
	}
	return out
}

// ContainerResolver returns the resolver of a container about to be created on network: the
// bridge's gateway (the network's DNS address with EngineDNS), where the agent's DNS answers
// the forwarder's names, then the host's non-loopback resolvers. nil (the engine's defaults, a
// legacy container) when the forwarder is off, the network has no IPv4 gateway or the DNS
// server cannot listen there. The listener is
// opened here when the network is new, so the container's first lookup finds it.
func (m *Manager) ContainerResolver(ctx context.Context, network string) *docker.ContainerResolver {
	servers := m.containerDNS(ctx, network)
	if len(servers) == 0 {
		return nil
	}
	rc := &docker.ContainerResolver{Servers: servers, Search: []string{vipdns.SearchDomain}}
	if f := m.cfg.Forward; f.Options != nil {
		for _, option := range f.Options() {
			if !strings.HasPrefix(option, "ndots:") {
				rc.Options = append(rc.Options, option)
			}
		}
	}
	// Service FQDNs as well as slugs search the agent first. Docker still resolves
	// local aliases after an unknown search candidate, and public names resolve normally.
	rc.Options = append(rc.Options, "ndots:15")
	return rc
}

func (m *Manager) containerDNS(ctx context.Context, network string) []netip.Addr {
	f := m.cfg.Forward
	if f == nil || !strings.HasPrefix(network, docker.NetworkPrefix) {
		return nil
	}
	// A container created without the agent resolver stays legacy for good, so a transient
	// failure to list the networks is retried, and a network already served keeps its gateway.
	nets, err := m.cfg.Docker.Networks(ctx)
	for i := 0; err != nil && i < 3 && ctx.Err() == nil; i++ {
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
		nets, err = m.cfg.Docker.Networks(ctx)
	}
	// gws and dev: where the DNS server listens for this network (dnsListen).
	var gws []netip.Addr
	var dev string
	if err != nil {
		m.fwd.dnsMu.Lock()
		cur, ok := m.fwd.dnsNets[network]
		failed := m.fwd.dnsFailed[network]
		m.fwd.dnsMu.Unlock()
		if !ok || failed || len(cur.Gateways) == 0 {
			m.cfg.Log.Warn("forwarder DNS for a new container", "network", network, "err", err)
			return nil
		}
		gws, dev = cur.Gateways, cur.Device
	}
	for _, n := range nets {
		if n.Sandbox || n.Name != network {
			continue
		}
		if gws, dev = ipv4(n.Gateways), n.Bridge; len(gws) == 0 {
			return nil
		}
		var lerr error
		if gws, dev, lerr = m.dnsListen(network, gws, dev); lerr != nil {
			m.cfg.Log.Warn("forwarder DNS for a new container", "network", network, "err", lerr)
			return nil
		}
	}
	if len(gws) == 0 {
		return nil
	}
	m.fwd.dnsMu.Lock()
	cur, ok := m.fwd.dnsNets[network]
	if !ok {
		// A network new to this node: its routes and names were skipped until now.
		defer m.spawn(m.reconcileLater)
	}
	if !ok || !slices.Equal(cur.Gateways, gws) || cur.Device != dev {
		next := maps.Clone(m.fwd.dnsNets)
		if next == nil {
			next = map[string]vipdns.Network{}
		}
		// A gone network whose gateway address this one reuses must not answer its names
		// here until the next reconcile.
		for name, n := range next {
			if name != network && slices.ContainsFunc(n.Gateways, func(g netip.Addr) bool { return slices.Contains(gws, g) }) {
				delete(next, name)
			}
		}
		next[network] = vipdns.Network{Gateways: gws, Device: dev, Names: cur.Names}
		if err := m.applyDNSLocked(next); err != nil {
			m.cfg.Log.Warn("forwarder DNS for a new container", "network", network, "err", err)
		}
	}
	failed := m.fwd.dnsFailed[network]
	m.fwd.dnsMu.Unlock()
	if failed {
		return nil
	}
	out := []netip.Addr{gws[0]}
	if f.Fallback != nil {
		for _, a := range f.Fallback() {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// LegacyResolvers lists this node's environments with legacy containers (Heartbeat). It lists
// the containers again (one labelled ContainerList), and asks for a reconcile when the set of
// environments changed, so a proxy nobody needs any more starts its grace at once. known is
// false when Docker could not be listed: an empty list would read as "no legacy containers"
// and let the panel retire proxies they still use.
func (m *Manager) LegacyResolvers(ctx context.Context) (envs []*agentpb.LegacyResolverEnv, known bool) {
	if m.cfg.Forward == nil || m.cfg.Containers == nil {
		return nil, true
	}
	cs, err := m.cfg.Containers.BerthContainers(ctx)
	if err != nil {
		m.cfg.Log.Warn("list containers for the heartbeat's legacy resolvers", "err", err)
		return nil, false
	}
	m.fwd.legacyMu.Lock()
	list := legacyResolvers(cs)
	changed := !sameEnvs(list, m.fwd.legacyList)
	m.fwd.legacyList = list
	m.fwd.legacyMu.Unlock()
	if changed {
		m.spawn(m.reconcileLater)
	}
	return cloneLegacy(list), true
}

func sameEnvs(a, b []*agentpb.LegacyResolverEnv) bool {
	return slices.EqualFunc(a, b, func(x, y *agentpb.LegacyResolverEnv) bool { return x.GetEnvId() == y.GetEnvId() })
}

func cloneLegacy(in []*agentpb.LegacyResolverEnv) []*agentpb.LegacyResolverEnv {
	out := make([]*agentpb.LegacyResolverEnv, len(in))
	for i, e := range in {
		out[i] = proto.Clone(e).(*agentpb.LegacyResolverEnv)
	}
	return out
}

// ContainersChanged is called on a container start, stop or death: the local backend map is
// dropped at once (a freed port or address may go to another container) and rebuilt shortly.
func (m *Manager) ContainersChanged() {
	f := m.cfg.Forward
	if f == nil || f.Local == nil || m.cfg.Containers == nil {
		return
	}
	f.Local.Invalidate()
	m.fwd.localGen.Add(1)
	if !m.fwd.localRun.CompareAndSwap(false, true) {
		return
	}
	go func() {
		for {
			time.Sleep(200 * time.Millisecond)
			gen := m.fwd.localGen.Load()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			cs, err := m.cfg.Containers.BerthContainers(ctx)
			cancel()
			if err == nil && m.fwd.localGen.Load() == gen {
				f.Local.Set(cs)
			}
			m.fwd.localRun.Store(false)
			// An event since the listing invalidated the map again: list once more, unless
			// that event's own call already took over.
			if err != nil || m.fwd.localGen.Load() == gen || !m.fwd.localRun.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

// persistable is req without the Redis probe credentials and external TLS keys, which never
// reach the disk: after a restart the dataplane keeps the ones it has (or, restarted itself,
// the routes follow the recorded primary and external listeners wait) until the panel pushes
// them again.
func persistable(req *agentpb.ApplyEnvProxies) *agentpb.ApplyEnvProxies {
	c := proto.Clone(req).(*agentpb.ApplyEnvProxies)
	for _, e := range c.GetEnvs() {
		for _, s := range e.GetServices() {
			if r := s.GetRedis(); r != nil {
				r.Probe = nil
				if x := r.GetExternal(); x != nil {
					x.KeyPem, x.CertPem = nil, nil // the pair comes back with the panel's next push
				}
			}
		}
	}
	return c
}

// HostDNSOptions returns the resolver options containers get with the agent resolver, or nil
// for the host's own. Docker's embedded DNS answers a single-label name (a service slug) itself,
// with nothing, when the container's options carry an explicit ndots, instead of forwarding it
// to the agent's DNS; without one it sets ndots:0 itself. So a host (or a node that is itself a
// container) whose resolv.conf sets ndots gets its other options without it.
func HostDNSOptions(resolvConf string) []string {
	data, err := os.ReadFile(resolvConf)
	if err != nil {
		return nil
	}
	return dnsOptionsWithoutNdots(string(data))
}

func dnsOptionsWithoutNdots(resolvConf string) []string {
	var opts []string
	ndots := false
	for line := range strings.SplitSeq(resolvConf, "\n") {
		if i := strings.IndexAny(line, "#;"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "options" {
			continue
		}
		for _, o := range f[1:] {
			if strings.HasPrefix(o, "ndots:") {
				ndots = true
				continue
			}
			if !slices.Contains(opts, o) {
				opts = append(opts, o)
			}
		}
	}
	if !ndots {
		return nil
	}
	if len(opts) == 0 {
		// Any option replaces the host's; this one is the resolvers' default.
		opts = []string{"timeout:5"}
	}
	return opts
}
