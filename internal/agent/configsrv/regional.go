package configsrv

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/queues"
)

// Regional Valkey (docs/proposals/regional-platform-services.md §2). The panel sends each node
// the Valkey cell it uses (EnvKV/EnvQueues.backend and friends, cell_region) and, for queues,
// every cell of the project (EnvQueues.cells). The agent never chooses an address: a send that
// names a region (queues.go) is served only when that region is in the list the panel sent, so a
// tenant cannot make the agent dial anything else.

// qCell is one Valkey cell of an environment's queues.
type qCell struct {
	region      string
	home        bool // the project's original Valkey: the alarms live here
	backend     string
	replicaAcks int
	redis       *redisProbe
}

// ownCell is the cell of this node: the one the dispatcher claims from and sends go to unless
// they name a region.
func (q *qEntry) ownCell() *qCell {
	if q.own != nil {
		return q.own
	}
	return &qCell{region: q.cellRegion, backend: q.backend, replicaAcks: q.replicaAcks, redis: q.redis}
}

// setCells records the cells the panel listed. The node's own cell is the top-level fields of
// the entry; its entry in the list is the same cell.
func (q *qEntry) setCells(p *agentpb.EnvQueues) {
	q.cellRegion = p.GetCellRegion()
	q.own = &qCell{region: q.cellRegion, backend: q.backend, replicaAcks: q.replicaAcks, redis: q.redis}
	for _, c := range p.GetCells() {
		if c.GetRegion() == q.cellRegion {
			q.own.home = c.GetHome()
			q.cells = append(q.cells, q.own)
			continue
		}
		q.cells = append(q.cells, &qCell{region: c.GetRegion(), home: c.GetHome(), backend: c.GetBackend(),
			replicaAcks: int(c.GetReplicaAcks()), redis: newRedisProbe(c.GetMembers(), c.GetProbe())})
	}
}

// sumCells adds the cell layout to the entry's change detector.
func (q *qEntry) sumCells(b *strings.Builder) {
	fmt.Fprintf(b, "|cell=%s", q.cellRegion)
	for _, c := range q.cells {
		fmt.Fprintf(b, "|%s/%s/%d/%t", c.region, c.backend, c.replicaAcks, c.home)
	}
}

// homeCell is where the alarms are: the cell marked home, else the node's own (one Valkey).
func (q *qEntry) homeCell() *qCell {
	for _, c := range q.cells {
		if c.home {
			return c
		}
	}
	return q.ownCell()
}

// cellFor finds the cell a request names: "" is the node's own cell, a region must be one the
// panel listed. nil: not a region of this project.
func (q *qEntry) cellFor(region string) *qCell {
	if region == "" || region == q.cellRegion {
		return q.ownCell()
	}
	for _, c := range q.cells {
		if c.region == region {
			return c
		}
	}
	return nil
}

// sendCell is the cell a send that names no region goes to: the node's own, unless the queue
// routes to consumers, the own cell has none and another cell does (the first in the panel's
// order, the project's region order). Without consumer information, or with no consumer
// anywhere, the send stays where it always went. An explicit region never comes through here.
func (q *qEntry) sendCell(d qdef) *qCell {
	own := q.ownCell()
	if !d.route || len(q.cells) < 2 || len(d.consumerRegions) == 0 || slices.Contains(d.consumerRegions, own.region) {
		return own
	}
	for _, c := range q.cells {
		if slices.Contains(d.consumerRegions, c.region) {
			return c
		}
	}
	return own
}

// pullMarkEvery bounds how often a pull writes its presence marker to the cell: the marker
// lives queues.PullSeenWindow, so refreshing it every half minute is plenty.
const pullMarkEvery = 30 * time.Second

