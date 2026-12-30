// Package capacity reports hardware and configured allocation for capacity planning.
// Only the memory_used and memory_free figures are measurements (node heartbeats).
package capacity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// ReservePercent is the OS/platform allowance, rounded up per resource. CPU placement
// enforces the same budget; memory remains a quota planning budget.
const ReservePercent = 10

type Resources struct {
	CPUMilli int `json:"cpu_milli"`
	MemoryMB int `json:"memory_mb"`
}

// KnownResources preserves missing observations as null instead of a measured zero.
type KnownResources struct {
	CPUMilli *int `json:"cpu_milli"`
	MemoryMB *int `json:"memory_mb"`
}

type Summary struct {
	CPULimitMilli *int           `json:"cpu_limit_milli"`
	Hardware      Resources      `json:"hardware"`
	Reserved      Resources      `json:"reserved"`
	Allocatable   Resources      `json:"allocatable"`
	Allocated     KnownResources `json:"allocated"`
	Available     KnownResources `json:"available"`
	// MemoryUsedMB and MemoryFreeMB add up the eligible nodes' measured memory; null when one of
	// them has not reported it.
	MemoryUsedMB  *int `json:"memory_used_mb"`
	MemoryFreeMB  *int `json:"memory_free_mb"`
	EligibleNodes int  `json:"eligible_nodes"`
	UnknownNodes  int  `json:"unknown_nodes"`
	// Planning is the allocatable capacity of every worker that is still in service, whether
	// or not it is connected or cordoned right now. Inherited team budgets follow it, so a
	// worker that briefly disconnects or is cordoned for maintenance does not turn every
	// team's budget into zero; placement still needs an eligible node (Allocatable).
	Planning       Resources `json:"planning"`
	PlanningNodes  int       `json:"planning_nodes"`
	ReservePercent int       `json:"reserve_percent"`
}

type Node struct {
	CPULimitMilli      *int            `json:"cpu_limit_milli"`
	ID                 string          `json:"id"`
	Name               string          `json:"name"`
	Status             core.NodeStatus `json:"status"`
	Worker             bool            `json:"worker"`
	Ingress            bool            `json:"ingress"`
	Schedulable        bool            `json:"schedulable"`
	Reason             string          `json:"reason"`
	Hardware           KnownResources  `json:"hardware"`
	Reserved           KnownResources  `json:"reserved"`
	Allocatable        KnownResources  `json:"allocatable"`
	Allocated          KnownResources  `json:"allocated"`
	Available          KnownResources  `json:"available"`
	LastSeen           *time.Time      `json:"last_seen"`
	CapacityReportedAt *time.Time      `json:"capacity_reported_at"`
	// DiskTotalMB and DiskFreeMB are the data disk from the node's last heartbeat (MiB, as df
	// counts it); null for a node that has not reported one (offline, or an older agent).
	// Disk is not part of the CPU and memory budget: placement only avoids a nearly full one.
	DiskTotalMB *int `json:"disk_total_mb"`
	DiskFreeMB  *int `json:"disk_free_mb"`
	// MemoryUsedMB and MemoryFreeMB are the whole node's memory in use and the rest of its
	// hardware memory, from the last heartbeat; null like the disk.
	MemoryUsedMB *int `json:"memory_used_mb"`
	MemoryFreeMB *int `json:"memory_free_mb"`
}

type Snapshot struct {
	At      time.Time `json:"at"`
	Summary Summary   `json:"summary"`
	Nodes   []Node    `json:"nodes"`
}

// Eligibility is shared with placement, including live connections and mesh/removal filters.
type Eligibility interface {
	Schedulable(core.Node) bool
}

type Service struct {
	Store     store.Store
	Scheduler Eligibility
	// Removing reports a node that is being removed: its capacity leaves the planning budget. The
	// scheduler's own filter does not decide this, because it also leaves out a node that has not
	// joined the mesh: right after a panel start that is every node, and the budget would be 0.
	Removing func(nodeID string) bool
	Clock    func() time.Time
}

// Defaults is the inherited team budget: the planning capacity of in-service workers (see
// Summary.Planning). It reads only node hardware: quota checks do not scan every instance.
func (s Service) Defaults(ctx context.Context) (core.Org, error) {
	snap, err := s.inventory(ctx)
	if err != nil {
		return core.Org{}, err
	}
	return core.Org{MaxCPUMilli: snap.Summary.Planning.CPUMilli, MaxMemoryMB: snap.Summary.Planning.MemoryMB}, nil
}

// MemoryFreshness is how old a node's latest memory sample may be to count as measured.
const MemoryFreshness = 5 * time.Minute

