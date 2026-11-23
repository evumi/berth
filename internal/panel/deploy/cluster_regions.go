package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// Deployment regions for replicated databases (ARCHITECTURE §10 "Deployment regions",
// "Replicated databases"). New members are placed by the scheduler's region constraint, which
// the run's context already carries; this file adds what is specific to members:
//
//   - place counts the members that stay (in-region) as Existing, so members spread over the
//     selected regions first;
//   - members on nodes outside the list (the `replication` requirement) are evacuated: the
//     flow counts only in-region members against `replicas`, never replaces or restarts an
//     outside replica, never starts a proxy on an outside node, switches an outside primary
//     over to an in-region replica, and finally removes the outside members (evacuate);
//   - engines that cannot do that (MongoDB, libSQL/D2), an external-access port pinned outside,
//     or a member count above databases.MaxMembers fail before anything changes.
//
// An outside primary is still restarted in place where the flow must bring the serving copy
// back (recovering a stopped primary, an aborted switchover, a single copy becoming member 0):
// that is not a new placement, and refusing it would leave the database down.

// regions is the service's deployment region list (empty: Auto).
func (c *cluster) regions() []string { return c.r.svc.DeploymentRegions }

// nodeInRegions: node may hold members under the deployment regions. A node whose record was
// not loaded never counts as in-region, and a node being taken offline never does: its members
// are evacuated as from a region left out (offline.go), with or without a region list.
func (c *cluster) nodeInRegions(id string) bool {
	n, ok := c.nodes[id]
	if ok && evacuating(n) {
		return false
	}
	if len(c.regions()) == 0 {
		return true
	}
	return ok && core.InRegions(n.Region, c.regions())
}

// evacuating reports a node that is being taken offline.
func evacuating(n core.Node) bool {
	return n.Cordoned && n.OfflineState == core.NodeOfflineMoving
}

// proxyOutside reports whether the proxy on node id is outside the regions. load only loads
// member and pin nodes, so a proxy's node is loaded here: an in-region node without a member
// must not read as outside. A node that cannot be loaded is outside (it is gone). In keep mode
// nothing is outside: the members stay, and so do their proxies.
func (c *cluster) proxyOutside(ctx context.Context, id string) bool {
	if c.keep {
		return false
	}
	_ = c.node(ctx, id)
	return !c.nodeInRegions(id)
}

// outside reports whether member o is on a node outside the deployment regions and is to be
// evacuated. In keep mode nothing is evacuated.
func (c *cluster) outside(o int) bool {
	m := c.members[o]
	return m != nil && !c.keep && !c.nodeInRegions(m.NodeID)
}

// outsideMembers are the members to evacuate, lowest ordinal first.
func (c *cluster) outsideMembers() []int {
	var out []int
	for _, o := range c.ordinals() {
		if c.outside(o) {
			out = append(out, o)
		}
	}
	return out
}

// inRegion counts the members that stay: the count compared with `replicas`.
func (c *cluster) inRegion() int { return len(c.members) - len(c.outsideMembers()) }

// stayingNodes are the nodes of the members that stay, one entry per member (scheduler
// Existing: new members spread around them, region first).
func (c *cluster) stayingNodes() []string {
	var out []string
	for _, o := range c.ordinals() {
		if !c.outside(o) {
			out = append(out, c.members[o].NodeID)
		}
	}
	return out
}

// memberCtx is the placement context of member o's own node. An outside primary restarts in
// place (see the top of this file), so the region constraint does not apply to it; every other
// member keeps the constraint, and the flow never starts an outside replica.
func (c *cluster) memberCtx(ctx context.Context, o int) context.Context {
	m := c.members[o]
	if m != nil && !c.nodeInRegions(m.NodeID) && (c.keep || m.Role == core.DBPrimary) {
		return scheduler.WithRegions(ctx, nil)
	}
	return ctx
}

// proxyCtx is the placement context of a proxy: in keep mode a proxy stays with the members on
// their nodes, inside the regions or not.
func (c *cluster) proxyCtx(ctx context.Context) context.Context {
	if c.keep {
		return scheduler.WithRegions(ctx, nil)
	}
	return ctx
}

func (c *cluster) describeNode(id string) string {
	n, ok := c.nodes[id]
	if !ok {
		return "node " + id
	}
	if n.Region == "" {
		return "node " + nodeName(n) + " (no region)"
	}
	return "node " + nodeName(n) + " (region " + n.Region + ")"
}

