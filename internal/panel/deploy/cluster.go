package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// A clustered database (databases.IsCluster) deploys member by member, so its clients never
// lose it (docs/ARCHITECTURE.md, "Replicated databases"):
//
//  1. members beyond the replica count are removed (never the primary);
//  2. replicas are replaced one at a time on their own volume, each waiting until it streams
//     from the primary again;
//  3. members are added up to the replica count, on nodes without a member when there is one;
//  4. the proxies (one per member node) are replaced next to the old ones;
//  5. the primary is switched over to a replica of the new version and then replaced as a
//     replica itself; a single member is restarted in place while the proxies hold queries.
//
// The member rows (store.DBMembers) are the source of truth for roles and nodes. A database
// that ran as a single copy before becomes member 0 on its own volume, which takes one restart.
//
// Each step leaves a working cluster, so a failure or a cancel keeps what was replaced (it is
// marked serving at once) and the next deployment picks up from there.

const (
	// memberSyncTimeout bounds a new member copying the primary's data.
	memberSyncTimeout = 6 * time.Hour
	// memberReadyTimeout bounds a restarted member catching up with the primary.
	memberReadyTimeout = 10 * time.Minute
	// memberStallTimeout fails a copying member whose replication state has not changed for this
	// long (a primary it cannot reach looks like this), rather than waiting memberSyncTimeout.
	memberStallTimeout = 15 * time.Minute
	// catchUpTimeout bounds the switchover target receiving the old primary's last writes.
	catchUpTimeout = 30 * time.Second
	controlTimeout = 2 * time.Minute
)

var (
	errNoReadyReplica = errors.New("no replica is streaming from the primary, so the primary cannot be switched over")
)

// clusterEngine is what differs between engines; the flow (clusterDeploy) is shared.
type clusterEngine interface {
	// joined runs once a member's container is healthy, before the deploy waits for it to be
	// ready (MySQL clones or follows the primary, MongoDB adds it to the replica set). fresh:
	// the member has no data of its own yet.
	joined(ctx context.Context, c *cluster, m int, fresh bool) error
	// leaving runs before a member is removed for good.
	leaving(ctx context.Context, c *cluster, m int) error
	// hold makes the proxies hold new queries while the only member restarts; release points
	// them at the primary and lets them go. Both may be no-ops.
	hold(ctx context.Context, c *cluster) error
	release(ctx context.Context, c *cluster) error
	// switchover makes member to the primary (and calls c.setPrimary). It may stop the old
	// primary's container; the old primary is replaced as a replica afterwards either way.
	switchover(ctx context.Context, c *cluster, to int) error
	// switchNote tells users what clients see during the switchover.
	switchNote() string
}

func engineFor(kind string) (clusterEngine, error) {
	switch kind {
	case "postgres":
		return pgEngine{}, nil
	case "mysql":
		return mysqlEngine{}, nil
	case "redis":
		return redisEngine{}, nil
	case "mongodb":
		return mongoEngine{}, nil
	case "libsql":
		return libsqlEngine{}, nil
	}
	return nil, fmt.Errorf("replicated %s deployments are not available", kind)
}

var errEngineMissing = errors.New("replicated deployments of this database engine are not available yet")

// cluster is the state of a clustered database during one deployment.
type cluster struct {
	r       *run
	kind    string
	eng     clusterEngine
	members map[int]*core.DBMember
	inst    map[int]*core.Instance    // running instance of each member
	proxies map[string]*core.Instance // node -> running proxy
	nodes   map[string]core.Node
	pulled  map[string]bool // node|image
	current map[int]bool    // member runs this deployment's version
	placed  map[int]bool    // member's node was reserved by place
	// switchedTo is the member the last planned switchover of this deployment made the primary
	// (switched: one ran). A primary that is another member later was elected by the database.
	switched   bool
	switchedTo int
	// wait is the deployment's cancellable context: members start under WithoutCancel, but
	// waiting for one to copy the primary stops on a cancel (the member is left syncing).
	wait context.Context
	// deferred: members on other nodes wait until the loopback-published primary is replaced
	// (see deferRemote); late: that replacement happened, so they cannot wait again.
	deferred, late bool
	// forwarder: a Redis the agents' forwarders carry (cluster_forwarder.go): no proxies but an
	// external-only one on the external-port node.
	forwarder bool
	// keep: members outside the deployment regions restart where they are instead of being
	// evacuated, with their proxies (cluster_regions.go; a libSQL finishing a failover, a
	// redeploy restoring a Redis's proxies).
	keep bool
	// pushed is memberSig when this run last re-pushed the member lists (forwarder mode).
	pushed string
	// legacyProxy: proxies replaced because they predate the agent resolver (proxyOutdated);
	// quiesce pauses them before they stop.
	legacyProxy map[string]bool
}

// memberSig identifies the members and their addresses: what the gateway, KV and queue member
// lists carry in forwarder mode.
func (c *cluster) memberSig() string {
	var b strings.Builder
	for _, o := range c.ordinals() {
		addr := ""
		if i := c.inst[o]; i != nil {
			addr = i.BackendAddr
		}
		fmt.Fprintf(&b, "%d=%s@%s;", o, c.members[o].NodeID, addr)
	}
	return b.String()
}

func (c *cluster) alias(m int) string { return databases.MemberAlias(c.r.svc.Slug, m) }

func (c *cluster) primary() int {
	for o, m := range c.members {
		if m.Role == core.DBPrimary {
			return o
		}
	}
	return -1
}

func (c *cluster) ordinals() []int {
	out := slices.Collect(maps.Keys(c.members))
	sort.Ints(out)
	return out
}

func (c *cluster) aliases() []string {
	var out []string
	for _, o := range c.ordinals() {
		out = append(out, c.alias(o))
	}
	return out
}

// proxyList is the proxies a switchover pauses and resumes: all but those on the node of a
// stranded member (the lost node of a forced promotion; fencePromoted repoints its PgBouncer
// when it returns, and ProxySQL follows read_only).
func (c *cluster) proxyList() []*core.Instance {
	nodes := slices.Sorted(maps.Keys(c.proxies))
	out := make([]*core.Instance, 0, len(nodes))
	for _, n := range nodes {
		if !c.strandedNode(n) {
			out = append(out, c.proxies[n])
		}
	}
	return out
}

func (c *cluster) strandedNode(node string) bool {
	for o, m := range c.members {
		if m.NodeID == node && c.stranded(o) {
			return true
		}
	}
	return false
}

// reaches reports whether a member on node can dial the primary. A primary published on
// loopback (started before its node joined the mesh) gets no east-west proxy on other nodes,
// so its member alias does not resolve there and a replica never connects.
func (c *cluster) reaches(node string) bool {
	p := c.primary()
	if p < 0 || c.inst[p] == nil || c.members[p].NodeID == node {
		return true
	}
	return !core.LoopbackBackend(c.inst[p].BackendAddr)
}

// deferRemote handles what (a member or a proxy) on node that cannot reach the primary. When
// the primary's node has a mesh address, replacing the primary publishes it there: what waits
// for that (nil). Otherwise nothing this deployment does makes it reachable.
func (c *cluster) deferRemote(ctx context.Context, what, node string) error {
	p := c.primary()
	pn := c.nodes[c.members[p].NodeID]
	if c.primaryRepublishes() {
		c.deferMembers(ctx)
		return nil
	}
	return fmt.Errorf("%s on node %s cannot reach the primary (member %d): it is published on %s on node %s, which other nodes cannot reach; give that node a mesh address, or keep the members on one node", what, nodeName(c.nodes[node]), p, c.inst[p].BackendAddr, nodeName(pn))
}

// primaryRepublishes: the primary is published on loopback while its node has a mesh address,
// so replacing it in this deployment makes it reachable from other nodes.
func (c *cluster) primaryRepublishes() bool {
	p := c.primary()
	if c.late || c.kind == "mongodb" || p < 0 || c.inst[p] == nil {
		return false
	}
	pn := c.nodes[c.members[p].NodeID]
	return NeedsMigration(*c.inst[p], &pn)
}

// deferMembers holds members on other nodes until the primary is replaced (once per run).
func (c *cluster) deferMembers(ctx context.Context) {
	if c.deferred {
		return
	}
	c.deferred = true
	p := c.primary()
	c.r.event(ctx, "", fmt.Sprintf("The primary (member %d) is published on %s, which other nodes cannot reach. Members and database proxies on other nodes are started after the primary is replaced on its node's mesh address.", p, c.inst[p].BackendAddr))
}

