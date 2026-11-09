package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// labelNodes sets node regions ("node1" -> "us-west", ...).
func labelNodes(t *testing.T, e *tenv, regions map[string]string) {
	t.Helper()
	ctx := context.Background()
	for id, region := range regions {
		if err := e.st.System().SetNodeRegion(ctx, id, region); err != nil {
			t.Fatal(err)
		}
	}
}

// setDeployRegions saves the service's deployment regions (and optionally its replica count).
func setDeployRegions(t *testing.T, e *tenv, svcID string, replicas int, regions ...string) {
	t.Helper()
	ctx := context.Background()
	s, err := e.st.Org(e.org).Service(ctx, svcID)
	if err != nil {
		t.Fatal(err)
	}
	s.DeploymentRegions = regions
	if replicas > 0 {
		s.Replicas = replicas
	}
	if err := e.st.Org(e.org).UpdateService(ctx, s); err != nil {
		t.Fatal(err)
	}
}

// memberNodes maps ordinal -> node.
func memberNodes(e *tenv, svcID string) map[int]string {
	out := map[int]string{}
	for _, m := range e.members(svcID) {
		out[m.Ordinal] = m.NodeID
	}
	return out
}

// sentTo lists the commands of kind sent to node since the last reset.
func sentTo(e *tenv, kind, node string) []sent {
	var out []sent
	for _, s := range e.agents.cmds(kind) {
		if s.node == node {
			out = append(out, s)
		}
	}
	return out
}

// Members spread over the selected regions first, counting the members that stay.
func TestClusterRegionsSpreadMembersRegionFirst(t *testing.T) {
	e := newTestEnv(t, 4)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "us-west", "node3": "hk", "node4": "hk"})
	pgCluster(e, "svc_pg", 2)
	setDeployRegions(t, e, "svc_pg", 0, "us-west", "hk")
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	nodes := memberNodes(e, "svc_pg")
	region := map[string]string{"node1": "us-west", "node2": "us-west", "node3": "hk", "node4": "hk"}
	if len(nodes) != 2 || region[nodes[0]] == region[nodes[1]] {
		t.Fatalf("members %v: want one per region", nodes)
	}
	// A third member goes to the region listed first (both have one), on a free node.
	setDeployRegions(t, e, "svc_pg", 3, "us-west", "hk")
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	nodes = memberNodes(e, "svc_pg")
	count := map[string]int{}
	used := map[string]bool{}
	for _, n := range nodes {
		count[region[n]]++
		used[n] = true
	}
	if len(nodes) != 3 || count["us-west"] != 2 || count["hk"] != 1 || len(used) != 3 {
		t.Fatalf("members %v", nodes)
	}
}

// Strict: with free nodes only outside the regions, members share the in-region node.
func TestClusterRegionsNeverPlaceOutside(t *testing.T) {
	e := newTestEnv(t, 3)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk", "node3": "hk"})
	pgCluster(e, "svc_pg", 2)
	setDeployRegions(t, e, "svc_pg", 0, "us-west")
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)
	for o, n := range memberNodes(e, "svc_pg") {
		if n != "node1" {
			t.Fatalf("member %d on %s, outside the regions", o, n)
		}
	}
	for _, n := range []string{"node2", "node3"} {
		if runs := sentTo(e, "run", n); len(runs) != 0 {
			t.Fatalf("started %d container(s) on %s", len(runs), n)
		}
	}
	if !strings.Contains(e.events(d.ID), "runs two") {
		t.Fatalf("no shared-node warning:\n%s", e.events(d.ID))
	}
}

// pgInRegion deploys a Postgres with members in hk and then selects to (the region change).
func pgInRegion(t *testing.T, nodes int, labels map[string]string, replicas int) *tenv {
	t.Helper()
	e := newTestEnv(t, nodes)
	labelNodes(t, e, labels)
	pgCluster(e, "svc_pg", replicas)
	setDeployRegions(t, e, "svc_pg", 0, "hk")
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	return e
}

