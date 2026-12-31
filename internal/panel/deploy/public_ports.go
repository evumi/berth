package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// PublicPortHooks wires optional external collaborators for service public TCP/UDP ports.
type PublicPortHooks struct {
	// SyncPublicTCP pushes forwarded L4 TCP listeners to nodes (called on route switches).
	SyncPublicTCP func(context.Context) error
	// DNSChanged notifies certs.Manager to reconcile *.tcp.<base> A records.
	DNSChanged func()
	// SupportsPublicUDP reports whether a node's connected agent advertises Hello.public_udp.
	SupportsPublicUDP func(nodeID string) bool
}

// SetPublicPortHooks installs hooks for Phase 1 & Phase 2 service public TCP/UDP ports.
func (o *Orchestrator) SetPublicPortHooks(h PublicPortHooks) {
	o.pubPortHooks = h
}

func (o *Orchestrator) notifyPublicPortsDNS() {
	if o.pubPortHooks.DNSChanged != nil {
		o.pubPortHooks.DNSChanged()
	}
}

func (o *Orchestrator) syncPublicTCP(ctx context.Context) {
	if o.pubPortHooks.SyncPublicTCP != nil {
		if err := o.pubPortHooks.SyncPublicTCP(ctx); err != nil {
			o.log.Warn("sync public TCP forwarder", "err", err)
		}
	}
}

// loadPublicPorts reads the service's configured public TCP/UDP ports when they apply to this
// run: a non-database, non-Worker, non-platform service in the production environment.
// For direct mode, it forces StrategyRecreate and verifies single-replica constraint.
func (r *run) loadPublicPorts(ctx context.Context) ([]core.ServicePublicPort, error) {
	if r.env.Kind != core.EnvProduction || r.svc.Source.Type == core.SourceDatabase || r.svc.Source.Type == core.SourceWorker || r.svc.Kind == core.ServiceKindStatic || r.svc.Platform != "" {
		return nil, nil
	}
	ports, err := r.os.ServicePublicPorts(ctx, r.svc.ID)
	if err != nil {
		return nil, fmt.Errorf("could not load service public ports: %w", err)
	}
	if len(ports) == 0 {
		return nil, nil
	}
	for i := range ports {
		if ports[i].Mode == core.PublicPortDirect && ports[i].ListenerNodeID != "" {
			if _, err := r.o.store.System().Node(ctx, ports[i].ListenerNodeID); errors.Is(err, core.ErrNotFound) {
				r.event(ctx, "", fmt.Sprintf("Direct public port %d/%s was reserved on removed node %s; it will be reserved on the placed node.", ports[i].HostPort, ports[i].Protocol, ports[i].ListenerNodeID))
				ports[i].ListenerNodeID = ""
			} else if err != nil {
				return nil, fmt.Errorf("could not load public port node: %w", err)
			}
		}
	}
	if dbexternal.HasDirectPorts(ports) {
		if r.svc.Replicas > 1 {
			return nil, errors.New("direct public ports require replicas = 1; switch ports to forwarded mode or set replicas to 1")
		}
		if r.svc.Strategy != core.StrategyRecreate {
			r.svc.Strategy = core.StrategyRecreate
			r.logf(ctx, "Direct public ports require recreate strategy so host ports are freed before the new container starts.")
		}
	}
	return ports, nil
}

// publicPortContainerPort returns the primary TCP container port to publish on backendIP:
// svc.Port when set, otherwise the first TCP public port for background services (so TCP
// health probes and forwarded L4 TCP listeners have an Instance.BackendAddr). Returns 0 for
// UDP-only or non-networked background services.
func (r *run) publicPortContainerPort() int {
	if r.svc.Port > 0 {
		return r.svc.Port
	}
	return dbexternal.FirstTCPContainerPort(r.pubPorts)
}

