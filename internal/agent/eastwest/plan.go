// Package eastwest gives services of one environment on different nodes a way to reach each
// other by slug (docs/ARCHITECTURE.md, "East-west traffic and isolation").
//
// For every service the panel lists for this node, the agent runs one system proxy container
// (berth-envproxy-<envid>-<alias>, pinned HAProxy) on the environment's network. Its network
// aliases are the service's slug and hostnames (the service has no routed instance on this
// node), and it forwards TCP <alias>:<port> to the remote backends (mesh IP:published port)
// with a connect timeout, active health checks and a retry on the next backend. One container
// per service, because network aliases and the container address are fixed at create time: a
// service whose names change is the only one whose container is replaced.
//
// The isolation half (iptables.go) keeps every container on a berth-* bridge off the mesh and
// host addresses, except each proxy container, which may reach exactly its listed backends.
package eastwest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/vipdns"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Container labels. Proxy containers never carry berth.instance, so the user-container code
// paths (stop, remove, logs, Hello reconciliation) never see them.
const (
	LabelSystem  = "berth.system"
	SystemProxy  = "envproxy"
	LabelOrg     = "berth.org"
	LabelProject = "berth.project"
	LabelEnv     = "berth.env"
	LabelAliases = "berth.envproxy.aliases"
	// LabelKey covers what cannot change on a running container (image, network, aliases).
	LabelKey = "berth.envproxy.key"

	NamePrefix = "berth-envproxy-"

	// MaxServicesPerEnv bounds one environment's proxy set (one container per service).
	MaxServicesPerEnv = 256
	maxBackends       = 64
)

// DefaultImage is the pinned proxy image (multi-arch index digest).
const DefaultImage = core.HAProxyImage