func TestClusterRegionsEvacuatePostgres(t *testing.T) {
	e := pgInRegion(t, 2, map[string]string{"node1": "us-west", "node2": "hk"}, 1)
	if n := memberNodes(e, "svc_pg"); len(n) != 1 || n[0] != "node2" {
		t.Fatalf("members %v", n)
	}
	old := e.live("svc_pg")[0][0]
	setDeployRegions(t, e, "svc_pg", 0, "us-west")
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)

	ms := e.members("svc_pg")
	if len(ms) != 1 || ms[0].Ordinal != 1 || ms[0].NodeID != "node1" || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v", ms)
	}
	// Switched over (not restarted in place), and nothing started in hk.
	if c := e.controls(); !slices.Contains(c, "fence") || !slices.Contains(c, "promote") {
		t.Fatalf("controls %v", c)
	}
	if runs := sentTo(e, "run", "node2"); len(runs) != 0 {
		t.Fatalf("started %d container(s) on the hk node", len(runs))
	}
	if !slices.ContainsFunc(sentTo(e, "stop", "node2"), func(s sent) bool { return s.msg.GetStop().GetContainerId() == old.ContainerID }) {
		t.Fatal("the hk member was not stopped")
	}
	if n := len(e.agents.cmds("removevolumes")); n != 0 {
		t.Fatalf("%d volume removal(s): the hk volume must stay", n)
	}
	live := e.live("svc_pg")
	if len(live[0]) != 0 || len(live[1]) != 1 || live[1][0].NodeID != "node1" {
		t.Fatalf("live %+v", live)
	}
	if ps := live[databases.ProxyMember]; len(ps) != 1 || ps[0].NodeID != "node1" {
		t.Fatalf("proxies %+v", ps)
	}
	ev := e.events(d.ID)
	for _, want := range []string{"outside the deployment regions us-west", "its volume stays on node node2 (region hk)"} {
		if !strings.Contains(ev, want) {
			t.Fatalf("events lack %q:\n%s", want, ev)
		}
	}
	// The next deployment is an ordinary one.
	e.agents.reset()
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	if n := memberNodes(e, "svc_pg"); len(n) != 1 || n[1] != "node1" {
		t.Fatalf("members after a redeploy %v", n)
	}
}

// Three hk members move to two us-west members (five members at most in between).
func TestClusterRegionsEvacuateThreeMembers(t *testing.T) {
	e := pgInRegion(t, 5, map[string]string{"node1": "hk", "node2": "hk", "node3": "hk", "node4": "us-west", "node5": "us-west"}, 3)
	setDeployRegions(t, e, "svc_pg", 2, "us-west")
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)
	ms := e.members("svc_pg")
	nodes := map[string]bool{}
	primary := 0
	for _, m := range ms {
		if m.NodeID != "node4" && m.NodeID != "node5" {
			t.Fatalf("member %+v outside us-west", m)
		}
		nodes[m.NodeID] = true
		if m.Role == core.DBPrimary {
			primary++
		} else if m.Role != core.DBReplica {
			t.Fatalf("member %+v", m)
		}
	}
	if len(ms) != 2 || len(nodes) != 2 || primary != 1 {
		t.Fatalf("members %+v", ms)
	}
	for _, n := range []string{"node1", "node2", "node3"} {
		if runs := sentTo(e, "run", n); len(runs) != 0 {
			t.Fatalf("started %d container(s) on %s", len(runs), n)
		}
	}
	for m, is := range e.live("svc_pg") {
		for _, i := range is {
			if i.NodeID != "node4" && i.NodeID != "node5" {
				t.Fatalf("member %d instance %+v still runs outside", m, i)
			}
		}
	}
}

