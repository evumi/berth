package objectstorage

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	// startTimeout bounds a new member's first start; a change that waits longer is abandoned
	// before the configuration was touched.
	startTimeout = 30 * time.Minute
	// repairTimeout bounds one repair run; a larger cluster is left to a manual repair.
	repairTimeout = 12 * time.Hour
	// maxRepairRounds: a round that repaired something is followed by another until one finds
	// nothing to do.
	maxRepairRounds = 10
	// clusterTick bounds the admin calls of one reconcile pass.
	clusterTick = 45 * time.Second
)

// clusterProbe is what one pass of reconcile learned from the members.
type clusterProbe struct {
	clients map[string]Client // answering members by service ID
	status  *ClusterStatus    // the Raft configuration as the leader (else any member) reports it
	leader  string            // service ID of the leader, "" while there is none
	repair  map[string]RepairStatus
	buckets map[string][]string // bucket names each answering member lists
}

// probeCluster asks every member whether it answers, which Raft configuration it sees and what
// its last repair scan found. Nothing is changed.
func (m *Manager) probeCluster(ctx context.Context, os store.OrgStore, d *document) *clusterProbe {
	p := &clusterProbe{clients: map[string]Client{}, repair: map[string]RepairStatus{}, buckets: map[string][]string{}}
	var fallback *ClusterStatus
	for _, mem := range d.Cluster.Members {
		c, err := m.memberClient(ctx, os, d, mem.ServiceID)
		if err != nil || c.Verify(ctx) != nil {
			continue
		}
		p.clients[mem.ServiceID] = c
		if r, err := c.RepairStatus(ctx); err == nil {
			p.repair[mem.ServiceID] = r
		}
		if names, err := c.Buckets(ctx); err == nil {
			p.buckets[mem.ServiceID] = names
		}
		st, err := c.ClusterStatus(ctx)
		if err != nil || !st.Clustered || len(st.Members) == 0 {
			continue
		}
		switch {
		case st.IsLeader && p.status == nil:
			p.status = &st
		case fallback == nil:
			fallback = &st
		}
	}
	if p.status == nil {
		p.status = fallback
	}
	if p.status != nil && p.status.LeaderID != "" {
		for _, mem := range d.Cluster.Members {
			if mem.RaftID == p.status.LeaderID && p.clients[mem.ServiceID] != nil {
				p.leader = mem.ServiceID
			}
		}
	}
	return p
}

func (m *Manager) memberClient(ctx context.Context, os store.OrgStore, d *document, service string) (Client, error) {
	return m.localClient(ctx, os, service, d.SourceEnvironmentID, d.Admin)
}

// leaderClient is the client of the Raft leader: join and leave work only there.
func (p *clusterProbe) leaderClient() (Client, bool) {
	c, ok := p.clients[p.leader]
	return c, ok && p.leader != ""
}

// repairTotals sums the last completed scan of every answering member.
func (p *clusterProbe) repairTotals() RepairView {
	var v RepairView
	for _, r := range p.repair {
		v.Scanned += r.Scanned
		v.Repaired += r.Repaired
		v.Undecidable += r.Undecidable
		v.Unrecoverable += r.Unrecoverable
		v.BytesCopied += r.BytesCopied
		if r.LastRun != nil && (v.LastRun == nil || r.LastRun.After(*v.LastRun)) {
			t := *r.LastRun
			v.LastRun = &t
		}
	}
	return v
}

// liveSet is the members that were ready at the last observation.
func liveSet(c *clusterRecord) map[string]bool {
	live := map[string]bool{}
	for _, mem := range c.Members {
		if mem.Joined && mem.Status == memberReady {
			live[mem.ServiceID] = true
		}
	}
	return live
}

// refresh probes and observes now, for a request that must decide on current facts.
func (m *Manager) refresh(ctx context.Context, os store.OrgStore, d *document) *clusterProbe {
	ctx, cancel := context.WithTimeout(ctx, clusterTick)
	defer cancel()
	p := m.probeCluster(ctx, os, d)
	m.observe(ctx, d, p)
	return p
}

