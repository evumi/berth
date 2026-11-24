package capabilities

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
)

// Per-node entries of the agents' config cache (docs/proposals/regional-platform-services.md
// §2.5). The config syncer asks for an environment's KV and queue entries once per node, with
// the node's region, and an agent with Hello.regional_cells gets the Valkey cell of that region:
// the cell in the node's region, else the first cell of the project's region order, else home
// (core.ValkeyCellRegion). Agents without it keep EnvKV and EnvQueues, the home cell.

// routeFor is the cell a node uses for env. A preview has its ACL user in the home cell only, so
// it always uses it; nil when that cell is not ready.
func routeFor(routes *CellRoutes, env *core.Environment, region string) *CellRoute {
	if routes == nil {
		return nil
	}
	if env.Kind == core.EnvPreview {
		return routes.HomeRoute()
	}
	return routes.Pick(region)
}

// cellRegionOf is EnvKV.cell_region and EnvQueues.cell_region: the chosen cell's region while the
// project is regional, "" for a single Valkey (so a single project sends what it always sent).
func cellRegionOf(routes *CellRoutes, r *CellRoute) string {
	if r == nil || routes.Mode != core.ValkeyRegional {
		return ""
	}
	return r.Region
}

// EnvKVOn is EnvKV for node n (config.NodeKVSource): the backend, members and probe of the node's
// cell, and the read-only endpoint: BERTH_KV_READ_URL's members, nearest the node first. A
// single project has one cell; its members in several regions are the read candidates.
func (m *Manager) EnvKVOn(ctx context.Context, orgID, projectID, envID string, n config.Node) (*agentpb.EnvKV, error) {
	kv, err := m.EnvKV(ctx, orgID, projectID, envID)
	if err != nil || kv == nil {
		return kv, err
	}
	env, err := m.Store.Org(orgID).Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	routes, err := m.CellRoutes(ctx, orgID, projectID)
	if errors.Is(err, ErrNotReady) {
		return kv, nil
	}
	if err != nil {
		return nil, err
	}
	r := routeFor(routes, env, n.Region)
	kv.Backend, kv.Members, kv.Probe = "", nil, nil
	if r == nil {
		return kv, nil // no ready cell: the agent waits like for a Valkey that is not running yet
	}
	kv.Backend, kv.Members, kv.Probe = r.Backend, r.Members, r.Probe
	kv.CellRegion = cellRegionOf(routes, r)
	kv.ReadMembers = nearestMembers(r.ReadMembers, n, routes.Order)
	if len(kv.ReadMembers) > 0 {
		kv.ReadBackend = kv.ReadMembers[0].GetAddr()
	}
	return kv, nil
}

// nearestMembers orders members for a node: a member on the node itself, then the node's region,
// then the project's region order, then the rest. Ties are broken by address, not by who is the
// primary, so a failover does not reorder them (and the agent does not drop read connections).
func nearestMembers(ms []*agentpb.DatabaseBackend, n config.Node, order []string) []*agentpb.DatabaseBackend {
	out := slices.Clone(ms)
	rank := func(b *agentpb.DatabaseBackend) int {
		switch {
		case n.ID != "" && b.GetNodeId() == n.ID:
			return 0
		case n.Region != "" && b.GetRegion() == n.Region:
			return 1
		}
		if i := slices.Index(order, b.GetRegion()); i >= 0 && b.GetRegion() != "" {
			return 2 + i
		}
		return 2 + len(order)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := rank(out[i]), rank(out[j]); ri != rj {
			return ri < rj
		}
		return out[i].GetAddr() < out[j].GetAddr()
	})
	return out
}

// EnvQueuesOn is EnvQueues for node n (config.NodeQueuesSource): the node's cell, and every
// ready cell in the project's region order for sends that name a region (the agent accepts only
// regions listed here). A preview sees its home cell only. Alarms use the home cell wherever the
// node's own cell is (QueueCell.home).
func (m *Manager) EnvQueuesOn(ctx context.Context, orgID, projectID, envID string, n config.Node) (*agentpb.EnvQueues, error) {
	eq, err := m.EnvQueues(ctx, orgID, projectID, envID)
	if err != nil || eq == nil {
		return eq, err
	}
	env, err := m.Store.Org(orgID).Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	routes, err := m.CellRoutes(ctx, orgID, projectID)
	if errors.Is(err, ErrNotReady) {
		return eq, nil
	}
	if err != nil {
		return nil, err
	}
	r := routeFor(routes, env, n.Region)
	eq.Backend, eq.ReplicaAcks, eq.Members, eq.Probe = "", 0, nil, nil
	if r == nil {
		return eq, nil
	}
	eq.Backend, eq.ReplicaAcks, eq.Members, eq.Probe = r.Backend, r.ReplicaAcks, r.Members, r.Probe
	eq.CellRegion = cellRegionOf(routes, r)
	if routes.Mode == core.ValkeyRegional {
		eq.Cells = queueCells(routes, env)
		m.routeToConsumers(ctx, m.Store.Org(orgID), env, routes, eq)
	}
	return eq, nil
}