func TestClusterRegionsMemberLimitRefusedBeforeChanges(t *testing.T) {
	e := pgInRegion(t, 6, map[string]string{"node1": "hk", "node2": "hk", "node3": "hk", "node4": "us-west", "node5": "us-west", "node6": "us-west"}, 3)
	before := e.members("svc_pg")
	setDeployRegions(t, e, "svc_pg", 0, "us-west")
	d := e.wait(e.queue("svc_pg", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "more than 5 members") || !strings.Contains(d.Error, "lower the replica count") {
		t.Fatalf("error %q", d.Error)
	}
	if k := len(e.agents.cmds("run")) + len(e.agents.cmds("stop")); k != 0 {
		t.Fatalf("%d container change(s) before refusing", k)
	}
	if after := e.members("svc_pg"); !slices.EqualFunc(before, after, func(a, b core.DBMember) bool {
		return a.Ordinal == b.Ordinal && a.NodeID == b.NodeID && a.Role == b.Role
	}) {
		t.Fatalf("members changed: %+v -> %+v", before, after)
	}
}

// No schedulable worker in the new region: the deployment fails before replacing anything.
func TestClusterRegionsNoCapacityFailsBeforeChanges(t *testing.T) {
	e := pgInRegion(t, 3, map[string]string{"node1": "us-west", "node2": "hk", "node3": "hk"}, 2)
	mustOffline(t, e, "node1", time.Now())
	before := memberNodes(e, "svc_pg")
	setDeployRegions(t, e, "svc_pg", 0, "us-west")
	d := e.wait(e.queue("svc_pg", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "cannot run 2 more database member(s)") || !strings.Contains(d.Error, "no schedulable worker in the deployment regions") {
		t.Fatalf("error %q", d.Error)
	}
	if k := len(e.agents.cmds("run")) + len(e.agents.cmds("stop")); k != 0 {
		t.Fatalf("%d container change(s) before failing", k)
	}
	if after := memberNodes(e, "svc_pg"); len(after) != len(before) || after[0] != before[0] || after[1] != before[1] {
		t.Fatalf("members changed: %v -> %v", before, after)
	}
}

// A new member that never catches up fails the deployment before the switchover: the hk
// primary keeps serving and no member is removed. A retry finishes the move.
func TestClusterRegionsFailureBeforeSwitchoverKeepsOutsidePrimary(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := newTestEnv(t, 2, func(c *Config) {
		c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			clock = clock.Add(d)
			mu.Unlock()
			return ctx.Err()
		}
	})
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
	pgCluster(e, "svc_pg", 1)
	setDeployRegions(t, e, "svc_pg", 0, "hk")
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	e.settle()
	old := e.live("svc_pg")[0][0]
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "status" && node == "node1" {
			res := okRes(m)
			res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: false, Position: "0/1"}}
			return res, nil, true
		}
		return nil, nil, false
	})
	setDeployRegions(t, e, "svc_pg", 0, "us-west")
	d := e.wait(e.queue("svc_pg", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "no replication progress") {
		t.Fatalf("error %q", d.Error)
	}
	if p := e.primaryOf("svc_pg"); p != 0 {
		t.Fatalf("primary %d", p)
	}
	ms := memberNodes(e, "svc_pg")
	if len(ms) != 2 || ms[0] != "node2" || ms[1] != "node1" {
		t.Fatalf("members %v", ms)
	}
	if live := e.live("svc_pg")[0]; len(live) != 1 || live[0].ID != old.ID {
		t.Fatalf("the hk primary does not serve: %+v", live)
	}
	if slices.ContainsFunc(e.agents.cmds("stop"), func(s sent) bool { return s.msg.GetStop().GetContainerId() == old.ContainerID }) {
		t.Fatal("the hk primary was stopped")
	}
	for _, s := range e.agents.cmds("dbcontrol") {
		if op := s.msg.GetDatabaseControl().GetOp(); op == "fence" || op == "promote" || op == "proxy_pause" {
			t.Fatalf("switchover op %s before the new member was ready", op)
		}
	}

	e.agents.setHook(nil)
	e.agents.reset()
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	if ms := e.members("svc_pg"); len(ms) != 1 || ms[0].Ordinal != 1 || ms[0].NodeID != "node1" || ms[0].Role != core.DBPrimary {
		t.Fatalf("members after the retry %+v", ms)
	}
}