// publicPortExtraPorts returns additional forwarded TCP container ports (distinct from
// primaryPort) that must be published on backendIP into Instance.ExtraBackends so the Phase 2
// dataplane forwarder can reach them.
func (r *run) publicPortExtraPorts(primaryPort int) []int32 {
	if len(r.pubPorts) == 0 {
		return nil
	}
	seen := map[int32]bool{}
	if primaryPort > 0 {
		seen[int32(primaryPort)] = true
	}
	var out []int32
	for _, p := range r.pubPorts {
		if p.Mode != core.PublicPortForwarded || p.Protocol != core.PublicPortTCP || p.ContainerPort <= 0 {
			continue
		}
		cp := int32(p.ContainerPort)
		if seen[cp] {
			continue
		}
		seen[cp] = true
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// directPublicPorts reserves/verifies direct public TCP/UDP ports on node and returns the
// RunContainer.ExternalPorts slice.
func (r *run) directPublicPorts(ctx context.Context, node core.Node) ([]*agentpb.ExternalPort, error) {
	if !dbexternal.HasDirectPorts(r.pubPorts) {
		return nil, nil
	}
	ports, err := r.loadPublicPorts(ctx)
	if err != nil {
		return nil, err
	}
	if !dbexternal.HasDirectPorts(ports) {
		r.pubPorts = ports
		return nil, nil
	}
	for _, p := range ports {
		if p.Mode != core.PublicPortDirect {
			continue
		}
		if len(p.AllowCIDRs) > 0 && !node.ExternalAllowlist {
			return nil, errors.New("external allowlist is not enforced on the selected node; public port publication refused")
		}
	}
	settings, err := dbexternal.LoadPublicPortSettings(ctx, r.o.store.System())
	if err != nil {
		return nil, fmt.Errorf("load public port settings: %w", err)
	}
	custom, _, err := dbexternal.ParseCustomPortRanges(settings.AllowedCustomPorts, r.o.cfg.ExternalPolicy)
	if err != nil {
		return nil, fmt.Errorf("parse platform allowed custom ports: %w", err)
	}
	needsAssign := false
	for i := range ports {
		if ports[i].Mode == core.PublicPortDirect {
			if ports[i].ListenerNodeID != node.ID || ports[i].HostPort == 0 {
				ports[i].ListenerNodeID = node.ID
				needsAssign = true
			}
		}
	}
	if needsAssign {
		assigned, err := dbexternal.AssignServicePublicPorts(ctx, r.o.store, r.dep.OrgID, r.svc.ID, ports, r.o.cfg.ExternalPolicy, custom)
		if err != nil {
			return nil, fmt.Errorf("could not reserve public ports on node %s: %w", nodeName(node), err)
		}
		ports = assigned
		r.event(ctx, "", fmt.Sprintf("Reserved direct public port(s) on node %s.", nodeName(node)))
		r.o.notifyPublicPortsDNS()
	}
	r.pubPorts = ports
	return dbexternal.ServiceRunPorts(ports, settings.DefaultUDPRateLimitPPS), nil
}

// holdPublicPorts records direct public ports the instance is about to bind so they remain
// reserved while the container exists.
func (r *run) holdPublicPorts(ctx context.Context, inst *core.Instance, node core.Node, ports []*agentpb.ExternalPort) error {
	for _, p := range ports {
		proto := core.PublicPortTCP
		if p.GetProtocol() == "udp" {
			proto = core.PublicPortUDP
		}
		if err := r.os.HoldPublicPort(ctx, &core.PublicPortHold{
			InstanceID:    inst.ID,
			NodeID:        node.ID,
			Protocol:      proto,
			HostPort:      int(p.GetHostPort()),
			ContainerPort: int(p.GetContainerPort()),
		}); err != nil {
			return fmt.Errorf("could not record public port hold: %w", err)
		}
	}
	return nil
}

// SetPublicPortAllowlist pushes updated allowlists/rate limits for a running container with
// direct public TCP/UDP ports without restarting it.
func (o *Orchestrator) SetPublicPortAllowlist(ctx context.Context, orgID, instanceID string, ports []core.ServicePublicPort, defaultUDPRateLimit int, closed bool) error {
	os := o.store.Org(orgID)
	inst, err := os.Instance(ctx, instanceID)
	if err != nil {
		return err
	}
	if inst.ContainerID == "" || inst.NodeID == "" {
		return errors.New("the instance has no container")
	}
	eps := dbexternal.ServiceRunPorts(ports, defaultUDPRateLimit)
	if len(eps) == 0 {
		return nil
	}
	// Verify the instance actually holds direct public ports before pushing or failing closed:
	// an instance started before direct ports were configured has none to close and must not be
	// killed if an allowlist update fails.
	holds, holdErr := os.PublicPortHolds(ctx, inst.ServiceID)
	hasHold := false
	if holdErr == nil {
		for _, h := range holds {
			if h.InstanceID == inst.ID {
				hasHold = true
				break
			}
		}
		if !hasHold {
			return fmt.Errorf("instance %s does not hold direct public ports: %w", inst.ID, core.ErrConflict)
		}
	}
	restricted := closed
	for _, ep := range eps {
		if closed {
			ep.Closed = true
			ep.AllowCidrs = append([]string(nil), closedCIDRs...)
		} else if len(ep.AllowCidrs) > 0 {
			restricted = true
		}
	}
	_, err = o.call(ctx, inst.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_ExternalAllowlist{
			ExternalAllowlist: &agentpb.SetExternalAllowlist{
				InstanceId:    inst.ID,
				ContainerId:   inst.ContainerID,
				ExternalPorts: eps,
			},
		},
	})
	if err != nil && restricted {
		o.stoppedOutside(inst.NodeID, inst.ID, inst.ContainerID)
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.RunTimeout)
		defer cancel()
		_, stopErr := o.call(sctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{ContainerId: inst.ContainerID, KeepStopped: true}}})
		if stopErr != nil {
			return fmt.Errorf("public port allowlist failed; container closure could not be confirmed: %w", err)
		}
		return fmt.Errorf("public port allowlist failed; container stopped to close its published ports: %w", err)
	}
	return err
}