// observe sets the status of every member that is in the Raft configuration and the cluster's
// state. A member whose node is not online is offline; one that does not answer, or is not a voter,
// is degraded; otherwise it is ready. Members that are still starting, joining or leaving belong to
// the operation that moves them.
func (m *Manager) observe(ctx context.Context, d *document, p *clusterProbe) {
	c := d.Cluster
	voters := map[string]bool{}
	if p.status != nil {
		for _, cm := range p.status.Members {
			if cm.Suffrage == SuffrageVoter {
				voters[cm.NodeID] = true
			}
		}
	}
	for i := range c.Members {
		mem := &c.Members[i]
		if !mem.Joined || mem.Status == memberLeaving {
			continue
		}
		switch n, err := m.Store.System().Node(ctx, mem.NodeID); {
		case err != nil || n.Status != core.NodeOnline:
			mem.Status, mem.Error = memberOffline, ""
		case p.clients[mem.ServiceID] == nil:
			mem.Status, mem.Error = memberDegraded, "The member does not answer."
		case p.status != nil && !voters[mem.RaftID]:
			mem.Status, mem.Error = memberDegraded, "The member is not a voter of the cluster."
		default:
			// Buckets, policies and keys live in Raft, so every member must list what the panel
			// recorded; a member that lags shows it, without losing its place in the cluster.
			mem.Status, mem.Error = memberReady, ""
			if names, ok := p.buckets[mem.ServiceID]; ok {
				if missing := missingBuckets(d, names); len(missing) > 0 {
					mem.Error = "Not yet replicated to this member: " + strings.Join(missing, ", ") + "."
				}
			}
		}
	}
	joined := len(c.joined())
	live := len(liveSet(c))
	o := clusterObserved{Voters: len(voters), Live: live, Leader: p.leader, At: m.now()}
	if p.status == nil {
		o.Voters = joined
	}
	switch {
	case c.Op != nil && c.Op.Kind == opForm:
		o.State = ClusterForming
	case live < majority(max(joined, 1)):
		o.State = ClusterNoQuorum
	case live < joined:
		o.State = ClusterDegraded
	default:
		o.State = ClusterReady
	}
	if r := p.repairTotals(); r.LastRun != nil {
		r.Running = c.Op != nil && c.Op.Step == "repairing"
		o.Repair = &r
	}
	c.Observed = o
}

// missingBuckets are the recorded buckets a member does not list.
func missingBuckets(d *document, listed []string) []string {
	var out []string
	for _, name := range bucketNames(d) {
		if !slices.Contains(listed, name) {
			out = append(out, name)
		}
	}
	return out
}

// reconcileCluster advances the cluster by one step: refresh what is known, then the running
// operation, or the pending replica-count rollout. It reports whether the project's reconcile
// should stop (an abandoned creation removed the storage). Called with the project lock held.
func (m *Manager) reconcileCluster(ctx context.Context, org, project string, os store.OrgStore, d *document) (stop bool) {
	c := d.Cluster
	ctx, cancel := context.WithTimeout(ctx, clusterTick)
	defer cancel()
	p := m.probeCluster(ctx, os, d)
	before := routedSet(c)
	m.observe(ctx, d, p)
	switch {
	case c.Op != nil:
		stop = m.advance(ctx, org, project, os, d, p)
	case c.Applied != c.Replicas && c.Observed.State == ClusterReady && p.leader != "":
		// Every member must run with the replica count: roll it out one member at a time.
		c.Applied = c.Replicas
		c.Op = &clusterOp{Kind: opReconfigure, Step: "restarting", Queue: restartOrder(c, p), StartedAt: m.now()}
	case c.Observed.State == ClusterReady && p.leader != "":
		// Members started before a member was added or replaced do not know its API address:
		// restart them one at a time so a follower can reach whichever member leads.
		// An empty list (a cluster formed before peer_apis was set) restarts every member once,
		// as does a start script that changed with a panel upgrade.
		if want, err := m.peerAPIs(ctx, os, c); err == nil && (peersMissing(c.AppliedPeers, want) || c.AppliedScript != scriptVersion) {
			c.AppliedPeers, c.AppliedScript = want, scriptVersion
			c.Op = &clusterOp{Kind: opReconfigure, Step: "restarting", Queue: restartOrder(c, p), StartedAt: m.now()}
		}
	}
	if !stop {
		m.observe(ctx, d, p) // the state after this step, not before it
		m.refreshSample(ctx, org, project, d, p)
	} else {
		m.forgetSample(org, project)
	}
	if !stop && !slices.Equal(before, routedSet(c)) && m.Routes != nil {
		_ = m.Routes.RefreshRoutes(ctx)
	}
	return stop
}

