// Package eastwest computes, per node, which services of each environment must be reached
// through a proxy because they run elsewhere, and pushes the sets to the agents
// (ApplyEnvProxies; docs/ARCHITECTURE.md, "East-west traffic and isolation").
package eastwest

import (
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/duckdb"
)

// Input is the live route table as the computation sees it.
type Input struct {
	// Instances are live instances (any state); only healthy, routed ones become backends,
	// but any live instance makes its environment present on its node.
	Instances []core.Instance
	// Services by id, each loaded through the org-scoped store of the instance's org.
	Services     map[string]core.Service
	Environments map[string]core.Environment
	// Nodes are the nodes to compute for (the connected ones).
	Nodes []string
	// Forwarder are the nodes whose agent advertises Hello.db_forwarder: they also get a
	// ProxiedService.redis route for every replicated Redis/Valkey of their environments.
	Forwarder map[string]bool
	// Redis describes replicated Redis/Valkey databases by redisKey(service, environment): the
	// recorded primary and the probe credentials. Missing: primary 0, no probe.
	Redis map[string]RedisInfo
	// Regions is the region of each node (missing or empty: none). A proxy's backends in the
	// region of the node it is computed for are listed as near_backends, which the agent's
	// forwarder dials first.
	Regions map[string]string
	// ExternalTLS are the forwarder nodes whose dataplane serves external TLS ports
	// (Hello.db_forwarder_external_tls).
	ExternalTLS map[string]bool
	// ReadRoutes are the forwarder nodes whose agent serves RedisRoute.read_members
	// (Hello.db_read_routes): they get the read-only route of every replicated Redis.
	ReadRoutes map[string]bool
}

// RedisInfo is what the forwarder route of a replicated Redis/Valkey needs besides its members.
type RedisInfo struct {
	Primary int // the recorded primary's ordinal
	// ProbePassword is core.RedisProbePassword of the database password ("": unknown, no probe).
	ProbePassword string
	// External is the database's external TLS port when the dataplane of its node serves it
	// (no container publishes it); nil: none.
	External *ExternalInfo
}

// ExternalInfo is a database external port for the dataplane (RedisRoute.external).
type ExternalInfo struct {
	Node       string
	Port       int
	AllowCIDRs []string
	CertPEM    []byte
	KeyPEM     []byte // memory only
}

func redisKey(serviceID, envID string) string { return serviceID + "|" + envID }

// redisReplicated reports whether sv gets forwarder routes: a replicated Redis or Valkey.
func redisReplicated(sv *core.Service) bool {
	return databases.Replicated(sv) && sv.Source.DatabaseKind == "redis"
}

// redisMember is one live member container of a replicated Redis/Valkey.
type redisMember struct {
	ordinal int
	node    string
	state   core.InstanceState
	addr    netip.AddrPort
}

type envKey struct{ org, env string }

// routable is what clients may be sent to: healthy, with traffic weight, and an address.
func routable(i core.Instance) bool {
	return i.State == core.InstanceHealthy && i.Weight > 0 && i.BackendAddr != ""
}

// peerReachable is what another instance of the same service may be sent to by its instance
// alias: any live copy with an address, routed or not. A new lease holder may still be starting,
// and a draining one keeps its lease until it stops.
func peerReachable(i core.Instance) bool {
	switch i.State {
	case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
		return i.BackendAddr != ""
	}
	return false
}

// aliases are the names an instance is dialled by in its environment: the service slug, except
// for a clustered database, whose members are dialled by their member alias and whose proxies
// carry the slug. While no proxy of it is live (a single-copy database being migrated to
// members), its members carry the slug too, as MongoDB members always do; a replicated Redis's
// never do (forwarder mode has no proxy, and only the master may get the slug's clients).
func aliases(sv *core.Service, i core.Instance, proxied bool) []string {
	if !databases.Replicated(sv) || i.Member == databases.ProxyMember {
		return []string{sv.Slug}
	}
	a := []string{databases.MemberAlias(sv.Slug, i.Member)}
	// A replicated Redis's members never carry the slug: an envproxy would balance clients over
	// replicas too (READONLY). Without a proxy only the agents' forwarders reach it by the slug.
	if !proxied && !redisReplicated(sv) {
		a = append(a, sv.Slug)
	}
	return a
}

