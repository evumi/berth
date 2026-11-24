package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// The preferred primary region (ARCHITECTURE "Deployment regions"): the first entry of
// deployment_regions. Members of a three-member database in [tokyo, sg] sit in tokyo, sg, tokyo.
var primaryRegionNodes = map[string]string{"node1": "tokyo", "node2": "sg", "node3": "tokyo", "node4": "sg"}

type primaryRegionEngine struct {
	name  string
	setup func(t *testing.T, e *tenv, replicas int)
}

func primaryRegionEngines() []primaryRegionEngine {
	return []primaryRegionEngine{
		{"postgres", func(_ *testing.T, e *tenv, n int) { pgCluster(e, "svc_x", n) }},
		{"mysql", func(_ *testing.T, e *tenv, n int) { mysqlCluster(e, "svc_x", n) }},
		{"redis", func(_ *testing.T, e *tenv, n int) {
			redisCluster(e, "svc_x", n)
			e.agents.setHook(handoverHook(e, "svc_x"))
		}},
		{"mongodb", func(_ *testing.T, e *tenv, n int) { mongoCluster(e, "svc_x", n) }},
		{"libsql", func(t *testing.T, e *tenv, n int) {
			d2Cluster(t, e, "svc_x", n)
			newLibSQLSim(e, 10)
		}},
	}
}

// deployedInRegions deploys a database over nodes 1-4 (tokyo, sg, tokyo, sg) with the regions.
func deployedInRegions(t *testing.T, eng primaryRegionEngine, replicas int, regions ...string) *tenv {
	t.Helper()
	e := newTestEnv(t, 4, fakeClock())
	labelNodes(t, e, primaryRegionNodes)
	eng.setup(t, e, replicas)
	setDeployRegions(t, e, "svc_x", 0, regions...)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	return e
}

func primaryRegion(e *tenv) string {
	for _, m := range e.members("svc_x") {
		if m.Role == core.DBPrimary {
			return primaryRegionNodes[m.NodeID]
		}
	}
	return ""
}

func memberRegions(e *tenv) []string {
	var out []string
	for _, m := range e.members("svc_x") {
		out = append(out, primaryRegionNodes[m.NodeID])
	}
	return out
}

// redeploy runs one more deployment and returns its events.
func redeploy(e *tenv) string {
	e.agents.reset()
	d := e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	return e.events(d.ID)
}

// Every redeployment switches the primary over, and the switchover goes to a replica in the
// preferred region: with members in two regions the primary no longer flips between them.
func TestPrimaryStaysInPreferredRegion(t *testing.T) {
	for _, eng := range primaryRegionEngines() {
		for _, tc := range []struct {
			name     string
			replicas int
			regions  []string
		}{
			{"3 members tokyo first", 3, []string{"tokyo", "sg"}},
			{"3 members sg first", 3, []string{"sg", "tokyo"}},
			// Only the primary itself is in the preferred region: the switchover goes to the other
			// region and the same deployment moves the primary back.
			{"2 members tokyo first", 2, []string{"tokyo", "sg"}},
		} {
			if eng.name == "mongodb" && tc.replicas == 2 {
				continue // MongoDB rolling updates need one member or three voting ones
			}
			t.Run(eng.name+"/"+tc.name, func(t *testing.T) {
				e := deployedInRegions(t, eng, tc.replicas, tc.regions...)
				if got := memberRegions(e); !slices.Contains(got, tc.regions[1]) || primaryRegion(e) != tc.regions[0] {
					t.Fatalf("members in %v, primary in %q: want members in both regions and the primary in %s", got, primaryRegion(e), tc.regions[0])
				}
				for i := 1; i <= 3; i++ {
					ev := redeploy(e)
					if got := primaryRegion(e); got != tc.regions[0] {
						t.Fatalf("redeployment %d: primary %d in %q, want %s\n%s", i, e.primaryOf("svc_x"), got, tc.regions[0], ev)
					}
				}
			})
		}
	}
}

// Changing the order of the regions and deploying moves the primary by a planned switchover.
func TestPreferredRegionChangeMovesPrimary(t *testing.T) {
	for _, eng := range primaryRegionEngines() {
		t.Run(eng.name, func(t *testing.T) {
			e := deployedInRegions(t, eng, 3, "sg", "tokyo") // members: sg, tokyo, sg
			redeploy(e)                                      // the primary moves between the sg members
			if got := primaryRegion(e); got != "sg" {
				t.Fatalf("primary in %q, want sg", got)
			}
			setDeployRegions(t, e, "svc_x", 0, "tokyo", "sg")
			ev := redeploy(e)
			if got := primaryRegion(e); got != "tokyo" {
				t.Fatalf("primary in %q after tokyo became the preferred region, want tokyo\n%s", got, ev)
			}
			if !strings.Contains(ev, "in the preferred region tokyo") {
				t.Fatalf("the switchover does not say why:\n%s", ev)
			}
			setDeployRegions(t, e, "svc_x", 0, "sg", "tokyo")
			redeploy(e)
			if got := primaryRegion(e); got != "sg" {
				t.Fatalf("primary in %q after sg became the preferred region again, want sg", got)
			}
		})
	}
}

