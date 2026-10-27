// Package scheduler decides which nodes run builds, instances and ingress. It is pure policy:
// node state comes from the store (status, capacity) and from the agent registry (connection,
// memory used in the latest heartbeat).
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/evumi/berth/internal/core"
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
}

// Candidate is a node eligible for placement with its estimated free memory.
type Candidate struct {
	Node   core.Node
	FreeMB int
}

// Scheduler is safe for concurrent use.
type Scheduler struct {
	nodes NodeLister
	usage Usage
	// exclude hides nodes being removed.
	exclude          func(nodeID string) bool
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
	if n.Status != core.NodeOnline {
		return false
	}
	if s.exclude != nil && s.exclude(n.ID) {
		return false
	}
	if s.usage != nil && !s.usage.Connected(n.ID) {
		return false
	}
	return true
}

// Schedulable is the worker eligibility policy shared with capacity reporting. Hardware
// observations do not affect eligibility: a newly connected worker can report them later.
func (s *Scheduler) Schedulable(n core.Node) bool {
	return n.Worker && s.online(n)
}

func (s *Scheduler) free(n core.Node) int {
	if s.usage == nil {
		return n.MemoryMB
	}
	used, ok := s.usage.MemoryUsedMB(n.ID)
	if !ok {
		return n.MemoryMB
	}
	f := n.MemoryMB - used
	if f < 0 {
		f = 0
	}
	return f
}

// Workers returns online worker nodes, most free memory first.
func (s *Scheduler) Workers(ctx context.Context) ([]Candidate, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var out []Candidate
	for _, n := range nodes {
		if s.Schedulable(n) {
			out = append(out, Candidate{Node: n, FreeMB: s.free(n)})
		}
	}
	sortCandidates(out)
	return out, nil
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

// BuildNode picks the online worker with the most free memory.
func (s *Scheduler) BuildNode(ctx context.Context) (core.Node, error) {
	ws, err := s.Workers(ctx)
	if err != nil {
		return core.Node{}, err
	}
	if len(ws) == 0 {
		return core.Node{}, ErrNoNode
	}
	return ws[0].Node, nil
}

// Place picks a node for each of replicas instances needing memMB each. When only is non-empty,
// placement is restricted to those node ids (images that exist on one node only).
func (s *Scheduler) Place(ctx context.Context, replicas, memMB int, only []string) ([]core.Node, error) {
	ws, err := s.Workers(ctx)
	if err != nil {
		return nil, err
	}
	if len(only) > 0 {
		allowed := map[string]bool{}
		for _, id := range only {
			allowed[id] = true
		}
		kept := ws[:0]
		for _, c := range ws {
			if allowed[c.Node.ID] {
				kept = append(kept, c)
			}
		}
		ws = kept
	}
	ids, err := Spread(ws, replicas, memMB)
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

// Spread assigns replicas to candidates. Each replica goes to the node with the fewest replicas
// of this placement among the nodes where it fits (free memory >= memMB), ties broken by most
// free memory then id. So two replicas share a node only when no other node fits. When no node
// fits at all the replica still goes to the least loaded node: Docker enforces the limit and an
// estimate from a 10 s old heartbeat must not block a deploy.
func Spread(cands []Candidate, replicas, memMB int) ([]string, error) {
	if len(cands) == 0 {
		return nil, ErrNoNode
	}
	free := make([]int, len(cands))
	count := make([]int, len(cands))
	for i, c := range cands {
		free[i] = c.FreeMB
	}
	better := func(a, b int) bool {
		if count[a] != count[b] {
			return count[a] < count[b]
		}
		if free[a] != free[b] {
			return free[a] > free[b]
		}
		return cands[a].Node.ID < cands[b].Node.ID
	}
	out := make([]string, 0, replicas)
	for r := 0; r < replicas; r++ {
		best := -1
		for i := range cands {
			if free[i] < memMB {
				continue
			}
			if best < 0 || better(i, best) {
				best = i
			}
		}
		if best < 0 {
			for i := range cands {
				if best < 0 || better(i, best) {
					best = i
				}
			}
		}
		count[best]++
		free[best] -= memMB
		out = append(out, cands[best].Node.ID)
	}
	return out, nil
}

func sortCandidates(c []Candidate) {
	sort.Slice(c, func(i, j int) bool {
		if c[i].FreeMB != c[j].FreeMB {
			return c[i].FreeMB > c[j].FreeMB
		}
		return c[i].Node.ID < c[j].Node.ID
	})
}
