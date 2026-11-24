package deploy

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// readEnv deploys a three-member PostgreSQL over two regions and answers its members' status
// with lag[instance container], so a test can make a replica lag.
type readEnv struct {
	*tenv
	mu  sync.Mutex
	lag map[string]int64 // member ordinal -> replay delay seconds; -1: does not answer
}

func newReadEnv(t *testing.T) *readEnv {
	t.Helper()
	fw := newFakeForwarder("node1", "node2", "node3")
	fw.readCap = map[string]bool{"node1": true, "node2": true, "node3": true}
	e := newTestEnv(t, 3, func(c *Config) { c.ReadRouteInterval = -1 })
	e.stop()
	e.fw = fw
	e.start(func(c *Config) { c.ReadRouteInterval = -1 })
	labelNodes(t, e, map[string]string{"node1": "nrt", "node2": "nrt", "node3": "sgp"})
	pgCluster(e, "svc_pg", 3)
	setDeployRegions(t, e, "svc_pg", 0, "nrt", "sgp")
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	e.settle()
	r := &readEnv{tenv: e, lag: map[string]int64{}}
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil || q.GetOp() != "status" {
			return nil, nil, false
		}
		e.agents.mu.Lock()
		primary := e.agents.primaries[q.GetContainerId()]
		e.agents.mu.Unlock()
		role := "replica"
		if primary {
			role = "primary"
		}
		ord := -1
		for o, in := range e.live("svc_pg") {
			for _, i := range in {
				if i.ContainerID == q.GetContainerId() {
					ord = o
				}
			}
		}
		r.mu.Lock()
		secs, known := r.lag[string(rune('0'+ord))]
		r.mu.Unlock()
		if known && secs < 0 {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "client exited with status 2"}, nil, true
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Role: role, Ready: true, LagSeconds: secs, Position: "0/1000000"}}}, nil, true
	})
	return r
}

func (r *readEnv) setLag(ordinal int, secs int64) {
	r.mu.Lock()
	r.lag[string(rune('0'+ordinal))] = secs
	r.mu.Unlock()
}

// reads lists the read entries sent: node -> members of the last proxy_read.
func (r *readEnv) reads() map[string][]string {
	out := map[string][]string{}
	for _, s := range r.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == "proxy_read" {
			out[s.node] = q.GetMembers()
		}
	}
	return out
}

// Each proxy is pointed at its nearest replicas: on its own node, else in its region, else any;
// a replica past the lag threshold leaves the lists, with none left they name the primary, and
// a recovered replica comes back. An unchanged list is not sent twice.
func TestReadRoutePassPointsProxiesAtNearestReplicas(t *testing.T) {
	r := newReadEnv(t)
	ctx := context.Background()
	nodeOf := memberNodes(r.tenv, "svc_pg")
	primary := ""
	for _, m := range r.members("svc_pg") {
		if m.Role == core.DBPrimary {
			primary = databases.MemberAlias("pg", m.Ordinal)
		}
	}
	r.agents.reset()
	r.o.readRoutePass(ctx)
	got := r.reads()
	if len(got) != 3 {
		t.Fatalf("proxy_read went to %v, want one per member node", got)
	}
	for node, members := range got {
		var own string
		for o, n := range nodeOf {
			if n == node {
				own = databases.MemberAlias("pg", o)
			}
		}
		if own == primary {
			// the proxy on the primary's node has no replica of its own: its region, else any
			if len(members) == 0 || slices.Contains(members, primary) {
				t.Errorf("%s (the primary's node) reads from %v", node, members)
			}
			continue
		}
		if len(members) != 1 || members[0] != own {
			t.Errorf("%s reads from %v, want its own replica %s", node, members, own)
		}
	}
	// Nothing changed: nothing is sent again.
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if n := len(r.reads()); n != 0 {
		t.Fatalf("%d unchanged read lists were sent again", n)
	}
	// Every replica lags past the threshold: the lists are the primary alone, and the timeline
	// says so once.
	for o := range nodeOf {
		if databases.MemberAlias("pg", o) != primary {
			r.setLag(o, 31)
		}
	}
	r.agents.reset()
	r.o.readRoutePass(ctx)
	for node, members := range r.reads() {
		if len(members) != 1 || members[0] != primary {
			t.Errorf("%s with every replica lagging reads from %v, want the primary %s", node, members, primary)
		}
	}
	if len(r.reads()) != 3 {
		t.Fatalf("lists sent after the lag: %v", r.reads())
	}
	live, err := r.st.Org(r.org).LiveDeployment(ctx, "svc_pg", r.env)
	if err != nil {
		t.Fatal(err)
	}
	if ev := r.events(live.ID); !strings.Contains(ev, "falls back to the primary") {
		t.Errorf("no fallback event:\n%s", ev)
	}
	// A replica that does not answer stays out; one that catches up returns.
	for o := range nodeOf {
		if databases.MemberAlias("pg", o) != primary {
			r.setLag(o, 0)
		}
	}
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if back := r.reads(); !reflect.DeepEqual(back, got) {
		t.Fatalf("after the replicas recovered the lists are %v, want %v again", back, got)
	}
}

// A node whose agent has no proxy_read is left alone, and so is a database a deployment holds.
func TestReadRoutePassSkipsAgentsWithoutTheCapability(t *testing.T) {
	r := newReadEnv(t)
	ctx := context.Background()
	r.fw.mu.Lock()
	r.fw.readCap = map[string]bool{"node1": true}
	r.fw.mu.Unlock()
	r.agents.reset()
	r.o.readRoutePass(ctx)
	for node := range r.reads() {
		if node != "node1" {
			t.Errorf("proxy_read sent to %s whose agent does not have it", node)
		}
	}
	r.o.mu.Lock()
	r.o.held["svc_pg|"]++
	r.o.mu.Unlock()
	r.o.rr.mu.Lock()
	r.o.rr.sent = nil
	r.o.rr.mu.Unlock()
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if len(r.reads()) != 0 {
		t.Errorf("proxy_read sent while a deployment holds the service: %v", r.reads())
	}
}
