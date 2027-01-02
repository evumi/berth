package deploy

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// A MySQL primary whose container restarted answers read-only. It is opened for writes again
// when, and only when, the other members agree that it is the primary.
func TestReopenRestartedMySQLPrimary(t *testing.T) {
	replica := &agentpb.DatabaseControlResult{Role: "replica", Ready: true}
	readOnly := &agentpb.DatabaseControlResult{Role: "replica"}
	writable := &agentpb.DatabaseControlResult{Role: "primary", Ready: true}
	for _, tc := range []struct {
		name     string
		replicas int
		member   int // whose container started
		hello    bool
		status   map[int]*agentpb.DatabaseControlResult // nil: an error
		booting  int                                    // status calls of the primary that fail first
		pending  bool
		exited   int // a member whose container does not run
		want     bool
		minLooks int // status calls of the primary, at least
		maxLooks int // at most; 0: any
	}{
		{name: "one member", replicas: 1, status: map[int]*agentpb.DatabaseControlResult{0: readOnly}, want: true},
		{name: "one member, hello", replicas: 1, hello: true, status: map[int]*agentpb.DatabaseControlResult{0: readOnly}, want: true},
		{name: "still starting", replicas: 1, booting: 5, status: map[int]*agentpb.DatabaseControlResult{0: readOnly}, want: true},
		{name: "cluster", replicas: 3, status: map[int]*agentpb.DatabaseControlResult{0: readOnly, 1: replica, 2: replica}, want: true},
		{name: "a replica started", replicas: 3, member: 1, status: map[int]*agentpb.DatabaseControlResult{0: readOnly, 1: replica, 2: replica}, want: true},
		{name: "already writable", replicas: 3, status: map[int]*agentpb.DatabaseControlResult{0: writable, 1: replica, 2: replica}},
		{name: "another member is writable", replicas: 3, status: map[int]*agentpb.DatabaseControlResult{0: readOnly, 1: writable, 2: replica}},
		{name: "follows another member", replicas: 3, status: map[int]*agentpb.DatabaseControlResult{0: replica, 1: replica, 2: replica}},
		{name: "a member never answers", replicas: 3, status: map[int]*agentpb.DatabaseControlResult{0: readOnly, 1: nil, 2: replica}, want: true, minLooks: mysqlReopenPeerLooks + 1},
		{name: "a member does not run", replicas: 3, exited: 1, status: map[int]*agentpb.DatabaseControlResult{0: readOnly, 1: nil, 2: replica}, want: true, maxLooks: 1},
		{name: "one never answers, another is writable", replicas: 3, status: map[int]*agentpb.DatabaseControlResult{0: readOnly, 1: nil, 2: writable}},
		{name: "unresolved switchover", replicas: 3, pending: true, status: map[int]*agentpb.DatabaseControlResult{0: readOnly, 1: replica, 2: replica}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 3)
			mysqlCluster(e, "svc_x", tc.replicas)
			e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
			e.settle()
			live := e.live("svc_x")
			member := map[string]int{}
			for _, i := range membersOf(live) {
				member[i.ContainerID] = i.Member
			}
			if tc.pending {
				m := e.members("svc_x")[1]
				m.PromotionPending = true
				if err := e.st.Org(e.org).PutDBMember(t.Context(), &m); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			var promoted []int
			booting, looks := tc.booting, 0
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				if rc := m.GetRecoverContainer(); rc.GetInspectOnly() {
					if n, ok := member[rc.ContainerId]; ok && tc.exited > 0 && n == tc.exited {
						return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_RecoverContainer{
							RecoverContainer: &agentpb.RecoverContainerResult{Outcome: "exited"}}}, nil, true
					}
					return nil, nil, false
				}
				q := m.GetDatabaseControl()
				if q == nil || q.GetOp() != "status" && q.GetOp() != "promote" {
					return nil, nil, false
				}
				mu.Lock()
				defer mu.Unlock()
				n, ok := member[q.ContainerId]
				if !ok {
					return nil, nil, false
				}
				if n == 0 && q.GetOp() == "status" {
					looks++
				}
				st := tc.status[n]
				if n == 0 && booting > 0 {
					booting--
					st = nil
				}
				if st == nil {
					return nil, errors.New("not ready"), true
				}
				if q.GetOp() == "promote" {
					promoted = append(promoted, n)
					st = writable
				}
				return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: st}}, nil, true
			})
			i := live[tc.member][0]
			if tc.hello {
				n, err := e.st.System().Node(t.Context(), i.NodeID)
				if err != nil {
					t.Fatal(err)
				}
				e.o.OnHello(t.Context(), *n, &agentpb.Hello{NodeId: i.NodeID, Containers: []*agentpb.RunningContainer{
					{InstanceId: i.ID, ContainerId: i.ContainerID, State: "running", BackendAddr: i.BackendAddr}}})
			} else {
				e.o.OnEvent(i.NodeID, &agentpb.ContainerEvent{InstanceId: i.ID, ContainerId: i.ContainerID, Action: "start"})
			}
			e.o.bg.Wait()
			mu.Lock()
			defer mu.Unlock()
			var want []int
			if tc.want {
				want = []int{0}
			}
			if !slices.Equal(promoted, want) {
				t.Errorf("opened members %v for writes, want %v", promoted, want)
			}
			if looks < tc.minLooks || tc.maxLooks > 0 && looks > tc.maxLooks {
				t.Errorf("looked %d times, want %d to %d", looks, tc.minLooks, tc.maxLooks)
			}
		})
	}
}

