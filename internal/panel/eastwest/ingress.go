package eastwest

import (
	"context"
	"net/netip"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// IngressRedisRoute is the forwarder route of a replicated Redis/Valkey for a database external
// ingress node (§14 "Multi-ingress"): the members node can dial, the recorded primary first, and
// the probe credentials, computed like the internal route's. insts are the database's instances
// in envID. nil when the service is not a replicated Redis or node can dial no member. The
// probe password is set only once the running members use the current database password, as
// for the internal routes.
func (m *Manager) IngressRedisRoute(ctx context.Context, sv *core.Service, envID string, insts []core.Instance, node string) *agentpb.RedisRoute {
	if !redisReplicated(sv) {
		return nil
	}
	var members []redisMember
	for _, i := range insts {
		if i.ServiceID != sv.ID || i.EnvironmentID != envID || i.Member == databases.ProxyMember || !peerReachable(i) {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Addr().IsUnspecified() {
			continue
		}
		members = append(members, redisMember{ordinal: i.Member, node: i.NodeID, state: i.State, addr: ap})
	}
	scoped := insts[:0:0]
	for _, i := range insts {
		if i.ServiceID == sv.ID && i.EnvironmentID == envID {
			scoped = append(scoped, i)
		}
	}
	// A nil environments map: redisInfo then loads no external listener of its own for it.
	info := m.redisInfo(ctx, scoped, map[string]core.Service{sv.ID: *sv}, nil, nil)[redisKey(sv.ID, envID)]
	return redisRoute(node, info, members)
}