// Engines whose members cannot move by replication fail before any change.
func TestClusterRegionsUnmovableEnginesFailEarly(t *testing.T) {
	for _, kind := range []string{"mongodb", "libsql"} {
		t.Run(kind, func(t *testing.T) {
			e := newTestEnv(t, 4)
			labelNodes(t, e, map[string]string{"node1": "hk", "node2": "hk", "node3": "hk", "node4": "us-west"})
			if kind == "mongodb" {
				mongoCluster(e, "svc_x", 3)
			} else {
				d2Cluster(t, e, "svc_x", 3)
			}
			setDeployRegions(t, e, "svc_x", 0, "hk")
			e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
			e.settle()
			before := memberNodes(e, "svc_x")
			e.agents.reset()
			setDeployRegions(t, e, "svc_x", 0, "us-west")
			d := e.wait(e.queue("svc_x", nil).ID, core.DeployFailed)
			if !strings.Contains(d.Error, "data migration required") || !strings.Contains(d.Error, "cannot move its members by replication") {
				t.Fatalf("error %q", d.Error)
			}
			if k := len(e.agents.cmds("run")) + len(e.agents.cmds("stop")); k != 0 {
				t.Fatalf("%d container change(s)", k)
			}
			if after := memberNodes(e, "svc_x"); len(after) != 3 || after[0] != before[0] || after[1] != before[1] || after[2] != before[2] {
				t.Fatalf("members changed: %v -> %v", before, after)
			}
		})
	}
}

// An external-access port pinned outside the regions is a conflict, not a stopped database.
func TestClusterRegionsExternalPinOutsideFails(t *testing.T) {
	e := newTestEnv(t, 2)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
	pgCluster(e, "svc_pg", 1)
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_pg", Enabled: true, RequestedPort: 25432, Port: 25432})
	setDeployRegions(t, e, "svc_pg", 0, "hk")
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	if a := e.external("svc_pg"); a.NodeID != "node2" {
		t.Fatalf("external access on %q", a.NodeID)
	}
	e.settle()
	e.agents.reset()
	setDeployRegions(t, e, "svc_pg", 0, "us-west")
	got := e.wait(e.queue("svc_pg", nil).ID, core.DeployFailed)
	if !strings.Contains(got.Error, "external access") || !strings.Contains(got.Error, "outside the deployment regions") || !strings.Contains(got.Error, "data migration required") {
		t.Fatalf("error %q", got.Error)
	}
	if k := len(e.agents.cmds("run")) + len(e.agents.cmds("stop")); k != 0 {
		t.Fatalf("%d container change(s)", k)
	}
}

