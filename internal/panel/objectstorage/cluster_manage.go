package objectstorage

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// SetCluster is PUT .../storage/cluster. Without storage it creates a cluster of in.Nodes (3 or 5)
// and returns at once with the members provisioning; reconcile forms the Raft cluster. On a
// cluster it adds the nodes it does not yet have (a superset of the current members, 3 or 5 in
// all) and applies a new replica count with a rolling restart. Existing single-node storage is not
// converted in place: Migrate builds a cluster beside it and switches over.
func (m *Manager) SetCluster(ctx context.Context, org, project string, in ClusterInput, by string) (*View, error) {
	seen := map[string]bool{}
	for _, n := range in.Nodes {
		if n == "" || seen[n] {
			return nil, invalid("nodes", "Choose distinct nodes.")
		}
		seen[n] = true
	}
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, "")
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if d.ServiceID != "" && d.Cluster == nil {
		return nil, &Error{http.StatusConflict, "conflict", "This project already has single-node storage. Migrate it into a cluster instead; it keeps serving while its objects are copied.", "nodes"}
	}
	if d.Cluster == nil {
		return m.createCluster(ctx, org, os, p, e, in, by)
	}
	return m.growCluster(ctx, org, os, p, e, d, in, by)
}

func (m *Manager) createCluster(ctx context.Context, org string, os store.OrgStore, p *core.Project, e *core.Environment, in ClusterInput, by string) (*View, error) {
	if m.Teardown == nil || m.Image == "" {
		return nil, unavailable()
	}
	if !validClusterSize(len(in.Nodes)) {
		return nil, invalid("nodes", "A storage cluster has 3 or 5 members. For two nodes use a standby.")
	}
	replicas := in.Replicas
	if replicas == 0 {
		replicas = defaultReplicas(len(in.Nodes))
	}
	if err := validReplicas(replicas, len(in.Nodes)); err != nil {
		return nil, err
	}
	nodes, err := m.clusterNodes(ctx, in.Nodes, nil, in.AllowStretch)
	if err != nil {
		return nil, err
	}
	_, _, prod, err := m.scope(ctx, org, p.ID, "")
	if err != nil {
		return nil, err
	}
	organization, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	d := &document{Version: 3, Enabled: true, Mode: "managed", SourceEnvironmentID: prod.ID, Status: "provisioning"}
	if d.Admin, err = m.seal(ctx, org, p.ID+"/admin", credential{"berth-" + ids.Random(20), ids.Random(48)}); err != nil {
		return nil, err
	}
	secret, err := m.seal(ctx, org, p.ID+"/cluster", credential{"cluster", ids.Random(48)})
	if err != nil {
		return nil, err
	}
	d.Cluster = &clusterRecord{Replicas: replicas, Applied: replicas, Stretch: in.AllowStretch, Secret: secret}
	var created []string
	for i, n := range nodes {
		id, err := m.addMember(ctx, org, p.ID, d, organization.Slug, n, by, i == 0)
		if err != nil {
			m.discard(ctx, org, created)
			if len(created) > 0 {
				_ = m.saveCapability(ctx, org, p.ID, &document{Version: 1, Status: "none"})
			}
			return nil, err
		}
		created = append(created, id)
	}
	d.Cluster.Op = &clusterOp{Kind: opForm, Step: "starting", StartedAt: m.now()}
	// Every member of a new cluster starts with the whole peer list (clusterEnv).
	if d.Cluster.AppliedPeers, err = m.peerAPIs(ctx, os, d.Cluster); err != nil {
		return nil, err
	}
	d.Cluster.AppliedScript = scriptVersion
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	if err = m.ensureDomain(ctx, org, os, p, e, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

// growCluster applies a PUT to an existing cluster.
func (m *Manager) growCluster(ctx context.Context, org string, os store.OrgStore, p *core.Project, e *core.Environment, d *document, in ClusterInput, by string) (*View, error) {
	if err := enabled(d); err != nil {
		return nil, err
	}
	c := d.Cluster
	if c.Op != nil {
		return nil, busy()
	}
	have := map[string]bool{}
	for _, mem := range c.Members {
		have[mem.NodeID] = true
	}
	for n := range have {
		if !slices.Contains(in.Nodes, n) {
			return nil, invalid("nodes", "A PUT keeps every current member. Use the remove or replace action to take one out.")
		}
	}
	var added []string
	for _, n := range in.Nodes {
		if !have[n] {
			added = append(added, n)
		}
	}
	total := len(c.Members) + len(added)
	if len(added) > 0 && !validClusterSize(total) {
		return nil, invalid("nodes", "A storage cluster grows to 3 or 5 members.")
	}
	replicas := in.Replicas
	if replicas == 0 {
		replicas = c.Replicas
	}
	if err := validReplicas(replicas, total); err != nil {
		return nil, err
	}
	if len(added) == 0 {
		// The replica count is the only thing a PUT without new nodes changes; reconcile applies it.
		c.Replicas = replicas
		if err := m.save(ctx, os, p.ID, d); err != nil {
			return nil, err
		}
		return m.view(ctx, os, p, e, d)
	}
	probe := m.refresh(ctx, os, d)
	if err := checkAdd(c, liveSet(c), len(added)); err != nil {
		return nil, err
	}
	if r := probe.repairTotals(); r.Undecidable > 0 || r.Unrecoverable > 0 {
		return nil, quorumError("The last repair found objects it could not place or recover. Resolve that before adding members.")
	}
	if probe.leader == "" {
		return nil, quorumError("The cluster has no leader right now.")
	}
	nodes, err := m.clusterNodes(ctx, added, c.Members, in.AllowStretch || c.Stretch)
	if err != nil {
		return nil, err
	}
	organization, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	var created []string
	for _, n := range nodes {
		id, err := m.addMember(ctx, org, p.ID, d, organization.Slug, n, by, false)
		if err != nil {
			m.discard(ctx, org, created)
			for _, id := range created {
				d.Cluster.remove(id)
			}
			_ = m.save(ctx, os, p.ID, d)
			return nil, err
		}
		created = append(created, id)
	}
	c.Replicas = replicas
	c.Stretch = c.Stretch || in.AllowStretch
	c.Op = &clusterOp{Kind: opAdd, Step: "starting", New: created, StartedAt: m.now()}
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

// RemoveMember takes a member out of the cluster: drain, leave, repair the rest, delete its
// service and volumes. The rules of checkRemove apply.
func (m *Manager) RemoveMember(ctx context.Context, org, project, member, by string) (*View, error) {
	return m.changeMember(ctx, org, project, member, "", opRemove, by)
}

// ReplaceMember replaces a member that is gone for good with a fresh one on node (empty: the same
// node). The owner decides; nothing replaces a member by itself, since a partitioned member looks
// dead from the other side.
func (m *Manager) ReplaceMember(ctx context.Context, org, project, member, node, by string) (*View, error) {
	return m.changeMember(ctx, org, project, member, node, opReplace, by)
}

func (m *Manager) changeMember(ctx context.Context, org, project, member, node, kind, by string) (*View, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, "")
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	c := d.Cluster
	if c == nil {
		return nil, &Error{http.StatusConflict, "conflict", "This storage is not a cluster.", ""}
	}
	// The member is looked up in this project's document and again through the org-scoped store:
	// another organization's service ID is "not found", whatever it is.
	if c.member(member) == nil {
		return nil, core.ErrNotFound
	}
	if _, err = os.Service(ctx, member); err != nil {
		return nil, err
	}
	if c.Op != nil {
		return nil, busy()
	}
	m.refresh(ctx, os, d)
	live := liveSet(c)
	if kind == opRemove {
		if err = checkRemove(c, live, member); err != nil {
			return nil, err
		}
		c.Op = &clusterOp{Kind: opRemove, Step: "drain", Target: member, StartedAt: m.now()}
	} else {
		if err = checkReplace(c, live, member); err != nil {
			return nil, err
		}
		if m.Teardown == nil {
			return nil, unavailable()
		}
		if node == "" {
			node = c.member(member).NodeID
		}
		others := slices.DeleteFunc(slices.Clone(c.Members), func(x memberRecord) bool { return x.ServiceID == member })
		nodes, err := m.clusterNodes(ctx, []string{node}, others, c.Stretch)
		if err != nil {
			return nil, err
		}
		organization, err := os.Get(ctx)
		if err != nil {
			return nil, err
		}
		id, err := m.addMember(ctx, org, p.ID, d, organization.Slug, nodes[0], by, false)
		if err != nil {
			return nil, err
		}
		c.Op = &clusterOp{Kind: opReplace, Step: "starting", Target: member, New: []string{id}, StartedAt: m.now()}
	}
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

// RepairCluster starts a replica repair of every member: a scan on each, repeated until a round
// finds nothing to do.
func (m *Manager) RepairCluster(ctx context.Context, org, project, by string) (*View, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, "")
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	if d.Cluster == nil {
		return nil, &Error{http.StatusConflict, "conflict", "This storage is not a cluster.", ""}
	}
	if d.Cluster.Op != nil {
		return nil, busy()
	}
	d.Cluster.Op = &clusterOp{Kind: opRepair, Step: "repairing", StartedAt: m.now()}
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

// clusterNodes loads and checks the nodes of new members: online workers that take work, not
// cordoned, each carrying one member (and none of the existing members' nodes), their agent able
// to forward the Raft port, in one region unless the owner allowed a stretched cluster.
func (m *Manager) clusterNodes(ctx context.Context, ids []string, existing []memberRecord, stretch bool) ([]core.Node, error) {
	var out []core.Node
	regions := map[string]bool{}
	for _, mem := range existing {
		regions[mem.Region] = true
	}
	for _, id := range ids {
		if slices.ContainsFunc(existing, func(x memberRecord) bool { return x.NodeID == id }) {
			return nil, invalid("nodes", "Each member needs a node of its own.")
		}
		n, err := m.Store.System().Node(ctx, id)
		if errors.Is(err, core.ErrNotFound) {
			return nil, invalid("nodes", "Choose online worker nodes.")
		}
		if err != nil {
			return nil, err
		}
		if !n.Worker || n.Status != core.NodeOnline || n.Cordoned || n.OfflineState != core.NodeInService {
			return nil, invalid("nodes", "Choose online worker nodes that take new work.")
		}
		if m.NodeSupportsExtraPorts != nil && !m.NodeSupportsExtraPorts(id) {
			return nil, invalid("nodes", "The agent on node "+n.Name+" is too old to forward the cluster port. Upgrade it first.")
		}
		regions[n.Region] = true
		out = append(out, *n)
	}
	if len(regions) > 1 && !stretch {
		return nil, invalid("allow_stretch", "These nodes are in different regions. Every write waits for a majority of members, so choose one region, or allow a stretched cluster and accept the latency.")
	}
	return out, nil
}

// addMember creates one member's service, volumes and first deployment, records it in d and
// saves d with them. It returns the service ID.
func (m *Manager) addMember(ctx context.Context, org, project string, d *document, orgSlug string, node core.Node, by string, head bool) (string, error) {
	s := m.serviceSpec(project, "S3 storage member", orgSlug)
	s.Public = head
	s.Command = ClusterMemberCommand()
	c := d.Cluster
	c.Members = append(c.Members, memberRecord{ServiceID: s.ID, NodeID: node.ID, Region: node.Region, RaftID: c.newRaftID(), Status: memberProvisioning})
	if head {
		d.ServiceID = s.ID
	}
	if err := m.createManaged(ctx, org, project, d.SourceEnvironmentID, node.ID, by, s, d); err != nil {
		c.Members = c.Members[:len(c.Members)-1]
		c.NextID--
		if head {
			d.ServiceID = ""
		}
		return "", err
	}
	return s.ID, nil
}

// discard deletes member services that were created for a change that did not complete.
func (m *Manager) discard(ctx context.Context, org string, services []string) {
	if m.Teardown == nil {
		return
	}
	for _, id := range services {
		_, _ = m.Teardown.DeleteService(context.WithoutCancel(ctx), org, id)
	}
}

// rehead moves the storage domains, and so the public endpoint's head, to another member. The head
// is only where the domain rows live; routing pools every joined member behind them.
func (m *Manager) rehead(ctx context.Context, org, project string, os store.OrgStore, d *document, to string) error {
	from := d.ServiceID
	if from == to {
		return nil
	}
	d.ServiceID = to
	err := m.Store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(org)
		domains, err := tos.Domains(ctx, from, d.SourceEnvironmentID)
		if err != nil {
			return err
		}
		for _, dom := range domains {
			dom.ServiceID = to
			if err := tos.UpdateDomain(ctx, &dom); err != nil {
				return err
			}
		}
		if err := m.save(ctx, tos, project, d); err != nil {
			return err
		}
		return audit.Record(ctx, tos, "", "storage.cluster.head", audit.Target("project", project), map[string]any{"from_service": from, "to_service": to})
	})
	if err != nil {
		d.ServiceID = from
		return err
	}
	if m.Routes != nil {
		_ = m.Routes.RefreshRoutes(ctx)
	}
	return nil
}

// clusterEnv is a member's cluster configuration: environment only, sealed secrets opened here.
// Raft binds to the member's own alias and announces it; bootstrap is set only for the first
// member until the cluster has formed (the image's yaml has bootstrap: true, so the other members
// must be told false explicitly).
func (m *Manager) clusterEnv(ctx context.Context, os store.OrgStore, d *document, mem *memberRecord) (map[string]string, []string, error) {
	c := d.Cluster
	svc, err := os.Service(ctx, mem.ServiceID)
	if err != nil {
		return nil, nil, err
	}
	secret, err := m.open(ctx, os.OrgID(), c.Secret)
	if err != nil {
		return nil, nil, err
	}
	replicas := c.Applied
	if replicas == 0 {
		replicas = c.Replicas
	}
	bootstrap := !c.Bootstrapped && len(c.Members) > 0 && c.Members[0].ServiceID == mem.ServiceID
	peers, err := m.peerAPIs(ctx, os, c)
	if err != nil {
		return nil, nil, err
	}
	return map[string]string{
		"BERTH_S3_CLUSTER_PEER_APIS": peers,
		"BERTH_S3_CLUSTER_REPLICAS":  strconv.Itoa(replicas),
		"VAULTS3_CLUSTER_ENABLED":    "true",
		"VAULTS3_CLUSTER_NODE_ID":    mem.RaftID,
		"VAULTS3_CLUSTER_BIND_ADDR":  svc.Slug,
		"VAULTS3_CLUSTER_RAFT_PORT":  strconv.Itoa(core.StorageRaftPort),
		"VAULTS3_CLUSTER_DATA_DIR":   "/metadata/raft",
		"VAULTS3_CLUSTER_SECRET":     secret.SecretKey,
		"VAULTS3_CLUSTER_BOOTSTRAP":  strconv.FormatBool(bootstrap),
	}, []string{secret.SecretKey}, nil
}

// StorageMembers maps the head service of every storage cluster to its other members that are in
// the Raft configuration. Routing pools their instances behind the head's domains (WP4). A member
// that is still joining or leaving serves no traffic: it is not (or no longer) part of the cluster.
func (m *Manager) StorageMembers(ctx context.Context) (map[string][]string, error) {
	rows, err := m.Store.System().ObjectStorages(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, row := range rows {
		d, err := load(ctx, m.Store.Org(row.OrgID), row.ProjectID)
		if err != nil || !d.Enabled || d.Cluster == nil || d.ServiceID == "" {
			continue
		}
		for _, mem := range d.Cluster.joined() {
			if mem.ServiceID != d.ServiceID {
				out[d.ServiceID] = append(out[d.ServiceID], mem.ServiceID)
			}
		}
	}
	return out, nil
}

// clusterNodeState is NodeOffline and NodeReturned for a cluster: Raft elects its own leader and a
// returning member catches up on its own, so only the recorded state changes. Nothing is promoted,
// redeployed or moved (the failover of a primary with standbys does not apply).
func (m *Manager) clusterNodeState(ctx context.Context, os store.OrgStore, project string, d *document, nodeID string, offline bool) error {
	n, err := m.Store.System().Node(ctx, nodeID)
	if err != nil {
		return nil
	}
	changed := false
	for i := range d.Cluster.Members {
		mem := &d.Cluster.Members[i]
		if mem.NodeID != nodeID || !mem.Joined || mem.Status == memberLeaving {
			continue
		}
		switch {
		case offline && n.Status == core.NodeOffline && mem.Status != memberOffline:
			mem.Status, mem.Error, changed = memberOffline, "", true
		case !offline && n.Status == core.NodeOnline && mem.Status == memberOffline:
			// Reconcile confirms it (answering and a voter) and sets it ready.
			mem.Status, changed = memberDegraded, true
		}
	}
	if !changed {
		return nil
	}
	return m.save(ctx, os, project, d)
}

// peerAPIs is BERTH_S3_CLUSTER_PEER_APIS: every member's Raft ID and API address (its alias),
// sorted, leaving members excluded. See clusterScript.
func (m *Manager) peerAPIs(ctx context.Context, os store.OrgStore, c *clusterRecord) (string, error) {
	var parts []string
	for _, mem := range c.Members {
		if mem.Status == memberLeaving {
			continue
		}
		svc, err := os.Service(ctx, mem.ServiceID)
		if err != nil {
			return "", err
		}
		parts = append(parts, mem.RaftID+"="+svc.Slug+":"+strconv.Itoa(core.StorageAPIPort))
	}
	sort.Strings(parts)
	return strings.Join(parts, " "), nil
}

// peersMissing reports whether want names a member that applied (what the running members
// started with) does not: they would forward to that member's container address if it led.
func peersMissing(applied, want string) bool {
	have := map[string]bool{}
	for _, e := range strings.Fields(applied) {
		have[e] = true
	}
	for _, e := range strings.Fields(want) {
		if !have[e] {
			return true
		}
	}
	return false
}
