package api

import (
	"context"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capacity"
	quotapkg "github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/store"
)

// Capacity reports the same eligible worker inventory used for resource defaults.
type Capacity interface {
	Inventory(context.Context) (capacity.Snapshot, error)
	Snapshot(context.Context) (capacity.Snapshot, error)
	Defaults(context.Context) (core.Org, error)
}

type quotaLimits struct {
	MaxServices         int `json:"max_services"`
	MaxMemoryMB         int `json:"max_memory_mb"`
	MaxCPUMilli         int `json:"max_cpu_milli"`
	MaxPreviews         int `json:"max_previews"`
	MaxStaticSites      int `json:"max_static_sites"`
	MaxStaticMB         int `json:"max_static_mb"`
	MaxPublicPorts      int `json:"max_public_ports"`
	MaxSandboxes        int `json:"max_sandboxes"`
	MaxSandboxCPUMilli  int `json:"max_sandbox_cpu_milli"`
	MaxSandboxMemoryMB  int `json:"max_sandbox_memory_mb"`
	MaxPausedSandboxes  int `json:"max_paused_sandboxes"`
	MaxSandboxStorageGB int `json:"max_sandbox_storage_gb"`
}

func limitsView(o core.Org) quotaLimits {
	return quotaLimits{
		MaxServices:         o.MaxServices,
		MaxMemoryMB:         o.MaxMemoryMB,
		MaxCPUMilli:         o.MaxCPUMilli,
		MaxPreviews:         o.MaxPreviews,
		MaxStaticSites:      o.MaxStaticSites,
		MaxStaticMB:         o.MaxStaticMB,
		MaxPublicPorts:      o.MaxPublicPorts,
		MaxSandboxes:        o.MaxSandboxes,
		MaxSandboxCPUMilli:  o.MaxSandboxCPUMilli,
		MaxSandboxMemoryMB:  o.MaxSandboxMemoryMB,
		MaxPausedSandboxes:  o.MaxPausedSandboxes,
		MaxSandboxStorageGB: o.MaxSandboxStorageGB,
	}
}

// Only hardware and the planning budget cross the tenant boundary. Other orgs' allocations
// and node identities remain in the admin-only resource endpoint.
type orgCapacity struct {
	At            time.Time          `json:"at"`
	Hardware      capacity.Resources `json:"hardware"`
	Reserved      capacity.Resources `json:"reserved"`
	Allocatable   capacity.Resources `json:"allocatable"`
	EligibleNodes int                `json:"eligible_nodes"`
	UnknownNodes  int                `json:"unknown_nodes"`
	// The eligible workers' measured memory (all teams and the system together), for platform
	// admins only: next to MemoryUse it would tell a member what the other teams use. Null when
	// unknown or not an admin.
	MemoryUsedMB   *int               `json:"memory_used_mb"`
	MemoryFreeMB   *int               `json:"memory_free_mb"`
	Planning       capacity.Resources `json:"planning"`
	PlanningNodes  int                `json:"planning_nodes"`
	ReservePercent int                `json:"reserve_percent"`
}

type quotaView struct {
	CPUAccounting string         `json:"cpu_accounting"`
	Limits        quotaLimits    `json:"limits"`
	Defaults      quotaLimits    `json:"defaults"`
	Usage         quotapkg.Usage `json:"usage"`
	Capacity      orgCapacity    `json:"capacity"`
	MemoryUse     memoryUse      `json:"memory_use"`
}

// memoryUse is what the org's running instances use now, from their nodes' last heartbeats.
// Reported below Instances means the sum is partial: an instance just started or its node is away.
type memoryUse struct {
	UsedMB    int `json:"used_mb"`
	Instances int `json:"instances"`
	Reported  int `json:"reported"`
}

func (s *server) orgMemoryUse(ctx context.Context, os store.OrgStore) (memoryUse, error) {
	var out memoryUse
	projects, err := os.Projects(ctx)
	if err != nil {
		return out, err
	}
	var insts []core.Instance
	for _, p := range projects {
		l, err := os.ProjectServiceInstances(ctx, p.ID)
		if err != nil {
			return out, err
		}
		insts = append(insts, l...)
	}
	byNode := map[string]map[string]int{} // node -> this org's reported instances
	for _, inst := range insts {
		out.Instances++
		used, seen := byNode[inst.NodeID]
		if !seen && s.d.EdgeAgents != nil {
			used = map[string]int{}
			if hb, ok := s.d.EdgeAgents.LastHeartbeat(inst.NodeID); ok {
				for _, c := range hb.GetContainers() {
					used[c.GetInstanceId()] = int(c.GetMemoryMb())
				}
			}
			byNode[inst.NodeID] = used
		}
		if mb, ok := used[inst.ID]; ok {
			out.UsedMB += mb
			out.Reported++
		}
	}
	return out, nil
}

func (s *server) orgQuota(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	o, err := os.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	snapshot, err := s.d.Capacity.Inventory(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	u, err := quotapkg.ReadUsage(r.Context(), s.quotaOrg(os))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	use, err := s.orgMemoryUse(r.Context(), s.quotaOrg(os))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Resolve both values from one inventory so they cannot describe different node states.
	q := s.quotaChecker()
	c := snapshot.Summary
	// The inherited budget is the planning capacity (as enforced); allocatable is what can
	// take new work right now.
	defaults := core.Org{MaxMemoryMB: c.Planning.MemoryMB, MaxCPUMilli: c.Planning.CPUMilli}
	if !s.isPlatformAdmin(r.Context(), s.user(r).ID) {
		c.MemoryUsedMB, c.MemoryFreeMB = nil, nil
	}
	writeJSON(w, http.StatusOK, quotaView{
		CPUAccounting: q.CPUAccounting(o),
		Limits:        limitsView(q.LimitsFor(o, defaults)), Defaults: limitsView(q.LimitsFor(&core.Org{}, defaults)), Usage: u, MemoryUse: use,
		Capacity: orgCapacity{At: snapshot.At, Hardware: c.Hardware, Reserved: c.Reserved, Allocatable: c.Allocatable,
			EligibleNodes: c.EligibleNodes, UnknownNodes: c.UnknownNodes, Planning: c.Planning, PlanningNodes: c.PlanningNodes,
			ReservePercent: c.ReservePercent, MemoryUsedMB: c.MemoryUsedMB, MemoryFreeMB: c.MemoryFreeMB},
	})
}

func (s *server) nodeResources(w http.ResponseWriter, r *http.Request) {
	snapshot, err := s.d.Capacity.Snapshot(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if snapshot.Nodes == nil {
		snapshot.Nodes = []capacity.Node{}
	}
	writeJSON(w, http.StatusOK, struct {
		At      time.Time        `json:"at"`
		Summary capacity.Summary `json:"summary"`
		Items   []capacity.Node  `json:"items"`
		Next    string           `json:"next"`
	}{At: snapshot.At, Summary: snapshot.Summary, Items: snapshot.Nodes})
}