// checkRegions runs before the deployment changes anything. With members (or the single copy
// in legacy) outside the deployment regions it refuses what replication cannot move and checks
// that the in-region members can be added; otherwise it only checks the external-access pin.
func (c *cluster) checkRegions(ctx context.Context, legacy []*core.Instance, want int) error {
	regions := c.regions()
	if c.keep {
		return nil // keep mode: a proxy restore, nothing moves (and nothing is refused)
	}
	if len(regions) == 0 && len(c.outsideMembers()) == 0 {
		return nil // Auto, and no member on a node being taken offline
	}
	r := c.r
	list := strings.Join(regions, ", ")
	if list == "" {
		list = "(any node not being taken offline)"
	}
	if pin := r.pinnedNode(); pin != "" {
		if err := c.node(ctx, pin); err != nil {
			return err
		}
		if !c.nodeInRegions(pin) {
			return fmt.Errorf("external access reserves this database's port on %s, which is outside the deployment regions %s; data migration required: disable external access or select that region: %w: %w",
				c.describeNode(pin), list, scheduler.ErrOutsideRegions, scheduler.ErrNoNode)
		}
	}
	var where []string
	for _, o := range c.outsideMembers() {
		where = append(where, fmt.Sprintf("member %d on %s", o, c.describeNode(c.members[o].NodeID)))
	}
	outside := len(where)
	if len(legacy) == 1 {
		if err := c.node(ctx, legacy[0].NodeID); err != nil {
			return err
		}
		if !c.nodeInRegions(legacy[0].NodeID) {
			where = append(where, "the database's single copy on "+c.describeNode(legacy[0].NodeID))
			outside = 1
		}
	}
	if len(c.members) == 0 && len(legacy) == 0 {
		// No member and no running copy: bootstrap prefers the volume node, and the region
		// filter would send member 0 to an empty volume in the regions while the data stays
		// behind. A stopped or failed single copy is moved by data migration only.
		if n, err := c.bootstrapVolumeNode(ctx); err != nil {
			return err
		} else if n != nil && !core.InRegions(n.Region, regions) {
			return volumeRegionErr(scheduler.WithRegions(ctx, regions), n)
		}
	}
	if outside == 0 {
		return nil
	}
	if !databases.RegionMovable(r.svc) {
		if c.libsqlFailedOver(ctx) {
			// Failing here would leave the promoted member a replica of a lost primary, so no
			// writes: the members restart where they are, and only new members follow the list.
			c.keep = true
			r.event(ctx, "", fmt.Sprintf("Warning: %s %s outside the deployment regions %s. A failover moved the primary, so this deployment restarts the members where they are; a %s database cannot move its members by replication (data migration required).",
				strings.Join(where, ", "), isAre(outside), list, engineName(c.kind)))
			return nil
		}
		return fmt.Errorf("%s: %s outside the deployment regions %s, and a %s database cannot move its members by replication; data migration required, so nothing was changed: select the region(s) its members are in: %w: %w",
			strings.Join(where, ", "), isAre(outside), list, engineName(c.kind), scheduler.ErrOutsideRegions, scheduler.ErrNoNode)
	}
	if want+outside > databases.MaxMembers {
		return fmt.Errorf("moving the database into the deployment regions %s needs %d new member(s) next to the %d outside them (%s), more than %d members in total; nothing was changed: lower the replica count or select regions in steps",
			list, want, outside, strings.Join(where, ", "), databases.MaxMembers)
	}
	if c.primaryRepublishes() && c.outside(c.primary()) {
		p := c.primary()
		return fmt.Errorf("the primary (member %d on %s) is published on %s, which members on other nodes cannot reach, and it is outside the deployment regions %s, so it cannot be replaced in place first; nothing was changed: give its node a mesh address and deploy again",
			p, c.describeNode(c.members[p].NodeID), c.inst[p].BackendAddr, list)
	}
	// Capacity for the members to add, before the flow removes or replaces anything.
	need := want - (len(c.members) - len(c.outsideMembers()))
	if need > 0 {
		if err := c.preflight(ctx, need); err != nil {
			return fmt.Errorf("the deployment regions %s cannot run %d more database member(s) now, so nothing was moved (%s stay where they are): %w", list, need, strings.Join(where, ", "), err)
		}
	}
	r.event(ctx, "", fmt.Sprintf("%s %s outside the deployment regions %s. This deployment adds members in the regions (each copies the primary), switches the primary over to one of them when it is outside, and then removes the outside members; their volumes stay on their nodes.",
		capitalize(strings.Join(where, ", ")), isAre(outside), list))
	return nil
}

// bootstrapVolumeNode is the node holding the volumes member 0 would bootstrap on (the
// recorded pin, else the legacy fallback), read without side effects. nil: none, or the node
// was removed (its volumes went with it, as run.volumeNode treats it).
func (c *cluster) bootstrapVolumeNode(ctx context.Context) (*core.Node, error) {
	r := c.r
	if len(r.svc.Volumes) == 0 {
		return nil, nil
	}
	id, err := r.os.VolumeNode(ctx, r.svc.ID, r.env.ID)
	if err != nil {
		return nil, fmt.Errorf("could not load the node of the service's volumes: %w", err)
	}
	if id == "" {
		if id, err = r.legacyVolumeNode(ctx); err != nil || id == "" {
			return nil, err
		}
	}
	n, err := r.o.store.System().Node(ctx, id)
	switch {
	case errors.Is(err, core.ErrNotFound) || err == nil && !n.Worker && n.CertSerial == "":
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("could not load node %s: %w", id, err)
	}
	return n, nil
}

