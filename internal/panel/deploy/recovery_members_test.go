package deploy

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// exitedAgent answers RecoverContainer and DatabaseControl as a node on which the containers in
// down have exited.
type exitedAgent struct {
	mu   sync.Mutex
	down map[string]bool // container ids
	fail bool            // the node does not answer inspections
}

func (x *exitedAgent) stop(is ...core.Instance) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, i := range is {
		x.down[i.ContainerID] = true
	}
}

func (x *exitedAgent) hook(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if rc := m.GetRecoverContainer(); rc != nil {
		if x.fail {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: "engine unavailable"}, nil, true
		}
		out := "running"
		if x.down[rc.ContainerId] {
			out = "exited"
			if !rc.InspectOnly {
				out = "started"
				delete(x.down, rc.ContainerId)
			}
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_RecoverContainer{
			RecoverContainer: &agentpb.RecoverContainerResult{Outcome: out}}}, nil, true
	}
	if q := m.GetDatabaseControl(); q != nil && x.down[q.ContainerId] {
		return &agentpb.CommandResult{RequestId: m.RequestId, Error: "container is not running"}, nil, true
	}
	return nil, nil, false
}

func membersOf(live map[int][]core.Instance) []core.Instance {
	var out []core.Instance
	for m, is := range live {
		if m != databases.ProxyMember {
			out = append(out, is...)
		}
	}
	return out
}

// Every member of a replicated database stopped with the engine: the redeploy starts the
// recorded primary first, as the primary and on its data, and only then the replicas.
func TestRedeployStartsAnExitedPrimaryFirst(t *testing.T) {
	kinds := map[string]func(*tenv, string, int) *core.Service{"redis": redisCluster, "postgres": pgCluster, "mysql": mysqlCluster}
	for kind, create := range kinds {
		for _, tc := range []struct {
			name string
			only int // -1: all members are down
			want []string
		}{
			{"all", -1, []string{"0:primary:", "1:replica:", "2:replica:"}},
			{"primary", 0, []string{"0:primary:", "1:replica:", "2:replica:"}},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				e := newTestEnv(t, 3)
				create(e, "svc_x", 3)
				e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
				e.settle()
				x := &exitedAgent{down: map[string]bool{}}
				for _, i := range membersOf(e.live("svc_x")) {
					if tc.only < 0 || i.Member == tc.only {
						x.stop(i)
					}
				}
				e.agents.setHook(x.hook)
				e.agents.reset()
				e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
				var got []string
				for _, s := range memberStarts(e) {
					if !strings.HasPrefix(s, ":") { // not a proxy
						got = append(got, s)
					}
				}
				if len(got) != len(tc.want) {
					t.Fatalf("starts %v, want %v", got, tc.want)
				}
				for n := range got {
					if !strings.HasPrefix(got[n], tc.want[n]) {
						t.Fatalf("starts %v, want %v", got, tc.want)
					}
				}
				for _, s := range e.agents.cmds("run") {
					if s.msg.GetRun().GetEnv()[databases.EnvReseed] != "" {
						t.Errorf("member %s was told to discard its data", s.msg.GetRun().GetEnv()[databases.EnvMember])
					}
				}
				if p := e.primaryOf("svc_x"); p != 0 {
					t.Errorf("primary is member %d, want 0", p)
				}
			})
		}
	}
}

// A node that cannot tell is not evidence: the primary is not stopped.
func TestRedeployKeepsMembersOfANodeThatDoesNotAnswer(t *testing.T) {
	e := newTestEnv(t, 1)
	redisCluster(e, "svc_x", 2)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	x := &exitedAgent{down: map[string]bool{}, fail: true}
	x.stop(membersOf(e.live("svc_x"))...)
	for _, i := range membersOf(e.live("svc_x")) {
		e.agents.setHook(x.hook)
		if e.o.containerGone(t.Context(), i) {
			t.Errorf("member %d taken for exited", i.Member)
		}
	}
}

// Members that stop while a deployment of their database runs are started once it is over.
func TestMembersStoppedDuringADeployment(t *testing.T) {
	for _, again := range []bool{true, false} { // false: the deployment replaced them, or they run
		e := newTestEnv(t, 1)
		redisCluster(e, "svc_x", 2)
		d := e.queue("svc_x", nil)
		e.wait(d.ID, core.DeployLive)
		e.settle()
		members := membersOf(e.live("svc_x"))
		x := &exitedAgent{down: map[string]bool{}}
		if again {
			x.stop(members...)
		}
		e.agents.setHook(x.hook)
		e.o.mu.Lock()
		e.o.held["svc_x|"]++ // what is queued here must not run
		e.o.mu.Unlock()
		ctx, os := t.Context(), e.st.Org(e.org)
		busy := &core.Deployment{ID: "dep_busy", OrgID: e.org, ProjectID: d.ProjectID, ServiceID: "svc_x", EnvironmentID: e.env,
			Status: core.DeployStarting, Trigger: "manual", CreatedAt: time.Now()}
		if err := os.CreateDeployment(ctx, busy); err != nil {
			t.Fatal(err)
		}
		n, err := e.st.System().Node(ctx, members[0].NodeID)
		if err != nil {
			t.Fatal(err)
		}
		e.o.queueClusterRestarts(ctx, *n, members)
		queued := func() int {
			ds, err := os.Deployments(ctx, "svc_x", e.env, 20)
			if err != nil {
				t.Fatal(err)
			}
			return len(slices.DeleteFunc(ds, func(d core.Deployment) bool { return d.Status != core.DeployQueued }))
		}
		if got := queued(); got != 0 {
			t.Fatalf("%d redeploys queued next to a running one", got)
		}
		if err := os.UpdateDeploymentStatus(ctx, busy.ID, core.DeployStarting, core.DeployFailed, "no", time.Now()); err != nil {
			t.Fatal(err)
		}
		e.o.bg.Wait()
		want := 0
		if again {
			want = 1
		}
		if got := queued(); got != want {
			t.Errorf("down=%v: %d redeploys queued after the deployment ended, want %d", again, got, want)
		}
	}
}
