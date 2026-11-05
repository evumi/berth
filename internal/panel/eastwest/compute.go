// Package eastwest computes, per node, which services of each environment must be reached
// through a proxy because they run elsewhere, and pushes the sets to the agents
// (ApplyEnvProxies; docs/ARCHITECTURE.md, "East-west traffic and isolation").
package eastwest

import (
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
// members), its members carry the slug too, as MongoDB members always do.
func aliases(sv *core.Service, i core.Instance, proxied bool) []string {
	if !databases.Replicated(sv) || i.Member == databases.ProxyMember {
		return []string{sv.Slug}
	}
	a := []string{databases.MemberAlias(sv.Slug, i.Member)}
	if !proxied {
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
				extra: map[string]map[int]map[string]netip.AddrPort{}}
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
		if !routable(i) {
			continue
		}
		if e.local[i.NodeID] == nil {
			e.local[i.NodeID] = map[string]bool{}
		}
		for _, a := range aliases(&sv, i, proxied[i.ServiceID+"|"+i.EnvironmentID]) {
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
				continue
			}
			// Only member aliases carry extra ports: a replica dials its primary by member alias.
			for cp, addr := range i.ExtraBackends {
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
			var ps []*agentpb.ProxiedService
			for _, id := range names {
				if e.local[node][id] {
					continue
				}
				seen := map[netip.AddrPort]bool{}
				var bs []string
				addrs := make([]netip.AddrPort, 0, len(e.backends[id]))
				for _, ap := range e.backends[id] {
					if !seen[ap] && e.nodeOf[id][ap] != node {
						seen[ap] = true
						addrs = append(addrs, ap)
					}
				}
				if len(addrs) == 0 {
					continue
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
				var extra []*agentpb.ProxiedPort
				cps := make([]int, 0, len(e.extra[id]))
				for cp := range e.extra[id] {
					cps = append(cps, cp)
				}
				sort.Ints(cps)
				for _, cp := range cps {
					var xs []netip.AddrPort
					for _, ap := range e.extra[id][cp] {
						if e.nodeOf[id][ap] != node && !slices.Contains(xs, ap) {
							xs = append(xs, ap)
						}
					}
					if len(xs) == 0 {
						continue
					}
					sort.Slice(xs, func(a, b int) bool { return xs[a].Compare(xs[b]) < 0 })
					x := &agentpb.ProxiedPort{Port: int32(cp)}
					for _, ap := range xs {
						x.Backends = append(x.Backends, ap.String())
					}
					extra = append(extra, x)
				}
				ps = append(ps, &agentpb.ProxiedService{Alias: id, ServiceId: e.serviceID[id], DnsLabel: in.Services[e.serviceID[id]].DNSLabel, Port: int32(e.port[id]), Backends: bs, ExtraPorts: extra, Instance: e.instance[id]})
			}
			if len(ps) == 0 {
				continue
			}
			env := strings.ToLower(k.env)
			out[node] = append(out[node], &agentpb.EnvProxy{
				EnvId:           env,
				Network:         "berth-" + env,
				Labels:          map[string]string{"berth.org": k.org, "berth.project": e.project, "berth.env": env},
				Services:        ps,
				DnsCode:         in.Environments[k.env].DNSCode,
				EnvironmentKind: string(in.Environments[k.env].Kind),
			})
		}
	}
	return out
}