// libsqlFailedOver: a libSQL whose recorded primary runs as a replica (promoteLibSQL recorded
// it and queued this deployment to restart it as the primary).
func (c *cluster) libsqlFailedOver(ctx context.Context) bool {
	p := c.primary()
	if c.kind != "libsql" || p < 0 || c.inst[p] == nil {
		return false
	}
	st, err := c.status(ctx, p)
	return err == nil && st.GetRole() != "primary"
}

// preflight checks that n members fit in the deployment regions now, holding nothing.
func (c *cluster) preflight(ctx context.Context, n int) error {
	r := c.r
	if p, ok := r.o.placer.(ReservingPlacer); ok {
		_, release, err := p.ReservePlace(ctx, n, r.svc.Resources, r.only, nil, false)
		if err != nil {
			return err
		}
		_, _ = release("", nil)
		return nil
	}
	_, err := r.o.placer.Place(ctx, n, r.svc.Resources.MemoryMB, r.only)
	return err
}

// errOutsidePrimary: the primary is outside the regions and no in-region replica can take over.
var errOutsidePrimary = errors.New("no replica in the deployment regions runs this version and streams from the primary, so the primary was not switched over; it keeps serving where it is, and a later deployment continues the move")

// evacuate removes the members outside the deployment regions once the primary is in-region,
// then the proxies on their nodes. Their volumes stay on the nodes, as with scale-down.
func (c *cluster) evacuate(ctx context.Context) error {
	gone := c.outsideMembers()
	if len(gone) == 0 {
		return nil
	}
	r := c.r
	if c.outside(c.primary()) {
		return errOutsidePrimary
	}
	for _, o := range gone {
		node := c.members[o].NodeID
		if err := c.eng.leaving(ctx, c, o); err != nil {
			return fmt.Errorf("database member %d could not leave the cluster: %w", o, err)
		}
		if err := c.stopMember(ctx, o); err != nil {
			return err
		}
		if err := r.os.DeleteDBMember(ctx, r.svc.ID, r.env.ID, o); err != nil {
			return fmt.Errorf("could not remove database member %d: %w", o, err)
		}
		r.event(ctx, "", fmt.Sprintf("Removed database member %d, which ran outside the deployment regions; its volume stays on %s.", o, c.describeNode(node)))
		delete(c.members, o)
	}
	var retiring []*core.Instance
	for id, p := range c.proxies {
		if !c.proxyOutside(ctx, id) {
			continue
		}
		r.event(ctx, "", fmt.Sprintf("The database proxy on %s, outside the deployment regions, is stopped with the members there; its client connections are closed once and reconnect through the other proxies.", c.describeNode(id)))
		retiring = append(retiring, p)
		delete(c.proxies, id)
	}
	if len(retiring) > 0 {
		if err := c.retire(ctx, retiring); err != nil {
			return err
		}
	}
	// The member set changed, so decide the Redis forwarder mode again over the members that
	// remain (ensureProxies ran while the outside members still counted) and give a node that
	// needs a proxy and has none (the external-access port followed the primary out of the old
	// region) its proxy now.
	if databases.UsesProxy(c.kind) {
		if err := c.ensureProxies(ctx); err != nil {
			return err
		}
	}
	if c.forwarder {
		r.o.backendsChanged(ctx, r.os, r.svc, r.env.ID) // the removed members leave the lists
	}
	return nil
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func engineName(kind string) string {
	switch kind {
	case "mongodb":
		return "MongoDB"
	case "libsql":
		return "libSQL"
	case "postgres":
		return "PostgreSQL"
	case "mysql":
		return "MySQL"
	case "redis":
		return "Redis"
	}
	return kind
}

// nodeInRegions reports whether nodeID is inside svc's deployment regions (always for Auto). A
// node that cannot be loaded counts as outside.
func (o *Orchestrator) nodeInRegions(ctx context.Context, svc *core.Service, nodeID string) bool {
	if len(svc.DeploymentRegions) == 0 {
		return true
	}
	n, err := o.store.System().Node(ctx, nodeID)
	return err == nil && core.InRegions(n.Region, svc.DeploymentRegions)
}

// betterPromotion orders failover candidates: the most advanced replica first, so a failover
// never drops writes another replica already has (its followers resync from the new primary
// and would discard them). The deployment regions only break ties; the next deployment moves
// an outside primary into the regions by a switchover, which loses nothing.
func betterPromotion(in bool, pos uint64, curIn bool, curPos uint64) bool {
	if pos != curPos {
		return pos > curPos
	}
	return in && !curIn
}
