// Package scheduler decides which nodes run builds, instances and ingress. It is pure policy:
// node state comes from the store (status, capacity) and from the agent registry (connection,
// memory used in the latest heartbeat).
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/diskguard"
	"github.com/evumi/berth/internal/panel/store"
)

// ErrNoNode means no online node can take the work.
var ErrNoNode = errors.New("no suitable node is online")

// NodeLister is the slice of the store the scheduler reads.
type NodeLister interface {
	ListNodes(ctx context.Context) ([]core.Node, error)
}

// Usage reports live node state from the agent connections.
type Usage interface {
	// Connected reports whether the node's agent stream is up.
	Connected(nodeID string) bool
	// MemoryUsedMB is the node memory in use from the latest heartbeat.
	MemoryUsedMB(nodeID string) (int, bool)
	// Isolation reports whether the node enforces container network isolation (its containers
	// cannot reach the mesh, host addresses or other environments), and why not.
	Isolation(nodeID string) (bool, string)
}

// ErrNotIsolated means every node that could take the work runs containers without network
// isolation, so none gets user code.
var ErrNotIsolated = errors.New("no node that enforces container network isolation is online")

// NotIsolatedError is the ErrNotIsolated (and ErrNoNode) the scheduler returns; Nodes says which
// connected nodes were refused and why, as sorted "name: reason" entries.
type NotIsolatedError struct{ Nodes []string }

func (e *NotIsolatedError) Error() string {
	return fmt.Sprintf("%v (%s): %v", ErrNotIsolated, strings.Join(e.Nodes, "; "), ErrNoNode)
}

func (e *NotIsolatedError) Unwrap() []error { return []error{ErrNotIsolated, ErrNoNode} }

// Candidate is a node eligible for placement with its estimated free memory.
type Candidate struct {
	Node   core.Node
	FreeMB int
	// Prefer: the placement's Constraint.Prefer names this node (it runs or last ran the
	// service, so its image is already there). It breaks ties, never spreading.
	Prefer bool
	// LowDisk: the node's disk is below diskguard's threshold (a tie-break, never a filter).
	LowDisk bool
}

// Scheduler is safe for concurrent use.
type Scheduler struct {
	nodes NodeLister
	usage Usage
	// exclude hides nodes being removed.
	exclude          func(nodeID string) bool
	sandboxCaps      SandboxCaps
	reservationMu    sync.Mutex
	reservationStore store.Store
	holds            map[*cpuHold]bool
}

// New returns a scheduler. usage may be nil (all store-online nodes count as connected and
// free memory is the full capacity).
func New(nodes NodeLister, usage Usage) *Scheduler {
	return &Scheduler{nodes: nodes, usage: usage}
}

// SetExclude installs a filter for nodes that must not receive new work (e.g. being removed).
func (s *Scheduler) SetExclude(f func(nodeID string) bool) { s.exclude = f }

func (s *Scheduler) online(n core.Node) bool {
	if n.Status != core.NodeOnline || n.OfflineState == core.NodeOfflineMoving || n.OfflineState == core.NodeOfflineDone {
		return false
	}
	if s.exclude != nil && s.exclude(n.ID) {
		return false
	}
	if s.usage != nil && !s.usage.Connected(n.ID) {
		return false
	}
	return s.isolated(n.ID)
}

// isolated fails closed: user code (instances, jobs, builds) never lands on a node whose
// containers could reach the mesh and so every other node's published containers.
func (s *Scheduler) isolated(nodeID string) bool {
	if s.usage == nil {
		return true
	}
	ok, _ := s.usage.Isolation(nodeID)
	return ok
}

// noNode explains an empty choice: a NotIsolatedError, naming the nodes and why, when nodes would
// have qualified but for isolation.
func (s *Scheduler) noNode(nodes []core.Node, would func(core.Node) bool) error {
	if s.usage == nil {
		return ErrNoNode
	}
	var why []string
	for _, n := range nodes {
		if ok, reason := s.usage.Isolation(n.ID); !ok && s.usage.Connected(n.ID) && would(n) {
			if reason == "" {
				reason = "isolation rules are not in force"
			}
			why = append(why, n.Name+": "+reason)
		}
	}
	if len(why) == 0 {
		return ErrNoNode
	}
	sort.Strings(why)
	return &NotIsolatedError{Nodes: why}
}