// clusterDeploy is the strategy of a clustered database (see the top of this file).
func (r *run) clusterDeploy(ctx context.Context) error {
	defer r.o.kickReadRoutes() // the proxies and the members it left are what the read entries follow
	eng, err := engineFor(r.svc.Source.DatabaseKind)
	if err != nil {
		return err
	}
	c := &cluster{r: r, kind: r.svc.Source.DatabaseKind, eng: eng, members: map[int]*core.DBMember{},
		inst: map[int]*core.Instance{}, proxies: map[string]*core.Instance{}, nodes: map[string]core.Node{},
		pulled: map[string]bool{}, current: map[int]bool{}, placed: map[int]bool{}, wait: ctx}
	legacy, extra, err := c.load(ctx)
	if err != nil {
		return err
	}
	if err := r.checkEnv(ctx); err != nil {
		return err
	}
	want := r.svc.Replicas
	if r.o.proxyRestore(r.dep.ID) {
		// Bringing the proxies back must not wait for a region move that may be impossible now:
		// members stay where they are (cluster_forwarder.go restoreProxies).
		c.keep = true
	}
	if err := c.checkRegions(ctx, legacy, want); err != nil {
		return err
	}
	if err := c.stopUnowned(ctx, extra); err != nil {
		return err
	}
	if err := c.dropExited(ctx); err != nil {
		return err
	}
	if err := c.recoverPrimary(ctx); err != nil {
		return err
	}
	// The primary serves. Clients of a proxy that an interrupted deployment left paused must not
	// wait until this one is done with the replicas.
	r.o.retryProxiesNow(c.proxyList())
	r.o.resumeLeftBehind(ctx, r)
	switch {
	case len(legacy) > 0:
		if err := c.migrate(ctx, legacy); err != nil {
			return err
		}
	case len(c.members) == 0:
		if err := c.bootstrap(ctx); err != nil {
			return err
		}
	}
	if c.primary() < 0 {
		return errors.New("the database has no primary member; restore one before deploying")
	}
	if c.kind == "mongodb" && len(c.members) == 2 && want >= 3 {
		if err := c.scaleUp(ctx, want); err != nil {
			return err
		}
	}
	if c.kind == "mongodb" && (want == 2 || (len(c.members) == 2 && want != 1)) {
		return errors.New("MongoDB rolling updates require one member or at least three voting members")
	}
	if err := c.scaleDown(ctx, want); err != nil {
		return err
	}
	if err := c.replaceReplicas(ctx); err != nil {
		return err
	}
	if err := c.scaleUp(ctx, want); err != nil {
		return err
	}
	if err := c.ensureProxies(ctx); err != nil {
		return err
	}
	if err := r.to(ctx, core.DeployHealthy, fmt.Sprintf("%d replica member(s) run the new version.", len(c.members)-1)); err != nil {
		return err
	}
	if err := r.beginSwitch(ctx); err != nil {
		return err
	}
	// From here on the primary changes; a cancel must not cut that short.
	sctx := context.WithoutCancel(ctx)
	if err := c.replacePrimary(sctx); err != nil {
		return err
	}
	if c.deferred {
		c.late = true
		r.event(sctx, "", "The primary now publishes on its node's mesh address; starting the members on other nodes.")
		c.wait = sctx
		if err := c.replaceReplicas(sctx); err != nil {
			return err
		}
		if err := c.scaleUp(sctx, want); err != nil {
			return err
		}
		if err := c.ensureProxies(sctx); err != nil {
			return err
		}
	}
	if err := c.returnToPreferred(sctx); err != nil {
		return err
	}
	if err := c.evacuate(sctx); err != nil {
		return err
	}
	if err := c.dropStaleProxies(sctx); err != nil {
		return err
	}
	if err := r.to(sctx, core.DeployLive, "Deployment is live."); err != nil {
		return err
	}
	r.supersede(sctx, "")
	return nil
}

// load reads the members and sorts the running instances: those of a member, the proxies,
// the instances of a database that ran as a single copy (legacy: no member rows yet), and
// extra ones (a second copy of a member or proxy, or of a removed member) that must go.
func (c *cluster) load(ctx context.Context) (legacy, extra []*core.Instance, err error) {
	r := c.r
	ms, err := r.os.DBMembers(ctx, r.svc.ID, r.env.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("could not load the database members: %w", err)
	}
	for i := range ms {
		m := ms[i]
		c.members[m.Ordinal] = &m
		if err := c.node(ctx, m.NodeID); err != nil {
			return nil, nil, fmt.Errorf("member %d: %w", m.Ordinal, err)
		}
	}
	for _, i := range r.oldPtrs(r.old) {
		switch {
		case i.Member == databases.ProxyMember:
			if c.proxies[i.NodeID] != nil {
				extra = append(extra, i)
			} else {
				c.proxies[i.NodeID] = i
			}
		case len(c.members) == 0:
			legacy = append(legacy, i)
		case c.members[i.Member] == nil || c.inst[i.Member] != nil || c.members[i.Member].NodeID != i.NodeID:
			extra = append(extra, i)
		default:
			c.inst[i.Member] = i
		}
	}
	if len(legacy) > 1 {
		return nil, nil, fmt.Errorf("%d copies of the database are running; a single-copy database must run once before it can be replicated", len(legacy))
	}
	extra = append(extra, r.oldPtrs(r.leftovers)...)
	return legacy, extra, nil
}

func (c *cluster) node(ctx context.Context, id string) error {
	if _, ok := c.nodes[id]; ok {
		return nil
	}
	n, err := c.r.o.store.System().Node(ctx, id)
	if err != nil {
		return fmt.Errorf("could not load node %s (its volume is there): %w", id, err)
	}
	c.nodes[id] = *n
	return nil
}

// stopUnowned stops instances that belong to no member or proxy slot (they may hold a
// member's volume, so nothing starts while one may run).
func (c *cluster) stopUnowned(ctx context.Context, insts []*core.Instance) error {
	if len(insts) == 0 {
		return nil
	}
	r := c.r
	for _, i := range insts {
		r.o.unkeep(i.ID)
	}
	r.event(ctx, "", fmt.Sprintf("Stopping %d earlier instance(s) of the database that belong to no member.", len(insts)))
	if err := r.drain(ctx, insts); err != nil {
		return err
	}
	if err := r.stopOld(insts); err != nil {
		return fmt.Errorf("an earlier instance could not be stopped, so no member was started (two copies never share a member's volume): %w", err)
	}
	return nil
}

