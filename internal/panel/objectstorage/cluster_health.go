package objectstorage

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// Observability of a storage cluster (docs/proposals/multi-node-object-storage.md §5). The
// reconcile pass already probes every member each interval; once per infoEvery it also reads the
// capacity rollup (GET /api/v1/cluster/info) from the first member that answers it, and keeps
// what it learned in memory only: View.cluster and the alert engine read it, nothing is stored,
// and a panel restart simply measures again. A project's sample is dropped when a whole pass no
// longer reconciles it (its cluster or project is gone).

const (
	// infoEvery is how often the capacity rollup is read (it walks no disk: upstream measures in
	// the background, but every member is asked over the mesh).
	infoEvery = 30 * time.Second
	// healthStale is the age after which the alert engine stops trusting a sample.
	healthStale = 3 * time.Minute
)

// memberSample is what the last pass learned about one member.
type memberSample struct {
	Voter     bool
	Reachable bool // answered the panel's own admin probe
	Stored    *int64
	DiskTotal int64 // 0: not reported
	DiskFree  int64
}

// clusterSample is one project's cluster as the last pass saw it.
type clusterSample struct {
	At     time.Time
	InfoAt time.Time // zero: no rollup yet
	// Forming: the cluster is being created; nothing is wrong yet.
	Forming                  bool
	Joined, Voters, Live     int
	HasLeader                bool
	RepairKnown              bool
	Unrecoverable            int
	Replicas                 int
	ObjectBytes, StoredBytes int64
	Amplification            float64 // 0: unknown
	Members                  map[string]memberSample
}

// MemberHealth is one joined member for the alert engine.
type MemberHealth struct {
	ServiceID string
	NodeID    string
	NodeName  string
	// Down: the member's node is offline, or the member does not answer or is not a voter.
	Down bool
	// DiskFreePct is the free share of the member's filesystem, -1 while unknown.
	DiskFreePct   float64
	DiskFreeBytes int64
}

// Health is one project's cluster for the alert engine (alerts.StorageHealth is the same shape,
// wired in cmd/berth-panel).
type Health struct {
	ProjectID string
	At        time.Time
	Stale     bool
	Forming   bool
	Joined    int
	Voters    int
	Live      int
	Quorum    int
	HasLeader bool
	// Unrecoverable counts objects the last completed repair scans found with no copy left;
	// RepairKnown is false until a scan completed.
	RepairKnown   bool
	Unrecoverable int
	Replicas      int
	ObjectBytes   int64
	StoredBytes   int64
	// Amplification is 0 while unknown.
	Amplification float64
	Members       []MemberHealth
}

