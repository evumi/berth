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

// mongoSet is a fake MongoDB replica set behind the agent's rs_sync, promote and status
// scripts. It enforces what the real server does and the generic fake agent does not:
//
//   - one reconfig adds or removes at most one voter (4.4+), so a call whose member list
//     differs from the set's by more than one member is a violation;
//   - a member added to the set is STARTUP2 (status not ready) for syncPolls status polls and
//     cannot be elected until then (5.0+ newlyAdded);
//   - a reconfig is refused with CurrentConfigNotCommittedYet right after an election, until it
//     is retried once;
//   - removing a member must leave the primary and a majority of the set in SECONDARY or
//     PRIMARY state, and the primary itself cannot be removed;
//   - rs_sync works on the primary only, and the primary is whoever the set elected last.
type mongoSet struct {
	t         *testing.T
	syncPolls int

	mu        sync.Mutex
	alias     map[string]string // container -> member alias
	config    []string          // voting members
	primary   string
	pending   map[string]int // member -> status polls left in STARTUP2
	freshTerm bool           // a primary elected since the last committed reconfig
	log       []string       // "add x--m3", "del x--m0", "stepup x--m1"
	bad       []string       // rules the panel broke
	stepFails int            // the next promote calls fail (election lost)
	// afterStepUp runs after a successful promote (an election the set makes by itself).
	afterStepUp func(m *mongoSet, from, to string)
}

func newMongoSet(e *tenv) *mongoSet {
	m := &mongoSet{t: e.t, syncPolls: 2, alias: map[string]string{}, pending: map[string]int{}}
	e.agents.setHook(m.hook)
	return m
}

func (m *mongoSet) violate(format string, a ...any) { m.bad = append(m.bad, fmt.Sprintf(format, a...)) }

func (m *mongoSet) hook(_ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	if r := msg.GetRun(); r != nil {
		if len(r.GetNetworkAliases()) > 0 && strings.Contains(r.GetNetworkAliases()[0], "--m") {
			m.mu.Lock()
			m.alias["ctr-"+r.GetInstanceId()] = r.GetNetworkAliases()[0]
			m.mu.Unlock()
		}
		return nil, nil, false
	}
	q := msg.GetDatabaseControl()
	if q == nil || q.GetKind() != "mongodb" {
		return nil, nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	me := m.alias[q.GetContainerId()]
	reply := func(role string, ready bool) (*agentpb.CommandResult, error, bool) {
		return &agentpb.CommandResult{RequestId: msg.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Role: role, Ready: ready, Position: "1"}}}, nil, true
	}
	switch q.GetOp() {
	case "status":
		switch {
		case !slices.Contains(m.config, me):
			return reply("uninitialized", false)
		case me == m.primary:
			return reply("primary", true)
		case m.pending[me] > 0:
			m.pending[me]--
			return reply("replica", false) // STARTUP2
		}
		return reply("replica", true)
	case "promote":
		switch {
		case !slices.Contains(m.config, me):
			return nil, errors.New("client exited with status 1"), true
		case m.pending[me] > 0:
			m.violate("member %s was elected while it still copied the primary", me)
			return nil, errors.New("client exited with status 1"), true
		case m.stepFails > 0:
			m.stepFails--
			return nil, errors.New("client exited with status 1"), true
		}
		if me != m.primary {
			m.log = append(m.log, "stepup "+me)
			from := m.primary
			m.primary, m.freshTerm = me, true
			if m.afterStepUp != nil {
				m.afterStepUp(m, from, me)
			}
		}
		return reply("primary", true)
	case "rs_sync":
		want := q.GetMembers()
		if len(m.config) == 0 { // replSetInitiate with the target alone
			m.config, m.primary = []string{q.GetTarget()}, q.GetTarget()
		}
		if me != m.primary {
			return nil, errors.New("not primary"), true
		}
		var add, del []string
		for _, w := range want {
			if !slices.Contains(m.config, w) {
				add = append(add, w)
			}
		}
		for _, h := range m.config {
			if !slices.Contains(want, h) {
				del = append(del, h)
			}
		}
		if len(add)+len(del) > 1 {
			m.violate("one rs_sync changes %d voters: +%v -%v", len(add)+len(del), add, del)
			return nil, errors.New("client exited with status 1"), true
		}
		if len(add)+len(del) == 0 {
			return reply("primary", true)
		}
		if m.freshTerm {
			m.freshTerm = false
			// What the real agent returns: it never forwards the client's stderr.
			return nil, errors.New("client exited with status 1"), true
		}
		if len(add) == 1 {
			m.config = append(m.config, add[0])
			m.pending[add[0]] = m.syncPolls
			m.log = append(m.log, "add "+add[0])
			return reply("primary", true)
		}
		if del[0] == m.primary {
			m.violate("the primary %s was removed", del[0])
			return nil, errors.New("client exited with status 1"), true
		}
		rest := slices.DeleteFunc(slices.Clone(m.config), func(h string) bool { return h == del[0] })
		up := 0
		for _, h := range rest {
			if m.pending[h] == 0 {
				up++
			}
		}
		if up < len(rest)/2+1 {
			m.violate("removing %s leaves %d of %d members in sync", del[0], up, len(rest))
			return nil, errors.New("client exited with status 1"), true
		}
		m.config = rest
		m.log = append(m.log, "del "+del[0])
		return reply("primary", true)
	}
	return nil, nil, false
}