// TCPRecordsWanted implements certs.Config.TCPRecordsWanted: returns the full map of
// <org>-<service>.tcp.<baseDomain> -> IPv4 A records for services with public TCP/UDP ports.
func (o *Orchestrator) TCPRecordsWanted(ctx context.Context) (map[string]string, error) {
	baseDomain := o.externalTLSDeps.baseDomain
	if baseDomain == "" {
		return nil, nil
	}
	all, err := o.store.System().AllServicePublicPorts(ctx)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, nil
	}
	type svcKey struct{ orgID, serviceID string }
	bySvc := map[svcKey][]core.ServicePublicPort{}
	var order []svcKey
	for _, p := range all {
		if p.HostPort <= 0 || p.ListenerNodeID == "" {
			continue
		}
		k := svcKey{p.OrgID, p.ServiceID}
		if _, seen := bySvc[k]; !seen {
			order = append(order, k)
		}
		bySvc[k] = append(bySvc[k], p)
	}
	want := map[string]string{}
	for _, k := range order {
		osx := o.store.Org(k.orgID)
		org, err := osx.Get(ctx)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		svc, err := osx.Service(ctx, k.serviceID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if svc.Deleting || svc.Paused {
			continue
		}
		host, err := dbexternal.PublicTCPHost(baseDomain, org.Slug, svc.DNSLabel)
		if err != nil {
			continue
		}
		// Pick listener node IP: prefer the first online forwarded port's listener node with an
		// IPv4 address, else the first online port's listener node with an IPv4 address.
		ports := bySvc[k]
		var chosen *core.Node
		pickNode := func(forwardedOnly bool) error {
			for _, p := range ports {
				if p.ListenerNodeID == "" || (forwardedOnly && p.Mode != core.PublicPortForwarded) {
					continue
				}
				n, err := o.store.System().Node(ctx, p.ListenerNodeID)
				if err != nil {
					if errors.Is(err, core.ErrNotFound) {
						continue
					}
					return err
				}
				if n.Status == core.NodeOnline && publicPortNodeIP(n) != "" {
					chosen = n
					return nil
				}
			}
			return nil
		}
		if err := pickNode(true); err != nil {
			return nil, err
		}
		if chosen == nil {
			if err := pickNode(false); err != nil {
				return nil, err
			}
		}
		if chosen != nil {
			want[host] = publicPortNodeIP(chosen)
		}
	}
	return want, nil
}

func publicPortNodeIP(node *core.Node) string {
	ip := node.PublicIP
	if node.PublicAddress != "" {
		if parsed := net.ParseIP(node.PublicAddress); parsed != nil && parsed.To4() != nil {
			return parsed.To4().String()
		}
		return ""
	}
	if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() != nil {
		return parsed.To4().String()
	}
	return ""
}