// routedSet is the members routing pools (see StorageMembers), sorted.
func routedSet(c *clusterRecord) []string {
	var out []string
	for _, mem := range c.joined() {
		out = append(out, mem.ServiceID)
	}
	slices.Sort(out)
	return out
}

// restartOrder lists the members for a rolling restart: followers first, the leader last.
func restartOrder(c *clusterRecord, p *clusterProbe) []string {
	var out []string
	for _, mem := range c.joined() {
		if mem.ServiceID != p.leader {
			out = append(out, mem.ServiceID)
		}
	}
	if p.leader != "" {
		out = append(out, p.leader)
	}
	return out
}

func (m *Manager) advance(ctx context.Context, org, project string, os store.OrgStore, d *document, p *clusterProbe) (stop bool) {
	op := d.Cluster.Op
	var done bool
	switch op.Kind {
	case opForm:
		done, stop = m.stepForm(ctx, org, project, os, d, p)
	case opAdd:
		done = m.stepAdd(ctx, org, project, os, d, p)
	case opRemove:
		done = m.stepRemove(ctx, org, project, os, d, p)
	case opReplace:
		done = m.stepReplace(ctx, org, project, os, d, p)
	case opReconfigure:
		done = m.stepReconfigure(ctx, os, d, p)
	case opRepair:
		done = m.stepRepair(ctx, d, p)
	default:
		d.Cluster.Op = nil
		return false
	}
	if done && !stop {
		// An unsettled repair ends the operation but stays visible as the last error.
		d.Cluster.LastError = op.Error
		d.Cluster.Op = nil
	}
	return stop
}

// startState says whether a member answers, or its deployment failed.
func (m *Manager) startState(ctx context.Context, os store.OrgStore, d *document, mem *memberRecord, p *clusterProbe) (up, failed bool) {
	if p.clients[mem.ServiceID] != nil {
		return true, false
	}
	deps, err := os.Deployments(ctx, mem.ServiceID, d.SourceEnvironmentID, 1)
	if err == nil && len(deps) == 1 && deps[0].Status == core.DeployFailed {
		return false, true
	}
	return false, false
}

// startMembers moves new members from provisioning to joining once they answer. failed names a
// member whose deployment failed or that did not start in time.
func (m *Manager) startMembers(ctx context.Context, os store.OrgStore, d *document, p *clusterProbe, services []string) (allUp bool, failed bool) {
	c := d.Cluster
	allUp = true
	for _, id := range services {
		mem := c.member(id)
		if mem == nil || mem.Joined || mem.Status == memberJoining {
			continue
		}
		up, bad := m.startState(ctx, os, d, mem, p)
		switch {
		case up:
			mem.Status, mem.Error = memberJoining, ""
		case bad || m.now().Sub(c.Op.StartedAt) > startTimeout:
			mem.Status, mem.Error = memberFailed, "The member did not start. Check its deployment logs."
			failed = true
			allUp = false
		default:
			allUp = false
		}
	}
	return allUp, failed
}