// queueCells are the ready cells in the project's region order (home first when it is not in
// the list). A preview has its home cell only.
func queueCells(routes *CellRoutes, env *core.Environment) []*agentpb.QueueCell {
	var out []*agentpb.QueueCell
	for _, c := range routes.Cells {
		if env.Kind == core.EnvPreview && !c.Home {
			continue
		}
		out = append(out, &agentpb.QueueCell{Region: c.Region, Backend: c.Backend, ReplicaAcks: c.ReplicaAcks, Members: c.Members,
			Probe: c.Probe, Home: c.Home})
	}
	idx := func(region string) int {
		if i := slices.Index(routes.Order, region); i >= 0 {
			return i
		}
		return len(routes.Order)
	}
	sort.SliceStable(out, func(i, j int) bool { return idx(out[i].GetRegion()) < idx(out[j].GetRegion()) })
	return out
}

// cellSet is a regional project's cells as the queue management views need them. The zero value
// (and a single project) has none: nothing in the views changes for such a project.
type cellSet struct {
	home     string
	regions  []string // the cells, the home cell first
	statuses map[string]string
	homeOnly bool // a preview: only the home cell
}

// cellSet loads the cells of sc's project (empty unless it is regional).
func (m *Manager) cellSet(ctx context.Context, sc *scope) *cellSet {
	out := &cellSet{statuses: map[string]string{}}
	pv, err := sc.os.ProjectValkey(ctx, sc.env.ProjectID)
	if err != nil || pv.Mode != core.ValkeyRegional {
		return out
	}
	cells, err := m.cells(ctx, sc.os, pv)
	if err != nil {
		return out
	}
	out.home = pv.HomeRegion
	out.homeOnly = sc.env.Kind == core.EnvPreview
	for _, c := range cells {
		out.regions = append(out.regions, c.Region)
		out.statuses[c.Region] = c.Status
	}
	return out
}

// regionOf is the region the cell picked by a ?region= value is in: the home region for "".
func (c *cellSet) regionOf(region string) string {
	if region == "" {
		return c.home
	}
	return region
}

// deleteRegions are the cells a deleted queue's data may be in.
func (c *cellSet) deleteRegions() []string {
	if len(c.regions) == 0 {
		return []string{""}
	}
	if c.homeOnly {
		return []string{""}
	}
	return c.regions
}

// views returns the per-cell view of queue q and the warnings for the cells a push queue's
// consumer does not run in. Nil for a single project.
func (c *cellSet) views(ctx context.Context, m *Manager, sc *scope, q *store.Queue, now time.Time) ([]QueueCellView, []string) {
	if len(c.regions) == 0 {
		return nil, nil
	}
	var present map[string]bool
	push := q.Mode == queues.ModePush && q.ConsumerServiceID != ""
	if push {
		present = m.consumerCells(ctx, sc, q)
	}
	var out []QueueCellView
	var warn []string
	for i, r := range c.regions {
		if c.homeOnly && i > 0 {
			break
		}
		v := QueueCellView{Region: r, Home: i == 0, Status: c.statuses[r]}
		if v.Status == store.ValkeyReady {
			region := r
			if i == 0 {
				region = ""
			}
			if ex, err := m.valkeyIn(ctx, sc, region); err == nil {
				if st, _, err := queues.ReadStats(ctx, ex, sc.def(q), now); err == nil {
					v.Stats = st
				}
			}
		}
		if push {
			has := present[r]
			v.HasConsumer = &has
			if !has && v.Status == store.ValkeyReady {
				warn = append(warn, fmt.Sprintf("no instance of the consumer runs in region %s: messages sent there wait until one does", r))
			}
		}
		out = append(out, v)
	}
	return out, warn
}

// consumerCells is the set of cell regions that have a running instance of the push queue's
// consumer, by the cell each instance's node uses (core.ValkeyCellRegion).
func (m *Manager) consumerCells(ctx context.Context, sc *scope, q *store.Queue) map[string]bool {
	routes, err := m.CellRoutes(ctx, sc.os.OrgID(), sc.env.ProjectID)
	if err != nil {
		return map[string]bool{}
	}
	return m.serviceCells(ctx, sc.os, sc.env, routes, q.ConsumerServiceID)
}

// serviceCells is consumerCells for a service id and routes already loaded.
func (m *Manager) serviceCells(ctx context.Context, os store.OrgStore, env *core.Environment, routes *CellRoutes, serviceID string) map[string]bool {
	out := map[string]bool{}
	insts, err := os.ServiceInstances(ctx, serviceID, env.ID)
	if err != nil {
		return out
	}
	regions := map[string]string{}
	for _, i := range insts {
		if i.State != core.InstanceHealthy || i.NodeID == "" {
			continue
		}
		region, ok := regions[i.NodeID]
		if !ok {
			if n, err := m.Store.System().Node(ctx, i.NodeID); err == nil {
				region = n.Region
			}
			regions[i.NodeID] = region
		}
		if r := routeFor(routes, env, region); r != nil {
			out[r.Region] = true
		}
	}
	return out
}

var (
	_ config.NodeKVSource     = (*Manager)(nil)
	_ config.NodeQueuesSource = (*Manager)(nil)
)