// Schedulable is the worker eligibility policy shared with capacity reporting. Hardware
// observations do not affect eligibility: a newly connected worker can report them later.
// DedicatedCI nodes never accept production workloads.
func (s *Scheduler) Schedulable(n core.Node) bool {
	return n.Worker && !n.DedicatedCI && !n.Cordoned && n.OfflineState == core.NodeInService && s.online(n)
}

// MemoryUsedMB is the node memory in use from its latest heartbeat; ok is false without one.
func (s *Scheduler) MemoryUsedMB(nodeID string) (int, bool) {
	if s.usage == nil {
		return 0, false
	}
	return s.usage.MemoryUsedMB(nodeID)
}

// DiskMB is the node's disk from its last heartbeat when the usage source reports one (ok is
// false for an agent too old to report a disk size).
func (s *Scheduler) DiskMB(nodeID string) (total, free int, ok bool) {
	d, has := s.usage.(interface {
		DiskMB(string) (int, int, bool)
	})
	if !has {
		return 0, 0, false
	}
	total, free, ok = d.DiskMB(nodeID)
	return total, free, ok && total > 0
}

// LowDisk reports whether the node is below the disk threshold, with its figures.
func (s *Scheduler) LowDisk(nodeID string) (total, free int, low bool) {
	total, free, ok := s.DiskMB(nodeID)
	return total, free, ok && diskguard.Low(total, free)
}

func (s *Scheduler) free(n core.Node) int {
	if s.usage == nil {
		return n.MemoryMB
	}
	used, ok := s.usage.MemoryUsedMB(n.ID)
	if !ok {
		return n.MemoryMB
	}
	f := max(n.MemoryMB-used, 0)
	return f
}

// WorkerArchs returns the distinct known architectures of schedulable workers, sorted.
func (s *Scheduler) WorkerArchs(ctx context.Context) ([]string, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	regions := regionsOf(ctx)
	for _, n := range nodes {
		if n.Arch == "" || !s.Schedulable(n) || seen[n.Arch] || !core.InRegions(n.Region, regions) {
			continue
		}
		seen[n.Arch] = true
		out = append(out, n.Arch)
	}
	sort.Strings(out)
	return out, nil
}

