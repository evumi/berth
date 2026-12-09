package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// Region constraint errors. Each also wraps ErrNoNode.
var (
	// ErrRegionUnavailable: no online, schedulable worker in any selected region.
	ErrRegionUnavailable = errors.New("no schedulable worker in the deployment regions")
	// ErrRegionCapacity: in-region workers exist, but none has room for the CPU reservation.
	ErrRegionCapacity = errors.New("no capacity in the deployment regions")
	// ErrOutsideRegions: every node the work is pinned to is outside the deployment regions.
	ErrOutsideRegions = errors.New("pinned node outside the deployment regions")
)

// Constraint is the placement constraint of one operation, carried in its context so every
// placement of a deployment inherits it (ARCHITECTURE §10 "Deployment regions").
type Constraint struct {
	// Regions is the service's ordered deployment region list; empty is Auto (no constraint,
	// placement unchanged).
	Regions []string
	// Existing are nodes (one entry per copy) already holding copies of the same placement,
	// e.g. earlier rolling batches or database members that stay. They only steer spreading
	// across regions and nodes, and only when Regions is set.
	Existing []string
	// Prefer are nodes that already hold the work's image (they run or last ran the service).
	// Among candidates that spreading treats as equal, a preferred node wins over the one with
	// more free memory; it never overrides spreading, regions or a pin.
	Prefer []string
	// NoEphemeral excludes cloud-provisioned ephemeral nodes from placement (stateful services,
	// databases, and services with persistent volumes or external port pins).
	NoEphemeral bool
}

type constraintKey struct{}

// WithNoEphemeral excludes ephemeral cloud nodes from placements under ctx.
func WithNoEphemeral(ctx context.Context) context.Context {
	c := ConstraintFrom(ctx)
	c.NoEphemeral = true
	return context.WithValue(ctx, constraintKey{}, c)
}

// WithRegions sets the deployment regions for every placement under ctx. It keeps Existing.
func WithRegions(ctx context.Context, regions []string) context.Context {
	c := ConstraintFrom(ctx)
	c.Regions = slices.Clone(regions)
	return context.WithValue(ctx, constraintKey{}, c)
}

// WithPrefer sets the nodes placement favours on ties, keeping the rest of the constraint.
func WithPrefer(ctx context.Context, nodeIDs []string) context.Context {
	c := ConstraintFrom(ctx)
	c.Prefer = slices.Clone(nodeIDs)
	return context.WithValue(ctx, constraintKey{}, c)
}

// WithExisting replaces the copies already placed, keeping the regions.
func WithExisting(ctx context.Context, nodeIDs []string) context.Context {
	c := ConstraintFrom(ctx)
	c.Existing = slices.Clone(nodeIDs)
	return context.WithValue(ctx, constraintKey{}, c)
}

// ConstraintFrom returns the constraint set on ctx (zero: Auto).
func ConstraintFrom(ctx context.Context) Constraint {
	c, _ := ctx.Value(constraintKey{}).(Constraint)
	return c
}

func regionsOf(ctx context.Context) []string { return ConstraintFrom(ctx).Regions }

// RegionStatus is the tenant-safe availability of one node region.
type RegionStatus struct {
	Region string `json:"region"`
	// Workers counts schedulable workers (online, connected, in service, uncordoned, isolated).
	Workers   int  `json:"workers"`
	Available bool `json:"available"`
	// Engines are the distinct container engines of the region's nodes ("docker", "podman"),
	// sorted, so a picker can tell Docker and Podman regions apart.
	Engines []string `json:"engines,omitempty"`
}