// abandon removes the members a change created and drops the change; nothing in the Raft
// configuration was touched yet.
func (m *Manager) abandon(ctx context.Context, org string, d *document, services []string, why string) {
	for _, id := range services {
		if mem := d.Cluster.member(id); mem != nil && !mem.Joined {
			m.discard(ctx, org, []string{id})
			d.Cluster.remove(id)
		}
	}
	d.Cluster.Op = nil
	d.Cluster.LastError = why
}

// confirmed: the configuration lists the member as a voter at its alias address.
func confirmed(st *ClusterStatus, mem *memberRecord, addr string) bool {
	if st == nil {
		return false
	}
	cm, ok := st.Member(mem.RaftID)
	return ok && cm.Suffrage == SuffrageVoter && cm.Address == addr
}

// joinMembers adds started members to the Raft configuration, one at a time, each confirmed a
// voter before the next. The first member is its own leader: it bootstrapped alone and is joined to
// itself so that its recorded address becomes its alias instead of the address it bound. A join is
// AddVoter upstream (the member votes at once), so a member is joined only after it answers, and
// only while the live voters still make a majority with it (checkJoin). It reports whether every
// listed member is in.
func (m *Manager) joinMembers(ctx context.Context, os store.OrgStore, d *document, p *clusterProbe, services []string, everyoneHealthy bool) (done bool, wait string) {
	c := d.Cluster
	for _, id := range services {
		mem := c.member(id)
		if mem == nil || mem.Joined {
			continue
		}
		if mem.Status != memberJoining {
			return false, "Waiting for the member to start."
		}
		svc, err := os.Service(ctx, id)
		if err != nil {
			return false, "Waiting for the member's service."
		}
		addr := memberRaftAddr(svc.Slug)
		if !confirmed(p.status, mem, addr) {
			var lc Client
			var ok bool
			if !c.Bootstrapped && c.Members[0].ServiceID == id {
				// Bootstrapped alone: its own client leads a one-member configuration.
				lc, ok = p.clients[id], p.leader == id
			} else {
				lc, ok = p.leaderClient()
			}
			if !ok {
				return false, "Waiting for the cluster leader."
			}
			if c.Bootstrapped {
				joined := c.joined()
				liveNow := len(liveSet(c))
				if everyoneHealthy && liveNow < len(joined) {
					return false, "Waiting for every member to be healthy."
				}
				if liveNow+1 < majority(len(joined)+1) {
					return false, "Waiting for a majority of members to be live."
				}
			}
			if err := lc.Join(ctx, mem.RaftID, addr); err != nil {
				return false, joinWait(err)
			}
			st, err := lc.ClusterStatus(ctx)
			if err != nil || !confirmed(&st, mem, addr) {
				return false, "Waiting for the member to become a voter."
			}
			p.status = &st
		}
		now := m.now()
		mem.Joined, mem.JoinedAt, mem.Status, mem.Error = true, &now, memberReady, ""
		if !c.Bootstrapped && c.Members[0].ServiceID == id {
			c.Bootstrapped = true
		}
	}
	return true, ""
}

func joinWait(err error) string {
	switch {
	case errors.Is(err, ErrNotLeader):
		return "Waiting for the cluster leader."
	case errors.Is(err, ErrNoQuorum):
		return "The cluster has no quorum right now."
	}
	return "The cluster did not accept the change yet. It is retried."
}

func (m *Manager) stepForm(ctx context.Context, org, project string, os store.OrgStore, d *document, p *clusterProbe) (done, stop bool) {
	c := d.Cluster
	op := c.Op
	all := make([]string, 0, len(c.Members))
	for _, mem := range c.Members {
		all = append(all, mem.ServiceID)
	}
	up, failed := m.startMembers(ctx, os, d, p, all)
	if failed {
		// Nothing was joined beyond the first member: start over rather than keep a stub.
		m.discard(ctx, org, all)
		*d = document{Version: 1, Status: "none", Error: "A storage cluster member did not start, so the cluster was not created."}
		_ = m.saveCapability(ctx, org, project, d)
		return false, true
	}
	if !up {
		op.Step, op.Error = "starting", ""
		return false, false
	}
	op.Step = "joining"
	ok, wait := m.joinMembers(ctx, os, d, p, all, false)
	op.Error = wait
	return ok, false
}