// ArchNodes returns the ids of schedulable workers that can run an image built for arch, or nil
// when every one runs it and no restriction is needed. Cordoned workers, and ephemeral ones under
// NoEphemeral, are left out: placement lets a node listed in only take work all the same.
func (s *Scheduler) ArchNodes(ctx context.Context, arch string) ([]string, error) {
	if arch == "" {
		return nil, nil
	}
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	out := []string{}
	uniform := true
	c := ConstraintFrom(ctx)
	for _, n := range nodes {
		if !s.Schedulable(n) || !core.InRegions(n.Region, c.Regions) || c.NoEphemeral && n.Ephemeral {
			continue
		}
		switch {
		case n.Arch == arch:
			out = append(out, n.ID)
		case n.Arch == "":
			// Unknown architecture: an older agent. It may or may not run the image.
			uniform = false
			out = append(out, n.ID)
		default:
			uniform = false
		}
	}
	// No schedulable worker at all is not an arch problem: placement reports it on its own.
	if uniform {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

// Workers returns schedulable worker nodes, most free memory first.
func (s *Scheduler) Workers(ctx context.Context) ([]Candidate, error) {
	return s.candidates(ctx, nil)
}

// candidates returns the nodes placement may use. Cordoned workers, and ephemeral ones under
// NoEphemeral, are only candidates when pinned by id in only: they take no new work, but work
// bound to them (its volume or port is there) still lands. A caller that passes a choice of nodes
// for new work has to leave them out itself. The deployment regions of ctx apply on top of
// everything, pins included.
func (s *Scheduler) candidates(ctx context.Context, only []string) ([]Candidate, error) {
	out, _, err := s.candidatesAll(ctx, only)
	return out, err
}

// candidatesAll is candidates plus the full node list it was taken from.
func (s *Scheduler) candidatesAll(ctx context.Context, only []string) ([]Candidate, []core.Node, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list nodes: %w", err)
	}
	allowed := map[string]bool{}
	for _, id := range only {
		allowed[id] = true
	}
	c := ConstraintFrom(ctx)
	regions := c.Regions
	prefer := c.Prefer
	var out []Candidate
	for _, n := range nodes {
		if len(only) > 0 && !allowed[n.ID] || !core.InRegions(n.Region, regions) {
			continue
		}
		if c.NoEphemeral && n.Ephemeral && !allowed[n.ID] {
			continue
		}
		if s.Schedulable(n) || allowed[n.ID] && n.Worker && !n.DedicatedCI && s.online(n) {
			_, _, low := s.LowDisk(n.ID)
			out = append(out, Candidate{Node: n, FreeMB: s.free(n), Prefer: slices.Contains(prefer, n.ID), LowDisk: low})
		}
	}
	sortCandidates(out)
	return out, nodes, nil
}

// IngressNodes returns every connected ingress node, sorted by id. The exclude filter does not
// apply: a node not mesh-ready (or being removed) gets no new work, but while it is connected
// it may still serve traffic, so it must get every route change; otherwise it keeps routing to
// old instances after they are stopped.
func (s *Scheduler) IngressNodes(ctx context.Context) ([]core.Node, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var out []core.Node
	for _, n := range nodes {
		if n.Ingress && n.Status == core.NodeOnline && (s.usage == nil || s.usage.Connected(n.ID)) {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// BuildOpts narrows the build node choice.
type BuildOpts struct {
	// NeedWorker: the image stays on the build node (no registry), so it must run workloads.
	NeedWorker bool
	// AllowCordoned also counts cordoned nodes: for asking whether any node is up at all, since
	// work pinned to a cordoned node (volumes, a reserved port) still runs there.
	AllowCordoned bool
	// Preview requires an explicit capability from the live agent connection.
	Preview bool
	// InFlight is how many builds the caller already has under way on each node.
	InFlight map[string]int
}

// PreviewBuildIsolation fails closed when the connection provider lacks the capability.
func (s *Scheduler) PreviewBuildIsolation(nodeID string) bool {
	u, ok := s.usage.(interface{ PreviewBuildIsolation(string) bool })
	return ok && u.PreviewBuildIsolation(nodeID)
}

// BuildNode picks a builder first, then avoids low-disk nodes, then prefers a cheaper node, then
// one with fewer builds under way, then the one with the most free memory.
func (s *Scheduler) BuildNode(ctx context.Context, opts BuildOpts) (core.Node, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return core.Node{}, fmt.Errorf("list nodes: %w", err)
	}
	var cands []Candidate
	// Only an image that stays on its build node ties the build to the deployment regions;
	// with a registry it is pulled wherever the instances are placed.
	var regions []string
	if opts.NeedWorker {
		regions = regionsOf(ctx)
	}
	for _, n := range nodes {
		if !s.online(n) || n.OfflineState != core.NodeInService && !opts.AllowCordoned || n.Cordoned && !opts.AllowCordoned || !(n.Worker || n.Builder) {
			continue
		}
		if opts.NeedWorker && !n.Worker || !core.InRegions(n.Region, regions) {
			continue
		}
		if opts.NeedWorker && n.Ephemeral && ConstraintFrom(ctx).NoEphemeral {
			continue // the instances would have to run here
		}
		if opts.Preview && !s.PreviewBuildIsolation(n.ID) {
			continue
		}
		_, _, low := s.LowDisk(n.ID)
		cands = append(cands, Candidate{Node: n, FreeMB: s.free(n), LowDisk: low})
	}
	if len(cands) == 0 {
		if err := s.noNode(nodes, func(n core.Node) bool {
			return n.Status == core.NodeOnline && (n.Worker || n.Builder) && (!opts.NeedWorker || n.Worker)
		}); errors.Is(err, ErrNotIsolated) {
			return core.Node{}, err
		}
		if opts.Preview {
			return core.Node{}, fmt.Errorf("preview builds require cache isolation: upgrade an eligible builder agent and reconnect it: %w", ErrNoNode)
		}
		if len(regions) > 0 {
			return core.Node{}, fmt.Errorf("%w (%s): without a registry the image stays on the node that builds it, so the build needs a worker there: %w", ErrRegionUnavailable, regionList(regions), ErrNoNode)
		}
		return core.Node{}, ErrNoNode
	}
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.Node.Builder != b.Node.Builder {
			return a.Node.Builder
		}
		if a.LowDisk != b.LowDisk {
			return !a.LowDisk
		}
		if a.Node.CostTier != b.Node.CostTier {
			return a.Node.CostTier < b.Node.CostTier
		}
		if x, y := opts.InFlight[a.Node.ID], opts.InFlight[b.Node.ID]; x != y {
			return x < y
		}
		if a.FreeMB != b.FreeMB {
			return a.FreeMB > b.FreeMB
		}
		return a.Node.ID < b.Node.ID
	})
	return cands[0].Node, nil
}

// RunnerOpts filters eligible static/cluster runner nodes for cost-first GitHub Actions execution.
type RunnerOpts struct {
	Arch               string
	RequireDedicatedCI bool // true -> dedicated CI-only host (worker=false, ingress=false)
	RequireRunsc       bool // true -> gVisor sandbox isolation on shared nodes
	MinFreeMB          int
}

// RunnerNodes returns eligible online runner nodes ordered cost-first (CostTier asc, then most free memory).
func (s *Scheduler) RunnerNodes(ctx context.Context, opts RunnerOpts) ([]Candidate, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var out []Candidate
	for _, n := range nodes {
		if !n.Runner || n.Cordoned || n.OfflineState != core.NodeInService || !s.online(n) {
			continue
		}
		if opts.Arch != "" && n.Arch != "" && n.Arch != opts.Arch {
			continue
		}
		if opts.RequireDedicatedCI {
			if !n.DedicatedCI || n.Worker || n.Ingress {
				continue
			}
		} else if opts.RequireRunsc && !n.Runsc {
			continue
		}
		freeMB := s.free(n)
		if opts.MinFreeMB > 0 && freeMB < opts.MinFreeMB {
			continue
		}
		out = append(out, Candidate{Node: n, FreeMB: freeMB})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Node.CostTier != b.Node.CostTier {
			return a.Node.CostTier < b.Node.CostTier
		}
		if a.FreeMB != b.FreeMB {
			return a.FreeMB > b.FreeMB
		}
		return a.Node.ID < b.Node.ID
	})
	return out, nil
}