// A single copy on an outside node becomes member 0 in place (the restart migration always
// needs) and is then moved by replication.
func TestClusterRegionsSingleCopyOutsideMigratesThenMoves(t *testing.T) {
	e := newTestEnv(t, 2)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
	svc := pgCluster(e, "svc_pg", 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	svc.Command = nil
	svc.DeploymentRegions = []string{"us-west"}
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	legacyDep := &core.Deployment{ID: "dep_legacy_r", ProjectID: e.proj, ServiceID: svc.ID, EnvironmentID: e.env, Status: core.DeployLive}
	if err := os.CreateDeployment(ctx, legacyDep); err != nil {
		t.Fatal(err)
	}
	legacy := &core.Instance{ID: "ins_legacy_r", OrgID: e.org, DeploymentID: legacyDep.ID, ServiceID: svc.ID, EnvironmentID: e.env,
		NodeID: "node2", ContainerID: "ctr-legacy-r", BackendAddr: "10.0.0.2:5432", State: core.InstanceHealthy, Weight: 100}
	if err := os.CreateInstance(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.SetVolumeNode(ctx, svc.ID, e.env, "node2"); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_pg", nil)
	e.wait(d.ID, core.DeployLive)
	ms := e.members("svc_pg")
	if len(ms) != 1 || ms[0].NodeID != "node1" || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v\n%s", ms, e.events(d.ID))
	}
	ev := e.events(d.ID)
	if !strings.Contains(ev, "single copy on node node2 (region hk)") || !strings.Contains(ev, "Removed database member 0") {
		t.Fatalf("events:\n%s", ev)
	}
}

// A single copy that is not running (stopped or crash-looping) has no member and no live
// copy: bootstrap must not start member 0 on an empty in-region volume while the data stays
// on the outside node. The deployment fails as a data migration before changing anything.
func TestClusterRegionsStoppedSingleCopyOutsideRefused(t *testing.T) {
	for _, state := range []core.InstanceState{core.InstanceStopped, core.InstanceFailed} {
		t.Run(string(state), func(t *testing.T) {
			e := newTestEnv(t, 2)
			labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
			svc := pgCluster(e, "svc_pg", 1)
			ctx := context.Background()
			os := e.st.Org(e.org)
			svc.Command = nil
			svc.DeploymentRegions = []string{"us-west"}
			if err := os.UpdateService(ctx, svc); err != nil {
				t.Fatal(err)
			}
			legacyDep := &core.Deployment{ID: "dep_legacy_s", ProjectID: e.proj, ServiceID: svc.ID, EnvironmentID: e.env, Status: core.DeployLive}
			if err := os.CreateDeployment(ctx, legacyDep); err != nil {
				t.Fatal(err)
			}
			legacy := &core.Instance{ID: "ins_legacy_s", OrgID: e.org, DeploymentID: legacyDep.ID, ServiceID: svc.ID, EnvironmentID: e.env,
				NodeID: "node2", ContainerID: "ctr-legacy-s", BackendAddr: "10.0.0.2:5432", State: state}
			if err := os.CreateInstance(ctx, legacy); err != nil {
				t.Fatal(err)
			}
			if err := os.SetVolumeNode(ctx, svc.ID, e.env, "node2"); err != nil {
				t.Fatal(err)
			}
			d := e.wait(e.queue("svc_pg", nil).ID, core.DeployFailed)
			if !strings.Contains(strings.ToLower(d.Error), "data migration required") || !strings.Contains(d.Error, "node2") {
				t.Fatalf("error %q", d.Error)
			}
			if ms := e.members("svc_pg"); len(ms) != 0 {
				t.Fatalf("members %+v", ms)
			}
			if runs := sentTo(e, "run", "node1"); len(runs) != 0 {
				t.Fatalf("started %d container(s) on an empty in-region volume", len(runs))
			}
		})
	}
}

// Without an in-region replica of this version to switch to, an outside primary is never
// restarted in place (which the strict scheduler would refuse after the stop).
func TestClusterRegionsOutsidePrimaryNotRestartedInPlace(t *testing.T) {
	c := &cluster{
		members: map[int]*core.DBMember{0: {Ordinal: 0, NodeID: "node2", Role: core.DBPrimary}},
		nodes:   map[string]core.Node{"node2": {ID: "node2", Region: "hk"}},
		inst:    map[int]*core.Instance{0: {ID: "ins_0", NodeID: "node2"}},
		current: map[int]bool{0: true}, // restarted in place by recovery: still to be moved
		r:       &run{svc: &core.Service{DeploymentRegions: []string{"us-west"}}},
	}
	if !c.outside(0) || c.inRegion() != 0 {
		t.Fatal("member 0 is outside")
	}
	if err := c.replacePrimary(context.Background()); !errors.Is(err, errOutsidePrimary) {
		t.Fatalf("err %v", err)
	}
	if ctx := c.memberCtx(context.Background(), 0); len(scheduler.ConstraintFrom(ctx).Regions) != 0 {
		t.Fatal("an outside primary restarts in place without the region constraint")
	}
	c.members[0].Role = core.DBReplica
	ctx := scheduler.WithRegions(context.Background(), []string{"us-west"})
	if got := scheduler.ConstraintFrom(c.memberCtx(ctx, 0)).Regions; len(got) != 1 {
		t.Fatal("an outside replica keeps the constraint")
	}
}

// Redis moves too: FAILOVER to the in-region member, then the hk member goes.
func TestClusterRegionsEvacuateRedis(t *testing.T) {
	e := newTestEnv(t, 2)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
	redisCluster(e, "svc_r", 1)
	setDeployRegions(t, e, "svc_r", 0, "hk")
	e.wait(e.queue("svc_r", nil).ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	e.agents.setHook(handoverHook(e, "svc_r"))
	setDeployRegions(t, e, "svc_r", 0, "us-west")
	e.wait(e.queue("svc_r", nil).ID, core.DeployLive)
	ms := e.members("svc_r")
	if len(ms) != 1 || ms[0].NodeID != "node1" || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v", ms)
	}
	if !slices.Contains(e.controls(), "handover>r--m1") {
		t.Fatalf("controls %v", e.controls())
	}
	if runs := sentTo(e, "run", "node2"); len(runs) != 0 {
		t.Fatalf("started %d container(s) on the hk node", len(runs))
	}
}

// Failover always promotes the most advanced replica, even outside the regions (an in-region
// replica that lags would lose the writes the outside one has); the regions only break ties.
func TestRedisFailoverPrefersAdvancedReplica(t *testing.T) {
	for _, tc := range []struct {
		name    string
		regions []string
		inPos   string
		want    func(advanced, inRegion int) int
	}{
		{"advanced outside wins", []string{"us-west"}, "100", func(adv, _ int) int { return adv }},
		{"tie goes in-region", []string{"us-west"}, "250", func(_, in int) int { return in }},
		{"no replica in regions", []string{"sg"}, "100", func(adv, _ int) int { return adv }},
		{"auto", nil, "100", func(adv, _ int) int { return adv }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, old, members := redisWithLostPrimary(t)
			p := e.primaryOf("svc_x")
			var others []int
			for o := range members {
				if o != p {
					others = append(others, o)
				}
			}
			slices.Sort(others)
			advanced, inRegion := others[0], others[1]
			labelNodes(t, e, map[string]string{old: "eu", members[advanced].NodeID: "hk", members[inRegion].NodeID: "us-west"})
			setDeployRegions(t, e, "svc_x", 0, tc.regions...)
			e.agents.setHook(lostPrimaryHook(e, map[string]string{members[advanced].ContainerID: "250", members[inRegion].ContainerID: tc.inPos}))
			if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
				t.Fatal(err)
			}
			if got, want := e.primaryOf("svc_x"), tc.want(advanced, inRegion); got != want {
				t.Fatalf("primary %d, want %d", got, want)
			}
		})
	}
}

