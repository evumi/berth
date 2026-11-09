package deploy

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// lostPrimaryHook makes replicas report a broken link to the primary at the given offsets
// (container id -> offset), as Redis does once its primary's node is gone.
func lostPrimaryHook(e *tenv, offsets map[string]string) func(string, *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	return func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil || q.GetOp() != "status" {
			return nil, nil, false
		}
		e.agents.mu.Lock()
		primary := e.agents.primaries[q.GetContainerId()]
		e.agents.mu.Unlock()
		pos, ok := offsets[q.GetContainerId()]
		if primary || !ok {
			return nil, nil, false
		}
		res := okRes(m)
		res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: false, Position: pos}}
		return res, nil, true
	}
}

func dbOps(e *tenv, op string) []*agentpb.DatabaseControl {
	var out []*agentpb.DatabaseControl
	for _, s := range e.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == op {
			out = append(out, q)
		}
	}
	return out
}

// redisWithLostPrimary deploys a three-member Redis and takes its primary's node offline.
func redisWithLostPrimary(t *testing.T) (*tenv, string, map[int]core.Instance) {
	e := newTestEnv(t, 3, func(c *Config) { c.OfflineGrace = time.Hour })
	redisCluster(e, "svc_x", 3)
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	members := map[int]core.Instance{}
	for o, is := range e.live("svc_x") {
		if o != databases.ProxyMember {
			members[o] = is[0]
		}
	}
	old := members[e.primaryOf("svc_x")].NodeID
	mustOffline(t, e, old, time.Now())
	e.agents.reset()
	return e, old, members
}

func TestRedisFailoverPromotesTheMostAdvancedReplica(t *testing.T) {
	e, old, members := redisWithLostPrimary(t)
	e.agents.setHook(lostPrimaryHook(e, map[string]string{members[1].ContainerID: "100", members[2].ContainerID: "250"}))
	if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	if p := e.primaryOf("svc_x"); p != 2 {
		t.Fatalf("primary %d, want the replica at the larger offset", p)
	}
	promotes := dbOps(e, "promote")
	if len(promotes) != 1 || promotes[0].GetContainerId() != members[2].ContainerID {
		t.Fatalf("promotes %+v", promotes)
	}
	follows := dbOps(e, "follow")
	if len(follows) != 1 || follows[0].GetContainerId() != members[1].ContainerID || follows[0].GetTarget() != databases.MemberAlias("x", 2) {
		t.Fatalf("follows %+v", follows)
	}
	// A retry finds the cluster already moved and does nothing.
	e.agents.reset()
	if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	if n := len(dbOps(e, "promote")); n != 0 {
		t.Fatalf("promoted again: %d", n)
	}
}

func TestRedisFailoverWaitsWhileAReplicaStillReachesThePrimary(t *testing.T) {
	e, old, members := redisWithLostPrimary(t)
	// Member 1 lost the primary, member 2 still streams from it (the default fake answer):
	// only the panel lost the node.
	e.agents.setHook(lostPrimaryHook(e, map[string]string{members[1].ContainerID: "900"}))
	if err := e.o.failoverNow(context.Background(), old); !errors.Is(err, errFailoverPending) {
		t.Fatalf("err %v, want pending", err)
	}
	if p := e.primaryOf("svc_x"); p != 0 || len(dbOps(e, "promote")) != 0 {
		t.Fatalf("promoted although the primary is alive: primary %d", p)
	}
}

func TestRedisFailoverWaitsForARunningDeployment(t *testing.T) {
	e, old, members := redisWithLostPrimary(t)
	e.agents.setHook(lostPrimaryHook(e, map[string]string{members[1].ContainerID: "1", members[2].ContainerID: "2"}))
	_, release, _ := e.o.claimRecovery(context.Background(), members[1])
	if release == nil {
		t.Fatal("could not claim the slot")
	}
	err := e.o.failoverNow(context.Background(), old)
	release()
	if !errors.Is(err, errFailoverPending) || e.primaryOf("svc_x") != 0 {
		t.Fatalf("err %v primary %d", err, e.primaryOf("svc_x"))
	}
}

func TestReconnectedFormerRedisPrimaryFollowsTheNewOne(t *testing.T) {
	e, old, members := redisWithLostPrimary(t)
	e.agents.setHook(lostPrimaryHook(e, map[string]string{members[1].ContainerID: "5", members[2].ContainerID: "3"}))
	if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	if e.primaryOf("svc_x") != 1 {
		t.Fatalf("primary %d", e.primaryOf("svc_x"))
	}
	// The old primary's container never heard of the promotion and still runs as a primary.
	var mu sync.Mutex
	var fenced []*agentpb.DatabaseControl
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "follow" {
			mu.Lock()
			fenced = append(fenced, q)
			mu.Unlock()
		}
		return nil, nil, false
	})
	e.agents.mu.Lock()
	e.agents.offline[old] = false
	e.agents.mu.Unlock()
	e.o.fenceRedisPrimaries(context.Background(), old)
	mu.Lock()
	defer mu.Unlock()
	if len(fenced) != 1 || fenced[0].GetContainerId() != members[0].ContainerID || fenced[0].GetTarget() != databases.MemberAlias("x", 1) {
		t.Fatalf("fenced %+v", fenced)
	}
	// Nothing to do once it follows.
	e.agents.mu.Lock()
	delete(e.agents.primaries, members[0].ContainerID)
	e.agents.mu.Unlock()
	fenced = nil
	mu.Unlock()
	e.o.fenceRedisPrimaries(context.Background(), old)
	mu.Lock()
	if len(fenced) != 0 {
		t.Fatalf("fenced a replica: %+v", fenced)
	}
}