// A primary that a failover (or an older deployment) left outside the preferred region goes
// back to it by a planned switchover on the next deployment, once a replica there streams.
func TestPrimaryReturnsToPreferredRegion(t *testing.T) {
	e := deployedInRegions(t, primaryRegionEngines()[0], 3, "tokyo", "sg")
	// Make the sg member the primary the way a failover would record it: the next deployment
	// replaces it, and its target must be a tokyo replica.
	ctx := context.Background()
	for _, m := range e.members("svc_x") {
		m := m
		switch {
		case m.Role == core.DBPrimary:
			m.Role = core.DBReplica
		case primaryRegionNodes[m.NodeID] == "sg":
			m.Role = core.DBPrimary
		default:
			continue
		}
		if err := e.st.Org(e.org).PutDBMember(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	e.agents.mu.Lock()
	for o, is := range e.live("svc_x") {
		for _, i := range is {
			e.agents.primaries[i.ContainerID] = o == 1
		}
	}
	e.agents.mu.Unlock()
	if got := primaryRegion(e); got != "sg" {
		t.Fatalf("setup: primary in %q", got)
	}
	redeploy(e)
	if got := primaryRegion(e); got != "tokyo" {
		t.Fatalf("primary in %q, want it back in tokyo", got)
	}
}

// A replica that is not ready is never the target, whatever its region: the primary stays
// outside the preferred region until a ready replica is there, and says so.
func TestLaggingPreferredReplicaIsNotChosen(t *testing.T) {
	for _, eng := range primaryRegionEngines()[:2] {
		t.Run(eng.name, func(t *testing.T) {
			e := deployedInRegions(t, eng, 3, "tokyo", "sg") // members: tokyo, sg, tokyo
			// Replicas in tokyo that start from now on stream while they start (the flow waits for
			// that) and are behind afterwards.
			var mu sync.Mutex
			calls, tokyo := map[string]int{}, map[string]bool{}
			lag := true
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				if r := m.GetRun(); r != nil && r.GetEnv()[databases.EnvRole] == "replica" && r.GetEnv()[databases.EnvMember] != "1" {
					mu.Lock()
					tokyo["ctr-"+r.GetInstanceId()] = true
					mu.Unlock()
					return nil, nil, false
				}
				q := m.GetDatabaseControl()
				if q == nil || q.GetOp() != "status" {
					return nil, nil, false
				}
				mu.Lock()
				defer mu.Unlock()
				if !tokyo[q.GetContainerId()] {
					return nil, nil, false
				}
				calls[q.GetContainerId()]++
				if !lag || calls[q.GetContainerId()] <= 1 {
					return nil, nil, false
				}
				res := okRes(m)
				res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: false, Position: "0/1"}}
				return res, nil, true
			})
			old := e.primaryOf("svc_x") // member 0 (tokyo)
			ev := redeploy(e)
			if p := e.primaryOf("svc_x"); p != 1 {
				t.Fatalf("primary %d (was %d), want member 1, the only replica that is ready\n%s", p, old, ev)
			}
			if !strings.Contains(ev, "stays outside the preferred region tokyo") {
				t.Fatalf("no note that the primary stays:\n%s", ev)
			}
			mu.Lock()
			lag = false
			mu.Unlock()
			redeploy(e)
			if got := primaryRegion(e); got != "tokyo" {
				t.Fatalf("primary in %q once the replica caught up, want tokyo", got)
			}
		})
	}
}

// Failover takes the most advanced replica; the regions only break ties, the preferred region
// first.
func TestFailoverTiesPreferTheFirstRegion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		regions []string
		advPos  string // the position of the replica in "hk" (lower ordinal); "us-west" has 250
		want    string // region of the new primary
	}{
		{"tie: first region wins", []string{"us-west", "hk"}, "250", "us-west"},
		{"tie: first region wins (hk)", []string{"hk", "us-west"}, "250", "hk"},
		{"most advanced still wins", []string{"us-west", "hk"}, "300", "hk"},
		{"tie outside the list loses", []string{"us-west"}, "250", "us-west"},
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
			hk, west := others[0], others[1]
			labelNodes(t, e, map[string]string{old: "eu", members[hk].NodeID: "hk", members[west].NodeID: "us-west"})
			setDeployRegions(t, e, "svc_x", 0, tc.regions...)
			e.agents.setHook(lostPrimaryHook(e, map[string]string{members[hk].ContainerID: tc.advPos, members[west].ContainerID: "250"}))
			if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
				t.Fatal(err)
			}
			want := map[string]int{"hk": hk, "us-west": west}[tc.want]
			if got := e.primaryOf("svc_x"); got != want {
				t.Fatalf("primary %d, want %d (%s)", got, want, tc.want)
			}
		})
	}
}

