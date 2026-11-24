package main

// ---- object storage observability (internal/panel/objectstorage cluster_health.go, alerts/storage.go) ----

import (
	"context"

	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/objectstorage"
)

// storageGateways adapts the registry's S3 gateway reports (the latest heartbeat of every connected
// node) to the storage manager's view of them.
func storageGateways(reg *agentsrv.Registry) func() []objectstorage.GatewayNode {
	return func() []objectstorage.GatewayNode {
		var out []objectstorage.GatewayNode
		for _, n := range reg.S3Gateways() {
			gn := objectstorage.GatewayNode{NodeID: n.NodeID}
			for _, e := range n.Envs {
				ge := objectstorage.GatewayEnv{EnvID: e.EnvID, ActiveConns: e.ActiveConns}
				for _, m := range e.Members {
					ge.Members = append(ge.Members, objectstorage.GatewayMember{NodeID: m.NodeID, Picks: m.Picks, DialFailures: m.DialFailures,
						ProbeMicros: m.ProbeMicros, Up: m.Up})
				}
				gn.Envs = append(gn.Envs, ge)
			}
			out = append(out, gn)
		}
		return out
	}
}

// storageEdgeHosts adapts the registry's per-host edge cache totals.
func storageEdgeHosts(reg *agentsrv.Registry) func([]string) map[string]objectstorage.EdgeHostTotals {
	return func(hosts []string) map[string]objectstorage.EdgeHostTotals {
		out := map[string]objectstorage.EdgeHostTotals{}
		for h, t := range reg.EdgeHosts(hosts) {
			out[h] = objectstorage.EdgeHostTotals{Hits: t.Hits, Misses: t.Misses, Bytes: t.Bytes, Entries: t.Entries, Nodes: t.Nodes}
		}
		return out
	}
}

// storageHealth gives the alert engine the storage manager's clusters of one org.
func storageHealth(m *objectstorage.Manager) func(context.Context, string) ([]alerts.StorageHealth, bool) {
	return func(ctx context.Context, org string) ([]alerts.StorageHealth, bool) {
		cs, ready := m.Health(ctx, org)
		out := make([]alerts.StorageHealth, 0, len(cs))
		for _, c := range cs {
			h := alerts.StorageHealth{ProjectID: c.ProjectID, Stale: c.Stale, Forming: c.Forming, Joined: c.Joined, Live: c.Live, Quorum: c.Quorum,
				HasLeader: c.HasLeader, RepairKnown: c.RepairKnown, Unrecoverable: c.Unrecoverable, Replicas: c.Replicas, ObjectBytes: c.ObjectBytes,
				Amplification: c.Amplification}
			for _, mem := range c.Members {
				h.Members = append(h.Members, alerts.StorageMember{ServiceID: mem.ServiceID, NodeID: mem.NodeID, NodeName: mem.NodeName, Down: mem.Down,
					DiskFreePct: mem.DiskFreePct})
			}
			out = append(out, h)
		}
		return out, ready
	}
}

// ---- end object storage observability ----
