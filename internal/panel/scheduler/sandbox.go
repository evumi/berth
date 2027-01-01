package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// Sandbox placement errors. Each also wraps ErrNoNode.
var (
	// ErrNoSandboxNode means no schedulable worker advertises Hello.sandboxes.
	ErrNoSandboxNode = errors.New("no sandbox-capable worker node is online; upgrade a worker agent to support sandboxes")
	// ErrNoRunscNode means no eligible sandbox worker has gVisor (runsc) enabled.
	ErrNoRunscNode = errors.New("no gVisor (runsc) worker node is online; install runsc or explicitly allow standard runtime")
	// ErrNoSandboxEgressNode means no eligible sandbox worker enforces BERTH-SBX egress firewall isolation.
	ErrNoSandboxEgressNode = errors.New("no worker node with sandbox egress firewall isolation is online")
	// ErrInsufficientSandboxMemory means eligible sandbox workers exist but none has enough free memory.
	ErrInsufficientSandboxMemory = errors.New("no eligible sandbox worker has enough free memory")
	// ErrNoSandboxArchNode means no eligible sandbox worker has a CPU architecture the image runs on.
	ErrNoSandboxArchNode = errors.New("no worker node with a CPU architecture this sandbox image supports is online")
	// ErrNoSandboxStartupNode means no eligible sandbox worker supervises startup processes.
	ErrNoSandboxStartupNode = errors.New("no worker node that supports sandbox startup processes is online; upgrade a worker agent")
)

// SandboxCaps reports live sandbox capabilities advertised by connected node agents.
// *agentsrv.Registry satisfies this interface directly.
type SandboxCaps interface {
	Sandboxes(nodeID string) bool
	SandboxEgressIsolation(nodeID string) bool
}

// SandboxPlacementRequest specifies the constraints for choosing a worker node for one sandbox.
type SandboxPlacementRequest struct {
	OrgID                  string
	NodeID                 string
	Region                 string
	MemoryMB               int
	RequireRunsc           bool
	RequireEgressIsolation bool
	// Persistent: the sandbox keeps its files until someone deletes it, so an Ephemeral node,
	// which goes away with them, is not an option.
	Persistent bool
	// Architectures lists the GOARCH names the image runs on; empty means any. A node that has not
	// reported its architecture does not match.
	Architectures []string
	// RequireStartup: the sandbox has a startup process, which older agents do not know.
	RequireStartup bool
}

// SetSandboxCaps installs the live sandbox capability lookup. Call before scheduling sandboxes.
func (s *Scheduler) SetSandboxCaps(c SandboxCaps) { s.sandboxCaps = c }

func (s *Scheduler) getSandboxCaps() SandboxCaps {
	if s.sandboxCaps != nil {
		return s.sandboxCaps
	}
	if c, ok := s.usage.(SandboxCaps); ok {
		return c
	}
	return nil
}

func (s *Scheduler) sandboxSupported(nodeID string) bool {
	c := s.getSandboxCaps()
	return c != nil && c.Sandboxes(nodeID)
}

func (s *Scheduler) sandboxEgressSupported(nodeID string) bool {
	c := s.getSandboxCaps()
	return c != nil && c.Sandboxes(nodeID) && c.SandboxEgressIsolation(nodeID)
}

func (s *Scheduler) sandboxStartupSupported(nodeID string) bool {
	c, ok := s.getSandboxCaps().(interface{ SandboxStartup(nodeID string) bool })
	return ok && c.SandboxStartup(nodeID)
}

func (req SandboxPlacementRequest) archAllowed(n core.Node) bool {
	return len(req.Architectures) == 0 || slices.Contains(req.Architectures, n.Arch)
}