// Compute returns, for every node in in.Nodes, the environments that have live instances on it
// and the services of each such environment that have routed instances on other nodes but
// none on this one. Grouping is by (org, environment) of the instance, and a service is used
// only when it belongs to the same org (and the environment's single project), so nothing of
// another environment, let alone another org, is ever listed.
//
// A service with a routed instance on the node is not proxied there: Docker DNS already
// resolves its slug to the local containers, and a proxy alias next to them would split
// traffic. The output is sorted.
func Compute(in Input) map[string][]*agentpb.EnvProxy {
	type envData struct {
		serviceID map[string]string // client alias -> service ID; member aliases have no stable client hostname
		instance  map[string]bool   // alias names one instance (duckdb.InstanceAlias)
		project   string
		bad       bool
		present   map[string]bool                      // node -> has any live instance
		local     map[string]map[string]bool           // node -> alias -> routed here
		backends  map[string]map[string]netip.AddrPort // alias -> instance -> addr
		nodeOf    map[string]map[netip.AddrPort]string // alias -> addr -> node
		port      map[string]int                       // alias -> port
		// alias -> container port -> instance -> addr: further ports of member aliases
		// (Instance.ExtraBackends, a D2 member's replication port).
		extra map[string]map[int]map[string]netip.AddrPort
		// redis: replicated Redis/Valkey slugs -> service ID and live members (loopback
		// addresses included: they are dialable on their own node).
		redis        map[string]string
		redisMembers map[string][]redisMember
	}
	envs := map[envKey]*envData{}
	proxied := map[string]bool{} // service|env -> a database proxy is live
	for _, i := range in.Instances {
		if i.Member == databases.ProxyMember && i.State != core.InstanceStopped && i.State != core.InstanceFailed {
			proxied[i.ServiceID+"|"+i.EnvironmentID] = true
		}
	}
	for _, i := range in.Instances {
		sv, ok := in.Services[i.ServiceID]
		if !ok || sv.OrgID != i.OrgID || i.EnvironmentID == "" || i.NodeID == "" {
			continue
		}
		if in.Environments != nil {
			env, found := in.Environments[i.EnvironmentID]
			if !found || env.OrgID != i.OrgID || env.ProjectID != sv.ProjectID {
				continue
			}
		}
		k := envKey{i.OrgID, i.EnvironmentID}
		e := envs[k]
		if e == nil {
			e = &envData{serviceID: map[string]string{}, instance: map[string]bool{}, project: sv.ProjectID, present: map[string]bool{}, local: map[string]map[string]bool{},
				backends: map[string]map[string]netip.AddrPort{}, nodeOf: map[string]map[netip.AddrPort]string{}, port: map[string]int{},
				extra: map[string]map[int]map[string]netip.AddrPort{}, redis: map[string]string{}, redisMembers: map[string][]redisMember{}}
			envs[k] = e
		}
		if sv.ProjectID != e.project {
			e.bad = true // an environment belongs to one project; never mix
			continue
		}
		switch i.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			e.present[i.NodeID] = true
		}
		if sv.Port <= 0 {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if redisReplicated(&sv) {
			e.redis[sv.Slug] = sv.ID
			if err == nil && !ap.Addr().IsUnspecified() && i.Member != databases.ProxyMember && peerReachable(i) {
				e.redisMembers[sv.Slug] = append(e.redisMembers[sv.Slug], redisMember{ordinal: i.Member, node: i.NodeID, state: i.State, addr: ap})
			}
		}
		if err != nil || ap.Addr().IsLoopback() || ap.Addr().IsUnspecified() {
			continue // a loopback address is not reachable from another node
		}
		if duckdb.PeerAddressed(&sv) && peerReachable(i) {
			a := duckdb.InstanceAlias(sv.Slug, i.ID)
			if e.local[i.NodeID] == nil {
				e.local[i.NodeID] = map[string]bool{}
			}
			e.local[i.NodeID][a] = true // its own container carries the alias there
			e.instance[a] = true
			e.backends[a] = map[string]netip.AddrPort{i.ID: ap}
			e.nodeOf[a] = map[netip.AddrPort]string{ap: i.NodeID}
			e.port[a] = sv.Port
		}
		// A database member's alias is how its peers and proxies reach it (a replica dials its
		// primary by it), not client traffic: a member whose traffic was withdrawn after it exited
		// is still dialled there, or no replica could follow a primary that restarted once until a
		// health check restored it (which waits while a deployment holds the service).
		member := databases.Replicated(&sv) && i.Member != databases.ProxyMember
		if !routable(i) && !(member && peerReachable(i)) {
			continue
		}
		if e.local[i.NodeID] == nil {
			e.local[i.NodeID] = map[string]bool{}
		}
		for _, a := range aliases(&sv, i, proxied[i.ServiceID+"|"+i.EnvironmentID]) {
			if a == sv.Slug && !routable(i) {
				continue // the slug carries clients
			}
			e.local[i.NodeID][a] = true
			if e.backends[a] == nil {
				e.backends[a] = map[string]netip.AddrPort{}
				e.nodeOf[a] = map[netip.AddrPort]string{}
			}
			e.backends[a][i.ID] = ap
			e.nodeOf[a][ap] = i.NodeID
			e.port[a] = sv.Port
			if a == sv.Slug {
				e.serviceID[a] = sv.ID
				if !core.StorageClusterMember(&sv) && len(sv.ExtraPorts) == 0 {
					continue
				}
			}
			// Member aliases carry extra ports: a replica dials its primary by member alias. A storage
			// cluster member is its own service, so its slug alias is a member alias too (its peers
			// dial it on the Raft port). Any other service's slug alias carries only the ports the
			// service declares (Service.ExtraPorts, e.g. a compose `expose`), not public TCP ports
			// that happen to be published in ExtraBackends.
			for cp, addr := range i.ExtraBackends {
				if a == sv.Slug && !core.StorageClusterMember(&sv) && !slices.Contains(sv.ExtraPorts, cp) {
					continue
				}
				xp, err := netip.ParseAddrPort(addr)
				if err != nil || cp <= 0 || cp > 65535 || cp == sv.Port || xp.Addr().IsLoopback() || xp.Addr().IsUnspecified() {
					continue
				}
				if e.extra[a] == nil {
					e.extra[a] = map[int]map[string]netip.AddrPort{}
				}
				if e.extra[a][cp] == nil {
					e.extra[a][cp] = map[string]netip.AddrPort{}
				}
				e.extra[a][cp][i.ID] = xp
				e.nodeOf[a][xp] = i.NodeID
			}
		}
	}

	out := map[string][]*agentpb.EnvProxy{}
	for _, node := range in.Nodes {
		out[node] = nil
	}
	keys := make([]envKey, 0, len(envs))
	for k := range envs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].org != keys[b].org {
			return keys[a].org < keys[b].org
		}
		return keys[a].env < keys[b].env
	})
	for _, node := range in.Nodes {
		for _, k := range keys {
			e := envs[k]
			if e.bad || !e.present[node] {
				continue
			}
			var names []string
			for a := range e.backends {
				names = append(names, a)
			}
			sort.Strings(names) // slugs are unique per project, so every alias is listed once
			// build lists id's backends that run elsewhere (local false: the proxy entry) or on
			// this node (local true: the routed copies a forwarder node answers
			// `<alias>.agent.berth.internal` with); nil when there are none.
			build := func(id string, local bool) *agentpb.ProxiedService {
				seen := map[netip.AddrPort]bool{}
				var bs []string
				addrs := make([]netip.AddrPort, 0, len(e.backends[id]))
				for _, ap := range e.backends[id] {
					if !seen[ap] && (e.nodeOf[id][ap] == node) == local {
						seen[ap] = true
						addrs = append(addrs, ap)
					}
				}
				if len(addrs) == 0 {
					return nil
				}
				sort.Slice(addrs, func(a, b int) bool {
					if c := addrs[a].Addr().Compare(addrs[b].Addr()); c != 0 {
						return c < 0
					}
					return addrs[a].Port() < addrs[b].Port()
				})
				for _, ap := range addrs {
					bs = append(bs, ap.String())
				}
				near := nearBackends(in.Regions, node, addrs, e.nodeOf[id])
				var extra []*agentpb.ProxiedPort
				cps := make([]int, 0, len(e.extra[id]))
				for cp := range e.extra[id] {
					cps = append(cps, cp)
				}
				sort.Ints(cps)
				for _, cp := range cps {
					var xs []netip.AddrPort
					for _, ap := range e.extra[id][cp] {
						if (e.nodeOf[id][ap] == node) == local && !slices.Contains(xs, ap) {
							xs = append(xs, ap)
						}
					}
					if len(xs) == 0 {
						continue
					}
					sort.Slice(xs, func(a, b int) bool { return xs[a].Compare(xs[b]) < 0 })
					x := &agentpb.ProxiedPort{Port: int32(cp), NearBackends: nearBackends(in.Regions, node, xs, e.nodeOf[id])}
					for _, ap := range xs {
						x.Backends = append(x.Backends, ap.String())
					}
					extra = append(extra, x)
				}
				return &agentpb.ProxiedService{Alias: id, ServiceId: e.serviceID[id], DnsLabel: in.Services[e.serviceID[id]].DNSLabel, Port: int32(e.port[id]), Backends: bs, NearBackends: near, ExtraPorts: extra, Instance: e.instance[id]}
			}
			var ps, locals []*agentpb.ProxiedService
			for _, id := range names {
				if e.local[node][id] {
					// A routed copy runs here, which Docker DNS answers for the bare slug. A
					// forwarder node also answers the search-domain form with those copies (an
					// instance alias is dialled by the proxy of the lease, not by name).
					// Replicated Redis slugs are routed in ps via withRedisRoutes, so they must
					// not also appear in locals (agent Plan rejects duplicate aliases).
					if in.Forwarder[node] && !e.instance[id] && e.serviceID[id] != "" && e.redis[id] == "" {
						if p := build(id, true); p != nil {
							locals = append(locals, p)
						}
					}
					continue
				}
				if p := build(id, false); p != nil {
					ps = append(ps, p)
				}
			}
			if in.Forwarder[node] {
				ps = withRedisRoutes(ps, node, k.env, e.redis, e.redisMembers, in)
			}
			if len(ps) == 0 && len(locals) == 0 {
				continue
			}
			env := strings.ToLower(k.env)
			out[node] = append(out[node], &agentpb.EnvProxy{
				EnvId:           env,
				Network:         "berth-" + env,
				Labels:          map[string]string{"berth.org": k.org, "berth.project": e.project, "berth.env": env},
				Services:        ps,
				LocalServices:   locals,
				DnsCode:         in.Environments[k.env].DNSCode,
				EnvironmentKind: string(in.Environments[k.env].Kind),
			})
		}
	}
	return out
}