var (
	envIDRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`)
	aliasRE   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	labelIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// ErrInvalid marks a request the agent refuses.
var ErrInvalid = errors.New("invalid env proxy request")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Service is one proxied service: clients dial Alias:Port.
type Service struct {
	Alias               string
	Hostname            string
	LegacyHostname      string
	EnvironmentHostname string
	Port                int
	Backends            []netip.AddrPort // sorted, deduplicated
	// Near are the backends in this node's region (subset of Backends): the forwarder dials them
	// first and the others when they all failed. HAProxy envproxies ignore it.
	Near []netip.AddrPort
	// Extra are further ports the same names listen on (a D2 member's replication port).
	Extra []Listener
	// Instance: the alias of one instance, which changes with every deployment (it has no
	// hostnames or extra ports).
	Instance bool
	// Local: a service with a routed copy on this node (EnvProxy.local_services). The forwarder
	// answers its name in the search domain, and only that name, with the local copies; the
	// bare alias stays the engine's DNS (the containers' own alias). No HAProxy proxy.
	Local bool
	// Redis: the agent forwarder follows the member reporting role:master on Port (HAProxy
	// envproxies never see it; they use Backends, which may be empty).
	Redis *RedisRoute
}

// RedisRoute is a replicated Redis/Valkey route (ProxiedService.redis), validated.
type RedisRoute struct {
	Members []netip.AddrPort // the panel's order, recorded primary first
	Primary netip.AddrPort   // zero: unknown
	// User and Password authenticate the forwarder's ROLE probes. Memory only: the state file
	// never holds them (saveLocked strips them).
	User, Password string
	// External is the database's external TLS port on this node (RedisRoute.external); nil:
	// none here.
	External *ExternalListener
	// Read are the members of the read-only route, nearest first, and ReadPort the port it
	// listens on (RedisRoute.read_members, read_port); none: no read route. Reader marks the
	// route PlanForward derives from them.
	Read     []netip.AddrPort
	ReadPort int
	Reader   bool
}

// ExternalListener is a database external port the dataplane serves with TLS on every host
// address (ARCHITECTURE §14).
type ExternalListener struct {
	Port   uint16
	Allow  []netip.Prefix // empty: every address, unless Closed
	Closed bool
	// CertPEM and KeyPEM are memory only (the state file has neither the key nor, after a
	// restart, anything to serve until the panel pushes it again; the dataplane keeps its own).
	CertPEM, KeyPEM []byte
}

// maxExternalPEM bounds a certificate chain or key.
const maxExternalPEM = 64 << 10

// names are the DNS names clients use for s, in the order of its proxy's network aliases.
func (s Service) names() []string {
	if s.Local {
		return []string{s.Alias + "." + vipdns.SearchDomain}
	}
	out := []string{s.Alias}
	if s.EnvironmentHostname != "" && s.EnvironmentHostname != s.Hostname && s.EnvironmentHostname != s.LegacyHostname {
		out = append(out, s.EnvironmentHostname)
	}
	if s.Hostname != "" {
		out = append(out, s.Hostname)
	}
	if s.LegacyHostname != "" && s.LegacyHostname != s.Hostname {
		out = append(out, s.LegacyHostname)
	}
	return out
}

// Listener is one extra port of a Service and where it forwards.
type Listener struct {
	Port     int
	Backends []netip.AddrPort // sorted, deduplicated
	Near     []netip.AddrPort // the backends in this node's region, dialled first (subset of Backends)
}

// ports are every port s listens on.
func (s Service) ports() []int {
	out := []int{s.Port}
	for _, x := range s.Extra {
		out = append(out, x.Port)
	}
	return out
}

// Proxy is one proxy container: one service, all its names and ports. Services never share a
// container, so a change to one service's names (the only thing a running container cannot take
// in place) never restarts, re-addresses or reloads another service's proxy.
type Proxy struct {
	EnvID    string
	Network  string
	Name     string
	Labels   map[string]string // org, project, env (validated)
	Services []Service         // exactly one
}

// Aliases are the network aliases of the container: the names the forwarder answers, and the
// alias in the forwarder's search domain too, so `<alias>.agent.berth.internal` resolves on a
// node served by this proxy as it does behind the forwarder (a node without the forwarder has
// no agent DNS and no search list, so a program that dials the fully qualified name needs it).
func (p Proxy) Aliases() []string {
	var out []string
	for _, s := range p.Services {
		out = append(out, s.names()...)
		out = append(out, s.Alias+"."+vipdns.SearchDomain)
	}
	return out
}

// Key changes whenever the container must be recreated rather than reloaded.
func (p Proxy) Key(image string) string {
	h := sha256.New()
	fmt.Fprintf(h, "v1\x00%s\x00%s\x00%s", image, p.Network, strings.Join(p.Aliases(), ","))
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// Backends lists every backend of the proxy (the iptables allowlist of its container).
func (p Proxy) Backends() []netip.AddrPort {
	seen := map[netip.AddrPort]bool{}
	var out []netip.AddrPort
	for _, s := range p.Services {
		lists := [][]netip.AddrPort{s.Backends}
		for _, x := range s.Extra {
			lists = append(lists, x.Backends)
		}
		for _, b := range slices.Concat(lists...) {
			if !seen[b] {
				seen[b] = true
				out = append(out, b)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return addrPortLess(out[i], out[j]) })
	return out
}

func addrPortLess(a, b netip.AddrPort) bool {
	if c := a.Addr().Compare(b.Addr()); c != 0 {
		return c < 0
	}
	return a.Port() < b.Port()
}

// ProxyName is the container name of a service's proxy. Environment ids have no hyphen, so the
// name is unambiguous.
func ProxyName(envID, alias string) string { return NamePrefix + envID + "-" + alias }

// Plan validates a request and turns it into one proxy container per service, sorted by name.
// Services without backends are dropped (nothing to forward to). The output is deterministic
// and depends on the service alone: nothing about other services decides where it runs, so
// there is no assignment to keep stable.
func Plan(req *agentpb.ApplyEnvProxies) ([]Proxy, error) {
	envs, err := parseRequest(req)
	if err != nil {
		return nil, err
	}
	var out []Proxy
	for _, e := range envs {
		for _, s := range e.Services {
			// HAProxy forwards only listed backends; a Redis route without them is the forwarder's.
			if len(s.Backends) == 0 || s.Local {
				continue
			}
			labels := map[string]string{}
			maps.Copy(labels, e.Labels)
			out = append(out, Proxy{EnvID: e.ID, Network: e.Network, Name: ProxyName(e.ID, s.Alias), Labels: labels, Services: []Service{s}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// parsedEnv is one validated environment of a request: services with backends or a Redis
// route, sorted by alias.
type parsedEnv struct {
	ID, Network string
	Labels      map[string]string
	Services    []Service
}

// parseRequest validates a request. Services with neither backends nor Redis members are
// dropped (nothing to forward to).
func parseRequest(req *agentpb.ApplyEnvProxies) ([]parsedEnv, error) {
	var out []parsedEnv
	seenEnv := map[string]bool{}
	for _, e := range req.GetEnvs() {
		envID := e.GetEnvId()
		if !envIDRE.MatchString(envID) {
			return nil, invalid("environment id %q", envID)
		}
		if seenEnv[envID] {
			return nil, invalid("environment %s listed twice", envID)
		}
		seenEnv[envID] = true
		env := core.Environment{ID: envID, DNSCode: e.GetDnsCode(), Kind: core.EnvKind(e.GetEnvironmentKind())}
		if env.DNSCode != "" && (!core.ValidEnvironmentDNSCode(env.DNSCode) || (env.Kind != core.EnvProduction && env.Kind != core.EnvPreview)) {
			return nil, invalid("environment %s: invalid DNS namespace", envID)
		}
		// The proxy of env X may only join env X's network.
		if e.GetNetwork() != "berth-"+envID {
			return nil, invalid("environment %s: network must be berth-%s", envID, envID)
		}
		labels := map[string]string{LabelEnv: envID}
		for k, v := range e.GetLabels() {
			switch k {
			case LabelOrg, LabelProject:
				if !labelIDRE.MatchString(v) {
					return nil, invalid("environment %s: label %s", envID, k)
				}
				labels[k] = v
			case LabelEnv:
				if v != envID {
					return nil, invalid("environment %s: label %s does not match", envID, k)
				}
			default:
				return nil, invalid("environment %s: unexpected label %q", envID, k)
			}
		}
		if len(e.GetServices())+len(e.GetLocalServices()) > MaxServicesPerEnv {
			return nil, invalid("environment %s: more than %d services", envID, MaxServicesPerEnv)
		}
		type entry struct {
			s     *agentpb.ProxiedService
			local bool
		}
		var entries []entry
		for _, s := range e.GetServices() {
			entries = append(entries, entry{s, false})
		}
		for _, s := range e.GetLocalServices() {
			if s.GetInstance() || s.GetRedis() != nil {
				return nil, invalid("environment %s: local service %s is an instance or a Redis route", envID, s.GetAlias())
			}
			entries = append(entries, entry{s, true})
		}
		var svcs []Service
		seenAlias := map[string]bool{}
		for _, ent := range entries {
			s := ent.s
			alias := s.GetAlias()
			if !aliasRE.MatchString(alias) {
				return nil, invalid("environment %s: alias %q", envID, alias)
			}
			if seenAlias[alias] {
				return nil, invalid("environment %s: alias %s listed twice", envID, alias)
			}
			seenAlias[alias] = true
			if s.GetInstance() && (s.GetServiceId() != "" || s.GetDnsLabel() != "" || len(s.GetExtraPorts()) > 0) {
				return nil, invalid("environment %s: instance alias %s has a hostname or extra ports", envID, alias)
			}
			hostname, legacyHostname, environmentHostname := "", "", ""
			if s.GetDnsLabel() != "" && (s.GetServiceId() == "" || !core.ValidServiceDNSLabel(s.GetDnsLabel())) {
				return nil, invalid("environment %s: invalid service DNS label", envID)
			}
			if id := s.GetServiceId(); id != "" {
				if !envIDRE.MatchString(id) {
					return nil, invalid("environment %s: service id %q", envID, id)
				}
				sv := core.Service{ID: id, DNSLabel: s.GetDnsLabel()}
				hostname = sv.ServiceHostname(env)
				environmentHostname = env.ServiceHostname(id)
				legacyHostname = core.ServiceHostname(id, envID)
				for _, name := range sv.ServiceHostnames(env) {
					for label := range strings.SplitSeq(name, ".") {
						if !aliasRE.MatchString(label) {
							return nil, invalid("environment %s: service hostname %q", envID, name)
						}
					}
					if seenAlias[name] {
						return nil, invalid("environment %s: hostname %s listed twice", envID, name)
					}
					seenAlias[name] = true
				}
			}
			if s.GetPort() < 1 || s.GetPort() > 65535 {
				return nil, invalid("environment %s: %s: port %d", envID, alias, s.GetPort())
			}
			if len(s.GetBackends()) > maxBackends {
				return nil, invalid("environment %s: %s: more than %d backends", envID, alias, maxBackends)
			}
			backends, err := parseBackends(envID, alias, s.GetBackends())
			if err != nil {
				return nil, err
			}
			near, err := parseNear(envID, alias, s.GetNearBackends(), backends)
			if err != nil {
				return nil, err
			}
			redis, err := parseRedis(envID, alias, s.GetRedis())
			if err != nil {
				return nil, err
			}
			if len(backends) == 0 && redis == nil {
				continue
			}
			if len(s.GetExtraPorts()) > docker.MaxExtraPorts {
				return nil, invalid("environment %s: %s: more than %d extra ports", envID, alias, docker.MaxExtraPorts)
			}
			var extra []Listener
			seenPort := map[int32]bool{s.GetPort(): true}
			for _, x := range s.GetExtraPorts() {
				if x.GetPort() < 1 || x.GetPort() > 65535 || seenPort[x.GetPort()] {
					return nil, invalid("environment %s: %s: extra port %d", envID, alias, x.GetPort())
				}
				seenPort[x.GetPort()] = true
				if len(x.GetBackends()) > maxBackends {
					return nil, invalid("environment %s: %s: more than %d backends", envID, alias, maxBackends)
				}
				bs, err := parseBackends(envID, alias, x.GetBackends())
				if err != nil {
					return nil, err
				}
				near, err := parseNear(envID, alias, x.GetNearBackends(), bs)
				if err != nil {
					return nil, err
				}
				if len(bs) > 0 {
					extra = append(extra, Listener{Port: int(x.GetPort()), Backends: bs, Near: near})
				}
			}
			if redis != nil && redis.ReadPort != 0 && seenPort[int32(redis.ReadPort)] {
				return nil, invalid("environment %s: %s: Redis read port %d is another listener's", envID, alias, redis.ReadPort)
			}
			sort.Slice(extra, func(i, j int) bool { return extra[i].Port < extra[j].Port })
			svcs = append(svcs, Service{Alias: alias, Hostname: hostname, LegacyHostname: legacyHostname, EnvironmentHostname: environmentHostname, Port: int(s.GetPort()), Backends: backends, Near: near, Extra: extra, Instance: s.GetInstance(), Redis: redis, Local: ent.local})
		}
		if len(svcs) == 0 {
			continue
		}
		sort.Slice(svcs, func(i, j int) bool { return svcs[i].Alias < svcs[j].Alias })
		out = append(out, parsedEnv{ID: envID, Network: e.GetNetwork(), Labels: labels, Services: svcs})
	}
	return out, nil
}

// maxProbeCredential bounds the probe user and password (they go into an AUTH command).
const maxProbeCredential = 256

// parseRedis validates a Redis route: members like backends but in the panel's order (the
// recorded primary first), the primary one of them. nil: no route (or no members).
func parseRedis(envID, alias string, r *agentpb.RedisRoute) (*RedisRoute, error) {
	if r == nil || len(r.GetMembers()) == 0 {
		return nil, nil
	}
	if len(r.GetMembers()) > maxBackends {
		return nil, invalid("environment %s: %s: more than %d Redis members", envID, alias, maxBackends)
	}
	out := &RedisRoute{User: r.GetProbe().GetUser(), Password: r.GetProbe().GetPassword()}
	if len(out.User) > maxProbeCredential || len(out.Password) > maxProbeCredential ||
		strings.ContainsAny(out.User, " \r\n\x00") || strings.ContainsAny(out.Password, "\r\n\x00") {
		return nil, invalid("environment %s: %s: Redis probe credentials", envID, alias)
	}
	seen := map[netip.AddrPort]bool{}
	for _, m := range r.GetMembers() {
		ap, err := parseAddrPort(m)
		if err != nil {
			return nil, invalid("environment %s: %s: Redis member %q", envID, alias, m)
		}
		if !seen[ap] {
			seen[ap] = true
			out.Members = append(out.Members, ap)
		}
	}
	if p := r.GetPrimary(); p != "" {
		ap, err := parseAddrPort(p)
		if err != nil || !seen[ap] {
			return nil, invalid("environment %s: %s: Redis primary %q is not a member", envID, alias, p)
		}
		out.Primary = ap
	}
	if len(r.GetReadMembers()) > 0 {
		if len(r.GetReadMembers()) > maxBackends {
			return nil, invalid("environment %s: %s: more than %d Redis read members", envID, alias, maxBackends)
		}
		if p := r.GetReadPort(); p < 1 || p > 65535 {
			return nil, invalid("environment %s: %s: Redis read port %d", envID, alias, p)
		}
		out.ReadPort = int(r.GetReadPort())
		seenRead := map[netip.AddrPort]bool{}
		for _, m := range r.GetReadMembers() {
			ap, err := parseAddrPort(m)
			if err != nil {
				return nil, invalid("environment %s: %s: Redis read member %q", envID, alias, m)
			}
			if !seenRead[ap] {
				seenRead[ap] = true
				out.Read = append(out.Read, ap)
			}
		}
	}
	if x := r.GetExternal(); x != nil {
		// The same rules as a container's external port (range, reserved ports, prefixes).
		if err := docker.ValidateExternalPorts([]*agentpb.ExternalPort{{HostPort: x.GetPort(), ContainerPort: x.GetPort(), AllowCidrs: x.GetAllowCidrs()}}); err != nil {
			return nil, invalid("environment %s: %s: external port: %v", envID, alias, err)
		}
		if len(x.GetCertPem()) > maxExternalPEM || len(x.GetKeyPem()) > maxExternalPEM {
			return nil, invalid("environment %s: %s: external TLS certificate too large", envID, alias)
		}
		l := &ExternalListener{Port: uint16(x.GetPort()), Closed: x.GetClosed(), CertPEM: x.GetCertPem(), KeyPEM: x.GetKeyPem()}
		for _, c := range x.GetAllowCidrs() {
			pf, _ := docker.ParseAllowCIDR(c) // validated above
			l.Allow = append(l.Allow, pf)
		}
		out.External = l
	}
	return out, nil
}

// parseAddrPort accepts IP:port with a port and a specified, zone-free address.
func parseAddrPort(s string) (netip.AddrPort, error) {
	ap, err := netip.ParseAddrPort(s)
	if err != nil || ap.Port() == 0 || !ap.Addr().IsValid() || ap.Addr().IsUnspecified() || ap.Addr().Zone() != "" {
		return netip.AddrPort{}, errors.New("invalid address")
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), nil
}

// parseBackends validates, normalizes, deduplicates and sorts backend addresses.
func parseBackends(envID, alias string, in []string) ([]netip.AddrPort, error) {
	seen := map[netip.AddrPort]bool{}
	var out []netip.AddrPort
	for _, b := range in {
		ap, err := parseAddrPort(b)
		if err != nil {
			return nil, invalid("environment %s: %s: backend %q", envID, alias, b)
		}
		if !seen[ap] {
			seen[ap] = true
			out = append(out, ap)
		}
	}
	sort.Slice(out, func(i, j int) bool { return addrPortLess(out[i], out[j]) })
	return out, nil
}

// parseNear validates the near backends and keeps those that are also in backends (a stray
// address names no backend). They are only a preference, so an unknown one is dropped, not an
// error; a malformed one is.
func parseNear(envID, alias string, in []string, backends []netip.AddrPort) ([]netip.AddrPort, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxBackends {
		return nil, invalid("environment %s: %s: more than %d near backends", envID, alias, maxBackends)
	}
	all, err := parseBackends(envID, alias, in)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(ap netip.AddrPort) bool { return !slices.Contains(backends, ap) }), nil
}

// Config renders the HAProxy configuration of a proxy. Every interpolated value was validated
// by Plan (aliases are DNS labels, backends parsed addresses), so nothing can break the syntax.
//
// TCP mode, round robin, a 2 s connect timeout and two retries that redispatch to another
// backend; active TCP checks every 3 s take a dead backend out after two failures and put it
// back after one success. No client or server timeout: an idle connection (SUBSCRIBE, BLPOP 0)
// stays open; TCP keepalive on both sides (idle 30 s, interval 10 s, 3 probes) finds dead peers.
func (p Proxy) Config() []byte {
	var b strings.Builder
	b.WriteString("# Generated by berth-agent for environment " + p.EnvID + "; do not edit.\n")
	b.WriteString(`global
    maxconn 20000
    log stdout format raw local0 notice

defaults
    mode tcp
    log global
    option dontlognull
    timeout connect 2s
    timeout check 2s
    option clitcpka
    option srvtcpka
    clitcpka-idle 30s
    clitcpka-intvl 10s
    clitcpka-cnt 3
    srvtcpka-idle 30s
    srvtcpka-intvl 10s
    srvtcpka-cnt 3
    retries 2
    option redispatch 1
    default-server inter 3s fall 2 rise 1
`)
	for _, s := range p.Services {
		fmt.Fprintf(&b, "\nfrontend fe_%s\n    bind :%d\n    default_backend be_%s\n", s.Alias, s.Port, s.Alias)
		fmt.Fprintf(&b, "\nbackend be_%s\n    balance roundrobin\n", s.Alias)
		for i, be := range s.Backends {
			fmt.Fprintf(&b, "    server b%d %s check\n", i, be.String())
		}
		for _, x := range s.Extra {
			name := fmt.Sprintf("%s_p%d", s.Alias, x.Port)
			fmt.Fprintf(&b, "\nfrontend fe_%s\n    bind :%d\n    default_backend be_%s\n", name, x.Port, name)
			fmt.Fprintf(&b, "\nbackend be_%s\n    balance roundrobin\n", name)
			// No active check: a TCP probe of a TLS listener (sqld's gRPC) only adds handshake
			// errors to the member's log. A failed connect still moves to the next server
			// (retries, redispatch).
			for i, be := range x.Backends {
				fmt.Fprintf(&b, "    server b%d %s\n", i, be.String())
			}
		}
	}
	return []byte(b.String())
}

// ConfigHash identifies a rendered config.
func ConfigHash(cfg []byte) string {
	h := sha256.Sum256(cfg)
	return hex.EncodeToString(h[:])[:24]
}