// markPulled records that a consumer pulled from the queue in this cell, for the panel's routing
// of sends to the nearest cell that has a consumer. A hint: a failure only logs. Written for
// every pull queue of a regional project (cheap, and the setting may be turned on later).
func (s *Server) markPulled(ctx context.Context, q *qEntry, d qdef, cell *qCell) {
	if len(q.cells) < 2 {
		return
	}
	key := q.env + "|" + d.Name + "|" + cell.region
	now := s.cfg.Now()
	if t, ok := s.pulledAt.Load(key); ok && now.Sub(t.(time.Time)) < pullMarkEvery {
		return
	}
	if err := queues.MarkPulled(ctx, cellExec{s, q, cell}, d.Def, now); err != nil {
		s.cfg.Log.Debug("queue pull marker", "environment", q.env, "queue", d.Name, "region", cell.region, "err", err)
		return
	}
	s.pulledAt.Store(key, now)
}

// regions lists the regions a send may name, in the panel's order.
func (q *qEntry) regions() []string {
	out := make([]string, 0, len(q.cells))
	for _, c := range q.cells {
		out = append(out, c.region)
	}
	return out
}

// allCells is every cell this agent may talk to: its own first, then the others.
func (q *qEntry) allCells() []*qCell {
	own := q.ownCell()
	out := []*qCell{own}
	for _, c := range q.cells {
		if c.region != own.region {
			out = append(out, c)
		}
	}
	return out
}

// trackerKey names the master tracker of one of this entry's cells. The node's own cell keeps
// the key it had before cells existed.
func (q *qEntry) trackerKey(c *qCell) string {
	if c.region == q.cellRegion {
		return qTrackerKey(q.env)
	}
	return qTrackerKey(q.env) + "|" + c.region
}

// execFor runs queue commands in the cell a job belongs to: the node's own cell, and the home
// cell for the alarm queue (an alarm is one per key, which needs one store).
func (s *Server) execFor(q *qEntry, alarm bool) cellExec {
	if alarm {
		return cellExec{s, q, q.homeCell()}
	}
	return cellExec{s, q, q.ownCell()}
}

func validateCells(env string, q *agentpb.EnvQueues) error {
	if r := q.GetCellRegion(); r != "" && !core.ValidRegion(r) {
		return fmt.Errorf("config: environment %s: bad cell region", env)
	}
	cells := q.GetCells()
	if len(cells) == 0 {
		return nil
	}
	if len(cells) > core.MaxValkeyCells {
		return fmt.Errorf("config: environment %s: too many queue cells", env)
	}
	seen := map[string]bool{}
	homes, own := 0, false
	for _, c := range cells {
		if c.GetRegion() == "" || !core.ValidRegion(c.GetRegion()) || seen[c.GetRegion()] {
			return fmt.Errorf("config: environment %s: bad or repeated queue cell region", env)
		}
		seen[c.GetRegion()] = true
		if c.GetHome() {
			homes++
		}
		own = own || c.GetRegion() == q.GetCellRegion()
		if b := c.GetBackend(); b != "" {
			if ap, err := netip.ParseAddrPort(b); err != nil || !ap.Addr().IsValid() || ap.Port() == 0 || ap.Addr().IsUnspecified() {
				return fmt.Errorf("config: environment %s: queue cell backend must be ip:port", env)
			}
		}
		if c.GetReplicaAcks() < 0 || c.GetReplicaAcks() > 8 {
			return fmt.Errorf("config: environment %s: queue cell replica acks out of range", env)
		}
		if err := validateMembers(env, "queue cell", c.GetMembers()); err != nil {
			return err
		}
	}
	if homes > 1 || !own {
		return fmt.Errorf("config: environment %s: queue cells need at most one home and must include this node's cell", env)
	}
	return nil
}

// regionOfLease splits the region a pulled lease was taken in from the lease: "<region>@<lease>"
// for a pull from another cell, a bare lease for the node's own cell.
func regionOfLease(l string) (region, lease string) {
	if r, rest, ok := strings.Cut(l, "@"); ok {
		return r, rest
	}
	return "", l
}

func prefixLease(region, lease string) string {
	if region == "" {
		return lease
	}
	return region + "@" + lease
}
