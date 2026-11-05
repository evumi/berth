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
	for _, i := range instances {
		if i.State != core.InstanceHealthy || i.Weight <= 0 {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() {
			continue
		}
		if route.Backend == "" || i.Member == primary {
			route.Backend, route.NodeId = ap.String(), i.NodeID
		}
		if i.Member == primary || primary < 0 {
			break
		}
	}
	return route, nil
}