// Opening the primary comes before the passes over its proxies, which would wait for a writable
// primary while holding what opening it needs.
func TestMySQLProxyPassesWaitForTheWriter(t *testing.T) {
	e := newTestEnv(t, 1)
	mysqlCluster(e, "svc_x", 1)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	member := e.live("svc_x")[0][0]
	in, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "status" && q.ContainerId == member.ContainerID {
			once.Do(func() { close(in); <-goOn })
		}
		return nil, nil, false
	})
	e.o.OnEvent(member.NodeID, &agentpb.ContainerEvent{InstanceId: member.ID, ContainerId: member.ContainerID, Action: "start"})
	<-in
	if !e.o.mysqlReopening("svc_x", e.env) {
		t.Error("the passes do not see that the primary is being opened")
	}
	close(goOn)
	e.o.bg.Wait()
	if e.o.mysqlReopening("svc_x", e.env) {
		t.Error("the passes stay held after the primary was opened")
	}
}

// A deployment can hold the database longer than all looks take, and then fail.
func TestReopenMySQLOutlastsADeployment(t *testing.T) {
	e := newTestEnv(t, 1)
	mysqlCluster(e, "svc_x", 1)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	member := e.live("svc_x")[0][0]
	var mu sync.Mutex
	promoted := 0
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil || q.ContainerId != member.ContainerID {
			return nil, nil, false
		}
		mu.Lock()
		defer mu.Unlock()
		if q.GetOp() == "promote" {
			promoted++
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica"}}}, nil, true
	})
	k := "svc_x|" + e.env
	e.o.mu.Lock()
	e.o.active[k] = &activeRun{}
	e.o.mu.Unlock()
	looks, sleep := 0, e.o.cfg.Sleep
	e.o.cfg.Sleep = func(ctx context.Context, d time.Duration) error {
		if d != mysqlReopenDelay {
			return sleep(ctx, d)
		}
		if looks++; looks == mysqlReopenAttempts+5 {
			e.o.mu.Lock()
			delete(e.o.active, k)
			e.o.mu.Unlock()
		}
		return ctx.Err()
	}
	e.o.reopenMySQL(member)
	e.o.bg.Wait()
	if promoted != 1 {
		t.Errorf("opened %d times for writes, want once", promoted)
	}
}

// A primary that stays down must not keep dead replicas in the read entry for long.
func TestMySQLReopeningLosesPriority(t *testing.T) {
	e := newTestEnv(t, 1)
	now := e.o.cfg.Now()
	e.o.reopening = map[string]*mysqlReopen{"svc_x|" + e.env: {since: now.Add(-mysqlReopenPriority / 2)}}
	if !e.o.mysqlReopening("svc_x", e.env) {
		t.Error("the passes do not wait at first")
	}
	e.o.reopening["svc_x|"+e.env].since = now.Add(-2 * mysqlReopenPriority)
	if e.o.mysqlReopening("svc_x", e.env) {
		t.Error("the passes still wait")
	}
}