func (m *Manager) stepAdd(ctx context.Context, org, project string, os store.OrgStore, d *document, p *clusterProbe) bool {
	c := d.Cluster
	op := c.Op
	switch op.Step {
	case "starting":
		up, failed := m.startMembers(ctx, os, d, p, op.New)
		if failed {
			m.abandon(ctx, org, d, op.New, "A new storage member did not start, so it was not added.")
			return false
		}
		if !up {
			return false
		}
		op.Step = "joining"
		fallthrough
	case "joining":
		ok, wait := m.joinMembers(ctx, os, d, p, op.New, true)
		op.Error = wait
		if !ok {
			return false
		}
		op.Step, op.Base, op.Round, op.Error = "repairing", nil, 0, ""
		return false
	default:
		return m.stepRepair(ctx, d, p)
	}
}

func (m *Manager) stepRemove(ctx context.Context, org, project string, os store.OrgStore, d *document, p *clusterProbe) bool {
	c := d.Cluster
	op := c.Op
	target := c.member(op.Target)
	if target == nil {
		return true // already gone
	}
	switch op.Step {
	case "drain", "leave":
		// The configuration no longer lists it, or a leave of ours committed: nothing to ask again.
		left := target.Status == memberLeaving || p.status != nil && !hasMember(p.status, target.RaftID)
		if !left {
			if err := checkRemove(c, liveSet(c), op.Target); err != nil {
				op.Error = errMessage(err)
				return false
			}
		}
		if d.ServiceID == op.Target {
			next := nextHead(c, op.Target)
			if next == "" || m.rehead(ctx, org, project, os, d, next) != nil {
				op.Error = "Waiting to hand the storage domains to another member."
				return false
			}
		}
		if !left {
			lc, ok := p.leaderClient()
			if !ok {
				op.Error = "Waiting for the cluster leader."
				return false
			}
			if op.Step == "drain" && p.clients[op.Target] != nil {
				// Best effort: a drained member refuses writes (reads stay), so nothing new lands on it.
				_ = lc.Drain(ctx, target.RaftID)
			}
			op.Step = "leave"
			if err := lc.Leave(ctx, target.RaftID); err != nil {
				op.Error = joinWait(err)
				return false
			}
		}
		target.Status = memberLeaving
		op.Step, op.Base, op.Round, op.Error = "repairing", nil, 0, ""
		return false
	case "repairing":
		// The leave committed first: the remaining members now count only their own copies, and
		// repair restores the ones that lived on the member. Its volume is deleted only after.
		if m.stepRepair(ctx, d, p) {
			if op.Error != "" {
				op.Base, op.Round = nil, 0 // keep trying; the error stays visible
				return false
			}
			op.Step = "delete"
		}
		return false
	default:
		if m.Teardown == nil {
			op.Error = "Storage cannot delete the member's service right now."
			return false
		}
		if _, err := m.Teardown.DeleteService(ctx, org, op.Target); err != nil && !errors.Is(err, core.ErrNotFound) {
			op.Error = "The member's service could not be deleted yet. It is retried."
			return false
		}
		c.remove(op.Target)
		op.Error = ""
		return true
	}
}

func errMessage(err error) string {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Message
	}
	return "The change is waiting."
}

func hasMember(st *ClusterStatus, raftID string) bool { _, ok := st.Member(raftID); return ok }

// nextHead picks the member that keeps the storage domains when the head goes: a joined, ready
// member other than the one leaving.
func nextHead(c *clusterRecord, leaving string) string {
	for _, mem := range c.joined() {
		if mem.ServiceID != leaving && mem.Status == memberReady {
			return mem.ServiceID
		}
	}
	return ""
}

