package capabilities

import (
	"context"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
)

// Routing a send to the nearest cell that has a consumer (QueueDef.route_to_consumers). The
// panel knows where consumers are, the agent does not: for every queue that asks for it, the
// entry lists the cells that have one (QueueDef.consumer_regions, in EnvQueues.cells order, which
// is the project's region order), and the agent picks the first of them when its own cell has
// none. A push queue's consumers are the healthy instances of its consumer service, placed by
// the cell their node uses; a pull queue's are the clients that pulled from that cell within
// queues.PullSeenWindow (the agent marks every pull).

// routeToConsumers fills QueueDef.consumer_regions on eq for the queues that route. Nothing to
// do for a project with fewer than two cells (previews see their home cell only).
func (m *Manager) routeToConsumers(ctx context.Context, os store.OrgStore, env *core.Environment, routes *CellRoutes, eq *agentpb.EnvQueues) {
	if len(eq.GetCells()) < 2 {
		return
	}
	push := map[string]map[string]bool{} // consumer service -> its cells
	for _, d := range eq.GetQueues() {
		if !d.GetRouteToConsumers() || d.GetName() == queues.AlarmQueue {
			continue
		}
		var has map[string]bool
		if d.GetMode() == queues.ModePush {
			if d.GetConsumerServiceId() == "" {
				continue
			}
			if has = push[d.GetConsumerServiceId()]; has == nil {
				has = m.serviceCells(ctx, os, env, routes, d.GetConsumerServiceId())
				push[d.GetConsumerServiceId()] = has
			}
		} else {
			has = m.pullCells(ctx, os, env, d.GetName(), eq.GetCells())
		}
		d.ConsumerRegions = nil
		for _, c := range eq.GetCells() {
			if has[c.GetRegion()] {
				d.ConsumerRegions = append(d.ConsumerRegions, c.GetRegion())
			}
		}
	}
}

// pullCells are the cells a pull consumer of the queue was seen in. A cell that does not answer
// keeps the answer it last gave, so a hiccup does not move messages across regions.
func (m *Manager) pullCells(ctx context.Context, os store.OrgStore, env *core.Environment, queue string, cells []*agentpb.QueueCell) map[string]bool {
	out := map[string]bool{}
	for _, c := range cells {
		key := env.ID + "|" + queue + "|" + c.GetRegion()
		seen, err := m.pulledIn(ctx, os, env, queue, c)
		m.mu.Lock()
		if err != nil {
			seen = m.pullSeen[key]
		} else {
			if m.pullSeen == nil {
				m.pullSeen = map[string]bool{}
			}
			m.pullSeen[key] = seen
		}
		m.mu.Unlock()
		if err != nil {
			m.log().Debug("queue consumer presence", "environment", env.ID, "queue", queue, "region", c.GetRegion(), "err", err)
		}
		out[c.GetRegion()] = seen
	}
	return out
}

func (m *Manager) pulledIn(ctx context.Context, os store.OrgStore, env *core.Environment, queue string, c *agentpb.QueueCell) (bool, error) {
	sc := &scope{os: os, env: env}
	region := c.GetRegion()
	if c.GetHome() {
		region = ""
	}
	ex, err := m.valkeyIn(ctx, sc, region)
	if err != nil {
		return false, err
	}
	return queues.PulledRecently(ctx, ex, sc.def(&store.Queue{EnvironmentID: env.ID, Name: queue, Mode: queues.ModePull}))
}
