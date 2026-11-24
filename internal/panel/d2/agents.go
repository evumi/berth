package d2

import (
	"context"
	"net/netip"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// EnvD2 routes only to the database of the authorized project's resource scope.
// The agent can reach same-node loopback bindings without joining tenant networks.
func (m *Manager) EnvD2(ctx context.Context, orgID, projectID, envID string) (*agentpb.EnvD2, error) {
	return m.EnvD2On(ctx, orgID, projectID, envID, "")
}

// EnvD2On is EnvD2 for the agent of nodeID (the config syncer pushes per node; "" is EnvD2): a
// replicated database's route is the nearest healthy member, so the application's requests go to
// a replica on its own node, else one in its node's region, else the primary, then any other
// member (a member on another node is reachable only by a non-loopback address). sqld replicas
// serve reads from their copy and forward writes to the primary, so any member is a valid
// backend. The cost: a read right after a write may not see it (docs/ARCHITECTURE.md "D2
// replicas"); a single-copy database, or a node with neither a replica nor a region match,
// keeps the primary.
func (m *Manager) EnvD2On(ctx context.Context, orgID, projectID, envID, nodeID string) (*agentpb.EnvD2, error) {
	os, env, err := m.scope(ctx, orgID, projectID, envID)
	if err != nil {
		return nil, err
	}
	db, err := m.find(ctx, os, projectID)
	if err != nil || db == nil || db.Deleting {
		return nil, err
	}
	instances, err := os.ServiceInstances(ctx, db.ID, env.ID)
	if err != nil {
		return nil, err
	}
	// A replicated database prefers its primary: a replica forwards writes but may not yet
	// have them when the next request reads. Without a healthy primary a replica still serves
	// reads.
	primary := -1
	if databases.ReplicatedD2(db) {
		ms, err := os.DBMembers(ctx, db.ID, env.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			if m.Role == core.DBPrimary {
				primary = m.Ordinal
			}
		}
	}
	route := &agentpb.EnvD2{ResourceEnvironmentId: env.ID}
	region := ""
	regionOf := map[string]string{}
	if nodeID != "" && primary >= 0 {
		if node, err := m.Store.System().Node(ctx, nodeID); err == nil && node != nil {
			region = node.Region
		}
	}
	rank := func(i core.Instance) int {
		switch {
		case nodeID != "" && i.NodeID == nodeID:
			return 0
		case region != "" && regionOf[i.NodeID] == region:
			return 1
		case i.Member == primary:
			return 2
		}
		return 3
	}
	best, bestRank := -1, 0
	var cands []core.Instance
	for _, i := range instances {
		if i.State != core.InstanceHealthy || i.Weight <= 0 {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() {
			continue
		}
		if nodeID != "" && primary >= 0 && ap.Addr().IsLoopback() && i.NodeID != nodeID {
			continue // another node's loopback is not reachable from here
		}
		cands = append(cands, i)
	}
	if region != "" {
		for _, i := range cands {
			if _, ok := regionOf[i.NodeID]; ok {
				continue
			}
			regionOf[i.NodeID] = ""
			if node, err := m.Store.System().Node(ctx, i.NodeID); err == nil && node != nil {
				regionOf[i.NodeID] = node.Region
			}
		}
	}
	for j, i := range cands {
		r := 0 // a single copy: its instance (the old behavior)
		if primary >= 0 {
			r = rank(i)
		}
		if best < 0 || r < bestRank || (r == bestRank && i.Member < cands[best].Member) {
			best, bestRank = j, r
		}
	}
	if best >= 0 {
		ap, _ := netip.ParseAddrPort(cands[best].BackendAddr)
		route.Backend, route.NodeId = ap.String(), cands[best].NodeID
	}
	return route, nil
}