// Place picks a node for each of replicas instances needing memMB each. When only is non-empty,
// placement is restricted to those node ids (images that exist on one node only).
func (s *Scheduler) Place(ctx context.Context, replicas, memMB int, only []string) ([]core.Node, error) {
	ws, nodes, err := s.candidatesAll(ctx, only)
	if err != nil {
		return nil, err
	}
	c := ConstraintFrom(ctx)
	if len(ws) == 0 {
		if len(c.Regions) > 0 {
			return nil, s.regionErr(nodes, only, c.Regions)
		}
		return nil, s.noNode(nodes, func(n core.Node) bool {
			return n.Status == core.NodeOnline && n.Worker && (len(only) == 0 || slices.Contains(only, n.ID))
		})
	}
	var ids []string
	if len(c.Regions) > 0 {
		ids, err = spreadRegions(ws, replicas, memMB, newRegionSpread(c.Regions, nodes, c.Existing), existingCounts(c.Existing))
	} else {
		ids, err = Spread(ws, replicas, memMB)
	}
	if err != nil {
		return nil, err
	}
	byID := map[string]core.Node{}
	for _, c := range ws {
		byID[c.Node.ID] = c.Node
	}
	out := make([]core.Node, len(ids))
	for i, id := range ids {
		out[i] = byID[id]
	}
	return out, nil
}