// MemoryFree is the measured free memory (total minus used, from agent heartbeats) of the
// workers behind the planning budget. It is unknown when any of them has no fresh sample: a
// partial sum would understate what is free and look precise.
func (s Service) MemoryFree(ctx context.Context) (int, bool) {
	nodes, err := s.Store.System().ListNodes(ctx)
	if err != nil {
		return 0, false
	}
	now := time.Now()
	if s.Clock != nil {
		now = s.Clock()
	}
	// The live heartbeat comes first: with a separate telemetry store, node samples are no longer
	// written to this one.
	latest, err := s.Store.System().LatestNodeMetrics(ctx, now.Add(-MemoryFreshness))
	if err != nil {
		return 0, false
	}
	free, n := 0, 0
	for _, node := range nodes {
		if !planned(node, KnownResources{positive(node.CPUMilli), positive(node.MemoryMB)}) || s.removing(node.ID) {
			continue
		}
		if _, live, ok := s.memory(node); ok {
			free += live
			n++
			continue
		}
		p, ok := latest[node.ID]
		total := p.TotalMB
		if total <= 0 {
			total = node.MemoryMB // older agents report used memory only
		}
		if !ok || total <= 0 {
			return 0, false
		}
		free += max(0, total-p.UsedMB)
		n++
	}
	return free, n > 0
}

// memory is an online node's measured memory from its last heartbeat.
func (s Service) memory(n core.Node) (used, free int, ok bool) {
	m, has := s.Scheduler.(interface {
		MemoryUsedMB(string) (int, bool)
	})
	if !has || n.Status != core.NodeOnline || n.MemoryMB <= 0 {
		return 0, 0, false
	}
	used, ok = m.MemoryUsedMB(n.ID)
	return used, max(0, n.MemoryMB-used), ok && used > 0
}

func (s Service) removing(id string) bool { return s.Removing != nil && s.Removing(id) }

// planned reports whether a node's capacity belongs to the planning budget. Connection state
// and cordon are transient and do not remove it; a pending node, a non-worker, unknown
// hardware, or a node being or already taken out of service does.
func planned(n core.Node, hardware KnownResources) bool {
	if !n.Worker || n.Status == core.NodePending || hardware.CPUMilli == nil || hardware.MemoryMB == nil {
		return false
	}
	return n.OfflineState == core.NodeInService || n.OfflineState == core.NodeOfflineFailed
}

// Inventory reads only hardware and worker eligibility. Allocation fields stay unknown;
// member-facing quota views need no access to other organizations' live instances.
func (s Service) Inventory(ctx context.Context) (Snapshot, error) {
	return s.inventory(ctx)
}

