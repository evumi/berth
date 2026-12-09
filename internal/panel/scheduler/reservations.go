package scheduler

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// cpuHold bridges node selection and persisted starting instances. All organizations share
// this ledger. Recreate credits cannot make old containers disappear from accounting: the
// additional reservation is max(new request - still-live replaced requests, 0).
type cpuHold struct {
	pending map[string]int
	credits map[string]bool
	request int
}

func (s *Scheduler) SetReservationStore(st store.Store) { s.reservationStore = st }

// ReservePlace reserves CPU before any pull/start. consume(node, persist) makes its starting
// row durable and releases the hold under one ledger lock; consume("", nil) releases unused
// holds on cancellation/failure. together places every replica on one CPU-capable node.
// replace contains instances that a recreate will stop before starting new containers.
func (s *Scheduler) ReservePlace(ctx context.Context, replicas int, resources core.Resources, only, replace []string, together bool) ([]core.Node, func(string, func() error) (bool, error), error) {
	s.reservationMu.Lock()
	defer s.reservationMu.Unlock()
	return s.reservePlace(ctx, replicas, resources, only, replace, together)
}

func (s *Scheduler) reservePlace(ctx context.Context, replicas int, resources core.Resources, only, replace []string, together bool) ([]core.Node, func(string, func() error) (bool, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if s.reservationStore == nil {
		if together && replicas > 1 {
			first, err := s.Place(ctx, 1, resources.MemoryRequest()*replicas, only)
			if err != nil {
				return nil, nil, err
			}
			only = []string{first[0].ID}
		}
		nodes, err := s.Place(ctx, replicas, resources.MemoryRequest(), only)
		return nodes, func(string, func() error) (bool, error) { return false, nil }, err
	}
	ws, all, err := s.candidatesAll(ctx, only)
	if err != nil {
		return nil, nil, err
	}
	cons := ConstraintFrom(ctx)
	if len(ws) == 0 && len(cons.Regions) > 0 {
		return nil, nil, s.regionErr(all, only, cons.Regions)
	}
	var rs *regionSpread
	existing := existingCounts(cons.Existing)
	if len(cons.Regions) > 0 {
		rs = newRegionSpread(cons.Regions, all, cons.Existing)
	}
	insts, err := s.reservationStore.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read CPU reservations: %w", err)
	}
	type allocation struct {
		node string
		cpu  int
	}
	active := map[string]allocation{}
	used := map[string]int{}
	type serviceKey struct{ org, service string }
	proxySvcs := map[serviceKey]*core.Service{} // read once per service (nil: unreadable)
	for _, inst := range insts {
		r := inst.Resources
		if inst.Member == databases.ProxyMember {
			// A database proxy reserves its kind's current reservation, not the one it was
			// created with (lowered without recreating proxies).
			key := serviceKey{inst.OrgID, inst.ServiceID}
			svc, seen := proxySvcs[key]
			if !seen {
				if got, err := s.reservationStore.Org(inst.OrgID).Service(ctx, inst.ServiceID); err == nil {
					svc = got
				}
				proxySvcs[key] = svc
			}
			if pr, ok := databases.ProxyAllocation(inst, svc); ok {
				r = &pr
			}
		}
		if r == nil {
			svc, err := s.reservationStore.Org(inst.OrgID).Service(ctx, inst.ServiceID)
			if err != nil {
				return nil, nil, fmt.Errorf("read legacy CPU reservation: %w", err)
			}
			r = &svc.Resources
		}
		active[inst.ID] = allocation{inst.NodeID, r.CPURequest()}
		used[inst.NodeID] += r.CPURequest()
	}
	claimed := map[string]bool{}
	for h := range s.holds {
		credit := map[string]int{}
		for id := range h.credits {
			claimed[id] = true
			a := active[id]
			credit[a.node] += a.cpu
		}
		for id, count := range h.pending {
			used[id] += max(0, count*h.request-credit[id])
		}
	}
	h := &cpuHold{pending: map[string]int{}, credits: map[string]bool{}, request: resources.CPURequest()}
	credits := map[string]int{}
	for _, id := range replace {
		if claimed[id] {
			return nil, nil, fmt.Errorf("replacement CPU reservation already in use")
		}
		if !h.credits[id] {
			a := active[id]
			credits[a.node] += a.cpu
			h.credits[id] = true
		}
	}
	allowed := map[string]bool{}
	for _, id := range only {
		allowed[id] = true
	}
	var nodes []core.Node
	memNeed := resources.MemoryRequest()
	count := 1
	if together {
		count = replicas
	}
	for len(nodes) < replicas {
		best := -1
		for i, c := range ws {
			if len(only) > 0 && !allowed[c.Node.ID] || c.Node.CPUMilli <= 0 {
				continue
			}
			budget := c.Node.CPUMilli - (c.Node.CPUMilli+9)/10
			needed := max(0, (h.pending[c.Node.ID]+count)*h.request-credits[c.Node.ID])
			if used[c.Node.ID]+needed > budget {
				continue
			}
			if rs != nil {
				if best < 0 {
					best = i
					continue
				}
				b := ws[best]
				sa := candidateScore{
					nodeID: c.Node.ID, count: h.pending[c.Node.ID] + existing[c.Node.ID], free: c.FreeMB,
					fit: c.FreeMB >= memNeed*count, lowDisk: c.LowDisk, prefer: c.Prefer,
				}
				sb := candidateScore{
					nodeID: b.Node.ID, count: h.pending[b.Node.ID] + existing[b.Node.ID], free: b.FreeMB,
					fit: b.FreeMB >= memNeed*count, lowDisk: b.LowDisk, prefer: b.Prefer,
				}
				if rs.less(c.Node, b.Node, sa, sb) {
					best = i
				}
				continue
			}
			if best < 0 || reserveBetter(c, ws[best], h.pending[c.Node.ID], h.pending[ws[best].Node.ID], memNeed*count) {
				best = i
			}
		}
		if best < 0 {
			if rs != nil {
				return nil, nil, fmt.Errorf("%w: no worker in the deployment regions %s has room for %d millicores of CPU reservation (10%% kept for the platform); reduce the reservation, use recreate, add a worker there or select another region: %w", ErrRegionCapacity, regionList(cons.Regions), h.request, ErrNoNode)
			}
			return nil, nil, fmt.Errorf("no worker has room for %d millicores of CPU reservation (10%% kept for the platform); reduce the reservation, use recreate, or add a worker: %w", h.request, ErrNoNode)
		}
		n := ws[best].Node
		if rs != nil {
			rs.add(n, count)
		}
		for range count {
			nodes = append(nodes, n)
		}
		h.pending[n.ID] += count
		ws[best].FreeMB -= resources.MemoryRequest() * count
	}
	if s.holds == nil {
		s.holds = map[*cpuHold]bool{}
	}
	s.holds[h] = true
	return nodes, func(node string, persist func() error) (bool, error) {
		s.reservationMu.Lock()
		defer s.reservationMu.Unlock()
		if !s.holds[h] {
			return false, nil
		}
		if node == "" {
			delete(s.holds, h)
			return true, nil
		}
		if h.pending[node] == 0 {
			return false, nil
		}
		if persist == nil {
			return true, fmt.Errorf("CPU reservation transfer requires durable instance persistence")
		}
		if err := persist(); err != nil {
			return true, err
		}
		h.pending[node]--
		if h.pending[node] == 0 {
			delete(h.pending, node)
		}
		// Durable instances now account for the whole group. Keeping its replacement
		// claims would block later members of the same rolling deployment.
		if len(h.pending) == 0 {
			delete(s.holds, h)
		}
		return true, nil
	}, nil
}

// reserveBetter orders candidates without regions: fewest copies first (spreading), then a node
// with room for the memory request, a disk that is not low, the node that runs the service, the
// most free memory, and finally node id. Only the first is a rule; the rest break ties.
func reserveBetter(c, b Candidate, pendC, pendB, mem int) bool {
	return (candidateScore{
		nodeID: c.Node.ID, count: pendC, free: c.FreeMB,
		fit: c.FreeMB >= mem, lowDisk: c.LowDisk, prefer: c.Prefer,
	}).better(candidateScore{
		nodeID: b.Node.ID, count: pendB, free: b.FreeMB,
		fit: b.FreeMB >= mem, lowDisk: b.LowDisk, prefer: b.Prefer,
	})
}
