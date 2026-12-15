package deploy

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
)

// DrainItem is one service in one environment that ran on a drained node.
type DrainItem struct {
	OrgID         string `json:"org_id"`
	ServiceID     string `json:"service_id"`
	ServiceName   string `json:"service_name"`
	EnvironmentID string `json:"environment_id"`
	// Reason says why a blocked service stays on the node (empty for moved ones).
	Reason string `json:"reason,omitempty"`
}

// DrainReport is what DrainNode did.
type DrainReport struct {
	Moved   []DrainItem `json:"moved"`
	Blocked []DrainItem `json:"blocked"`
}

// Drain reasons.
const (
	DrainVolumes            = "volumes"              // node-local data: moving it would start on empty volumes
	DrainExternal           = "external_access"      // the database's external port is reserved on this node
	DrainPublicPortConflict = "public_port_conflict" // direct public port conflicts on all eligible target workers
)

// DrainNode queues a move of every stateless service with an instance on the node. Call it
// after the node is cordoned, so the moves land elsewhere. Services whose data is on the node
// (volumes) or whose external port is reserved there stay and are reported: their redeploys
// keep landing on the cordoned node until their data is moved.
func (o *Orchestrator) DrainNode(ctx context.Context, nodeID string) (DrainReport, error) {
	rep := DrainReport{Moved: []DrainItem{}, Blocked: []DrainItem{}}
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return rep, fmt.Errorf("load instances: %w", err)
	}
	type key struct{ org, svc, env string }
	seen := map[key]bool{}
	var move []core.Instance
	for _, i := range live {
		k := key{i.OrgID, i.ServiceID, i.EnvironmentID}
		if i.NodeID != nodeID || seen[k] {
			continue // queueMoves needs one instance per service and environment
		}
		seen[k] = true
		os := o.store.Org(i.OrgID)
		svc, err := os.Service(ctx, i.ServiceID)
		if err != nil || svc.Deleting || svc.Paused {
			continue
		}
		env, err := os.Environment(ctx, i.EnvironmentID)
		if err != nil || env.Status == core.EnvDeleted || env.Status == core.EnvSleeping || (svc.Sleeping && env.Kind == core.EnvProduction) {
			continue // nothing runs to move (queueMoves skips it too)
		}
		item := DrainItem{OrgID: i.OrgID, ServiceID: svc.ID, ServiceName: svc.Name, EnvironmentID: i.EnvironmentID}
		switch {
		case len(svc.Volumes) > 0:
			item.Reason = DrainVolumes
		case svc.Source.Type == core.SourceDatabase:
			a, err := os.ExternalAccess(ctx, svc.ID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return rep, fmt.Errorf("load external access of %s: %w", svc.ID, err)
			}
			if err == nil && a.Enabled && a.NodeID == nodeID && env.Kind == core.EnvProduction {
				item.Reason = DrainExternal
			}
		case env.Kind == core.EnvProduction:
			ports, err := os.ServicePublicPorts(ctx, svc.ID)
			if err != nil {
				return rep, fmt.Errorf("load public ports of %s: %w", svc.ID, err)
			}
			if dbexternal.HasDirectPorts(ports) && dbexternal.DirectNode(ports) == nodeID {
				target, err := o.findPublicPortTarget(ctx, nodeID, svc, i.EnvironmentID, ports)
				if err != nil {
					return rep, fmt.Errorf("find target for public ports of %s: %w", svc.ID, err)
				}
				if target == "" {
					item.Reason = DrainPublicPortConflict
				} else if err := o.migrateDirectPublicPorts(ctx, i.OrgID, svc.ID, target, ports); err != nil {
					item.Reason = DrainPublicPortConflict
				}
			}
		}
		if item.Reason != "" {
			rep.Blocked = append(rep.Blocked, item)
			continue
		}
		rep.Moved = append(rep.Moved, item)
		move = append(move, i)
	}
	o.queueMoves(ctx, move, nodeID, "which is being drained")
	sortItems(rep.Moved)
	sortItems(rep.Blocked)
	return rep, nil
}

func sortItems(items []DrainItem) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.ServiceName != b.ServiceName {
			return a.ServiceName < b.ServiceName
		}
		return a.ServiceID+a.EnvironmentID < b.ServiceID+b.EnvironmentID
	})
}
