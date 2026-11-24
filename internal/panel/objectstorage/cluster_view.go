package objectstorage

import (
	"context"
	"sort"

	"github.com/evumi/berth/internal/panel/store"
)

// clusterView is View.cluster: what the last reconcile saw, plus the members and the change in
// progress. It contains no secret.
func (m *Manager) clusterView(ctx context.Context, os store.OrgStore, project string, d *document) *ClusterView {
	c := d.Cluster
	names := map[string]string{}
	if nodes, err := m.Store.System().ListNodes(ctx); err == nil {
		for _, n := range nodes {
			names[n.ID] = n.Name
		}
	}
	state := c.Observed.State
	if state == "" {
		state = ClusterForming
	}
	v := &ClusterView{State: state, Replicas: c.Replicas, Stretch: c.Stretch, Voters: c.Observed.Voters, Live: c.Observed.Live,
		Quorum: majority(max(len(c.joined()), 1)), Leader: c.Observed.Leader, Members: []ClusterMemberView{}, LastError: c.LastError, Repair: c.Observed.Repair}
	sample := m.sample(os.OrgID(), project)
	var gateway map[string]*MemberGateway
	if m.Gateways != nil {
		var g GatewayView
		if g, gateway = mergeGateway(m.Gateways(), projectEnvs(ctx, os, project)); g.Nodes > 0 {
			v.Gateway = &g
		}
	}
	if sample != nil && !sample.InfoAt.IsZero() {
		at, objects, stored := sample.InfoAt, sample.ObjectBytes, sample.StoredBytes
		v.ObservedAt, v.ObjectBytes, v.StoredBytes = &at, &objects, &stored
		if sample.Amplification > 0 {
			a := sample.Amplification
			v.Amplification = &a
		}
	}
	for _, mem := range c.Members {
		mv := ClusterMemberView{ServiceID: mem.ServiceID, NodeID: mem.NodeID, NodeName: names[mem.NodeID], Region: mem.Region,
			Status: mem.Status, Error: mem.Error, Head: mem.ServiceID == d.ServiceID, Leader: mem.ServiceID == c.Observed.Leader, JoinedAt: mem.JoinedAt}
		if ms, ok := sample.member(mem.ServiceID); ok {
			voter := ms.Voter
			mv.Voter = &voter
			mv.UsedBytes = ms.Stored
			if ms.DiskTotal > 0 {
				total, free := ms.DiskTotal, ms.DiskFree
				mv.DiskTotalBytes, mv.DiskFreeBytes = &total, &free
			}
		}
		if g := gateway[mem.NodeID]; g != nil && mem.Joined {
			cp := *g
			mv.Gateway = &cp
		}
		v.Members = append(v.Members, mv)
	}
	sort.SliceStable(v.Members, func(i, j int) bool { return v.Members[i].Head && !v.Members[j].Head })
	if op := c.Op; op != nil {
		v.Operation = &ClusterOperation{Kind: op.Kind, Step: op.Step, Target: op.Target, StartedAt: op.StartedAt, Error: op.Error}
	}
	return v
}
