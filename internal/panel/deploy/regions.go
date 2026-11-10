package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// Deployment regions (ARCHITECTURE §10 "Deployment regions"): the scheduler enforces the list
// it reads from the context; this file only adds the deploy-level context to its errors (which
// pin is outside, and what fixes it) so call sites stay one-liners.

// errNoRegionDestination: a take-offline found no eligible destination in the service's regions.
var errNoRegionDestination = errors.New("no eligible destination worker in the deployment regions")

func regionNames(regions []string) string { return strings.Join(regions, ", ") }

// nodeRegionLabel is "name (region r)" or "name (no region)".
func nodeRegionLabel(n core.Node) string {
	if n.Region == "" {
		return nodeName(n) + " (no region)"
	}
	return nodeName(n) + " (region " + n.Region + ")"
}

// outsideNode loads a pinned node and reports whether it is outside the regions of ctx. A node
// that cannot be loaded is left to the existing pin handling (nil, false).
func (r *run) outsideNode(ctx context.Context, id string) (*core.Node, bool) {
	regions := scheduler.ConstraintFrom(ctx).Regions
	if len(regions) == 0 || id == "" {
		return nil, false
	}
	n, err := r.o.store.System().Node(ctx, id)
	if err != nil {
		return nil, false
	}
	return n, !core.InRegions(n.Region, regions)
}

// volumeRegionErr: the volume node is outside the regions. The pin is never released for a
// region and the service never starts elsewhere on empty volumes.
func volumeRegionErr(ctx context.Context, n *core.Node) error {
	regions := scheduler.ConstraintFrom(ctx).Regions
	return fmt.Errorf("data migration required: the service's volumes are on node %s, outside the deployment regions %s; volumes are node-local, so the service only runs there and never starts elsewhere on empty volumes. Move the data into a selected region (a platform admin migrates the service to a node there, or takes the node offline to move all its services) or add region %q back to the deployment regions: %w",
		nodeRegionLabel(*n), regionNames(regions), n.Region, scheduler.ErrOutsideRegions)
}

// externalRegionErr: the external access port is reserved on a node outside the regions.
func externalRegionErr(ctx context.Context, n *core.Node) error {
	regions := scheduler.ConstraintFrom(ctx).Regions
	return fmt.Errorf("external access keeps this database on node %s (its port and data are there), outside the deployment regions %s; disable external access or move the node's services (take it offline), or add region %q back to the deployment regions: %w",
		nodeRegionLabel(*n), regionNames(regions), n.Region, scheduler.ErrOutsideRegions)
}

// imageRegionCheck fails when every node holding a node-local image is outside the regions.
func (r *run) imageRegionCheck(ctx context.Context) error {
	regions := scheduler.ConstraintFrom(ctx).Regions
	if len(regions) == 0 || len(r.only) == 0 {
		return nil
	}
	var where []string
	for _, id := range r.only {
		n, err := r.o.store.System().Node(ctx, id)
		if err != nil {
			where = append(where, id)
			continue
		}
		if core.InRegions(n.Region, regions) {
			return nil
		}
		where = append(where, nodeRegionLabel(*n))
	}
	slices.Sort(where)
	return fmt.Errorf("the image exists only on node(s) %s, outside the deployment regions %s; deploy again from source so it is rebuilt on a worker in a selected region, or configure a registry so any node can pull it: %w",
		strings.Join(where, ", "), regionNames(regions), scheduler.ErrOutsideRegions)
}

// placeRegionChecks rejects pins outside the regions before anything is placed: an external
// access node, else the volume node, else node-local images.
func (r *run) placeRegionChecks(ctx context.Context, extPin, volPin string) error {
	if n, out := r.outsideNode(ctx, extPin); out {
		return externalRegionErr(ctx, n)
	}
	if n, out := r.outsideNode(ctx, volPin); out {
		return volumeRegionErr(ctx, n)
	}
	if extPin == "" && volPin == "" {
		return r.imageRegionCheck(ctx)
	}
	return nil
}

// archRegionErr is the "no worker runs this architecture" message, naming the regions.
func archRegionErr(ctx context.Context, arch string) error {
	if regions := scheduler.ConstraintFrom(ctx).Regions; len(regions) > 0 {
		return fmt.Errorf("no online worker in the deployment regions %s runs %s images; deploy again from source to build for them, or add such a worker: %w", regionNames(regions), arch, scheduler.ErrRegionUnavailable)
	}
	return fmt.Errorf("no online worker runs %s images", arch)
}

// withPlaced makes earlier placements of this run count for region spreading (rolling
// batches). Auto ignores it, so the context is left untouched there.
func (r *run) withPlaced(ctx context.Context) context.Context {
	if len(scheduler.ConstraintFrom(ctx).Regions) == 0 || len(r.placed) == 0 {
		return ctx
	}
	return scheduler.WithExisting(ctx, r.placed)
}

// migrateRegionCheck: migrate-backend recreates instances on their own nodes, so one on a node
// outside the regions needs a normal deployment instead.
func (r *run) migrateRegionCheck(ctx context.Context, targets []*core.Instance, nodes map[string]*core.Node) error {
	regions := scheduler.ConstraintFrom(ctx).Regions
	if len(regions) == 0 {
		return nil
	}
	for _, i := range targets {
		n := nodes[i.NodeID]
		if n == nil || core.InRegions(n.Region, regions) {
			continue
		}
		return fmt.Errorf("instance %s runs on node %s, outside the deployment regions %s; migrate-backend recreates instances on their own nodes, so deploy the service normally instead: the new deployment places it in the selected regions: %w",
			i.ID, nodeRegionLabel(*n), regionNames(regions), scheduler.ErrOutsideRegions)
	}
	return nil
}

// regionDestinations keeps the take-offline destinations inside the service's regions.
func regionDestinations(nodes []core.Node, ids []string, regions []string) []string {
	if len(regions) == 0 {
		return ids
	}
	in := map[string]bool{}
	for _, n := range nodes {
		in[n.ID] = core.InRegions(n.Region, regions)
	}
	out := ids[:0:0]
	for _, id := range ids {
		if in[id] {
			out = append(out, id)
		}
	}
	return out
}

// offlineTargetReason is the take-offline item reason for a failed destination choice.
func offlineTargetReason(svc *core.Service, err error) string {
	if len(svc.DeploymentRegions) > 0 && (errors.Is(err, errNoRegionDestination) || errors.Is(err, scheduler.ErrRegionUnavailable) || errors.Is(err, scheduler.ErrRegionCapacity) || errors.Is(err, scheduler.ErrOutsideRegions)) {
		return fmt.Sprintf("no eligible destination worker in the deployment regions %s can take the service; it stays on this node with its data", regionNames(svc.DeploymentRegions))
	}
	if errors.Is(err, errNoArchDestination) {
		return err.Error() + "; it stays on this node with its data"
	}
	return "no eligible destination worker can take the service"
}