// drain takes instances out of the routes.
func (r *run) drain(ctx context.Context, insts []*core.Instance) error {
	var changes []weightChange
	for _, i := range insts {
		if i.State == core.InstanceHealthy {
			changes = append(changes, weightChange{i, 0, core.InstanceDraining})
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return r.applyRoutes(ctx, changes)
}

// migrate turns a database that ran as a single copy into member 0 on the same volume and
// node. The container must be recreated as a member, so clients wait for one restart.
func (c *cluster) migrate(ctx context.Context, legacy []*core.Instance) error {
	r := c.r
	old := legacy[0]
	if err := c.node(ctx, old.NodeID); err != nil {
		return err
	}
	if err := c.pull(ctx, c.nodes[old.NodeID]); err != nil {
		return err
	}
	m := &core.DBMember{OrgID: r.dep.OrgID, ServiceID: r.svc.ID, EnvironmentID: r.env.ID, Ordinal: 0, NodeID: old.NodeID, Role: core.DBPrimary, CreatedAt: r.now()}
	if err := r.os.PutDBMember(ctx, m); err != nil {
		return fmt.Errorf("could not record the database member: %w", err)
	}
	c.members[0] = m
	r.event(ctx, "", "The database becomes member 0 of a replicated cluster on its own volume. This needs one restart: clients are disconnected until it is up again. Later deployments switch members over without interrupting clients.")
	c.inst[0] = old
	cctx := context.WithoutCancel(ctx) // stopped: it must be started again
	if err := c.stopMember(cctx, 0); err != nil {
		return err
	}
	return c.startMember(cctx, 0, false)
}

// bootstrap creates member 0, the primary of a new database.
func (c *cluster) bootstrap(ctx context.Context) error {
	r := c.r
	var prefer []string
	var strictVolumePin bool
	if pin := r.pinnedNode(); pin != "" {
		prefer = []string{pin} // the external port is reserved there
	} else if pin, err := r.volumeNode(ctx); err != nil {
		return err
	} else if pin != "" {
		prefer = []string{pin} // volumes of an earlier attempt or a restored backup
		strictVolumePin = true
	}
	node, err := c.placeMode(ctx, prefer, strictVolumePin)
	if err != nil {
		return err
	}
	m := &core.DBMember{OrgID: r.dep.OrgID, ServiceID: r.svc.ID, EnvironmentID: r.env.ID, Ordinal: 0, NodeID: node.ID, Role: core.DBPrimary, CreatedAt: r.now()}
	if err := r.os.PutDBMember(ctx, m); err != nil {
		return fmt.Errorf("could not record the database member: %w", err)
	}
	c.members[0] = m
	c.placed[0] = true
	return c.startMember(ctx, 0, false)
}

// place picks the node of a new member: one of prefer, else a node without a member, else any.
func (c *cluster) place(ctx context.Context, prefer []string) (core.Node, error) {
	return c.placeMode(ctx, prefer, false)
}

func (c *cluster) placeMode(ctx context.Context, prefer []string, strict bool) (core.Node, error) {
	r := c.r
	ctx = scheduler.WithExisting(ctx, c.stayingNodes()) // region-first around the members that stay
	try := func(only []string) (core.Node, error) {
		if len(r.only) > 0 {
			if only == nil {
				only = r.only
			} else {
				only = slices.DeleteFunc(slices.Clone(only), func(n string) bool { return !slices.Contains(r.only, n) })
				if len(only) == 0 {
					return core.Node{}, errors.New("no candidate node has the image")
				}
			}
		}
		var nodes []core.Node
		var err error
		if p, ok := r.o.placer.(ReservingPlacer); ok {
			var consume func(string, func() error) (bool, error)
			nodes, consume, err = p.ReservePlace(ctx, 1, r.svc.Resources, only, nil, false)
			if err == nil {
				r.mu.Lock()
				r.reservations = append(r.reservations, consume)
				r.mu.Unlock()
			}
		} else {
			nodes, err = r.o.placer.Place(ctx, 1, r.svc.Resources.MemoryRequest(), only)
		}
		if err != nil {
			return core.Node{}, err
		}
		c.nodes[nodes[0].ID] = nodes[0]
		return nodes[0], nil
	}
	if len(prefer) > 0 {
		n, err := try(prefer)
		if err == nil {
			return n, nil
		}
		if strict {
			return core.Node{}, fmt.Errorf("volumes are pinned to node %s, which is not schedulable: %w", prefer[0], err)
		}
	}
	all, err := r.o.store.System().ListNodes(ctx)
	if err != nil {
		return core.Node{}, fmt.Errorf("could not list nodes: %w", err)
	}
	used := map[string]bool{}
	for _, m := range c.members {
		used[m.NodeID] = true
	}
	// Members on other nodes reach each other over the mesh, so nodes with a mesh address come
	// first; one without can only hold a member the others never need to dial.
	var meshed, free []string
	for _, n := range all {
		// The placer takes a listed node for one the member is bound to, so nodes that get no new
		// data are left out here.
		if used[n.ID] || n.Cordoned || n.Ephemeral || n.OfflineState != core.NodeInService {
			continue
		}
		free = append(free, n.ID)
		if n.BackendIP != "" && !core.LoopbackBackend(n.BackendIP) {
			meshed = append(meshed, n.ID)
		}
	}
	for _, cand := range [][]string{meshed, free} {
		if len(cand) > 0 {
			if n, err := try(cand); err == nil {
				if len(meshed) > 0 && !slices.Contains(meshed, n.ID) {
					r.event(ctx, "", fmt.Sprintf("Warning: no node with a mesh address can run another database member, so it runs on node %s, which has none; the other members cannot reach it, so it never becomes the primary.", nodeName(n)))
				}
				return n, nil
			}
		}
	}
	n, err := try(nil)
	if err != nil {
		return core.Node{}, fmt.Errorf("no node can run another database member: %w", err)
	}
	if used[n.ID] {
		r.event(ctx, "", fmt.Sprintf("Warning: no other node can run a database member, so node %s runs two; the database does not survive the loss of that node.", nodeName(n)))
	}
	return n, nil
}

// reserve checks that node can run an instance with res now (it may be offline or full) and
// holds the capacity until the instance is recorded. replace: instances it takes over from.
func (c *cluster) reserve(ctx context.Context, node string, res core.Resources, replace []string) (core.Node, error) {
	r := c.r
	var nodes []core.Node
	var err error
	if p, ok := r.o.placer.(ReservingPlacer); ok {
		var consume func(string, func() error) (bool, error)
		nodes, consume, err = p.ReservePlace(ctx, 1, res, []string{node}, replace, false)
		if err == nil {
			r.mu.Lock()
			r.reservations = append(r.reservations, consume)
			r.mu.Unlock()
		}
	} else {
		nodes, err = r.o.placer.Place(ctx, 1, res.MemoryRequest(), []string{node})
	}
	if err != nil {
		if node == r.pinnedNode() {
			return core.Node{}, fmt.Errorf("external access keeps this database on node %s (its port is reserved there), which cannot run it now: %w", node, err)
		}
		return core.Node{}, fmt.Errorf("node %s cannot run it now (its volume is there): %w", node, err)
	}
	c.nodes[node] = nodes[0]
	return nodes[0], nil
}

// pull prepares node for members: the environment network and the database image.
func (c *cluster) pull(ctx context.Context, node core.Node) error { return c.r.prepare(ctx, node) }

// pullProxy prepares node for a proxy: the network and the proxy image.
func (c *cluster) pullProxy(ctx context.Context, node core.Node) error {
	r := c.r
	img := databases.ProxyImage(c.kind)
	if c.pulled[node.ID+"|"+img] {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, r.o.cfg.RunTimeout)
	defer cancel()
	if _, err := r.o.call(cctx, node.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Network{Network: &agentpb.EnsureNetwork{
		Name:   networkName(r.env.ID),
		Labels: map[string]string{"berth.org": r.dep.OrgID, "berth.project": r.svc.ProjectID, "berth.env": r.env.ID},
	}}}); err != nil {
		return fmt.Errorf("could not create the environment network on node %s: %w", node.ID, err)
	}
	pctx, pcancel := context.WithTimeout(ctx, r.o.cfg.PullTimeout)
	defer pcancel()
	r.logf(ctx, "Pulling %s on node %s…", img, nodeName(node))
	if _, err := r.callLogged(pctx, node.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Pull{Pull: &agentpb.PullImage{Image: img, Progress: true}}}, ""); err != nil {
		return fmt.Errorf("could not pull %s on node %s: %w", img, node.ID, err)
	}
	c.pulled[node.ID+"|"+img] = true
	return nil
}

// extNode is the node whose instance publishes the database's external ports: where they are
// reserved, else the primary's node.
func (c *cluster) extNode() string {
	if c.r.ext == nil {
		return ""
	}
	if n := c.r.pinnedNode(); n != "" {
		return n
	}
	if p := c.members[c.primary()]; p != nil {
		return p.NodeID
	}
	return ""
}

// startMember starts member m's container on its node and volume with the member's role,
// waits until it is healthy, routes it, and waits until it is ready (a replica streams from
// the primary). reseed discards a replica's data first.
func (c *cluster) startMember(ctx context.Context, m int, reseed bool) error {
	r := c.r
	mem := c.members[m]
	if err := r.checkEnv(ctx); err != nil {
		return err
	}
	if !c.placed[m] {
		if _, err := c.reserve(c.memberCtx(ctx, m), mem.NodeID, r.svc.Resources, c.stoppedIDs()); err != nil {
			return fmt.Errorf("database member %d: %w", m, err)
		}
	}
	delete(c.placed, m)
	node := c.nodes[mem.NodeID]
	if err := c.pull(ctx, node); err != nil {
		return err
	}
	if c.inst[m] != nil {
		return fmt.Errorf("member %d is still running", m)
	}
	for _, p := range r.o.pendingCleanup(r.svc.ID, r.env.ID) {
		if strings.HasSuffix(p, " on node "+mem.NodeID) {
			return fmt.Errorf("container %s of this database could not be stopped yet, so database member %d does not start next to it (two copies never share a member's volume); deploy again once the node is reachable", p, m)
		}
	}
	fresh := reseed || mem.Role == core.DBSyncing
	env := r.env_()
	maps.Copy(env, databases.MemberEnv(r.svc.Slug, m, mem.Role, c.primary(), reseed))
	// Panel-owned: a service variable of the same name never sets it. Sized by the target
	// count, so a member that becomes primary later in a resize carries the setting too.
	delete(env, databases.EnvMinReplicas)
	maps.Copy(env, databases.QuorumEnv(c.kind, r.svc.Replicas))
	maps.Copy(env, databases.RedisMemoryEnv(c.kind, r.svc.Resources.MemoryMB))
	// A token that tells this start apart from Docker restarting the same container later
	// (postgresMemberScript, databases.ReseedGuard).
	env[databases.EnvStartToken] = ids.Random(16)
	if c.kind == "postgres" {
		// The data directory: the version's, or an older database's own PGDATA under the mount.
		user := env[databases.EnvPGDATA]
		delete(env, databases.EnvPGDATA)
		data, ignored := databases.MemberDataEnv(r.svc, user)
		maps.Copy(env, data)
		if ignored {
			r.event(ctx, "", fmt.Sprintf("The PGDATA variable is ignored: Berth keeps this database's data in %s, on its volume.", data[databases.EnvPGDATA]))
		}
	}
	aliases := memberAliases(r.svc, m)
	var vols []*agentpb.VolumeMount
	for _, v := range r.svc.Volumes {
		vols = append(vols, &agentpb.VolumeMount{Name: databases.MemberVolume(r.volumeName(v.Name), m), MountPath: v.MountPath})
	}
	spec := instanceSpec{image: r.image, command: databases.MemberCommandFor(r.svc), aliases: aliases, member: m, volumes: vols,
		auth: r.registryAuth(), resources: r.svc.Resources, pin: m == 0,
		external: !databases.UsesProxy(c.kind) && mem.NodeID == c.extNode()}
	if c.kind == "libsql" {
		files, err := c.libsqlFiles(ctx, m)
		if err != nil {
			return fmt.Errorf("database member %d: %w", m, err)
		}
		// The script is the whole startup: it re-enters the image's wrapper itself.
		spec.files, spec.execCommand = files, true
		// Any member may become the primary, so each publishes the replication port.
		spec.extraPorts = []int32{databases.LibSQLReplicationPort}
	}
	r.logf(ctx, "Starting database member %d (%s) on node %s.", m, roleName(mem.Role), nodeName(node))
	inst, err := r.startInstance(ctx, node, env, spec)
	if err == nil {
		timeout := time.Duration(0)
		hctx := ctx
		if fresh {
			timeout = memberSyncTimeout // a Postgres replica copies the primary before it listens
			// A cancel stops waiting for the copy; the half-copied member is stopped with the run.
			if c.wait != nil {
				var cancel context.CancelCauseFunc
				hctx, cancel = context.WithCancelCause(ctx)
				stop := context.AfterFunc(c.wait, func() { cancel(context.Cause(c.wait)) })
				defer stop()
				defer cancel(nil)
			}
		}
		err = r.healthWithin(hctx, inst, timeout)
	}
	if err != nil {
		return fmt.Errorf("database member %d: %w", m, err)
	}
	if err := c.serve(ctx, inst); err != nil {
		return err
	}
	c.inst[m] = inst
	c.current[m] = true
	if err := c.eng.joined(ctx, c, m, fresh); err != nil {
		return fmt.Errorf("database member %d could not join the cluster: %w", m, err)
	}
	timeout := memberReadyTimeout
	if fresh {
		timeout = memberSyncTimeout
	}
	return c.waitReady(ctx, m, timeout)
}

