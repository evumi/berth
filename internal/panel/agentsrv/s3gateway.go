package agentsrv

import (
	"sort"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// What the nodes report about the object storage gateway and the edge's storage hosts, kept as the
// latest heartbeat of each node's current connection (nothing is stored, nothing is summed over
// time: counters are cumulative from the agent's start, so a report replaces the previous one).
// A node that disconnects, or whose heartbeats stop for longer than heartbeatStale, reports none,
// so a dead node's counters never keep an alert or a screen alive.

// heartbeatStale is how old a heartbeat may be and still count (agents send one every 10 s).
const heartbeatStale = 60 * time.Second

// S3GatewayMember is one storage member as one node's gateway sees it for one environment.
type S3GatewayMember struct {
	NodeID       string `json:"node_id"`
	Picks        int64  `json:"picks"`
	DialFailures int64  `json:"dial_failures"`
	ProbeMicros  int64  `json:"probe_micros"`
	Up           bool   `json:"up"`
}

// S3GatewayEnv is one environment's gateway on one node.
type S3GatewayEnv struct {
	EnvID       string            `json:"env_id"`
	ActiveConns int               `json:"active_conns"`
	Members     []S3GatewayMember `json:"members"`
}

// S3GatewayNode is what one node reported.
type S3GatewayNode struct {
	NodeID string         `json:"node_id"`
	At     time.Time      `json:"at"`
	Envs   []S3GatewayEnv `json:"envs"`
}

// ActiveConns totals the node's open gateway connections.
func (n S3GatewayNode) ActiveConns() int {
	total := 0
	for _, e := range n.Envs {
		total += e.ActiveConns
	}
	return total
}

func s3GatewayOf(nodeID string, at time.Time, st *agentpb.S3GatewayStatus) (S3GatewayNode, bool) {
	if st == nil {
		return S3GatewayNode{}, false
	}
	out := S3GatewayNode{NodeID: nodeID, At: at, Envs: []S3GatewayEnv{}}
	for _, e := range st.GetEnvs() {
		ev := S3GatewayEnv{EnvID: e.GetEnvId(), ActiveConns: int(e.GetActiveConns()), Members: []S3GatewayMember{}}
		for _, m := range e.GetMembers() {
			ev.Members = append(ev.Members, S3GatewayMember{NodeID: m.GetNodeId(), Picks: m.GetPicks(), DialFailures: m.GetDialFailures(),
				ProbeMicros: m.GetProbeEwmaMicros(), Up: m.GetUp()})
		}
		out.Envs = append(out.Envs, ev)
	}
	return out, true
}

// S3Gateway is the node's gateway report from its latest heartbeat; false when the node reported
// none (an older agent, no environment with storage members), is not connected or went quiet.
func (r *Registry) S3Gateway(nodeID string) (S3GatewayNode, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.s3GatewayLocked(nodeID)
}

func (r *Registry) s3GatewayLocked(nodeID string) (S3GatewayNode, bool) {
	c := r.conns[nodeID]
	if c == nil || c.hb == nil || r.now().Sub(c.hbAt) > heartbeatStale {
		return S3GatewayNode{}, false
	}
	return s3GatewayOf(nodeID, c.hbAt, c.hb.GetS3Gateway())
}

// S3Gateways lists every connected node's gateway report, by node ID.
func (r *Registry) S3Gateways() []S3GatewayNode {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []S3GatewayNode
	for id := range r.conns {
		if n, ok := r.s3GatewayLocked(id); ok {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out
}

// EdgeHostTotals is one host's edge cache as every ingress node reports it, added up.
type EdgeHostTotals struct {
	Hits    int64 `json:"hits"`
	Misses  int64 `json:"misses"`
	Bytes   int64 `json:"bytes"`
	Entries int64 `json:"entries"`
	Nodes   int   `json:"nodes"` // ingress nodes that report the host
}

// EdgeHosts adds up, per requested host, what the connected ingress nodes' edge caches hold and
// served. A host nobody reports is absent. hosts are exact lower-case names.
func (r *Registry) EdgeHosts(hosts []string) map[string]EdgeHostTotals {
	want := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		want[h] = true
	}
	out := map[string]EdgeHostTotals{}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for _, c := range r.conns {
		if c == nil || c.hb == nil || now.Sub(c.hbAt) > heartbeatStale {
			continue
		}
		for _, h := range c.hb.GetEdge().GetCache().GetHosts() {
			if !want[h.GetHost()] {
				continue
			}
			t := out[h.GetHost()]
			t.Hits += h.GetHits()
			t.Misses += h.GetMisses()
			t.Bytes += h.GetBytes()
			t.Entries += h.GetEntries()
			t.Nodes++
			out[h.GetHost()] = t
		}
	}
	return out
}