// switchovers counts the planned primary switchovers in a deployment's events.
func switchovers(ev string) int { return strings.Count(ev, "Switching the primary over") }

// A redeployment ends with one switchover when a second member runs in the preferred region,
// and with two when only the primary itself does: its container must be replaced, which needs
// another member to serve meanwhile, and the primary then returns to the preferred region.
func TestPrimaryRegionSwitchoverCount(t *testing.T) {
	for _, eng := range primaryRegionEngines() {
		for _, tc := range []struct {
			replicas, want int
		}{{3, 1}, {2, 2}} {
			if eng.name == "mongodb" && tc.replicas == 2 {
				continue // MongoDB rolling updates need one member or three voting ones
			}
			t.Run(fmt.Sprintf("%s/%d members", eng.name, tc.replicas), func(t *testing.T) {
				e := deployedInRegions(t, eng, tc.replicas, "tokyo", "sg")
				for i := 1; i <= 2; i++ {
					if got := switchovers(redeploy(e)); got != tc.want {
						t.Fatalf("redeployment %d: %d switchovers, want %d", i, got, tc.want)
					}
				}
			})
		}
	}
}

// The move back to the preferred region is optional: when its switchover fails and the primary
// stays where it is, the otherwise healthy deployment goes live with an event, and the next
// deployment moves the primary.
func TestReturnToPreferredFailureIsBestEffort(t *testing.T) {
	e := deployedInRegions(t, primaryRegionEngines()[2], 2, "tokyo", "sg") // redis
	handover := handoverHook(e, "svc_x")
	var mu sync.Mutex
	handovers := 0
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "handover" {
			mu.Lock()
			handovers++
			n := handovers
			mu.Unlock()
			if n == 2 { // the return switchover; the first moves the primary off its node
				return nil, errors.New("client exited with status 1"), true
			}
		}
		return handover(node, m)
	})
	e.agents.reset()
	d := e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	if got := primaryRegion(e); got != "sg" {
		t.Fatalf("primary in %q, want it to stay in sg", got)
	}
	if ev := e.events(d.ID); !strings.Contains(ev, "stays in its region instead of returning to the preferred region tokyo") {
		t.Fatalf("events:\n%s", ev)
	}
	e.agents.setHook(handover)
	redeploy(e)
	if got := primaryRegion(e); got != "tokyo" {
		t.Fatalf("next deployment: primary in %q, want tokyo", got)
	}
}

// MongoDB elects by itself: when the primary's node leaves the regions, the switchover is
// followed by an election the panel did not ask for (here onto the sg member), and returnToPreferred
// acts on the member the set elected, not on the one the panel switched to.
func TestMongoReturnToPreferredFollowsElection(t *testing.T) {
	e := newTestEnv(t, 4, fakeClock())
	set := newMongoSet(e)
	mongoCluster(e, "svc_x", 3)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	nodeOf := map[int]string{}
	used := map[string]bool{}
	for _, m := range e.members("svc_x") {
		nodeOf[m.Ordinal] = m.NodeID
		used[m.NodeID] = true
	}
	region := map[string]string{nodeOf[0]: "eu", nodeOf[1]: "sg", nodeOf[2]: "tokyo"}
	for _, n := range []string{"node1", "node2", "node3", "node4"} {
		if !used[n] {
			region[n] = "tokyo"
		}
	}
	labelNodes(t, e, region)
	setDeployRegions(t, e, "svc_x", 0, "tokyo", "sg")
	set.mu.Lock()
	set.afterStepUp = func(m *mongoSet, _, _ string) { m.primary, m.afterStepUp = "x--m1", nil }
	set.mu.Unlock()
	e.agents.reset()
	d := e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	_, primary, _, bad := set.snapshot()
	rec := e.primaryOf("svc_x")
	var node string
	for _, m := range e.members("svc_x") {
		if m.Ordinal == rec {
			node = m.NodeID
		}
	}
	if len(bad) > 0 || region[node] != "tokyo" || databases.MemberAlias("x", rec) != primary {
		t.Fatalf("elected %s, recorded %d in %q, broken rules %v\n%s", primary, rec, region[node], bad, e.events(d.ID))
	}
}
