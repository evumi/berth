package d2

import (
	"context"
	"net/netip"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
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
	route := &agentpb.EnvD2{ResourceEnvironmentId: env.ID}
	for _, i := range instances {
		if i.State != core.InstanceHealthy || i.Weight <= 0 {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() {
			continue
		}
		route.Backend, route.NodeId = ap.String(), i.NodeID
		break
	}
	return route, nil
}
