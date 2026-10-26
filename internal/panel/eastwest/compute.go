// Package eastwest computes, per node, which services of each environment must be reached
// through a proxy because they run elsewhere, and pushes the sets to the agents
// (ApplyEnvProxies; docs/ARCHITECTURE.md, "East-west traffic and isolation").
package eastwest

import (
	"net/netip"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Input is the live route table as the computation sees it.
type Input struct {
	// Instances are live instances (any state); only healthy, routed ones become backends,
	// but any live instance makes its environment present on its node.
	Instances []core.Instance
	// Services by id, each loaded through the org-scoped store of the instance's org.
	Services map[string]core.Service
	// Nodes are the nodes to compute for (the connected ones).
	Nodes []string
}

type envKey struct{ org, env string }

// routable is what clients may be sent to: healthy, with traffic weight, and an address.
func routable(i core.Instance) bool {
	return i.State == core.InstanceHealthy && i.Weight > 0 && i.BackendAddr != ""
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
		project  string
		bad      bool
		present  map[string]bool                      // node -> has any live instance
		local    map[string]map[string]bool           // node -> service -> routed here
		backends map[string]map[string]netip.AddrPort // service -> instance -> addr
		nodeOf   map[string]map[netip.AddrPort]string // service -> addr -> node
	}
	envs := map[envKey]*envData{}
	for _, i := range in.Instances {
		sv, ok := in.Services[i.ServiceID]
		if !ok || sv.OrgID != i.OrgID || i.EnvironmentID == "" || i.NodeID == "" {
			continue
		}
		k := envKey{i.OrgID, i.EnvironmentID}
		e := envs[k]
		if e == nil {
			e = &envData{project: sv.ProjectID, present: map[string]bool{}, local: map[string]map[string]bool{},
				backends: map[string]map[string]netip.AddrPort{}, nodeOf: map[string]map[netip.AddrPort]string{}}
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
		if !routable(i) || sv.Port <= 0 {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Addr().IsLoopback() || ap.Addr().IsUnspecified() {
			continue // a loopback address is not reachable from another node
		}
		if e.local[i.NodeID] == nil {
			e.local[i.NodeID] = map[string]bool{}
		}
		e.local[i.NodeID][sv.ID] = true
		if e.backends[sv.ID] == nil {
			e.backends[sv.ID] = map[string]netip.AddrPort{}
			e.nodeOf[sv.ID] = map[netip.AddrPort]string{}
		}
		e.backends[sv.ID][i.ID] = ap
		e.nodeOf[sv.ID][ap] = i.NodeID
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
			var svcIDs []string
			for id := range e.backends {
				svcIDs = append(svcIDs, id)
			}
			sort.Strings(svcIDs)
			var ps []*agentpb.ProxiedService
			aliases := map[string]bool{}
			for _, id := range svcIDs {
				sv := in.Services[id]
				if e.local[node][id] || aliases[sv.Slug] {
					continue // slugs are unique per project; the agent refuses duplicates
				}
				aliases[sv.Slug] = true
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
				ps = append(ps, &agentpb.ProxiedService{Alias: sv.Slug, Port: int32(sv.Port), Backends: bs})
			}
			if len(ps) == 0 {
				continue
			}
			env := strings.ToLower(k.env)
			out[node] = append(out[node], &agentpb.EnvProxy{
				EnvId:    env,
				Network:  "berth-" + env,
				Labels:   map[string]string{"berth.org": k.org, "berth.project": e.project, "berth.env": env},
				Services: ps,
			})
		}
	}
	return out
}
