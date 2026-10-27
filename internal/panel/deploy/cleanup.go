package deploy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// The cleanup queue: what a stop, delete or teardown could not remove from a node yet (the node
// was unreachable, a volume still in use). It lives in memory for this process and in the store
// (store.SystemStore.PutRemoval), so a panel restart keeps it. It runs when the node connects
// (OnHello) and every CleanupRetry while the node is connected; containers go first, then
// volumes and networks.

// cleanupItem is one queued removal (core.Removal in the store).
type cleanupItem struct {
	kind      core.RemovalKind // "" is a container
	container string
	owner     string // "service|environment", "" when unknown
	// org, instance: the instance row that becomes `to` once the container is stopped (it
	// stays draining until then); empty for a container without a row.
	org, instance string
	to            core.InstanceState
	// svc, env: the scope of a volumes (env "" = every environment) or network removal.
	svc, env string
	attempts int
	at       time.Time // first queued
}

func (c cleanupItem) kindOrContainer() core.RemovalKind {
	if c.kind == "" {
		return core.RemoveContainerKind
	}
	return c.kind
}

// key identifies the item on its node (the removal id without the node).
func (c cleanupItem) key() string {
	switch c.kindOrContainer() {
	case core.RemoveInstanceKind:
		return "i:" + c.instance
	case core.RemoveJobKind:
		return "j:" + c.instance
	case core.RemoveVolumesKind:
		return "v:" + c.org + ":" + c.svc + ":" + c.env
	case core.RemoveNetworkKind:
		return "n:" + c.org + ":" + c.env
	}
	return "c:" + c.container
}

func (c cleanupItem) removal(nodeID string) *core.Removal {
	k := c.kindOrContainer()
	r := &core.Removal{OrgID: c.org, NodeID: nodeID, Kind: k, ContainerID: c.container, InstanceID: c.instance,
		ServiceID: c.svc, EnvironmentID: c.env, To: c.to, Attempts: c.attempts, CreatedAt: c.at}
	if c.svc == "" && c.owner != "" {
		r.ServiceID, r.EnvironmentID, _ = strings.Cut(c.owner, "|")
	}
	switch k {
	case core.RemoveInstanceKind, core.RemoveJobKind:
		r.ID = core.RemovalID(k, nodeID, c.instance)
	case core.RemoveVolumesKind:
		r.ID = core.RemovalID(k, nodeID, c.org, c.svc, c.env)
	case core.RemoveNetworkKind:
		r.ID = core.RemovalID(k, nodeID, c.org, c.env)
	default:
		r.ID = core.RemovalID(k, nodeID, c.container)
	}
	return r
}

func itemOf(r core.Removal) cleanupItem {
	c := cleanupItem{kind: r.Kind, container: r.ContainerID, org: r.OrgID, instance: r.InstanceID, to: r.To,
		attempts: r.Attempts, at: r.CreatedAt}
	switch r.Kind {
	case core.RemoveVolumesKind, core.RemoveNetworkKind:
		c.svc, c.env = r.ServiceID, r.EnvironmentID
	default:
		c.kind = r.Kind
		if c.kind == core.RemoveContainerKind {
			c.kind = ""
		}
		if r.ServiceID != "" {
			c.owner = r.ServiceID + "|" + r.EnvironmentID
		}
	}
	return c
}

func (o *Orchestrator) persist(ctx context.Context, nodeID string, c cleanupItem) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := o.store.System().PutRemoval(ctx, c.removal(nodeID)); err != nil {
		o.log.Warn("persist a queued removal (kept in memory)", "node", nodeID, "kind", c.kindOrContainer(), "err", err)
		return err
	}
	return nil
}

func (o *Orchestrator) unpersist(nodeID string, c cleanupItem) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := o.store.System().DeleteRemoval(ctx, c.removal(nodeID).ID); err != nil {
		o.log.Warn("forget a finished removal", "node", nodeID, "err", err)
	}
}