// PickSandboxNode selects a schedulable worker node that satisfies all sandbox security,
// region, memory, and capability requirements. Fails closed when gVisor, sandbox support,
// egress isolation, region, or memory capacity is unavailable.
func (s *Scheduler) PickSandboxNode(ctx context.Context, req SandboxPlacementRequest) (core.Node, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return core.Node{}, fmt.Errorf("list nodes: %w", err)
	}

	regions := regionsOf(ctx)
	if r := strings.TrimSpace(req.Region); r != "" {
		if len(regions) == 0 || core.InRegions(r, regions) {
			regions = []string{r}
		} else {
			return core.Node{}, fmt.Errorf("%w (%s): %w", ErrRegionUnavailable, r, ErrNoNode)
		}
	}

	if req.NodeID != "" {
		return s.pickPinnedSandboxNode(nodes, regions, req)
	}

	var schedulable []core.Node
	for _, n := range nodes {
		if !s.Schedulable(n) || !core.InRegions(n.Region, regions) || req.Persistent && n.Ephemeral {
			continue
		}
		schedulable = append(schedulable, n)
	}
	if len(schedulable) == 0 {
		if len(regions) > 0 {
			return core.Node{}, s.regionErr(nodes, nil, regions)
		}
		return core.Node{}, s.noNode(nodes, func(n core.Node) bool {
			return n.Status == core.NodeOnline && n.Worker && !n.Cordoned && n.OfflineState == core.NodeInService && core.InRegions(n.Region, regions)
		})
	}

	var withSandboxes []core.Node
	for _, n := range schedulable {
		if s.sandboxSupported(n.ID) {
			withSandboxes = append(withSandboxes, n)
		}
	}
	if len(withSandboxes) == 0 {
		return core.Node{}, fmt.Errorf("%w: %w", ErrNoSandboxNode, ErrNoNode)
	}

	if len(req.Architectures) > 0 {
		withSandboxes = slices.DeleteFunc(withSandboxes, func(n core.Node) bool { return !req.archAllowed(n) })
		if len(withSandboxes) == 0 {
			return core.Node{}, fmt.Errorf("%w: %w", ErrNoSandboxArchNode, ErrNoNode)
		}
	}
	if req.RequireStartup {
		withSandboxes = slices.DeleteFunc(withSandboxes, func(n core.Node) bool { return !s.sandboxStartupSupported(n.ID) })
		if len(withSandboxes) == 0 {
			return core.Node{}, fmt.Errorf("%w: %w", ErrNoSandboxStartupNode, ErrNoNode)
		}
	}

	withRuntime := withSandboxes
	if req.RequireRunsc {
		withRuntime = nil
		for _, n := range withSandboxes {
			if n.Runsc {
				withRuntime = append(withRuntime, n)
			}
		}
		if len(withRuntime) == 0 {
			return core.Node{}, fmt.Errorf("%w: %w", ErrNoRunscNode, ErrNoNode)
		}
	}

	eligible := withRuntime
	if req.RequireEgressIsolation {
		eligible = nil
		for _, n := range withRuntime {
			if s.sandboxEgressSupported(n.ID) {
				eligible = append(eligible, n)
			}
		}
		if len(eligible) == 0 {
			return core.Node{}, fmt.Errorf("%w: %w", ErrNoSandboxEgressNode, ErrNoNode)
		}
	}

	cands := make([]Candidate, 0, len(eligible))
	for _, n := range eligible {
		freeMB := s.free(n)
		if req.MemoryMB > 0 && n.MemoryMB > 0 && freeMB < req.MemoryMB {
			continue
		}
		cands = append(cands, Candidate{Node: n, FreeMB: freeMB})
	}
	if len(cands) == 0 {
		return core.Node{}, fmt.Errorf("%w (%d MB requested): %w", ErrInsufficientSandboxMemory, req.MemoryMB, ErrNoNode)
	}
	sortCandidates(cands)
	return cands[0].Node, nil
}

func (s *Scheduler) pickPinnedSandboxNode(nodes []core.Node, regions []string, req SandboxPlacementRequest) (core.Node, error) {
	var found *core.Node
	for i := range nodes {
		if nodes[i].ID == req.NodeID {
			found = &nodes[i]
			break
		}
	}
	if found == nil {
		return core.Node{}, fmt.Errorf("node %s: %w", req.NodeID, core.ErrNotFound)
	}
	n := *found
	if !s.Schedulable(n) {
		if err := s.noNode([]core.Node{n}, func(x core.Node) bool {
			return x.Status == core.NodeOnline && x.Worker && !x.Cordoned && x.OfflineState == core.NodeInService
		}); errors.Is(err, ErrNotIsolated) {
			return core.Node{}, err
		}
		return core.Node{}, fmt.Errorf("node %s is not schedulable: %w", nodeLabel(n), ErrNoNode)
	}
	if req.Persistent && n.Ephemeral {
		return core.Node{}, fmt.Errorf("node %s is a temporary cloud machine and cannot keep a persistent sandbox: %w", nodeLabel(n), ErrNoNode)
	}
	if len(regions) > 0 && !core.InRegions(n.Region, regions) {
		return core.Node{}, fmt.Errorf("%w: node %s is outside the deployment regions %s: %w", ErrOutsideRegions, describeRegion(n), regionList(regions), ErrNoNode)
	}
	if !s.sandboxSupported(n.ID) {
		return core.Node{}, fmt.Errorf("node %s does not support sandboxes: %w: %w", nodeLabel(n), ErrNoSandboxNode, ErrNoNode)
	}
	if !req.archAllowed(n) {
		return core.Node{}, fmt.Errorf("node %s has an unsupported CPU architecture: %w: %w", nodeLabel(n), ErrNoSandboxArchNode, ErrNoNode)
	}
	if req.RequireStartup && !s.sandboxStartupSupported(n.ID) {
		return core.Node{}, fmt.Errorf("node %s does not support sandbox startup processes: %w: %w", nodeLabel(n), ErrNoSandboxStartupNode, ErrNoNode)
	}
	if req.RequireRunsc && !n.Runsc {
		return core.Node{}, fmt.Errorf("node %s does not have gVisor (runsc): %w: %w", nodeLabel(n), ErrNoRunscNode, ErrNoNode)
	}
	if req.RequireEgressIsolation && !s.sandboxEgressSupported(n.ID) {
		return core.Node{}, fmt.Errorf("node %s does not enforce sandbox egress isolation: %w: %w", nodeLabel(n), ErrNoSandboxEgressNode, ErrNoNode)
	}
	if req.MemoryMB > 0 && n.MemoryMB > 0 && s.free(n) < req.MemoryMB {
		return core.Node{}, fmt.Errorf("node %s does not have enough free memory: %w: %w", nodeLabel(n), ErrInsufficientSandboxMemory, ErrNoNode)
	}
	return n, nil
}