func TestBetterPromotion(t *testing.T) {
	if betterPromotion(true, 1, false, 9) || !betterPromotion(false, 9, true, 1) || !betterPromotion(true, 5, true, 4) || betterPromotion(false, 4, false, 5) ||
		!betterPromotion(true, 5, false, 5) || betterPromotion(false, 5, true, 5) || betterPromotion(true, 5, true, 5) {
		t.Fatal("the most advanced first, then in-region")
	}
}

// An aborted switchover starts the outside primary again in place: restoring the serving copy
// is not a new placement, so the strict region constraint does not leave it stopped.
func TestClusterRegionsAbortedSwitchoverRestartsOutsidePrimary(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := newTestEnv(t, 2, func(c *Config) {
		c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			clock = clock.Add(d)
			mu.Unlock()
			return ctx.Err()
		}
	})
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
	pgCluster(e, "svc_pg", 1)
	setDeployRegions(t, e, "svc_pg", 0, "hk")
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	fenced := false
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		switch {
		case q == nil:
		case q.GetOp() == "fence":
			fenced = true
		case q.GetOp() == "status" && fenced && node == "node1":
			// The target never replays the old primary's last writes.
			res := okRes(m)
			res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: true, Position: "0/1000000"}}
			return res, nil, true
		}
		return nil, nil, false
	})
	setDeployRegions(t, e, "svc_pg", 0, "us-west")
	d := e.wait(e.queue("svc_pg", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "did not replay the primary's last writes") {
		t.Fatalf("error %q", d.Error)
	}
	if p := e.primaryOf("svc_pg"); p != 0 {
		t.Fatalf("primary %d", p)
	}
	live := e.live("svc_pg")
	if len(live[0]) != 1 || live[0][0].NodeID != "node2" || len(live[1]) != 1 || live[1][0].NodeID != "node1" {
		t.Fatalf("live %+v", live)
	}
	if ms := memberNodes(e, "svc_pg"); len(ms) != 2 {
		t.Fatalf("members %v", ms)
	}
}