func (o *Orchestrator) queueCleanup(nodeID string, c cleanupItem) error {
	if nodeID == "" || c.kindOrContainer() == core.RemoveContainerKind && c.container == "" {
		return nil
	}
	if c.at.IsZero() {
		c.at = o.cfg.Now()
	}
	o.mu.Lock()
	replaced := false
	for n, x := range o.cleanup[nodeID] {
		if x.key() == c.key() {
			if c.owner != "" || c.kind != "" {
				c.at = x.at
				c.attempts = x.attempts
				o.cleanup[nodeID][n] = c
			} else {
				c = x
			}
			replaced = true
			break
		}
	}
	if !replaced {
		o.cleanup[nodeID] = append(o.cleanup[nodeID], c)
	}
	o.mu.Unlock()
	return o.persist(context.Background(), nodeID, c)
}

// dequeueCleanup forgets a container that was just stopped.
func (o *Orchestrator) dequeueCleanup(nodeID, containerID string) {
	o.dequeueItem(nodeID, cleanupItem{container: containerID})
}

func (o *Orchestrator) dequeueItem(nodeID string, c cleanupItem) {
	o.mu.Lock()
	n := len(o.cleanup[nodeID])
	o.cleanup[nodeID] = slices.DeleteFunc(o.cleanup[nodeID], func(x cleanupItem) bool { return x.key() == c.key() })
	found := len(o.cleanup[nodeID]) != n
	if len(o.cleanup[nodeID]) == 0 {
		delete(o.cleanup, nodeID)
	}
	o.mu.Unlock()
	if found {
		o.unpersist(nodeID, c)
	}
}

// dropNode forgets a removed node's queue (the store drops its rows with the node).
func (o *Orchestrator) dropNode(nodeID string) {
	o.mu.Lock()
	items := o.cleanup[nodeID]
	delete(o.cleanup, nodeID)
	o.mu.Unlock()
	for _, c := range items {
		o.unpersist(nodeID, c)
	}
}

// loadCleanup reads the queue a previous panel process left (call before recovery).
func (o *Orchestrator) loadCleanup(ctx context.Context) {
	rs, err := o.store.System().Removals(ctx, "")
	if err != nil {
		o.log.Warn("load the cleanup queue", "err", err)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, r := range rs {
		c := itemOf(r)
		if !slices.ContainsFunc(o.cleanup[r.NodeID], func(x cleanupItem) bool { return x.key() == c.key() }) {
			o.cleanup[r.NodeID] = append(o.cleanup[r.NodeID], c)
		}
	}
	if len(rs) > 0 {
		o.log.Info("loaded queued removals", "count", len(rs))
	}
}

// connected reports whether the node's agent is connected now (agentsrv.Registry); an Agents
// that cannot tell counts as connected.
func (o *Orchestrator) connected(nodeID string) bool {
	if c, ok := o.agents.(interface{ Connected(string) bool }); ok {
		return c.Connected(nodeID)
	}
	return true
}

// removeContainer stops and removes a container. It returns an error only when the container
// may still be running (the stop failed or the node is unreachable); callers mark an instance
// stopped only after a nil result. A failed stop or remove is also queued for when the node
// reconnects (c says whose it is: a stateful service does not start while a container of its
// own is queued, see pendingCleanup).
func (o *Orchestrator) removeContainer(nodeID string, c cleanupItem, grace int) error {
	containerID := c.container
	if containerID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(grace)*time.Second+30*time.Second)
	defer cancel()
	_, err := o.call(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{ContainerId: containerID, GraceSeconds: int32(grace)}}})
	if err != nil {
		o.log.Warn("could not stop container; will retry when the node reconnects", "node", nodeID, "container", containerID, "err", err)
		o.queueCleanup(nodeID, c)
		return fmt.Errorf("could not stop container %s on node %s: %w", containerID, nodeID, err)
	}
	o.dequeueCleanup(nodeID, containerID)
	if _, err := o.call(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{ContainerId: containerID}}}); err != nil {
		// Stopped, so it no longer holds anything; the removal is retried on reconnect.
		o.log.Warn("could not remove a stopped container; will retry when the node reconnects", "node", nodeID, "container", containerID, "err", err)
		o.queueCleanup(nodeID, cleanupItem{container: containerID, org: c.org})
	}
	return nil
}