// refreshSample records what the pass just observed, reading the capacity rollup when it is due.
// Called with the project lock held, after observe.
func (m *Manager) refreshSample(ctx context.Context, org, project string, d *document, p *clusterProbe) {
	c := d.Cluster
	now := m.now()
	prev := m.sample(org, project)
	s := &clusterSample{At: now, Forming: c.Op != nil && c.Op.Kind == opForm, Joined: len(c.joined()), Voters: c.Observed.Voters,
		Live: c.Observed.Live, HasLeader: c.Observed.Leader != "", Replicas: c.Replicas, Members: map[string]memberSample{}}
	if r := c.Observed.Repair; r != nil && r.LastRun != nil {
		s.RepairKnown, s.Unrecoverable = true, r.Unrecoverable
	}
	voters := map[string]bool{}
	if p.status != nil {
		for _, cm := range p.status.Members {
			if cm.Suffrage == SuffrageVoter {
				voters[cm.NodeID] = true
			}
		}
	}
	for _, mem := range c.Members {
		s.Members[mem.ServiceID] = memberSample{Voter: voters[mem.RaftID], Reachable: p.clients[mem.ServiceID] != nil}
	}
	// The rollup: carried over until it is due again, so the 10 s pass does not ask every member
	// every time. A pass that cannot read it keeps the old numbers until they go stale.
	if prev != nil {
		s.InfoAt, s.ObjectBytes, s.StoredBytes, s.Amplification = prev.InfoAt, prev.ObjectBytes, prev.StoredBytes, prev.Amplification
		for id, ms := range prev.Members {
			if cur, ok := s.Members[id]; ok {
				cur.Stored, cur.DiskTotal, cur.DiskFree = ms.Stored, ms.DiskTotal, ms.DiskFree
				s.Members[id] = cur
			}
		}
	}
	if prev == nil || now.Sub(prev.InfoAt) >= infoEvery {
		if info, ok := m.readInfo(ctx, d, p); ok {
			s.InfoAt, s.ObjectBytes, s.StoredBytes = now, info.ObjectBytes, info.StoredBytes
			s.Amplification = 0
			if a, ok := info.Amplification(); ok {
				s.Amplification = a
			}
			byRaft := map[string]ClusterNodeInfo{}
			for _, n := range info.Nodes {
				byRaft[n.NodeID] = n
			}
			for _, mem := range c.Members {
				cur := s.Members[mem.ServiceID]
				cur.Stored, cur.DiskTotal, cur.DiskFree = nil, 0, 0
				if n, ok := byRaft[mem.RaftID]; ok && n.Reachable {
					cur.Stored, cur.DiskTotal, cur.DiskFree = n.Stored, n.DiskTotal, n.DiskFree
				}
				s.Members[mem.ServiceID] = cur
			}
		}
	}
	m.hmu.Lock()
	if m.samples == nil {
		m.samples = map[string]map[string]*clusterSample{}
		m.visited = map[string]map[string]bool{}
	}
	if m.samples[org] == nil {
		m.samples[org] = map[string]*clusterSample{}
	}
	m.samples[org][project] = s
	if m.visited[org] == nil {
		m.visited[org] = map[string]bool{}
	}
	m.visited[org][project] = true
	m.hmu.Unlock()
}

// readInfo asks the leader, then the other answering members, for the capacity rollup.
func (m *Manager) readInfo(ctx context.Context, d *document, p *clusterProbe) (ClusterInfo, bool) {
	order := make([]string, 0, len(d.Cluster.Members))
	if p.leader != "" {
		order = append(order, p.leader)
	}
	for _, mem := range d.Cluster.Members {
		if mem.ServiceID != p.leader {
			order = append(order, mem.ServiceID)
		}
	}
	for _, id := range order {
		c := p.clients[id]
		if c == nil {
			continue
		}
		if info, err := c.ClusterInfo(ctx); err == nil {
			return info, true
		}
	}
	return ClusterInfo{}, false
}

// member is the sample of one member; false when there is no sample.
func (s *clusterSample) member(service string) (memberSample, bool) {
	if s == nil {
		return memberSample{}, false
	}
	ms, ok := s.Members[service]
	return ms, ok
}

func (m *Manager) sample(org, project string) *clusterSample {
	m.hmu.Lock()
	defer m.hmu.Unlock()
	return m.samples[org][project]
}

// forgetSample drops a project's sample at once (its cluster is gone).
func (m *Manager) forgetSample(org, project string) {
	m.hmu.Lock()
	delete(m.samples[org], project)
	m.hmu.Unlock()
}

// beginPass and endPass bracket one reconcile of every project: a sample that the pass did not
// refresh belongs to a cluster that no longer exists and is dropped, and only after the first
// complete pass can the alert engine tell "gone" from "not looked at yet".
func (m *Manager) beginPass() {
	m.hmu.Lock()
	m.visited = map[string]map[string]bool{}
	m.hmu.Unlock()
}

func (m *Manager) endPass() {
	m.hmu.Lock()
	for org, byProject := range m.samples {
		for project := range byProject {
			if !m.visited[org][project] {
				delete(byProject, project)
			}
		}
		if len(byProject) == 0 {
			delete(m.samples, org)
		}
	}
	m.passes++
	m.hmu.Unlock()
}