// nearBackends are the addrs that run in the region of node, as strings in the order of addrs:
// the backends the forwarder dials first (WP7: nearest backend first). Only a preference that
// separates the backends is worth sending: with none or all of them near, every backend is
// equal and nothing is listed, which also keeps the set of a single-region setup unchanged. A
// node without a region has no near backends.
func nearBackends(regions map[string]string, node string, addrs []netip.AddrPort, nodeOf map[netip.AddrPort]string) []string {
	region := regions[node]
	if region == "" {
		return nil
	}
	var near []string
	for _, ap := range addrs {
		if regions[nodeOf[ap]] == region {
			near = append(near, ap.String())
		}
	}
	if len(near) == len(addrs) {
		return nil
	}
	return near
}

// withRedisRoutes gives a forwarder node a ProxiedService.redis route for every replicated
// Redis/Valkey of the environment, also where a proxy or member of it runs locally (the slug no
// longer needs a container there). An entry the legacy computation already made keeps its
// backends (what the node's HAProxy envproxy serves to containers created before the agent
// resolver); one it did not make (a local proxy or member, or nothing on another node) gets
// none, as before.
func withRedisRoutes(ps []*agentpb.ProxiedService, node, envID string, redis map[string]string, members map[string][]redisMember, in Input) []*agentpb.ProxiedService {
	for _, slug := range slices.Sorted(maps.Keys(redis)) {
		svID := redis[slug]
		sv := in.Services[svID]
		info := in.Redis[redisKey(svID, envID)]
		route := redisRoute(node, info, members[slug])
		if route == nil {
			continue
		}
		if in.ReadRoutes[node] {
			addReadRoute(route, node, in.Regions, members[slug])
		}
		if x := info.External; x != nil && x.Node == node && in.ExternalTLS[node] {
			route.External = &agentpb.ExternalTLSListener{Port: int32(x.Port), AllowCidrs: slices.Clone(x.AllowCIDRs),
				CertPem: slices.Clone(x.CertPEM), KeyPem: slices.Clone(x.KeyPEM)}
		}
		idx := slices.IndexFunc(ps, func(p *agentpb.ProxiedService) bool { return p.GetAlias() == slug })
		if idx < 0 {
			ps = append(ps, &agentpb.ProxiedService{Alias: slug, ServiceId: svID, DnsLabel: sv.DNSLabel, Port: int32(sv.Port)})
			idx = len(ps) - 1
		}
		ps[idx].Redis = route
	}
	sort.SliceStable(ps, func(a, b int) bool { return ps[a].GetAlias() < ps[b].GetAlias() })
	return ps
}