func roleName(r core.DBRole) string {
	if r == core.DBSyncing {
		return "new replica"
	}
	return string(r)
}

// serve routes a healthy new instance and marks it serving: it replaced an instance that is
// already stopped, so a later failure of this deployment keeps it.
func (c *cluster) serve(ctx context.Context, inst *core.Instance) error {
	r := c.r
	r.journalServing([]*core.Instance{inst})
	r.mu.Lock()
	r.serving[inst.ID] = true
	r.mu.Unlock()
	return r.applyRoutes(ctx, []weightChange{{inst, 100, core.InstanceHealthy}})
}

// stopMember takes member m's running container out of the routes and stops it.
func (c *cluster) stopMember(ctx context.Context, m int) error {
	r := c.r
	inst := c.inst[m]
	if inst == nil {
		return nil
	}
	if err := r.drain(ctx, []*core.Instance{inst}); err != nil {
		return err
	}
	if err := r.stopOld([]*core.Instance{inst}); err != nil {
		return fmt.Errorf("database member %d could not be stopped, so it was not replaced (two copies never share its volume): %w", m, err)
	}
	delete(c.inst, m)
	delete(c.current, m)
	return nil
}

// stoppedIDs are the instances this deployment stopped (their capacity is free again).
func (c *cluster) stoppedIDs() []string {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	return slices.Sorted(maps.Keys(c.r.stopped))
}

// control runs a DatabaseControl operation in inst's container.
func (c *cluster) control(ctx context.Context, inst *core.Instance, op, target, position string) (*agentpb.DatabaseControlResult, error) {
	return c.controlMembers(ctx, inst, op, target, position, c.aliases())
}

func databaseControlTimeout(op string) time.Duration {
	switch op {
	case "clone":
		return 2*time.Hour + time.Minute
	case "rs_sync":
		return 6 * time.Minute
	case "proxy_route":
		return proxyRouteWait
	default:
		return controlTimeout
	}
}

// controlMembers is control with the member list the operation acts on (MongoDB's rs_sync
// drops a leaving member from it).
func (c *cluster) controlMembers(ctx context.Context, inst *core.Instance, op, target, position string, members []string) (*agentpb.DatabaseControlResult, error) {
	if inst == nil {
		return nil, fmt.Errorf("%s: the container is not running", op)
	}
	cctx, cancel := context.WithTimeout(ctx, databaseControlTimeout(op))
	defer cancel()
	res, err := c.r.o.call(cctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseControl{DatabaseControl: &agentpb.DatabaseControl{
		ContainerId: inst.ContainerID, InstanceId: inst.ID, OrgId: inst.OrgID, ServiceId: inst.ServiceID, EnvironmentId: inst.EnvironmentID,
		Kind: c.kind, Op: op, Target: target, Members: members, Position: position,
	}}})
	if err != nil {
		return nil, fmt.Errorf("%s on instance %s: %w", op, inst.ID, err)
	}
	if res.GetDatabaseControl() == nil {
		return &agentpb.DatabaseControlResult{}, nil
	}
	return res.GetDatabaseControl(), nil
}

// status reads member m's replication state.
func (c *cluster) status(ctx context.Context, m int) (*agentpb.DatabaseControlResult, error) {
	return c.control(ctx, c.inst[m], "status", "", "")
}