// Health lists one org's clusters for the alert engine, and whether a complete reconcile pass has
// run since the panel started: before that an absent project says nothing. Only the org's own
// samples are returned.
func (m *Manager) Health(ctx context.Context, org string) (clusters []Health, ready bool) {
	m.hmu.Lock()
	byProject := make(map[string]*clusterSample, len(m.samples[org]))
	for id, s := range m.samples[org] {
		byProject[id] = s
	}
	ready = m.passes > 0
	m.hmu.Unlock()
	if len(byProject) == 0 {
		return nil, ready
	}
	os := m.Store.Org(org)
	names := map[string]string{}
	if nodes, err := m.Store.System().ListNodes(ctx); err == nil {
		for _, n := range nodes {
			names[n.ID] = n.Name
		}
	}
	ids := make([]string, 0, len(byProject))
	for id := range byProject {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	now := m.now()
	for _, id := range ids {
		s := byProject[id]
		d, err := load(ctx, os, id)
		if err != nil || d.Cluster == nil {
			continue
		}
		h := Health{ProjectID: id, At: s.At, Stale: now.Sub(s.At) > healthStale, Forming: s.Forming, Joined: s.Joined, Voters: s.Voters, Live: s.Live,
			Quorum: majority(max(s.Joined, 1)), HasLeader: s.HasLeader, RepairKnown: s.RepairKnown, Unrecoverable: s.Unrecoverable,
			Replicas: s.Replicas, ObjectBytes: s.ObjectBytes, StoredBytes: s.StoredBytes, Amplification: s.Amplification}
		if now.Sub(s.InfoAt) > healthStale {
			h.Amplification = 0 // an old rollup is no evidence
		}
		for _, mem := range d.Cluster.joined() {
			ms := s.Members[mem.ServiceID]
			mh := MemberHealth{ServiceID: mem.ServiceID, NodeID: mem.NodeID, NodeName: names[mem.NodeID], Down: mem.Status == memberOffline || mem.Status == memberDegraded,
				DiskFreePct: -1}
			if mh.NodeName == "" {
				mh.NodeName = mem.NodeID
			}
			if ms.DiskTotal > 0 && !now.After(s.InfoAt.Add(healthStale)) {
				mh.DiskFreePct = float64(ms.DiskFree) * 100 / float64(ms.DiskTotal)
				mh.DiskFreeBytes = ms.DiskFree
			}
			h.Members = append(h.Members, mh)
		}
		clusters = append(clusters, h)
	}
	return clusters, ready
}

// ---- gateway counters and edge hosts, as the nodes reported them ----

// GatewayMember, GatewayEnv and GatewayNode are what one node's S3 gateway reported
// (agentsrv.S3GatewayNode; wired in cmd/berth-panel).
type GatewayMember struct {
	NodeID       string
	Picks        int64
	DialFailures int64
	ProbeMicros  int64
	Up           bool
}
type GatewayEnv struct {
	EnvID       string
	ActiveConns int
	Members     []GatewayMember
}
type GatewayNode struct {
	NodeID string
	Envs   []GatewayEnv
}

// EdgeHostTotals is one public bucket host's edge cache summed over the ingress nodes
// (agentsrv.EdgeHostTotals).
type EdgeHostTotals struct {
	Hits, Misses, Bytes, Entries int64
	Nodes                        int
}

// GatewayView is what the gateways of a project's environments did, per member node and in all.
type GatewayView struct {
	// Connections are the client connections open now on every node that reports.
	Connections int `json:"connections"`
	// Nodes is how many nodes report a gateway for the project.
	Nodes int `json:"nodes"`
}

// MemberGateway is one member's share of the gateways' work.
type MemberGateway struct {
	Picks        int64 `json:"picks"`
	DialFailures int64 `json:"dial_failures"`
	// ProbeMS is the lowest /ready latency any gateway measured; 0: none yet.
	ProbeMS float64 `json:"probe_ms"`
	// Down: every gateway that probes it says so.
	Down bool `json:"down,omitempty"`
}

// mergeGateway adds up the reports of the nodes for the given environments. Counters are
// cumulative from each agent's start, so the sum is "since the agents started"; a node whose
// report is missing or expired contributes nothing (it is not in nodes).
func mergeGateway(nodes []GatewayNode, envs map[string]bool) (GatewayView, map[string]*MemberGateway) {
	var g GatewayView
	per := map[string]*MemberGateway{}
	up := map[string]bool{} // some gateway sees the member up
	for _, n := range nodes {
		counted := false
		for _, e := range n.Envs {
			if !envs[e.EnvID] {
				continue
			}
			counted = true
			g.Connections += e.ActiveConns
			for _, m := range e.Members {
				mg := per[m.NodeID]
				if mg == nil {
					mg = &MemberGateway{}
					per[m.NodeID] = mg
				}
				mg.Picks += m.Picks
				mg.DialFailures += m.DialFailures
				if ms := float64(m.ProbeMicros) / 1000; m.ProbeMicros > 0 && (mg.ProbeMS == 0 || ms < mg.ProbeMS) {
					mg.ProbeMS = ms
				}
				if m.Up {
					up[m.NodeID] = true
				}
			}
		}
		if counted {
			g.Nodes++
		}
	}
	for id, mg := range per {
		mg.Down = !up[id]
	}
	return g, per
}

// EdgeHostView is one public bucket domain as the ingress edge serves it.
type EdgeHostView struct {
	Host   string `json:"host"`
	Bucket string `json:"bucket"`
	Hits   int64  `json:"hits"`
	Misses int64  `json:"misses"`
	// HitRatio is hits over hits and misses, null before the first request.
	HitRatio *float64 `json:"hit_ratio"`
	Bytes    int64    `json:"bytes"`
	Entries  int64    `json:"entries"`
	// Nodes is how many ingress nodes report the host.
	Nodes int `json:"nodes"`
}

// edgeHosts lists the project's public bucket domains with what the edge reports for them. A
// domain whose bucket is no longer public is not served by the edge and is left out.
func (m *Manager) edgeHosts(ctx context.Context, os store.OrgStore, project string, d *document) []EdgeHostView {
	out := []EdgeHostView{}
	domains, err := os.ProjectDomains(ctx, project)
	if err != nil {
		return out
	}
	public := map[string]bool{}
	for _, b := range d.Buckets {
		if b.Public && !b.Retired {
			public[b.Name] = true
		}
	}
	var hosts []string
	byHost := map[string]string{}
	for _, dom := range domains {
		if dom.StorageBucket == "" || !public[dom.StorageBucket] {
			continue
		}
		h := strings.ToLower(dom.Hostname)
		if _, dup := byHost[h]; !dup {
			hosts = append(hosts, h)
			byHost[h] = dom.StorageBucket
		}
	}
	slices.Sort(hosts)
	var totals map[string]EdgeHostTotals
	if m.EdgeHosts != nil && len(hosts) > 0 {
		totals = m.EdgeHosts(hosts)
	}
	for _, h := range hosts {
		t := totals[h]
		v := EdgeHostView{Host: h, Bucket: byHost[h], Hits: t.Hits, Misses: t.Misses, Bytes: t.Bytes, Entries: t.Entries, Nodes: t.Nodes}
		if n := t.Hits + t.Misses; n > 0 {
			r := float64(t.Hits) / float64(n)
			v.HitRatio = &r
		}
		out = append(out, v)
	}
	return out
}

// projectEnvs is the set of the project's environment IDs, loaded through the org's own store.
func projectEnvs(ctx context.Context, os store.OrgStore, project string) map[string]bool {
	out := map[string]bool{}
	if envs, err := os.Environments(ctx, project); err == nil {
		for _, e := range envs {
			if !e.Status.RemovesData() {
				out[e.ID] = true
			}
		}
	}
	return out
}