func TestRedisFailoverWaitsWhenAReplicaDoesNotAnswer(t *testing.T) {
	e, old, members := redisWithLostPrimary(t)
	lost := lostPrimaryHook(e, map[string]string{members[1].ContainerID: "900"})
	// Member 2 is on a connected node but its status fails: it may still stream from the primary.
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "status" && q.GetContainerId() == members[2].ContainerID {
			return nil, errors.New("container not answering"), true
		}
		return lost(n, m)
	})
	if err := e.o.failoverNow(context.Background(), old); !errors.Is(err, errFailoverPending) {
		t.Fatalf("err %v, want pending", err)
	}
	if p := e.primaryOf("svc_x"); p != 0 || len(dbOps(e, "promote")) != 0 {
		t.Fatalf("promoted beside an unknown replica: primary %d", p)
	}
}

func TestReconnectedRedisPrimaryYieldsToAnUnrecordedPromotion(t *testing.T) {
	e, old, members := redisWithLostPrimary(t)
	// A promotion of member 2 ran but was not recorded (the failover was cancelled by the reconnect).
	e.agents.mu.Lock()
	e.agents.primaries[members[2].ContainerID] = true
	e.agents.offline[old] = false
	e.agents.mu.Unlock()
	e.o.fenceRedisPrimaries(context.Background(), old)
	if p := e.primaryOf("svc_x"); p != 2 {
		t.Fatalf("recorded primary %d, want the promoted member", p)
	}
	follows := dbOps(e, "follow")
	if len(follows) != 1 || follows[0].GetContainerId() != members[0].ContainerID || follows[0].GetTarget() != databases.MemberAlias("x", 2) {
		t.Fatalf("follows %+v", follows)
	}
}

func TestRedisFailoverRetryReturnsAnEarlyPromotionWhileThePrimaryLives(t *testing.T) {
	e, old, members := redisWithLostPrimary(t)
	// An earlier attempt promoted member 1 without recording it; member 2 still streams from
	// the primary (the default fake answer), so the primary is alive.
	e.agents.mu.Lock()
	e.agents.primaries[members[1].ContainerID] = true
	e.agents.mu.Unlock()
	if err := e.o.failoverNow(context.Background(), old); !errors.Is(err, errFailoverPending) {
		t.Fatalf("err %v, want pending", err)
	}
	if p := e.primaryOf("svc_x"); p != 0 {
		t.Fatalf("recorded primary %d beside a live primary", p)
	}
	follows := dbOps(e, "follow")
	if len(follows) != 1 || follows[0].GetContainerId() != members[1].ContainerID || follows[0].GetTarget() != databases.MemberAlias("x", 0) {
		t.Fatalf("follows %+v", follows)
	}
}

func TestReconnectedRedisPrimaryFenceRetriesUntilItFollows(t *testing.T) {
	e, old, members := redisWithLostPrimary(t)
	e.agents.setHook(lostPrimaryHook(e, map[string]string{members[1].ContainerID: "5", members[2].ContainerID: "3"}))
	if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	// The returning container does not answer at first, as right after a node restart.
	var mu sync.Mutex
	failures := 1
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "status" && q.GetContainerId() == members[0].ContainerID {
			mu.Lock()
			defer mu.Unlock()
			if failures > 0 {
				failures--
				return nil, errors.New("container starting"), true
			}
		}
		return nil, nil, false
	})
	e.agents.mu.Lock()
	e.agents.offline[old] = false
	e.agents.mu.Unlock()
	e.agents.reset()
	e.o.fenceRedisUntilDone(old)
	follows := dbOps(e, "follow")
	if len(follows) != 1 || follows[0].GetContainerId() != members[0].ContainerID || follows[0].GetTarget() != databases.MemberAlias("x", 1) {
		t.Fatalf("follows %+v", follows)
	}
}

// A recorded promotion re-pushes the gateways and KV/queue entries that name the primary.
func TestRedisFailoverRepushesBackends(t *testing.T) {
	e := newTestEnv(t, 3, func(c *Config) { c.OfflineGrace = time.Hour })
	e.stop()
	bp := &backendPushes{}
	e.hooks.DatabaseBackendsChanged = func(_ string, svc core.Service, _ core.Environment) {
		bp.mu.Lock()
		bp.svcs = append(bp.svcs, svc.ID)
		bp.mu.Unlock()
	}
	e.start()
	redisCluster(e, "svc_x", 3)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	members := map[int]core.Instance{}
	for o, is := range e.live("svc_x") {
		if o != databases.ProxyMember {
			members[o] = is[0]
		}
	}
	old := members[e.primaryOf("svc_x")].NodeID
	mustOffline(t, e, old, time.Now())
	e.agents.reset()
	before := bp.count()
	others := map[string]string{}
	for o, m := range members {
		if m.NodeID != old {
			others[m.ContainerID] = strconv.Itoa(100 + o)
		}
	}
	e.agents.setHook(lostPrimaryHook(e, others))
	if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	if members[e.primaryOf("svc_x")].NodeID == old {
		t.Fatal("not promoted")
	}
	waitCount(t, "backend pushes", bp.count, before+1)
}