// Regions lists every non-empty node region with its schedulable worker count, sorted.
func (s *Scheduler) Regions(ctx context.Context) ([]RegionStatus, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	by := map[string]*RegionStatus{}
	for _, n := range nodes {
		if n.Region == "" {
			continue
		}
		st := by[n.Region]
		if st == nil {
			st = &RegionStatus{Region: n.Region}
			by[n.Region] = st
		}
		if s.Schedulable(n) {
			st.Workers++
			st.Available = true
		}
		if e := n.ContainerEngine; e != "" && !slices.Contains(st.Engines, e) {
			st.Engines = append(st.Engines, e)
			slices.Sort(st.Engines)
		}
	}
	out := make([]RegionStatus, 0, len(by))
	for _, st := range by {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Region < out[j].Region })
	return out, nil
}

func regionList(regions []string) string { return strings.Join(regions, ", ") }

func describeRegion(n core.Node) string {
	if n.Region == "" {
		return nodeLabel(n) + " (no region)"
	}
	return nodeLabel(n) + " (region " + n.Region + ")"
}

func nodeLabel(n core.Node) string {
	if n.Name != "" {
		return n.Name
	}
	return n.ID
}

// regionErr explains why a region-constrained candidate list is empty. Isolation problems of
// in-region nodes win, since fixing them is what makes the placement possible.
func (s *Scheduler) regionErr(nodes []core.Node, only, regions []string) error {
	var inRegion []core.Node
	var outside []string
	for _, n := range nodes {
		if core.InRegions(n.Region, regions) {
			inRegion = append(inRegion, n)
			continue
		}
		if len(only) > 0 && slices.Contains(only, n.ID) && n.Worker && n.Status == core.NodeOnline {
			outside = append(outside, describeRegion(n))
		}
	}
	if err := s.noNode(inRegion, func(n core.Node) bool {
		return n.Status == core.NodeOnline && n.Worker && (len(only) == 0 || slices.Contains(only, n.ID))
	}); errors.Is(err, ErrNotIsolated) {
		return err
	}
	if len(outside) > 0 {
		sort.Strings(outside)
		return fmt.Errorf("%w: node(s) %s are outside the deployment regions %s: %w", ErrOutsideRegions, strings.Join(outside, ", "), regionList(regions), ErrNoNode)
	}
	return fmt.Errorf("%w (%s): %w", ErrRegionUnavailable, regionList(regions), ErrNoNode)
}

// regionSpread orders candidates for region-aware placement: fewest copies in the node's
// region, then the region listed first, then fewest copies on the node, then a preferred node, then most free
// memory, then id.
type regionSpread struct {
	rank        map[string]int
	regionCount map[string]int
}

func newRegionSpread(regions []string, nodes []core.Node, existing []string) *regionSpread {
	rs := &regionSpread{rank: map[string]int{}, regionCount: map[string]int{}}
	for i, r := range regions {
		rs.rank[r] = i
	}
	region := map[string]string{}
	for _, n := range nodes {
		region[n.ID] = n.Region
	}
	for _, id := range existing {
		if r, ok := region[id]; ok && core.InRegions(r, regions) {
			rs.regionCount[r]++
		}
	}
	return rs
}

func (rs *regionSpread) less(a, b core.Node, countA, countB, freeA, freeB int, preferA, preferB bool, fitA, fitB, lowA, lowB bool) bool {
	if ra, rb := rs.regionCount[a.Region], rs.regionCount[b.Region]; ra != rb {
		return ra < rb
	}
	if ra, rb := rs.rank[a.Region], rs.rank[b.Region]; ra != rb {
		return ra < rb
	}
	if countA != countB {
		return countA < countB
	}
	// Past spreading, the rest only breaks ties: memory fit, then a disk that is not low,
	// then the node that runs the service, then free memory.
	if fitA != fitB {
		return fitA
	}
	if lowA != lowB {
		return lowB
	}
	if preferA != preferB {
		return preferA
	}
	if freeA != freeB {
		return freeA > freeB
	}
	return a.ID < b.ID
}

func (rs *regionSpread) add(n core.Node, copies int) { rs.regionCount[n.Region] += copies }

func existingCounts(existing []string) map[string]int {
	out := map[string]int{}
	for _, id := range existing {
		out[id]++
	}
	return out
}