func (m *mongoSet) snapshot() (config []string, primary string, log []string, bad []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.config), m.primary, slices.Clone(m.log), slices.Clone(m.bad)
}

// check fails the test on a broken MongoDB rule and on a set that differs from the members the
// panel recorded.
func (m *mongoSet) check(e *tenv, svc string, want int, in func(node string) bool) {
	e.t.Helper()
	config, primary, _, bad := m.snapshot()
	if len(bad) > 0 {
		e.t.Fatalf("MongoDB rules broken: %v", bad)
	}
	ms := e.members(svc)
	if len(ms) != want {
		e.t.Fatalf("%d members, want %d: %+v", len(ms), want, ms)
	}
	var aliases []string
	for _, mem := range ms {
		aliases = append(aliases, databases.MemberAlias("x", mem.Ordinal))
		if !in(mem.NodeID) {
			e.t.Errorf("member %d is on %s, outside the regions", mem.Ordinal, mem.NodeID)
		}
		if is := e.live(svc)[mem.Ordinal]; len(is) != 1 {
			e.t.Errorf("member %d runs %d instance(s)", mem.Ordinal, len(is))
		}
	}
	slices.Sort(aliases)
	if got := slices.Sorted(slices.Values(config)); !slices.Equal(got, aliases) {
		e.t.Errorf("replica set %v, recorded members %v", got, aliases)
	}
	if rec := e.primaryOf(svc); primary == "" || databases.MemberAlias("x", rec) != primary {
		e.t.Errorf("recorded primary %d, elected %q", rec, primary)
	}
	for _, mem := range ms {
		if mem.Role == core.DBPrimary && !in(mem.NodeID) {
			e.t.Errorf("the primary is on %s, outside the regions", mem.NodeID)
		}
	}
}

func allIngress(t *testing.T, e *tenv, nodes ...string) {
	t.Helper()
	for _, id := range nodes {
		n, _ := e.st.System().Node(context.Background(), id)
		n.Ingress = true
		if err := e.st.System().UpsertNode(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
}

// Taking a node offline moves a replicated MongoDB's member off it by replication (it was
// refused before): a member is added elsewhere and copies the primary, the primary moves by a
// step-up when it was on the node, and the member leaves the set; each reconfig changes one voter.
func TestOfflineEvacuatesReplicatedMongo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		primary bool
	}{{"a replica on the node", false}, {"the primary on the node", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newTestEnv(t, 4)
			allIngress(t, e, "node2", "node3", "node4")
			set := newMongoSet(e)
			s := mongoCluster(e, "svc_x", 3)
			e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
			e.settle()
			ord := 1
			if tc.primary {
				ord = 0
			}
			node := e.live(s.ID)[ord][0].NodeID
			set.mu.Lock()
			set.log = nil // the steps of the move only
			set.mu.Unlock()
			if err := e.o.TakeNodeOffline(ctx, node); err != nil {
				t.Fatal(err)
			}
			if r := waitOffline(t, e.o, node); r.State != core.NodeOfflineDone {
				t.Fatalf("%+v", r)
			}
			set.check(e, s.ID, 3, func(n string) bool { return n != node })
			for _, is := range e.live(s.ID) {
				for _, i := range is {
					if i.NodeID == node {
						t.Errorf("instance %s (member %d) still on %s", i.ID, i.Member, node)
					}
				}
			}
			_, _, log, _ := set.snapshot()
			add := slices.IndexFunc(log, func(s string) bool { return strings.HasPrefix(s, "add ") })
			step := slices.IndexFunc(log, func(s string) bool { return strings.HasPrefix(s, "stepup ") })
			del := slices.IndexFunc(log, func(s string) bool { return s == "del x--m"+fmt.Sprint(ord) })
			// The primary leaves only after another member took over (the deployment's rolling
			// switchover may also elect a replica first when the primary was not on the node).
			if add < 0 || del < add || tc.primary && (step < add || del < step) {
				t.Fatalf("steps %v: want the member added first, then (primary only) the step-up, then the removal of member %d", log, ord)
			}
		})
	}
}