// Snapshot sums live instance CPU and memory reservations. Starting and draining
// instances count too. Legacy instances lack snapshots and use current service settings.
func (s Service) Snapshot(ctx context.Context) (Snapshot, error) {
	snap, err := s.inventory(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	instances, err := s.Store.System().AllLiveInstances(ctx)
	if err != nil {
		return Snapshot{}, fmt.Errorf("list resource allocations: %w", err)
	}
	byID := make(map[string]*Node, len(snap.Nodes))
	for i := range snap.Nodes {
		snap.Nodes[i].Allocated = known(Resources{})
		snap.Nodes[i].CPULimitMilli = new(int)
		byID[snap.Nodes[i].ID] = &snap.Nodes[i]
	}
	snap.Summary.Allocated = known(Resources{})
	snap.Summary.CPULimitMilli = new(int)
	snap.Summary.Available = known(Resources{})
	type serviceKey struct{ org, service string }
	limits := map[serviceKey]*core.Resources{}
	// Database services of proxy instances, read once per service (nil: unreadable).
	proxySvcs := map[serviceKey]*core.Service{}
	for _, inst := range instances {
		n := byID[inst.NodeID]
		if n == nil {
			continue // A removed node is no longer capacity, even if an old instance row remains.
		}
		key := serviceKey{inst.OrgID, inst.ServiceID}
		r := inst.Resources
		if inst.Member == databases.ProxyMember {
			// A database proxy counts its kind's current reservation (databases.ProxyAllocation).
			svc, seen := proxySvcs[key]
			if !seen {
				if got, err := s.Store.Org(inst.OrgID).Service(ctx, inst.ServiceID); err == nil {
					svc = got
				}
				proxySvcs[key] = svc
			}
			if pr, ok := databases.ProxyAllocation(inst, svc); ok {
				r = &pr
			}
		}
		cached, seen := limits[key]
		if r == nil && seen {
			r = cached
		}
		if r == nil && !seen {
			svc, err := s.Store.Org(inst.OrgID).Service(ctx, inst.ServiceID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return Snapshot{}, fmt.Errorf("read resource allocation: %w", err)
			}
			if err == nil {
				v := svc.Resources
				r = &v
			}
			limits[key] = r
		}
		if r == nil {
			// A deletion racing this snapshot, or a platform-managed instance without a
			// service row, makes its node's allocation unknown rather than artificially free.
			n.Allocated = KnownResources{}
			n.CPULimitMilli = nil
			continue
		}
		addKnown(&n.Allocated.CPUMilli, r.CPURequest())
		addKnown(&n.CPULimitMilli, max(0, r.CPUMilli))
		addKnown(&n.Allocated.MemoryMB, max(0, r.MemoryRequest()))
	}
	for i := range snap.Nodes {
		n := &snap.Nodes[i]
		if !n.Schedulable {
			continue
		}
		n.Available = KnownResources{remaining(n.Allocatable.CPUMilli, n.Allocated.CPUMilli), remaining(n.Allocatable.MemoryMB, n.Allocated.MemoryMB)}
		sumKnown(&snap.Summary.Allocated.CPUMilli, n.Allocated.CPUMilli)
		sumKnown(&snap.Summary.CPULimitMilli, n.CPULimitMilli)
		sumKnown(&snap.Summary.Allocated.MemoryMB, n.Allocated.MemoryMB)
		sumKnown(&snap.Summary.Available.CPUMilli, n.Available.CPUMilli)
		sumKnown(&snap.Summary.Available.MemoryMB, n.Available.MemoryMB)
	}
	return snap, nil
}

func (s Service) inventory(ctx context.Context) (Snapshot, error) {
	nodes, err := s.Store.System().ListNodes(ctx)
	if err != nil {
		return Snapshot{}, fmt.Errorf("list node capacity: %w", err)
	}
	now := time.Now()
	if s.Clock != nil {
		now = s.Clock()
	}
	out := Snapshot{At: now.UTC(), Nodes: make([]Node, 0, len(nodes)), Summary: Summary{
		ReservePercent: ReservePercent, MemoryUsedMB: new(int), MemoryFreeMB: new(int),
	}}
	for _, n := range nodes {
		r := Node{ID: n.ID, Name: n.Name, Status: n.Status, Worker: n.Worker, Ingress: n.Ingress,
			Hardware: KnownResources{positive(n.CPUMilli), positive(n.MemoryMB)},
			LastSeen: timestamp(n.LastSeen), CapacityReportedAt: timestamp(n.CapacityReportedAt)}
		if d, ok := s.Scheduler.(interface {
			DiskMB(string) (int, int, bool)
		}); ok && n.Status == core.NodeOnline {
			if total, free, ok := d.DiskMB(n.ID); ok && total > 0 {
				r.DiskTotalMB, r.DiskFreeMB = &total, &free
			}
		}
		if used, free, ok := s.memory(n); ok {
			r.MemoryUsedMB, r.MemoryFreeMB = &used, &free
		}
		r.Reserved = KnownResources{reserve(r.Hardware.CPUMilli), reserve(r.Hardware.MemoryMB)}
		r.Allocatable = KnownResources{remaining(r.Hardware.CPUMilli, r.Reserved.CPUMilli), remaining(r.Hardware.MemoryMB, r.Reserved.MemoryMB)}
		switch {
		case n.Status == core.NodePending:
			r.Reason = "pending"
		case n.Status != core.NodeOnline:
			r.Reason = "offline"
		case !n.Worker:
			r.Reason = "not_worker"
		case s.Scheduler != nil && !s.Scheduler.Schedulable(n):
			r.Reason = "excluded"
		case r.Hardware.CPUMilli == nil || r.Hardware.MemoryMB == nil:
			r.Reason = "unknown_capacity"
			out.Summary.UnknownNodes++
		default:
			r.Schedulable = true
			out.Summary.EligibleNodes++
			sumKnown(&out.Summary.MemoryUsedMB, r.MemoryUsedMB)
			sumKnown(&out.Summary.MemoryFreeMB, r.MemoryFreeMB)
			add(&out.Summary.Hardware, Resources{n.CPUMilli, n.MemoryMB})
			add(&out.Summary.Reserved, Resources{*r.Reserved.CPUMilli, *r.Reserved.MemoryMB})
			add(&out.Summary.Allocatable, Resources{*r.Allocatable.CPUMilli, *r.Allocatable.MemoryMB})
		}
		if planned(n, r.Hardware) && !s.removing(n.ID) {
			out.Summary.PlanningNodes++
			add(&out.Summary.Planning, Resources{*r.Allocatable.CPUMilli, *r.Allocatable.MemoryMB})
		}
		if !r.Schedulable && r.Reason != "unknown_capacity" {
			r.Available = known(Resources{})
		}
		out.Nodes = append(out.Nodes, r)
	}
	return out, nil
}

func known(r Resources) KnownResources { return KnownResources{&r.CPUMilli, &r.MemoryMB} }
func positive(v int) *int {
	if v <= 0 {
		return nil
	}
	return &v
}
func reserve(v *int) *int {
	if v == nil {
		return nil
	}
	// Division first avoids overflowing on a malformed large hardware report.
	r := *v / 10
	if *v%10 != 0 {
		r++
	}
	return &r
}
func remaining(total, used *int) *int {
	if total == nil || used == nil {
		return nil
	}
	r := max(0, *total-*used)
	return &r
}
func timestamp(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}
func add(to *Resources, from Resources) {
	to.CPUMilli += from.CPUMilli
	to.MemoryMB += from.MemoryMB
}
func addKnown(to **int, value int) {
	if *to != nil {
		**to += value
	}
}
func sumKnown(to **int, value *int) {
	if value == nil {
		*to = nil
		return
	}
	addKnown(to, *value)
}