// removeInstance stops and removes an instance's container (see removeContainer). to is the
// state its row gets once the container is stopped, also when that happens on a reconnect. An
// instance without a container id (its start never reported back) is removed by instance id.
func (o *Orchestrator) removeInstance(i core.Instance, grace int, to core.InstanceState) error {
	c := cleanupItem{container: i.ContainerID, owner: i.ServiceID + "|" + i.EnvironmentID, org: i.OrgID, instance: i.ID, to: to}
	if i.ContainerID == "" {
		if i.NodeID == "" {
			return nil // never placed
		}
		c.kind = core.RemoveInstanceKind
		return o.removeByInstance(i.NodeID, c)
	}
	return o.removeContainer(i.NodeID, c, grace)
}

// errNoInstanceRemoval: the agent is older than RemoveContainer.instance_id. Nothing more can
// be done from here; its Hello reconciliation removes a container whose instance is not live.
func noInstanceRemoval(res *agentpb.CommandResult) bool {
	e := res.GetError()
	return strings.Contains(e, "container_id is required") || strings.Contains(e, "not available on this node")
}

// removeByInstance removes every container of an instance whose start did not report back
// (failed, cancelled, or the panel stopped waiting). The agent waits for a start still in
// progress and refuses later ones, so no container of it survives. Queued when the node cannot
// be reached; nil once nothing of it can run.
func (o *Orchestrator) removeByInstance(nodeID string, c cleanupItem) error {
	c.kind = core.RemoveInstanceKind
	ctx, cancel := context.WithTimeout(context.Background(), o.cfg.RunTimeout+30*time.Second)
	defer cancel()
	res, err := o.agents.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{InstanceId: c.instance}}})
	switch {
	case err == nil && res.GetOk():
		o.dequeueItem(nodeID, c)
		return nil
	case err == nil && noInstanceRemoval(res):
		o.log.Warn("the agent cannot remove containers by instance id; its next reconnect removes any container of the instance", "node", nodeID, "instance", c.instance)
		o.dequeueItem(nodeID, c)
		return nil
	case err == nil:
		err = errors.New(res.GetError())
	}
	o.log.Warn("could not remove the containers of an instance; will retry when the node reconnects", "node", nodeID, "instance", c.instance, "err", err)
	o.queueCleanup(nodeID, c)
	return fmt.Errorf("could not remove instance %s on node %s: %w", c.instance, nodeID, err)
}

// abandonedAfter: a volumes or network removal whose target is alive again (a reopened pull
// request, a delete that did not go through) is dropped after this long, so it never removes the
// data of something that lives.
const abandonedAfter = 10 * time.Minute

// targetGone reports whether the service (or environment) a data removal is for is deleted:
// the row is gone or tombstoned, or the environment is a closed preview.
func (o *Orchestrator) targetGone(ctx context.Context, c cleanupItem) (bool, error) {
	os := o.store.Org(c.org)
	if c.svc != "" {
		svc, err := os.Service(ctx, c.svc)
		switch {
		case errors.Is(err, core.ErrNotFound):
			return true, nil
		case err != nil:
			return false, err
		case svc.Deleting:
			return true, nil
		}
	}
	if c.env == "" {
		return false, nil
	}
	env, err := os.Environment(ctx, c.env)
	switch {
	case errors.Is(err, core.ErrNotFound):
		return true, nil
	case err != nil:
		return false, err
	}
	if p, err := os.Project(ctx, env.ProjectID); err == nil && p.Deleting {
		return true, nil
	}
	return env.Status.RemovesData(), nil
}