func (m *Manager) stepReplace(ctx context.Context, org, project string, os store.OrgStore, d *document, p *clusterProbe) bool {
	c := d.Cluster
	op := c.Op
	target := c.member(op.Target)
	switch op.Step {
	case "starting":
		up, failed := m.startMembers(ctx, os, d, p, op.New)
		if failed {
			m.abandon(ctx, org, d, op.New, "The replacement member did not start, so nothing was replaced.")
			return false
		}
		if !up {
			return false
		}
		op.Step = "leave"
		fallthrough
	case "leave":
		if target == nil {
			op.Step = "joining"
			return false
		}
		left := target.Status == memberLeaving || p.status != nil && !hasMember(p.status, target.RaftID)
		if !left {
			if err := checkReplace(c, liveSet(c), op.Target); err != nil {
				op.Error = errMessage(err)
				return false
			}
			if d.ServiceID == op.Target {
				next := nextHead(c, op.Target)
				if next == "" || m.rehead(ctx, org, project, os, d, next) != nil {
					op.Error = "Waiting to hand the storage domains to another member."
					return false
				}
			}
			lc, ok := p.leaderClient()
			if !ok {
				op.Error = "Waiting for the cluster leader."
				return false
			}
			if err := lc.Leave(ctx, target.RaftID); err != nil {
				op.Error = joinWait(err)
				return false
			}
		}
		target.Status, op.Step, op.Error = memberLeaving, "joining", ""
		return false
	case "joining":
		ok, wait := m.joinMembers(ctx, os, d, p, op.New, false)
		op.Error = wait
		if ok {
			op.Step = "removing"
		}
		return false
	case "removing":
		if target != nil {
			if m.Teardown == nil {
				op.Error = "Storage cannot delete the member's service right now."
				return false
			}
			if _, err := m.Teardown.DeleteService(ctx, org, op.Target); err != nil && !errors.Is(err, core.ErrNotFound) {
				op.Error = "The old member's service could not be deleted yet. It is retried."
				return false
			}
			c.remove(op.Target)
		}
		op.Step, op.Base, op.Round, op.Error = "repairing", nil, 0, ""
		return false
	default:
		return m.stepRepair(ctx, d, p)
	}
}

// stepReconfigure restarts the members one at a time so each reads the new replica count: a
// member is restarted only while every other one is ready, the next only once the previous one
// answers and votes again.
func (m *Manager) stepReconfigure(ctx context.Context, os store.OrgStore, d *document, p *clusterProbe) bool {
	c := d.Cluster
	op := c.Op
	if op.Step == "repairing" {
		return m.stepRepair(ctx, d, p)
	}
	for len(op.Queue) > 0 && c.member(op.Queue[0]) == nil {
		op.Queue = op.Queue[1:]
	}
	if len(op.Queue) == 0 {
		op.Step, op.Base, op.Round = "repairing", nil, 0
		return false
	}
	head := op.Queue[0]
	if !op.Restarted {
		for _, mem := range c.joined() {
			if mem.ServiceID != head && mem.Status != memberReady {
				op.Error = "Waiting for every other member to be healthy."
				return false
			}
		}
		if err := m.queueDeploy(ctx, os, head, d.SourceEnvironmentID, ""); err != nil {
			op.Error = "A member could not be restarted. It is retried."
			return false
		}
		op.Restarted, op.Error = true, ""
		return false
	}
	if mem := c.member(head); m.redeployed(ctx, os, head, d.SourceEnvironmentID) && mem.Status == memberReady {
		op.Queue, op.Restarted, op.Retries, op.Error = op.Queue[1:], false, 0, ""
		return false
	}
	// A restart that failed would hold the rollout on this member for good (a panel upgrade
	// starts one, see reconcileCluster): queue it again a few times, then wait for a deployment
	// of the member that goes live.
	if deps, err := os.Deployments(ctx, head, d.SourceEnvironmentID, 1); err == nil && len(deps) == 1 && deps[0].Status.Terminal() && deps[0].Status != core.DeployLive {
		if op.Retries < maxRestartRetries {
			op.Retries++
			op.Restarted, op.Error = false, "A member's restart failed. It is retried."
		} else {
			op.Error = "A member's restart failed " + strconv.Itoa(op.Retries+1) + " times; its deployment says why. Deploy the member again to continue."
		}
	}
	return false
}