// waitReady polls member m until it reports ready in its role.
func (c *cluster) waitReady(ctx context.Context, m int, timeout time.Duration) error {
	r := c.r
	want := "replica"
	if c.members[m].Role == core.DBPrimary {
		want = "primary"
	}
	deadline := r.now().Add(timeout)
	var last, seen string
	changed := r.now()
	for {
		st, err := c.status(ctx, m)
		switch {
		case err != nil:
			last = err.Error()
		case st.GetRole() == want && st.GetReady():
			if want == "replica" {
				r.logf(ctx, "Database member %d streams from the primary (lag %d).", m, st.GetLag())
			}
			return nil
		default:
			last = fmt.Sprintf("role %s, ready %t", st.GetRole(), st.GetReady())
		}
		// A copy in progress moves its position or bytes left; one that cannot reach the primary
		// does not.
		if state := fmt.Sprintf("%s|%s|%d", last, st.GetPosition(), st.GetLag()); state != seen {
			seen, changed = state, r.now()
		}
		if !r.now().Before(deadline) {
			return fmt.Errorf("database member %d was not ready as %s within %s (%s)", m, want, timeout, last)
		}
		if timeout > memberStallTimeout && reportsSyncProgress(c.kind) && !r.now().Before(changed.Add(memberStallTimeout)) {
			r.logf(ctx, "Database member %d made no replication progress for %s (%s); check that it can reach the primary %s.", m, memberStallTimeout, last, c.alias(c.primary()))
			return fmt.Errorf("database member %d made no replication progress for %s (%s): it may not reach the primary", m, memberStallTimeout, last)
		}
		if c.wait != nil && c.wait.Err() != nil {
			return fmt.Errorf("database member %d is left %s, not yet ready: %w", m, last, context.Cause(c.wait))
		}
		if err := r.o.cfg.Sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

// reportsSyncProgress: kinds whose status moves while a replica copies the primary (Redis's
// bytes left, Postgres's replay position). A MongoDB initial sync shows no progress there.
func reportsSyncProgress(kind string) bool { return kind == "redis" || kind == "postgres" }

// setPrimary records member to as the primary (every other member becomes a replica).
func (c *cluster) setPrimary(ctx context.Context, to int) error {
	r := c.r
	if err := r.os.SetDBPrimary(ctx, r.svc.ID, r.env.ID, to); err != nil {
		return fmt.Errorf("could not record the new primary: %w", err)
	}
	for o, m := range c.members {
		// As the store does: only the old primary is demoted; a member waiting to be copied again
		// (the stranded old primary of a forced promotion) stays so.
		if o == to {
			m.Role = core.DBPrimary
		} else if m.Role == core.DBPrimary {
			m.Role = core.DBReplica
		}
	}
	r.event(ctx, "", fmt.Sprintf("Database member %d is the primary.", to))
	return nil
}

// scaleDown removes the highest members beyond want, never the primary. Their volumes stay on
// their nodes (a member added later starts from a fresh copy).
func (c *cluster) scaleDown(ctx context.Context, want int) error {
	r := c.r
	ords := c.ordinals()
	slices.Reverse(ords)
	for _, o := range ords {
		if c.inRegion() <= want {
			return nil
		}
		if c.members[o].Role == core.DBPrimary || c.outside(o) { // outside members go in evacuate
			continue
		}
		if err := c.eng.leaving(ctx, c, o); err != nil {
			return fmt.Errorf("database member %d could not leave the cluster: %w", o, err)
		}
		if err := c.stopMember(ctx, o); err != nil {
			return err
		}
		if err := r.os.DeleteDBMember(ctx, r.svc.ID, r.env.ID, o); err != nil {
			return fmt.Errorf("could not remove database member %d: %w", o, err)
		}
		r.event(ctx, "", fmt.Sprintf("Removed database member %d; its volume stays on node %s.", o, c.members[o].NodeID))
		delete(c.members, o)
	}
	return nil
}

// replaceReplicas recreates every replica (and member left syncing by an earlier deployment)
// with this version, one at a time.
func (c *cluster) replaceReplicas(ctx context.Context) error {
	for _, o := range c.ordinals() {
		if c.members[o].Role == core.DBPrimary || c.current[o] || c.outside(o) { // never restarted: evacuate removes it
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if (c.kind == "libsql" || c.stranded(o)) && !c.r.o.connected(c.members[o].NodeID) {
			// After a failover the old primary's node is away: the others keep serving, and the
			// next deployment once it is back copies the primary to it again.
			c.r.event(ctx, "", fmt.Sprintf("Database member %d is on node %s, which is not connected; it is replaced by a later deployment.", o, nodeName(c.nodes[c.members[o].NodeID])))
			continue
		}
		if node := c.members[o].NodeID; !c.reaches(node) {
			if err := c.deferRemote(ctx, fmt.Sprintf("Database member %d", o), node); err != nil {
				return err
			}
			continue
		}
		if err := c.replace(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

// replace recreates replica m on its volume. A replica that does not catch up (it diverged
// from the primary) is copied again from the primary.
func (c *cluster) replace(ctx context.Context, m int) error {
	cctx := context.WithoutCancel(ctx) // a member stopped must be started again
	if c.kind == "mongodb" {
		if err := c.recoverPrimary(cctx); err != nil {
			return err
		}
		if m == c.primary() {
			return errors.New("MongoDB elected this member primary; retry deployment before replacing it")
		}
	}
	syncing := c.members[m].Role == core.DBSyncing
	if c.kind == "libsql" && c.inst[m] != nil && !syncing {
		// A former primary (promoted away from while its node was offline) may hold writes the
		// new primary never received: it copies the primary again instead of resuming.
		st, err := c.status(cctx, m)
		switch {
		case err != nil:
			// Unknown is not safe to resume from: copying again only costs time.
			c.r.event(ctx, "", fmt.Sprintf("Database member %d did not report its role; it copies the current primary's data again.", m))
			syncing = true
		case st.GetRole() == "primary":
			c.r.event(ctx, "", fmt.Sprintf("Database member %d still ran as a primary; it copies the current primary's data again, and writes it took after the failover are discarded.", m))
			syncing = true
		}
	}
	if err := c.stopMember(cctx, m); err != nil {
		return err
	}
	err := c.startMember(cctx, m, syncing)
	if err == nil {
		return c.markReplica(cctx, m)
	}
	if errors.Is(err, errServiceDeleting) || c.inst[m] == nil || c.wait != nil && c.wait.Err() != nil {
		return err
	}
	c.r.event(ctx, "", fmt.Sprintf("Database member %d did not catch up with the primary (%s). Copying the primary's data to it again.", m, c.r.red.String(err.Error())))
	if err := c.stopMember(cctx, m); err != nil {
		return err
	}
	if err := c.startMember(cctx, m, true); err != nil {
		return err
	}
	return c.markReplica(cctx, m)
}

func (c *cluster) markReplica(ctx context.Context, m int) error {
	mem := c.members[m]
	if mem.Role != core.DBSyncing {
		return nil
	}
	mem.Role = core.DBReplica
	if err := c.r.os.PutDBMember(ctx, mem); err != nil {
		return fmt.Errorf("could not record database member %d: %w", m, err)
	}
	return nil
}

// scaleUp adds members until there are want.
func (c *cluster) scaleUp(ctx context.Context, want int) error {
	r := c.r
	for c.inRegion() < want {
		if err := ctx.Err(); err != nil {
			return err
		}
		o := 0
		for c.members[o] != nil {
			o++
		}
		if o >= databases.MaxOrdinal {
			return errors.New("no free member ordinal")
		}
		// Before placing: a reservation made now would be held twice once the member is added.
		if c.primaryRepublishes() {
			c.deferMembers(ctx)
			return nil
		}
		node, err := c.place(ctx, nil)
		if err != nil {
			return err
		}
		if !c.reaches(node.ID) {
			return c.deferRemote(ctx, "A new database member", node.ID)
		}
		m := &core.DBMember{OrgID: r.dep.OrgID, ServiceID: r.svc.ID, EnvironmentID: r.env.ID, Ordinal: o, NodeID: node.ID, Role: core.DBSyncing, CreatedAt: r.now()}
		if err := r.os.PutDBMember(ctx, m); err != nil {
			return fmt.Errorf("could not record the database member: %w", err)
		}
		c.members[o] = m
		c.placed[o] = true
		r.event(ctx, "", fmt.Sprintf("Adding database member %d on node %s; it copies the primary's data first.", o, nodeName(node)))
		if err := c.startMember(context.WithoutCancel(ctx), o, true); err != nil {
			return err
		}
		if err := c.markReplica(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

// proxyNodes are the nodes that run a proxy: every member's node, and the node of the
// external ports. None in forwarder mode: the agents forward the slug, and the dataplane of the
// external-port node serves the TLS port (serveExternal).
func (c *cluster) proxyNodes() []string {
	if c.forwarder {
		return nil
	}
	set := map[string]bool{}
	for _, m := range c.members {
		set[m.NodeID] = true
	}
	if n := c.extNode(); n != "" {
		set[n] = true
	}
	// No proxy starts outside the deployment regions; those there go with their members. In
	// keep mode the members stay, and so do their proxies.
	maps.DeleteFunc(set, func(n string, _ bool) bool { return c.proxyOutside(context.Background(), n) })
	return slices.Sorted(maps.Keys(set))
}

// ensureProxies keeps existing client sessions unless the published port bindings change or the
// proxy runs an older configuration. It runs before the switchover, so every proxy that serves
// clients during it, including one kept on a node whose members were removed, has the current
// configuration.
func (c *cluster) ensureProxies(ctx context.Context) error {
	if !databases.UsesProxy(c.kind) {
		return nil
	}
	r := c.r
	c.forwarder = c.useForwarder(ctx)
	holds, err := r.os.ExternalHolds(ctx, r.svc.ID)
	if err != nil {
		return err
	}
	// Replaced proxies drain together once every node has its new proxy.
	var retiring []*core.Instance
	var skipped []error // pulls that failed on a node whose clients have another proxy
	nodes := c.proxyNodes()
	for id, p := range c.proxies {
		if slices.Contains(nodes, id) {
			continue
		}
		published := slices.ContainsFunc(holds, func(h store.ExternalHold) bool { return h.InstanceID == p.ID })
		if published && c.forwarder {
			r.event(ctx, "", fmt.Sprintf("The database proxy on node %s published the external TLS port; the agent's dataplane serves it from now on, so external clients reconnect once.", nodeName(core.Node{ID: id, Name: c.nodes[id].Name})))
		}
		if published && c.forwarder {
			// Its clients reconnect through the forwarder now: the gateway, KV and queue member
			// lists must already name the members this deployment started, and the switchover
			// right after must not wait for that push again while those clients reconnect (they
			// would land on the old primary and be closed a second time).
			r.o.backendsChangedWait(ctx, r.os, r.svc, r.env.ID, 0)
			c.pushed = c.memberSig()
		}
		if published {
			// Retained internal entry points keep their sessions, but a published listener
			// outside the desired nodes must close even if replacement later fails.
			if err := r.drain(ctx, []*core.Instance{p}); err != nil {
				return err
			}
			if err := r.stopOld([]*core.Instance{p}); err != nil {
				return fmt.Errorf("the retained database proxy's external port could not be closed: %w", err)
			}
			delete(c.proxies, id)
			continue
		}
		if c.forwarder {
			r.event(ctx, "", fmt.Sprintf("The database proxy on node %s is retired: the agents on every node of the environment forward the database themselves. Its clients reconnect once through the agent forwarder.", nodeName(core.Node{ID: id, Name: c.nodes[id].Name})))
			retiring = append(retiring, p)
			delete(c.proxies, id)
			continue
		}
		why, err := c.proxyOutdated(ctx, p)
		if err != nil {
			return err
		}
		if why == "" {
			continue
		}
		r.event(ctx, "", fmt.Sprintf("The database proxy kept on node %s is stopped: %s. Its client connections are closed once and reconnect through the other proxies.", nodeName(core.Node{ID: id, Name: c.nodes[id].Name}), why))
		retiring = append(retiring, p)
		delete(c.proxies, id)
	}
	if c.forwarder {
		// Right after the proxy that published it stopped, so external clients are refused
		// as briefly as possible.
		if err := c.serveExternal(ctx); err != nil {
			return err
		}
	}
	for _, id := range nodes {
		old := c.proxies[id]
		bindingMatches := true
		wantsPort := r.ext != nil && id == c.extNode()
		foundPort := false
		// The published port is the proxy's TLS-only listener.
		externalPort := databases.ExternalTLSPort(c.kind)
		for _, h := range holds {
			if old == nil || h.InstanceID != old.ID {
				continue
			}
			foundPort = true
			if !wantsPort || h.Port != r.ext.Port || h.ContainerPort != externalPort {
				bindingMatches = false
			}
		}
		if wantsPort && !foundPort {
			bindingMatches = false
		}
		if wantsPort && old != nil {
			// A certificate that must change (host, expiry) replaces the proxy below, and the
			// replacement's start issues it; here nothing is written and no key is unsealed.
			node, err := r.o.store.System().Node(ctx, id)
			if err != nil {
				return err
			}
			if r.externalCertStale(*node) {
				bindingMatches = false
			} else {
				res, err := c.control(ctx, old, "external_tls_config", "", "")
				if err != nil {
					return fmt.Errorf("could not verify external TLS proxy settings: %w", err)
				}
				if res.GetPosition() != r.externalTLSFingerprintWant(ctx) {
					bindingMatches = false
				}
			}
		}
		// A proxy created before its node joined the mesh is published on loopback, so the
		// east-west proxies of other nodes skip it and the slug does not resolve there.
		loopback := false
		if old != nil && bindingMatches {
			if err := c.node(ctx, id); err != nil {
				return err
			}
			n := c.nodes[id]
			loopback = NeedsMigration(*old, &n)
		}
		outdated, why := false, ""
		if old != nil && bindingMatches && !loopback {
			why, err = c.proxyOutdated(ctx, old)
			if err != nil {
				return err
			}
			outdated = why != ""
		}
		if old != nil && bindingMatches && !outdated && !loopback {
			if err := c.serve(ctx, old); err != nil {
				return err
			}
			continue
		}
		// A new proxy whose node cannot resolve the primary never passes its health check
		// ("no server available"), so it starts once the primary is republished.
		if !c.reaches(id) {
			if err := c.deferRemote(ctx, "The database proxy", id); err != nil {
				return err
			}
			continue
		}
		var replace []string
		if old := c.proxies[id]; old != nil {
			replace = []string{old.ID}
		}
		node, err := c.reserve(c.proxyCtx(ctx), id, databases.ProxyResources(c.kind), replace)
		if err != nil {
			return fmt.Errorf("database proxy: %w", err)
		}
		if err := c.pullProxy(ctx, node); err != nil {
			// Nothing was stopped yet: a proxy that already runs here, or the other nodes'
			// proxies, keep serving rather than failing the whole deployment.
			if c.skipProxy(ctx, node, c.proxies[id], bindingMatches, loopback, why, err) {
				skipped = append(skipped, err)
				continue
			}
			return err
		}
		// Announced once the image is there: a failed pull keeps the old proxy (skipProxy).
		if loopback {
			r.event(ctx, "", fmt.Sprintf("The database proxy on node %s is published on %s, which other nodes cannot reach; it is replaced on the node's mesh address and its client connections are closed once.", nodeName(core.Node{ID: id, Name: c.nodes[id].Name}), old.BackendAddr))
		}
		if outdated {
			msg := "The database proxy on node %s is replaced (%s); its client connections are closed once and must reconnect."
			if _, _, pause := c.holdOp(); pause && c.legacyProxy[old.ID] {
				msg = "The database proxy on node %s is replaced (%s); the new one starts first, the old one is paused so running queries finish, then stopped, and its idle client connections reconnect once."
			} else if c.legacyProxy[old.ID] {
				msg = "The database proxy on node %s is replaced (%s); the new one starts first, then the old one stops and its client connections reconnect once."
			}
			if id == c.extNode() {
				msg = "The database proxy on node %s is replaced (%s); it owns the published port, so external connections are closed and refused until the new proxy is healthy."
			}
			r.event(ctx, "", fmt.Sprintf(msg, nodeName(core.Node{ID: id, Name: c.nodes[id].Name}), why))
		}
		old = c.proxies[id]
		external := id == c.extNode()
		cctx := ctx
		if external {
			// The old proxy owns the published port, so it stops before its replacement
			// starts. Make sure the replacement can start at all first: on a node that cannot
			// enforce the allowlist or run container files, stopping the old proxy would take
			// the database down for its internal clients too, with nothing to replace it.
			if err := r.externalPreflight(node); err != nil {
				return fmt.Errorf("database proxy on node %s: %w", id, err)
			}
		}
		if old != nil && external {
			cctx = context.WithoutCancel(ctx)
			if err := r.drain(cctx, []*core.Instance{old}); err != nil {
				return err
			}
			held := c.quiesce(cctx, []*core.Instance{old})
			if err := r.stopOld([]*core.Instance{old}); err != nil {
				c.release(cctx, held)
				return fmt.Errorf("the database proxy on node %s could not be stopped: %w", id, err)
			}
			old = nil
		}
		env := databases.ProxySecretEnv(c.kind, r.env_())
		maps.Copy(env, databases.ProxyEnv(r.svc.Slug, c.primary()))
		if c.kind == "postgres" {
			env[databases.PostgresPoolModeEnv] = databases.PostgresPoolMode(r.svc)
			env[databases.PostgresMajorEnv] = strconv.Itoa(databases.PostgresMajor(r.svc))
		}
		if c.kind == "mysql" {
			ords := c.ordinals()
			parts := make([]string, len(ords))
			for i, o := range ords {
				parts[i] = strconv.Itoa(o)
			}
			if len(parts) == 0 {
				parts = []string{strconv.Itoa(c.primary())}
			}
			env[databases.MySQLMembersEnv] = strings.Join(parts, ",")
		}
		aliases := []string{r.svc.Slug}
		spec := instanceSpec{image: databases.ProxyImage(c.kind), command: databases.ProxyCommand(c.kind), aliases: aliases,
			member: databases.ProxyMember, resources: databases.ProxyResources(c.kind), external: external, execCommand: true}
		r.logf(ctx, "Starting the database proxy on node %s.", nodeName(node))
		inst, err := r.startInstance(cctx, node, env, spec)
		if err == nil {
			err = r.health(cctx, inst)
		}
		if err != nil {
			return fmt.Errorf("database proxy on node %s: %w", id, err)
		}
		if err := c.serve(cctx, inst); err != nil {
			return err
		}
		c.proxies[id] = inst
		if old != nil {
			retiring = append(retiring, old)
		}
	}
	if len(skipped) > 0 && len(c.proxies) == 0 {
		return skipped[0] // no proxy serves at all
	}
	if len(retiring) == 0 {
		return nil
	}
	return c.retire(ctx, retiring)
}

// skipProxy decides, after the proxy image could not be pulled on node, whether the deployment
// goes on without a new proxy there: the proxy already running on the node keeps serving with
// its configuration (unless its published external port must change), or, with none there and
// the node not publishing the external port, clients on it reach the other nodes' proxies. The
// event names the node and the reason. ensureProxies fails when no proxy serves at all.
func (c *cluster) skipProxy(ctx context.Context, node core.Node, old *core.Instance, bindingMatches, loopback bool, why string, err error) bool {
	r := c.r
	if old != nil && why == olderConfigReason && c.kind == "postgres" {
		// Its configuration carries the pooling mode the owner chose; like a mode that cannot
		// be verified (proxyOutdated), a mode that cannot be applied fails the deployment.
		return false
	}
	how := "Make " + databases.ProxyImage(c.kind) + " available on that node (registry access, a registry mirror, or docker load; DEPLOYMENT troubleshooting \"Deployment still uses HAProxy after an upgrade\") and deploy again."
	switch {
	case old != nil && bindingMatches:
		if serr := c.serve(ctx, old); serr != nil {
			return false
		}
		serving := "keeps serving"
		if loopback {
			serving = "stays published on " + old.BackendAddr + ", which other nodes cannot reach (only this node's clients use it)"
		}
		r.event(ctx, "", fmt.Sprintf("Warning: the database proxy on node %s could not be replaced (%s), so the proxy already running there is kept with its current configuration and %s. %s", nodeName(node), r.red.String(humanize(err)), serving, how))
		return true
	case old == nil && node.ID != c.extNode():
		r.event(ctx, "", fmt.Sprintf("Warning: no database proxy starts on node %s (%s); clients there reach the database through the proxies on the other nodes. %s", nodeName(node), r.red.String(humanize(err)), how))
		return true
	}
	return false
}

// serveExternal moves the database's external TLS port into the dataplane of its node (forwarder
// mode, §14): the port is reserved and the certificate prepared as for a proxy that publishes it,
// then the node's east-west set carries the listener (RedisRoute.external) and must be applied.
// The proxy that published the port has stopped by now (a live hold keeps the panel from listing
// the listener, so the two never compete for the port).
func (c *cluster) serveExternal(ctx context.Context) error {
	r := c.r
	id := c.extNode()
	if r.ext == nil || id == "" {
		return nil
	}
	if c.proxyOutside(ctx, id) {
		// As no proxy starts outside the deployment regions: the port is neither reserved nor
		// served on the outside primary's node (a pin there would fail every later deployment);
		// ensureProxies after the evacuation serves it on the in-region primary's node.
		return nil
	}
	node, err := r.o.store.System().Node(ctx, id)
	if err != nil {
		return err
	}
	if err := r.externalPreflight(*node); err != nil {
		return fmt.Errorf("external access on node %s: %w", nodeName(*node), err)
	}
	ports, err := r.externalPorts(ctx, *node)
	if err != nil || len(ports) == 0 {
		return err
	}
	files, err := r.externalTLS(ctx, *node, ports)
	for _, f := range files {
		clear(f.Content) // the dataplane gets the key with the node's east-west set
	}
	if err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, forwarderSyncTimeout)
	defer cancel()
	if err := r.o.forwarders().SyncEastWest(sctx, []string{id}); err != nil {
		return fmt.Errorf("the external TLS port %d could not be opened on node %s: %w", ports[0].GetHostPort(), nodeName(*node), err)
	}
	r.event(ctx, "", fmt.Sprintf("External TLS port %d is served by the agent's dataplane on node %s.", ports[0].GetHostPort(), nodeName(*node)))
	return nil
}

// proxyOutdated reports why a running proxy must be replaced ("" when it is current): it was
// started with an older configuration than the service requires, or before the agent resolver
// while its node has it now (proxy_runtime): such a container still reaches the members on other
// nodes through its node's HAProxy envproxy, which the node then keeps running for the
// environment. One replacement fixes it (the new container has the resolver); with the forwarder
// off (a rollback) nothing is reported legacy, and an agent without proxy_runtime replaces
// nothing for it. An explicit mode requires a verifiable
// configuration; legacy settings keep an unreadable proxy to preserve its client sessions.
func (c *cluster) proxyOutdated(ctx context.Context, p *core.Instance) (string, error) {
	if want := databases.ServiceProxyConfigVersion(c.r.svc); want != "" {
		res, err := c.control(ctx, p, "proxy_config", "", "")
		if err != nil {
			if c.kind == "postgres" && c.r.svc.Source.DatabasePoolMode != "" {
				return "", fmt.Errorf("cannot verify the PostgreSQL proxy pooling mode: %w", err)
			}
			c.r.event(ctx, "", "Warning: the configuration of database proxy "+p.ID+" could not be read, so it is kept and may still route clients with an older configuration (for Redis: up to about 2 s of READONLY after a switchover); the next deployment checks again. "+c.r.red.String(humanize(err)))
			return "", nil
		}
		if !databases.ProxyConfigCurrent(c.r.svc, res.GetPosition()) {
			return olderConfigReason, nil
		}
	}
	res, err := c.control(ctx, p, "proxy_runtime", "", "")
	if err != nil {
		return "", nil // an agent before proxy_runtime: nothing more to compare
	}
	if res.GetLegacyResolver() {
		if c.legacyProxy == nil {
			c.legacyProxy = map[string]bool{}
		}
		c.legacyProxy[p.ID] = true
		return legacyResolverReason, nil
	}
	return "", nil
}

// olderConfigReason is why a proxy started with another configuration is replaced.
const olderConfigReason = "it runs an older configuration"

// holdOp is how quiesce holds a retiring pooler: PgBouncer PAUSE with transaction pooling,
// ProxySQL OFFLINE_SOFT on the primary. ok is false for session pooling (PAUSE would wait for
// every client to disconnect; its sessions end at the stop anyway) and HAProxy (no hold).
func (c *cluster) holdOp() (op, target string, ok bool) {
	switch {
	case c.kind == "postgres" && databases.PostgresPoolMode(c.r.svc) != "session":
		return "proxy_pause", "", true
	case c.kind == "mysql" && c.primary() >= 0:
		return "proxy_pause", c.alias(c.primary()), true
	}
	return "", "", false
}

// legacyResolverReason is why a proxy created before the agent resolver is replaced.
const legacyResolverReason = "it was created before the agent resolver, so it still reaches the members on other nodes through its node's HAProxy envproxy and keeps that proxy running"

// quiesce lets in-flight work on the connection poolers replaced because they predate the agent
// resolver (legacyProxy) finish before they stop, with the switchover's own hold operations:
// PgBouncer PAUSE (transaction pooling: it returns once every server connection is back in the
// pool, and queries sent meanwhile wait instead of failing), ProxySQL OFFLINE_SOFT on the primary
// (no new transactions, the ones running finish). Their client connections close at the stop and
// reconnect to the proxy that replaced them. A pooler that does not answer is stopped anyway,
// with a warning. Other retirements are unchanged.
func (c *cluster) quiesce(ctx context.Context, old []*core.Instance) (held []*core.Instance) {
	op, target, ok := c.holdOp()
	if !ok {
		return nil
	}
	for _, p := range old {
		if !c.legacyProxy[p.ID] {
			continue
		}
		held = append(held, p) // a pause that timed out may still hold
		if _, err := c.control(ctx, p, op, target, ""); err != nil {
			c.r.event(ctx, "", "Warning: database proxy "+p.ID+" could not be paused before it stops, so queries still running on it are interrupted: "+c.r.red.String(humanize(err)))
		}
	}
	return held
}

// release resumes the poolers quiesce held when they could not be stopped: one left running
// paused would hang the clients still connected to it (and, through its network alias, new
// ones) until it is finally stopped. Best effort: one already stopped refuses the op.
func (c *cluster) release(ctx context.Context, held []*core.Instance) {
	_, target, _ := c.holdOp()
	for _, p := range held {
		if _, err := c.control(ctx, p, "proxy_resume", target, ""); err != nil {
			c.mayBePaused(p)
			c.r.event(ctx, "", "Warning: database proxy "+p.ID+" could not be stopped or resumed, so its clients wait until it stops: "+c.r.red.String(humanize(err)))
		}
	}
}

func (c *cluster) mayBePaused(ps ...*core.Instance) {
	for _, p := range ps {
		c.r.o.mayBePaused(p.ID)
	}
}

// retire drains old proxies (their clients finish on them while new ones reach the other
// proxies), waits one drain period for all of them and stops them.
func (c *cluster) retire(ctx context.Context, old []*core.Instance) error {
	r := c.r
	if err := r.drain(ctx, old); err != nil {
		return err
	}
	drain := time.Duration(r.svc.DrainSecs) * time.Second
	if c.forwarder {
		// Gateways and the KV proxy follow the members now; tell them, and give the re-push
		// time to land, before the proxies stop.
		r.o.backendsChangedWait(ctx, r.os, r.svc, r.env.ID, drain)
		c.pushed = c.memberSig()
	} else {
		_ = r.o.cfg.Sleep(ctx, drain)
	}
	held := c.quiesce(ctx, old)
	if err := r.stopOld(old); err != nil {
		c.release(ctx, held)
		r.event(ctx, "", "Warning: "+r.red.String(humanize(err))+" It stays out of the routes and is stopped when its node can be reached.")
	}
	return nil
}

// dropStaleProxies retains entry points after removing members.
func (c *cluster) dropStaleProxies(ctx context.Context) error {
	// A removed member's proxy may still own client sessions. Keep it as an entry point.
	for _, p := range c.proxies {
		if err := c.serve(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// stranded: member o waits to be copied again on a node that is not connected, as the old
// primary of a forced promotion does until its node returns (cluster_forced.go). Postgres and
// MySQL only; it takes part in nothing until then.
func (c *cluster) stranded(o int) bool {
	return (c.kind == "postgres" || c.kind == "mysql") && c.members[o].Role == core.DBSyncing && !c.r.o.connected(c.members[o].NodeID)
}

// liveMembers counts the members that can take part in a switchover: all but the stranded ones.
func (c *cluster) liveMembers() int {
	n := 0
	for o := range c.members {
		if !c.stranded(o) {
			n++
		}
	}
	return n
}

// replacePrimary brings the primary to this version: a switchover to a replica that runs it,
// then the old primary is recreated as a replica. A single member restarts in place while the
// proxies hold queries.
func (c *cluster) replacePrimary(ctx context.Context) error {
	r := c.r
	p := c.primary()
	if c.current[p] && !c.outside(p) {
		return nil
	}
	to, err := 0, errNoReadyReplica
	if c.liveMembers() > 1 {
		to, err = c.switchTarget(ctx)
	}
	// Without a replica to switch to (the only member, or the others wait for this primary to be
	// reachable from their nodes), the primary restarts in place.
	if errors.Is(err, errNoReadyReplica) && c.outside(p) {
		return errOutsidePrimary // never restarted in place outside the regions
	}
	if errors.Is(err, errNoReadyReplica) && (c.liveMembers() == 1 || c.deferred) {
		msg := "Restarting the only database member with the new version; the proxies hold queries until it is up."
		if c.liveMembers() > 1 {
			msg = "No replica on this version streams from the primary, so the primary restarts in place on its node's mesh address; the proxies hold queries until it is up."
		}
		if c.forwarder {
			msg = strings.Replace(msg, "the proxies hold queries until it is up", "clients reconnect through the agent forwarder once it is up", 1)
		}
		r.event(ctx, "", msg)
		if err := c.eng.hold(ctx, c); err != nil {
			var open *openTransactionsError
			if errors.As(err, &open) {
				return err // it says what was not done, and why
			}
			return fmt.Errorf("the database proxies could not hold queries, so the database was not restarted: %w", err)
		}
		err := c.stopMember(ctx, p)
		if err == nil {
			err = c.startMember(ctx, p, false)
		}
		if rerr := c.releaseHeld(ctx); rerr != nil {
			err = errors.Join(err, fmt.Errorf("the database proxies could not be released, so queries through them may still wait: %w", rerr))
		}
		return err
	}
	if err != nil {
		return err
	}
	return c.switchPrimary(ctx, p, to, c.preferenceNote(to))
}

// switchPrimary makes replica to the primary by a planned switchover and recreates the old
// primary p as a replica of this version. why, when set, is appended to the event.
func (c *cluster) switchPrimary(ctx context.Context, p, to int, why string) error {
	r := c.r
	note := c.eng.switchNote()
	if c.forwarder {
		note = forwarderNote
	}
	if c.kind == "postgres" && databases.PostgresPoolMode(r.svc) == "session" {
		note = "session-pool clients are disconnected and must reconnect and reacquire session locks."
	}
	r.event(ctx, "", fmt.Sprintf("Switching the primary over from member %d to member %d%s; %s", p, to, why, note))
	if sig := c.memberSig(); c.forwarder && sig != c.pushed {
		// The agents' trackers probe only the members the gateway, KV and queue entries list,
		// and the target may be new or have a new address in this deployment: push the lists
		// (and let them land) before it becomes the master.
		r.o.backendsChangedWait(ctx, r.os, r.svc, r.env.ID, 0)
		c.pushed = sig
	}
	if err := c.eng.switchover(ctx, c, to); err != nil {
		return fmt.Errorf("switchover to member %d: %w", to, err)
	}
	if c.primary() != to {
		return fmt.Errorf("switchover to member %d did not record it as the primary", to)
	}
	c.switched, c.switchedTo = true, to
	if c.outside(p) {
		return nil // evacuate removes it
	}
	// The old primary is a replica now: recreate it with this version.
	return c.replace(ctx, p)
}

// switchTarget picks the replica to make the primary: one of this version that streams from
// the primary. A replica in the preferred region (the first deployment region) comes first, then
// the lowest ordinal; a replica that is not ready is never chosen, whatever its region.
func (c *cluster) switchTarget(ctx context.Context) (int, error) {
	if c.preferredRegion() != "" {
		if o, err := c.readyReplica(ctx, true); err == nil {
			return o, nil
		}
	}
	return c.readyReplica(ctx, false)
}

// readyReplica is the lowest-ordinal replica of this version that streams from the primary
// (preferred: only one in the preferred region).
func (c *cluster) readyReplica(ctx context.Context, preferred bool) (int, error) {
	for _, o := range c.ordinals() {
		if c.members[o].Role != core.DBReplica || !c.current[o] || c.outside(o) || preferred && !c.inPreferred(o) {
			continue
		}
		st, err := c.status(ctx, o)
		if err == nil && st.GetRole() == "replica" && st.GetReady() {
			return o, nil
		}
	}
	return 0, errNoReadyReplica
}

// ---------- Postgres ----------

// pgEngine: PgBouncer pauses (running transactions finish, new ones wait), the old primary is
// checkpointed and stopped cleanly (which sends the standbys everything it wrote), the target
// is promoted once it has replayed that, and PgBouncer resumes against it.
type pgEngine struct{}

func (pgEngine) joined(ctx context.Context, c *cluster, m int, _ bool) error {
	if m == c.primary() {
		_, err := c.control(ctx, c.inst[m], "unfence", "", "")
		return err
	}
	return nil
}
func (pgEngine) leaving(context.Context, *cluster, int) error { return nil }
func (pgEngine) switchNote() string                           { return "the proxies hold queries meanwhile." }

// release points every proxy at the primary and resumes it; it carries on past a failing proxy
// so the others are not left paused.
func (pgEngine) release(ctx context.Context, c *cluster) error {
	var errs []error
	for _, m := range c.members {
		if m.PromotionPending {
			c.mayBePaused(c.proxyList()...)
			return errors.New("promotion outcome is unknown; proxies remain paused")
		}
	}
	target := c.alias(c.primary())
	for _, p := range c.proxyList() {
		if _, err := c.control(ctx, p, "proxy_primary", target, ""); err != nil {
			c.mayBePaused(p)
			errs = append(errs, err)
			continue
		}
		if _, err := c.control(ctx, p, "proxy_resume", "", ""); err != nil {
			c.mayBePaused(p)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e pgEngine) switchover(ctx context.Context, c *cluster, to int) (err error) {
	from := c.primary()
	if err := e.hold(ctx, c); err != nil {
		return fmt.Errorf("the proxies could not pause: %w", err)
	}
	defer func() {
		if rerr := e.release(ctx, c); rerr != nil {
			err = errors.Join(err, fmt.Errorf("the proxies could not resume: %w", rerr))
		}
	}()
	if err := c.beginPromotion(ctx, to); err != nil {
		return err
	}
	fence, err := c.control(ctx, c.inst[from], "fence", "", "")
	if err != nil {
		return c.fenceFailed(ctx, from, to, err)
	}
	if err := c.stopMember(ctx, from); err != nil {
		return err
	}
	// abort brings the old primary back: the target is not promoted.
	abort := func(cause error) error {
		c.members[to].PromotionPending = false
		if err := c.r.os.PutDBMember(ctx, c.members[to]); err != nil {
			return errors.Join(cause, err)
		}
		c.r.event(ctx, "", fmt.Sprintf("Switchover aborted (%s); starting member %d as the primary again.", c.r.red.String(cause.Error()), from))
		if err := c.startMember(ctx, from, false); err != nil {
			return errors.Join(cause, err)
		}
		return cause
	}
	if err := e.catchUp(ctx, c, to, fence.GetPosition()); err != nil {
		return abort(err)
	}
	_, err = c.control(ctx, c.inst[to], "promote", "", "")
	if err := c.finishPromotion(ctx, to, err); err != nil {
		return err
	}
	return c.restartPromoted(ctx, to)
}

// restartPromoted recreates a member promoted in place (Postgres and MySQL while the proxies
// still hold queries), so its container says what it is: BERTH_ROLE=primary, no BERTH_RESEED.
// Until then a Docker restart of the old container (an OOM kill) would run the member script
// as a replica: Postgres refuses to start, Redis would follow the former primary. A failed
// start is retried once; after that the member stays the recorded primary and the next
// deployment starts it.
func (c *cluster) restartPromoted(ctx context.Context, to int) error {
	cctx := context.WithoutCancel(ctx) // the stopped primary must start again
	if c.inst[to] != nil {
		if err := c.stopMember(cctx, to); err != nil {
			return fmt.Errorf("restart promoted member %d: %w", to, err)
		}
	}
	err := c.startMember(cctx, to, false)
	if err != nil && c.inst[to] == nil {
		c.r.event(ctx, "", fmt.Sprintf("The promoted database member %d did not start as the primary (%s); trying once more.", to, c.r.red.String(err.Error())))
		err = c.startMember(cctx, to, false)
	}
	if err != nil {
		c.r.event(ctx, "", fmt.Sprintf("Database member %d is the recorded primary but is not running; deploy again to start it.", to))
		return fmt.Errorf("restart promoted member %d: %w", to, err)
	}
	return nil
}

// catchUp waits until member to has replayed the old primary's WAL up to its fence position.
func (pgEngine) catchUp(ctx context.Context, c *cluster, to int, fence string) error {
	want, ok := parseLSN(fence)
	if !ok {
		return fmt.Errorf("unexpected WAL position %q", fence)
	}
	deadline := c.r.now().Add(catchUpTimeout)
	for {
		st, err := c.status(ctx, to)
		if err == nil {
			if got, ok := parseLSN(st.GetPosition()); ok && got >= want {
				return nil
			}
		}
		if !c.r.now().Before(deadline) {
			return fmt.Errorf("member %d did not replay the primary's last writes within %s", to, catchUpTimeout)
		}
		if err := c.r.o.cfg.Sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
}

// parseLSN reads a Postgres WAL position ("16/B374D848").
func parseLSN(s string) (uint64, bool) {
	hi, lo, ok := strings.Cut(strings.TrimSpace(s), "/")
	if !ok {
		return 0, false
	}
	var h, l uint64
	if _, err := fmt.Sscanf(hi+" "+lo, "%x %x", &h, &l); err != nil || h > 0xffffffff || l > 0xffffffff {
		return 0, false
	}
	return h<<32 | l, true
}

// fenceFailed undoes a switchover whose fence failed: nothing was promoted, so the outcome is
// known. The old primary is unfenced (the fence may have closed its client paths before it
// failed) and the target's pending promotion is withdrawn, so the deferred release resumes the
// proxies on the old primary instead of leaving the database unreachable.
func (c *cluster) fenceFailed(ctx context.Context, from, to int, cause error) error {
	uctx := context.WithoutCancel(ctx)
	if _, err := c.control(uctx, c.inst[from], "unfence", "", ""); err != nil {
		cause = errors.Join(cause, fmt.Errorf("unfence member %d: %w", from, err))
	}
	c.members[to].PromotionPending = false
	if err := c.r.os.PutDBMember(uctx, c.members[to]); err != nil {
		return errors.Join(cause, err)
	}
	c.r.event(ctx, "", fmt.Sprintf("Switchover to member %d stopped before any promotion (%s); member %d stays the primary and the proxies resume.", to, c.r.red.String(cause.Error()), from))
	return cause
}
