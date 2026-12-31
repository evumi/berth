package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

// Database external access (ARCHITECTURE "Database external access"): a database service's
// production instance may publish its port on the node's host addresses at a fixed port. The
// port is reserved per node, so an enabled database is pinned to the node that holds its
// reservation (which is also where its data volume is).

// loadExternal reads the service's external access when it applies to this run: a database in
// the production environment with access enabled.
func (r *run) loadExternal(ctx context.Context) (*store.ExternalAccess, error) {
	if r.svc.Source.Type != core.SourceDatabase || r.env.Kind != core.EnvProduction {
		return nil, nil
	}
	a, err := r.os.ExternalAccess(ctx, r.svc.ID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not load the database's external access: %w", err)
	}
	if !a.Enabled {
		return nil, nil
	}
	if a.NodeID != "" {
		// A pin to a node that was removed is dropped: the port is reserved where the
		// database lands (its data volume went with the node).
		if _, err := r.o.store.System().Node(ctx, a.NodeID); errors.Is(err, core.ErrNotFound) {
			r.event(ctx, "", fmt.Sprintf("External access was reserved on node %s, which no longer exists; the port is reserved on the node the database is placed on.", a.NodeID))
			a.NodeID = ""
		} else if err != nil {
			return nil, fmt.Errorf("could not load the database's external access node: %w", err)
		}
	}
	return a, nil
}

// pinnedNode is the node an enabled database external access or direct service public port
// holds its port reservation on ("" when not placed).
func (r *run) pinnedNode() string {
	if r.ext != nil {
		return r.ext.NodeID
	}
	return dbexternal.DirectNode(r.pubPorts)
}

// placeOnly narrows the placement to the external access node.
func (r *run) placeOnly() ([]string, error) {
	pin := r.pinnedNode()
	if pin == "" {
		return r.only, nil
	}
	if len(r.only) > 0 && !slices.Contains(r.only, pin) {
		return nil, fmt.Errorf("external access keeps this database on node %s (its port is reserved there), but its image exists only on node(s) %v", pin, r.only)
	}
	return []string{pin}, nil
}

// externalPorts reserves the external port on node (re-reading the row, which the API may have
// changed since the run started) and returns what RunContainer carries.
func (r *run) externalPorts(ctx context.Context, node core.Node) ([]*agentpb.ExternalPort, error) {
	if r.ext == nil {
		return nil, nil
	}
	a, err := r.loadExternal(ctx)
	if err != nil {
		return nil, err
	}
	if a == nil {
		r.ext = nil
		return nil, nil
	}
	// A nonempty list restricts at least one address family, even when another has /0.
	if len(a.AllowCIDRs) > 0 && !node.ExternalAllowlist {
		return nil, errors.New("external allowlist is not enforced on the selected node; port publication refused")
	}
	if !dbexternal.TLSSupported(r.svc) {
		// Saved before access became TLS-only: keep the database running, publish nothing.
		r.event(ctx, "", "External access was not published: "+dbexternal.ErrTLSUnsupported+". Disable it in the database's connection settings.")
		r.ext = nil
		return nil, nil
	}
	if a.NodeID != node.ID {
		before := a.Port
		a.NodeID = node.ID
		if err := dbexternal.Assign(ctx, r.o.store, r.dep.OrgID, a, r.o.cfg.ExternalPolicy); err != nil {
			if errors.Is(err, dbexternal.ErrPortReserved) {
				return nil, fmt.Errorf("external port %d is used by the platform on node %s (its edge proxy); choose another port in the database's connection settings", a.RequestedPort, nodeName(node))
			}
			if errors.Is(err, dbexternal.ErrPortTaken) {
				return nil, fmt.Errorf("external port %d is already used by another database on node %s; choose another port in the database's connection settings", a.RequestedPort, nodeName(node))
			}
			return nil, fmt.Errorf("could not reserve an external port on node %s: %w", nodeName(node), err)
		}
		msg := fmt.Sprintf("External port %d reserved on node %s.", a.Port, nodeName(node))
		if before != 0 && before != a.Port {
			msg = fmt.Sprintf("External port %d was taken on node %s; reserved %d instead.", before, nodeName(node), a.Port)
		}
		r.event(ctx, "", msg)
	}
	r.ext = a
	return dbexternal.RunPorts(a, r.svc.Port), nil
}

// checkExternal fails a start whose agent did not publish the requested external ports (an
// agent older than the feature ignores the field). Counts multiplicities so publishing both
// TCP and UDP on the same host port verifies both bindings.
func checkExternal(want []*agentpb.ExternalPort, got []int32, node core.Node) error {
	have := map[int32]int{}
	for _, p := range got {
		have[p]++
	}
	for _, p := range want {
		hp := p.GetHostPort()
		if have[hp] <= 0 {
			return fmt.Errorf("the agent on node %s did not publish external port %d (upgrade the agent to use external ports)", nodeName(node), hp)
		}
		have[hp]--
	}
	return nil
}

// closedCIDRs is what a closed external port carries for agents that predate
// ExternalPort.closed: source addresses no client has, so such an agent drops every source too.
var closedCIDRs = []string{"0.0.0.0/32", "::/128"}

// SetExternalAllowlist pushes a new allowlist for a running database instance's external port
// to its node; the agent rewrites its BERTH-EXTERNAL rules without restarting the container.
// closed drops every source (a port being turned off or moved, until it is replaced).
func (o *Orchestrator) SetExternalAllowlist(ctx context.Context, orgID, instanceID string, hostPort, containerPort int, cidrs []string, closed bool) error {
	inst, err := o.store.Org(orgID).Instance(ctx, instanceID)
	if err != nil {
		return err
	}
	if inst.ContainerID == "" || inst.NodeID == "" {
		return errors.New("the instance has no container")
	}
	p := &agentpb.ExternalPort{ContainerPort: int32(containerPort), HostPort: int32(hostPort), AllowCidrs: append([]string(nil), cidrs...)}
	if closed {
		p.Closed, p.AllowCidrs = true, append([]string(nil), closedCIDRs...)
	}
	_, err = o.call(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ExternalAllowlist{ExternalAllowlist: &agentpb.SetExternalAllowlist{
		InstanceId: inst.ID, ContainerId: inst.ContainerID, ExternalPorts: []*agentpb.ExternalPort{p},
	}}})
	if err != nil && (closed || len(cidrs) > 0) {
		// Old agents and failed firewall writes must not leave an existing open listener, and
		// container recovery must not reopen it.
		o.stoppedOutside(inst.NodeID, inst.ID, inst.ContainerID)
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RunTimeout)
		defer cancel()
		_, stopErr := o.call(sctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{ContainerId: inst.ContainerID, KeepStopped: true}}})
		if stopErr != nil {
			return fmt.Errorf("external allowlist failed; container closure could not be confirmed: %w", err)
		}
		return fmt.Errorf("external allowlist failed; container stopped to close its published port: %w", err)
	}
	return err
}

// holdExternal records the external port inst is about to be started with, so the port stays
// reserved on the node for as long as the container may publish it (even after the setting is
// turned off or moved: "closing").
func (r *run) holdExternal(ctx context.Context, inst *core.Instance, node core.Node, ports []*agentpb.ExternalPort) error {
	for _, p := range ports {
		if err := r.os.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: inst.ID, NodeID: node.ID,
			Port: int(p.GetHostPort()), ContainerPort: int(p.GetContainerPort())}); err != nil {
			return fmt.Errorf("could not record the external port of the instance: %w", err)
		}
	}
	return nil
}