// maxRestartRetries is how often a rollout queues a failed member restart again by itself.
const maxRestartRetries = 3

// stepRepair runs repair scans on every answering member, round after round, until one round
// repaired, could not place and could not recover nothing. Repair is per member upstream (each scan
// handles the objects its member is ring primary for) and its status shows the last finished scan
// only, so a round is "ask every member, then wait until every LastRun is newer than before".
func (m *Manager) stepRepair(ctx context.Context, d *document, p *clusterProbe) (done bool) {
	c := d.Cluster
	op := c.Op
	if op.Step != "repairing" {
		op.Step, op.Base, op.Round = "repairing", nil, 0
	}
	var targets []string
	for _, mem := range c.joined() {
		targets = append(targets, mem.ServiceID)
	}
	if op.Base == nil {
		op.Base = map[string]time.Time{}
		op.Round++
		for _, id := range targets {
			cl := p.clients[id]
			if cl == nil {
				continue
			}
			var base time.Time
			if st, err := cl.RepairStatus(ctx); err == nil && st.LastRun != nil {
				base = *st.LastRun
			}
			if cl.Repair(ctx) == nil {
				op.Base[id] = base
			}
		}
		return len(op.Base) == 0 && len(targets) == 0
	}
	var total RepairView
	pending := false
	for _, id := range targets {
		base, asked := op.Base[id]
		if !asked {
			pending = true // not asked: it did not answer when the round began
			continue
		}
		cl := p.clients[id]
		if cl == nil {
			pending = true
			continue
		}
		st, err := cl.RepairStatus(ctx)
		if err != nil || st.LastRun == nil || !st.LastRun.After(base) {
			pending = true
			continue
		}
		total.Repaired += st.Repaired
		total.Undecidable += st.Undecidable
		total.Unrecoverable += st.Unrecoverable
	}
	if pending {
		if m.now().Sub(op.StartedAt) > repairTimeout {
			op.Error = "The repair is taking too long. Check the members and run it again."
			return true
		}
		// A member that did not answer when the round began is asked again.
		if len(op.Base) < len(targets) {
			for _, id := range targets {
				if _, ok := op.Base[id]; !ok && p.clients[id] != nil {
					base := time.Time{}
					if st, err := p.clients[id].RepairStatus(ctx); err == nil && st.LastRun != nil {
						base = *st.LastRun
					}
					if p.clients[id].Repair(ctx) == nil {
						op.Base[id] = base
					}
				}
			}
		}
		return false
	}
	if repairSettled(op.Round, op.PrevRepaired, total) {
		op.Error = ""
		return true
	}
	op.PrevRepaired = total.Repaired
	if op.Round >= maxRepairRounds {
		op.Error = "The repair did not settle: each round found more objects short of a copy, or some could not be placed or recovered."
		return true
	}
	op.Base = nil
	return false
}

// repairSettled says a finished repair round leaves nothing to wait for: it found nothing, or
// (steady writes) from the second round on it copied no more than the round before and nothing
// was undecidable or lost, so what remains is writes made during the round. Without the second
// rule a busy cluster stayed "repairing", refusing every other change, for maxRepairRounds.
func repairSettled(round, prevRepaired int, total RepairView) bool {
	if total.Undecidable != 0 || total.Unrecoverable != 0 {
		return false
	}
	return total.Repaired == 0 || round >= 2 && total.Repaired <= prevRepaired
}