// removeData sends a volumes or network removal. It returns the volumes removed and whether the
// item is done (removed, or dropped because its target lives).
func (o *Orchestrator) removeData(nodeID string, c cleanupItem) ([]string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	gone, err := o.targetGone(ctx, c)
	if err != nil {
		return nil, false
	}
	if !gone {
		if o.cfg.Now().Sub(c.at) > abandonedAfter {
			o.log.Info("dropping a data removal whose service or environment lives", "node", nodeID, "kind", c.kind, "service", c.svc, "environment", c.env)
			return nil, true
		}
		return nil, false
	}
	var cmd *agentpb.PanelMessage
	if c.kind == core.RemoveVolumesKind {
		cmd = &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveVolumes{RemoveVolumes: &agentpb.RemoveVolumes{
			OrgId: strings.ToLower(c.org), ServiceId: strings.ToLower(c.svc), EnvironmentId: strings.ToLower(c.env)}}}
	} else {
		cmd = &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveNetwork{RemoveNetwork: &agentpb.RemoveNetwork{
			OrgId: c.org, EnvironmentId: strings.ToLower(c.env)}}}
	}
	// Persist before sending. A timeout says nothing about whether the agent is still
	// executing; retries must join that command through its stable cache key.
	if err := o.persist(ctx, nodeID, c); err != nil {
		return nil, false
	}
	cmd.RequestId = c.dataRequestID(nodeID)
	res, err := o.agents.Send(ctx, nodeID, cmd)
	removed := res.GetRemoveVolumes().GetRemoved()
	if err == nil && res.GetOk() {
		if len(removed) > 0 {
			o.log.Info("removed volumes of a deleted service", "node", nodeID, "service", c.svc, "environment", c.env, "volumes", removed)
		}
		return removed, true
	}
	msg := res.GetError()
	if err != nil {
		msg = err.Error()
	}
	o.log.Info("data removal not done yet; retrying later", "node", nodeID, "kind", c.kind, "service", c.svc, "environment", c.env, "reason", msg)
	if err == nil {
		c.attempts++
	} // explicit result: the remote attempt has ended
	o.mu.Lock()
	for n, x := range o.cleanup[nodeID] {
		if x.key() == c.key() {
			o.cleanup[nodeID][n].attempts = c.attempts
		}
	}
	o.mu.Unlock()
	r := c.removal(nodeID)
	r.LastError = msg
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = o.store.System().PutRemoval(sctx, r)
	scancel()
	return removed, false
}

// flushCleanup runs the node's queue: containers first, then volumes and networks (a volume
// still mounted is refused by Docker and stays queued). Failures stay queued. It returns the
// volumes removed.
func (o *Orchestrator) flushCleanup(nodeID string) []string {
	// One run per node at a time. A caller that arrives during a run waits for it and then runs
	// itself: returning at once would let it believe the queue was handled (teardown reports the
	// volumes it removed; a test or a reconnect expects the queue drained).
	o.mu.Lock()
	l := o.flushLocks[nodeID]
	if l == nil {
		l = &sync.Mutex{}
		o.flushLocks[nodeID] = l
	}
	o.mu.Unlock()
	l.Lock()
	defer l.Unlock()
	o.mu.Lock()
	items := append([]cleanupItem(nil), o.cleanup[nodeID]...)
	o.mu.Unlock()
	rank := func(c cleanupItem) int {
		switch c.kindOrContainer() {
		case core.RemoveVolumesKind:
			return 1
		case core.RemoveNetworkKind:
			return 2
		}
		return 0
	}
	sort.SliceStable(items, func(i, j int) bool { return rank(items[i]) < rank(items[j]) })
	var removed []string
	for _, c := range items {
		switch c.kindOrContainer() {
		case core.RemoveContainerKind:
			if o.removeContainer(nodeID, c, 10) == nil && c.instance != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_ = o.store.Org(c.org).UpdateInstanceRouting(ctx, c.instance, core.InstanceDraining, c.to, 0)
				cancel()
			}
		case core.RemoveJobKind:
			_ = o.removeJob(nodeID, c)
		case core.RemoveInstanceKind:
			if o.removeByInstance(nodeID, c) == nil && c.to != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_ = o.store.Org(c.org).UpdateInstanceRouting(ctx, c.instance, core.InstanceDraining, c.to, 0)
				cancel()
			}
		default:
			vols, done := o.removeData(nodeID, c)
			removed = append(removed, vols...)
			if done {
				o.dequeueItem(nodeID, c)
			}
		}
	}
	return removed
}

// cleanupLoop retries the queue of every connected node every CleanupRetry.
func (o *Orchestrator) cleanupLoop(ctx context.Context) {
	if o.cfg.CleanupRetry < 0 {
		return
	}
	t := time.NewTicker(o.cfg.CleanupRetry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		o.mu.Lock()
		nodes := make([]string, 0, len(o.cleanup))
		for n := range o.cleanup {
			nodes = append(nodes, n)
		}
		o.mu.Unlock()
		for _, n := range nodes {
			if o.connected(n) {
				o.flushCleanup(n)
			}
		}
	}
}