// A proxy on an in-region node that holds no member is not retired by the evacuation (load
// only loads member nodes).
func TestClusterRegionsProxyOutsideLoadsNode(t *testing.T) {
	e := newTestEnv(t, 3)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk", "node3": "us-west"})
	c := &cluster{nodes: map[string]core.Node{}, r: &run{o: e.o, svc: &core.Service{DeploymentRegions: []string{"us-west"}}}}
	if c.proxyOutside(context.Background(), "node3") {
		t.Fatal("in-region proxy node read as outside")
	}
	if !c.proxyOutside(context.Background(), "node2") || !c.proxyOutside(context.Background(), "node_gone") {
		t.Fatal("outside or removed proxy node read as inside")
	}
}

// The outside member's node is the only one whose agent cannot forward: the run starts on
// HAProxy proxies (that member still counts), and once it is evacuated the mode is decided again
// over the members that remain, so the deployment ends without proxies and the routes are pushed
// to the remaining member's node.
func TestClusterRegionsEvacuateRedecidesForwarderMode(t *testing.T) {
	fw := newFakeForwarder("node1")
	e, _ := fwEnv(t, 2, fw)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
	redisCluster(e, "svc_r", 1)
	setDeployRegions(t, e, "svc_r", 0, "hk")
	e.wait(e.queue("svc_r", nil).ID, core.DeployLive)
	e.settle()
	if live := e.live("svc_r"); len(live[databases.ProxyMember]) == 0 {
		t.Fatalf("no proxy while node2 cannot forward: %+v", live)
	}
	e.agents.reset()
	e.agents.setHook(handoverHook(e, "svc_r"))
	syncs := fw.synced("node1")
	setDeployRegions(t, e, "svc_r", 0, "us-west")
	d := e.queue("svc_r", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	ms := e.members("svc_r")
	if len(ms) != 1 || ms[0].NodeID != "node1" || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v", ms)
	}
	live := e.live("svc_r")
	if len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("proxies left after the outside member was evacuated: %+v\n%s", live[databases.ProxyMember], e.events(d.ID))
	}
	for o, is := range live {
		for _, i := range is {
			if i.NodeID != "node1" {
				t.Fatalf("member %d still runs on %s", o, i.NodeID)
			}
		}
	}
	if fw.synced("node1") <= syncs {
		t.Fatal("the remaining member's node got no routes")
	}
	if fw.synced("node2") != 0 {
		t.Fatal("routes pushed to the evacuated node")
	}
}

// External access is enabled but not placed yet and the primary is outside the regions: in
// forwarder mode the dataplane must not reserve and serve the port on the outside node (that pin
// would make every later deployment fail as "outside the regions"); it lands on the in-region
// primary's node once the outside member is evacuated.
func TestClusterRegionsForwarderExternalNotServedOutside(t *testing.T) {
	fw := newFakeForwarder("node1", "node2")
	e, _ := fwEnv(t, 2, fw)
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk"})
	redisCluster(e, "svc_r", 1)
	setDeployRegions(t, e, "svc_r", 0, "hk")
	e.wait(e.queue("svc_r", nil).ID, core.DeployLive)
	e.settle()
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_r", Enabled: true, RequestedPort: 26379})
	e.agents.reset()
	e.agents.setHook(handoverHook(e, "svc_r"))
	setDeployRegions(t, e, "svc_r", 0, "us-west")
	d := e.queue("svc_r", nil)
	e.wait(d.ID, core.DeployLive)
	if a := e.external("svc_r"); a.NodeID != "node1" {
		t.Fatalf("external port reserved on %q, want node1\n%s", a.NodeID, e.events(d.ID))
	}
	if evs := e.events(d.ID); strings.Contains(evs, "reserved on node node2") || !strings.Contains(evs, "is served by the agent's dataplane on node node1") {
		t.Fatalf("events:\n%s", evs)
	}
	// The next deployment is not refused as pinned outside the regions.
	e.wait(e.queue("svc_r", nil).ID, core.DeployLive)
}