// A region change moves a MongoDB the same way: the members outside the list are replaced by
// in-region ones (here two of three, five voters at the peak), and one that is a single member
// moves through a temporary pair.
func TestClusterRegionsMovesMongo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas int
	}{{"three members, two outside", 3}, {"one member", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 5)
			labelNodes(t, e, map[string]string{"node1": "hk", "node2": "hk", "node3": "hk", "node4": "us-west", "node5": "us-west"})
			set := newMongoSet(e)
			s := mongoCluster(e, "svc_x", tc.replicas)
			setDeployRegions(t, e, s.ID, 0, "hk")
			e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
			e.settle()
			// node3 changes region too, so one of three members already is in the new list.
			labelNodes(t, e, map[string]string{"node3": "us-west"})
			setDeployRegions(t, e, s.ID, 0, "us-west")
			e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
			e.settle()
			set.check(e, s.ID, tc.replicas, func(n string) bool { return n == "node3" || n == "node4" || n == "node5" })
			if _, _, log, _ := set.snapshot(); !slices.ContainsFunc(log, func(s string) bool { return strings.HasPrefix(s, "del ") }) {
				t.Fatalf("no member left the set: %v", log)
			}
		})
	}
}

// An election the set makes by itself after the switchover (the outside member wins again) must
// not be overwritten by the recorded primary: the outside member stays in the set, the
// deployment fails without removing anything, and the next one finishes the move.
func TestClusterMongoEvacuationFollowsElection(t *testing.T) {
	e := newTestEnv(t, 4)
	set := newMongoSet(e)
	s := mongoCluster(e, "svc_x", 3)
	e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
	e.settle()
	node := e.live(s.ID)[0][0].NodeID // the primary's
	set.mu.Lock()
	set.afterStepUp = func(m *mongoSet, from, _ string) { m.primary, m.afterStepUp = from, nil }
	set.mu.Unlock()
	for _, n := range []string{"node1", "node2", "node3", "node4"} {
		region := "ok"
		if n == node {
			region = "gone"
		}
		labelNodes(t, e, map[string]string{n: region})
	}
	setDeployRegions(t, e, s.ID, 0, "ok")
	d := e.wait(e.queue(s.ID, nil).ID, core.DeployFailed)
	// The switchover did happen; an election then gave the primary back to the outside member,
	// which is not "no replica could take over".
	if !strings.Contains(d.Error, "n election made member") || strings.Contains(strings.ToLower(d.Error), "no replica in the deployment regions") {
		t.Fatalf("error %q", d.Error)
	}
	config, primary, log, bad := set.snapshot()
	if len(bad) > 0 {
		t.Fatalf("MongoDB rules broken: %v", bad)
	}
	if slices.ContainsFunc(log, func(s string) bool { return strings.HasPrefix(s, "del ") }) || len(config) != 4 {
		t.Fatalf("a member was removed although the outside member is the primary again: %v %v", config, log)
	}
	if rec := e.primaryOf(s.ID); databases.MemberAlias("x", rec) != primary {
		t.Fatalf("recorded primary %d, elected %s", rec, primary)
	}
	e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
	e.settle()
	set.check(e, s.ID, 3, func(n string) bool { return n != node })
}

// A lost election (the member is a little behind) is tried again; the primary stays meanwhile.
func TestClusterMongoStepUpRetried(t *testing.T) {
	e := newTestEnv(t, 3)
	set := newMongoSet(e)
	mongoCluster(e, "svc_x", 3)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	set.mu.Lock()
	set.stepFails = 2
	set.mu.Unlock()
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	if _, primary, _, bad := set.snapshot(); len(bad) > 0 || primary != "x--m1" || e.primaryOf("svc_x") != 1 {
		t.Fatalf("primary %q (recorded %d), broken rules %v", primary, e.primaryOf("svc_x"), bad)
	}
}