// pendingCleanup lists queued containers of the service in the environment, on any node.
func (o *Orchestrator) pendingCleanup(serviceID, envID string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for node, items := range o.cleanup {
		for _, c := range items {
			if c.owner == serviceID+"|"+envID {
				what := c.container
				if what == "" {
					what = "of instance " + c.instance
				}
				out = append(out, what+" on node "+node)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PendingCleanup returns the containers (or "instance:<id>", "volumes:<service>/<env>",
// "network:<env>") waiting to be removed from a node (for tests and diagnostics).
func (o *Orchestrator) PendingCleanup(nodeID string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for _, c := range o.cleanup[nodeID] {
		switch c.kindOrContainer() {
		case core.RemoveInstanceKind:
			out = append(out, "instance:"+c.instance)
		case core.RemoveJobKind:
			out = append(out, "job:"+c.instance)
		case core.RemoveVolumesKind:
			out = append(out, "volumes:"+c.svc+"/"+c.env)
		case core.RemoveNetworkKind:
			out = append(out, "network:"+c.env)
		default:
			out = append(out, c.container)
		}
	}
	return out
}

// stopBuild tells the build node to cancel a build the panel no longer waits for (agents
// cancel a Build by its request id with StopStream; older agents ignore it).
func (o *Orchestrator) stopBuild(nodeID, reqID string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := o.agents.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_StopStream{
			StopStream: &agentpb.StopStream{StreamId: reqID}}}); err != nil {
			o.log.Info("could not cancel a build on its node", "node", nodeID, "err", err)
		}
	}()
}

// queueInstance queues the removal of an instance's container without trying now (a teardown
// does not wait for a node that is not connected; Hello runs the queue).
func (o *Orchestrator) queueInstance(i core.Instance, to core.InstanceState) {
	c := cleanupItem{container: i.ContainerID, owner: i.ServiceID + "|" + i.EnvironmentID, org: i.OrgID, instance: i.ID, to: to}
	if i.ContainerID == "" {
		c.kind = core.RemoveInstanceKind
	}
	o.queueCleanup(i.NodeID, c)
}

// RemoveJob removes the RunJob container of a run (Cron, predeploy) from a node: the agent stops
// it, removes it and refuses a later RunJob of that run. Queued (durably) when the node cannot be
// reached or fails; an agent too old to know job_run_id never ran a job, so nothing is queued.
func (o *Orchestrator) RemoveJob(nodeID, orgID, runID string) error {
	if nodeID == "" || runID == "" {
		return nil
	}
	return o.removeJob(nodeID, cleanupItem{kind: core.RemoveJobKind, org: orgID, instance: runID})
}

// QueueJobRemoval queues the removal of a run's container without trying now (restart
// recovery: the node's Hello runs the queue).
func (o *Orchestrator) QueueJobRemoval(nodeID, orgID, runID string) {
	if nodeID == "" || runID == "" {
		return
	}
	o.queueCleanup(nodeID, cleanupItem{kind: core.RemoveJobKind, org: orgID, instance: runID})
}

func (o *Orchestrator) removeJob(nodeID string, c cleanupItem) error {
	c.kind = core.RemoveJobKind
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := o.agents.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{JobRunId: c.instance, OrgId: c.org}}})
	switch {
	case err == nil && res.GetOk(), err == nil && noInstanceRemoval(res):
		o.dequeueItem(nodeID, c)
		return nil
	case err == nil:
		err = errors.New(res.GetError())
	}
	o.log.Warn("could not remove a job container; will retry when the node reconnects", "node", nodeID, "run", c.instance, "err", err)
	o.queueCleanup(nodeID, c)
	return fmt.Errorf("could not remove the container of run %s on node %s: %w", c.instance, nodeID, err)
}

func (c cleanupItem) dataRequestID(node string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", c.removal(node).ID, c.at.UnixMilli(), c.attempts)))
	return fmt.Sprintf("cleanup-%x", sum[:16])
}