// publicPortNodeCanHost reports whether node n can host all direct public ports of svcID
// (allowlist capability, UDP capability, and every direct host port free on n).
func (o *Orchestrator) publicPortNodeCanHost(ctx context.Context, n core.Node, svcID string, ports []core.ServicePublicPort) (bool, string, error) {
	if n.Ephemeral && dbexternal.HasDirectPorts(ports) {
		return false, "destination node is a temporary cloud machine", nil
	}
	for _, p := range ports {
		if p.Mode != core.PublicPortDirect {
			continue
		}
		if len(p.AllowCIDRs) > 0 && !n.ExternalAllowlist {
			return false, "allowlist rules cannot be enforced on destination node", nil
		}
		if p.Protocol == core.PublicPortUDP && o.pubPortHooks.SupportsPublicUDP != nil && !o.pubPortHooks.SupportsPublicUDP(n.ID) {
			return false, "destination node does not support UDP public ports", nil
		}
		if p.HostPort <= 0 {
			continue
		}
		if n.EdgePort > 0 && p.HostPort == n.EdgePort {
			return false, fmt.Sprintf("public port %d conflicts with destination node edge port", p.HostPort), nil
		}
		used, err := o.store.System().PortsInUse(ctx, n.ID, p.Protocol, svcID)
		if err != nil {
			return false, "", err
		}
		if slices.Contains(used, p.HostPort) {
			return false, fmt.Sprintf("public %s port %d is already in use on destination node", p.Protocol, p.HostPort), nil
		}
	}
	return true, "", nil
}

// findPublicPortTarget finds an eligible online, uncordoned, permanent worker (other than excludeNode)
// matching svc's regions, resources, image architecture, and where all direct public ports of
// svc are free (and allowlist/UDP requirements are met). Returns "" if no eligible node exists.
func (o *Orchestrator) findPublicPortTarget(ctx context.Context, excludeNode string, svc *core.Service, envID string, ports []core.ServicePublicPort) (string, error) {
	if !dbexternal.HasDirectPorts(ports) {
		return "", nil
	}
	nodes, err := o.store.System().ListNodes(ctx)
	if err != nil {
		return "", err
	}
	arch, err := o.movedImageArch(ctx, svc, envID)
	if err != nil {
		return "", err
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	var allowed []string
	for _, n := range nodes {
		if n.ID == excludeNode || !n.Worker || n.Status != core.NodeOnline || n.Cordoned || n.Ephemeral || n.OfflineState != core.NodeInService {
			continue
		}
		if core.ArchMismatch(arch, n.Arch) {
			continue
		}
		ok, _, err := o.publicPortNodeCanHost(ctx, n, svc.ID, ports)
		if err != nil {
			return "", err
		}
		if ok {
			allowed = append(allowed, n.ID)
		}
	}
	if allowed = regionDestinations(nodes, allowed, svc.DeploymentRegions); len(allowed) == 0 {
		return "", nil
	}
	node, err := o.roomFor(scheduler.WithRegions(ctx, svc.DeploymentRegions), svc, allowed)
	if err != nil {
		return "", nil
	}
	return node.ID, nil
}

// migrateDirectPublicPorts atomically moves a service's direct public port reservations to
// targetNodeID (preserving existing auto host ports when free without turning them into
// explicit RequestedPort) and notifies DNS reconciliation.
func (o *Orchestrator) migrateDirectPublicPorts(ctx context.Context, orgID, svcID, targetNodeID string, ports []core.ServicePublicPort) error {
	settings, err := dbexternal.LoadPublicPortSettings(ctx, o.store.System())
	if err != nil {
		return err
	}
	custom, _, err := dbexternal.ParseCustomPortRanges(settings.AllowedCustomPorts, o.cfg.ExternalPolicy)
	if err != nil {
		return err
	}
	moved := make([]core.ServicePublicPort, len(ports))
	copy(moved, ports)
	for i := range moved {
		if moved[i].Mode == core.PublicPortDirect {
			moved[i].ListenerNodeID = targetNodeID
		}
	}
	if _, err := dbexternal.AssignServicePublicPorts(ctx, o.store, orgID, svcID, moved, o.cfg.ExternalPolicy, custom); err != nil {
		return err
	}
	o.notifyPublicPortsDNS()
	return nil
}