// candidateScore holds the shared ordering inputs used by Place and ReservePlace (with or
// without deployment regions): spreading (count) first, then memory fit, a disk that is not
// low, the preferred node, most free memory, and finally node id.
type candidateScore struct {
	nodeID  string
	count   int
	free    int
	fit     bool
	lowDisk bool
	prefer  bool
}

func (a candidateScore) better(b candidateScore) bool {
	if a.count != b.count {
		return a.count < b.count
	}
	if a.fit != b.fit {
		return a.fit
	}
	if a.lowDisk != b.lowDisk {
		return !a.lowDisk
	}
	if a.prefer != b.prefer {
		return a.prefer
	}
	if a.free != b.free {
		return a.free > b.free
	}
	return a.nodeID < b.nodeID
}

// Spread assigns replicas to candidates. Each replica goes to the node with the fewest replicas
// of this placement, ties broken by memory fit (free memory >= memMB), a disk that is not low,
// the preferred node, most free memory, then id. When no node fits in memory the replica still
// goes to the best candidate: Docker enforces the limit and an estimate from a 10 s old
// heartbeat must not block a deploy.
func Spread(cands []Candidate, replicas, memMB int) ([]string, error) {
	if len(cands) == 0 {
		return nil, ErrNoNode
	}
	free := make([]int, len(cands))
	count := make([]int, len(cands))
	for i, c := range cands {
		free[i] = c.FreeMB
	}
	score := func(i int) candidateScore {
		return candidateScore{
			nodeID:  cands[i].Node.ID,
			count:   count[i],
			free:    free[i],
			fit:     free[i] >= memMB,
			lowDisk: cands[i].LowDisk,
			prefer:  cands[i].Prefer,
		}
	}
	out := make([]string, 0, replicas)
	for range replicas {
		best := 0
		bestScore := score(0)
		for i := 1; i < len(cands); i++ {
			if s := score(i); s.better(bestScore) {
				best, bestScore = i, s
			}
		}
		count[best]++
		free[best] -= memMB
		out = append(out, cands[best].Node.ID)
	}
	return out, nil
}

// spreadRegions is Spread for a region-constrained placement: region first, then node
// (regionSpread). Existing copies count from the start.
func spreadRegions(cands []Candidate, replicas, memMB int, rs *regionSpread, existing map[string]int) ([]string, error) {
	if len(cands) == 0 {
		return nil, ErrNoNode
	}
	free := make([]int, len(cands))
	count := make([]int, len(cands))
	for i, c := range cands {
		free[i] = c.FreeMB
		count[i] = existing[c.Node.ID]
	}
	score := func(i int) candidateScore {
		return candidateScore{
			nodeID:  cands[i].Node.ID,
			count:   count[i],
			free:    free[i],
			fit:     free[i] >= memMB,
			lowDisk: cands[i].LowDisk,
			prefer:  cands[i].Prefer,
		}
	}
	out := make([]string, 0, replicas)
	for range replicas {
		best := 0
		bestScore := score(0)
		for i := 1; i < len(cands); i++ {
			if s := score(i); rs.less(cands[i].Node, cands[best].Node, s, bestScore) {
				best, bestScore = i, s
			}
		}
		count[best]++
		free[best] -= memMB
		rs.add(cands[best].Node, 1)
		out = append(out, cands[best].Node.ID)
	}
	return out, nil
}

func sortCandidates(c []Candidate) {
	sort.Slice(c, func(i, j int) bool {
		if c[i].Node.CostTier != c[j].Node.CostTier {
			return c[i].Node.CostTier < c[j].Node.CostTier
		}
		if c[i].FreeMB != c[j].FreeMB {
			return c[i].FreeMB > c[j].FreeMB
		}
		return c[i].Node.ID < c[j].Node.ID
	})
}