// addReadRoute gives route the read-only route (REDIS_READ_URL): every member node can dial,
// nearest first: on node itself, then in its region, then the rest by ordinal. The forwarder
// uses the first replica among them and the master only while there is none, so the primary's
// place in the list does not matter. Regions are only a preference: without one (a node with no
// region label) the order is by ordinal.
func addReadRoute(route *agentpb.RedisRoute, node string, regions map[string]string, ms []redisMember) {
	region := regions[node]
	rank := func(m redisMember) int {
		switch {
		case m.node == node:
			return 0
		case region != "" && regions[m.node] == region:
			return 1
		}
		return 2
	}
	var dial []redisMember
	for _, m := range ms {
		if !m.addr.Addr().IsLoopback() || m.node == node {
			dial = append(dial, m)
		}
	}
	sort.SliceStable(dial, func(a, b int) bool {
		if ra, rb := rank(dial[a]), rank(dial[b]); ra != rb {
			return ra < rb
		}
		if dial[a].ordinal != dial[b].ordinal {
			return dial[a].ordinal < dial[b].ordinal
		}
		return dial[a].addr.Compare(dial[b].addr) < 0
	})
	seen := map[netip.AddrPort]bool{}
	for _, m := range dial {
		if !seen[m.addr] {
			seen[m.addr] = true
			route.ReadMembers = append(route.ReadMembers, m.addr.String())
		}
	}
	if len(route.ReadMembers) > 0 {
		route.ReadPort = databases.RedisReadPort
	}
}

// redisRoute lists the members node can dial (a loopback address only on its own node), the
// recorded primary first, then by ordinal; a member being replaced may have two containers,
// the serving one first. nil when node can dial none.
func redisRoute(node string, info RedisInfo, ms []redisMember) *agentpb.RedisRoute {
	rank := func(s core.InstanceState) int {
		switch s {
		case core.InstanceHealthy:
			return 0
		case core.InstanceStarting:
			return 1
		}
		return 2
	}
	var dial []redisMember
	for _, m := range ms {
		if m.addr.Addr().IsLoopback() && m.node != node {
			continue
		}
		dial = append(dial, m)
	}
	sort.SliceStable(dial, func(a, b int) bool {
		pa, pb := dial[a].ordinal == info.Primary, dial[b].ordinal == info.Primary
		if pa != pb {
			return pa
		}
		if dial[a].ordinal != dial[b].ordinal {
			return dial[a].ordinal < dial[b].ordinal
		}
		if ra, rb := rank(dial[a].state), rank(dial[b].state); ra != rb {
			return ra < rb
		}
		return dial[a].addr.Compare(dial[b].addr) < 0
	})
	r := &agentpb.RedisRoute{}
	seen := map[netip.AddrPort]bool{}
	for _, m := range dial {
		if seen[m.addr] {
			continue
		}
		seen[m.addr] = true
		r.Members = append(r.Members, m.addr.String())
		if m.ordinal == info.Primary && r.Primary == "" {
			r.Primary = m.addr.String()
		}
	}
	if len(r.Members) == 0 {
		return nil
	}
	if info.ProbePassword != "" {
		r.Probe = &agentpb.RedisProbe{User: core.RedisProbeUser, Password: info.ProbePassword}
	}
	return r
}
