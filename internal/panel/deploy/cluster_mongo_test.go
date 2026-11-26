package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func mongoCluster(e *tenv, id string, replicas int) *core.Service {
	return e.service(id, func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 27017, false, true
		s.Replicas, s.Strategy = replicas, core.StrategyRolling
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "mongodb", Image: "mongo:8"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data/db"}}
		s.Command = databases.MemberCommand("mongodb")
	})
}

// rsSyncs returns the rs_sync operations sent since the last reset.
func rsSyncs(e *tenv) []*agentpb.DatabaseControl {
	var out []*agentpb.DatabaseControl
	for _, s := range e.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == "rs_sync" {
			out = append(out, q)
		}
	}
	return out
}

// memberStarts lists "member:role:primary host" of each member container started since the last reset.
func memberStarts(e *tenv) []string {
	var out []string
	for _, s := range e.agents.cmds("run") {
		env := s.msg.GetRun().GetEnv()
		out = append(out, env[databases.EnvMember]+":"+env[databases.EnvRole]+":"+env[databases.EnvPrimaryHost])
	}
	return out
}

func TestClusterMongoBootstrap(t *testing.T) {
	e := newTestEnv(t, 3)
	mongoCluster(e, "svc_x", 3)
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)

	if ms := e.members("svc_x"); len(ms) != 3 || e.primaryOf("svc_x") != 0 {
		t.Fatalf("members %+v", ms)
	}
	live := e.live("svc_x")
	if len(live[databases.ProxyMember]) != 0 || len(live) != 3 {
		t.Fatalf("live %+v", live)
	}
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		m := r.GetEnv()[databases.EnvMember]
		if want := []string{"x--m" + m, "x", core.ServiceHostname("svc_x", e.env)}; !slices.Equal(r.GetNetworkAliases(), want) {
			t.Errorf("member %s aliases %v, want %v", m, r.GetNetworkAliases(), want)
		}
	}
	if got, want := e.controls(), []string{"rs_sync>x--m0", "rs_sync>x--m0", "rs_sync>x--m0"}; !slices.Equal(got, want) {
		t.Fatalf("controls\n got %v\nwant %v", got, want)
	}
	m0 := live[0][0].ContainerID
	var lists [][]string
	for _, q := range rsSyncs(e) {
		if q.GetContainerId() != m0 {
			t.Errorf("rs_sync sent to container %s, want member 0's %s", q.GetContainerId(), m0)
		}
		lists = append(lists, q.GetMembers())
	}
	want := [][]string{{"x--m0"}, {"x--m0", "x--m1"}, {"x--m0", "x--m1", "x--m2"}}
	if !slices.EqualFunc(lists, want, slices.Equal[[]string]) {
		t.Fatalf("rs_sync members %v, want %v", lists, want)
	}
}

func TestClusterMongoRollingRedeploy(t *testing.T) {
	e := newTestEnv(t, 3)
	mongoCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()

	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if p := e.primaryOf("svc_x"); p != 1 {
		t.Fatalf("primary %d, want the first replica of the new version", p)
	}
	want := []string{"rs_sync>x--m0", "rs_sync>x--m0", "promote", "rs_sync>x--m1"}
	if got := e.controls(); !slices.Equal(got, want) {
		t.Fatalf("controls\n got %v\nwant %v", got, want)
	}
	// Replicas first, one at a time; the old primary last, as a replica of member 1.
	if got, want := memberStarts(e), []string{"1:replica:x--m0", "2:replica:x--m0", "0:replica:x--m1"}; !slices.Equal(got, want) {
		t.Fatalf("member starts %v, want %v", got, want)
	}
	live := e.live("svc_x")
	if len(live) != 3 || len(live[databases.ProxyMember]) != 0 {
		t.Fatalf("live %+v", live)
	}
	for m := range 3 {
		if len(live[m]) != 1 || live[m][0].DeploymentID != d2.ID {
			t.Fatalf("member %d instances %+v", m, live[m])
		}
	}
	if got := e.supersededStatus(d1.ID); got != core.DeploySuperseded {
		t.Fatalf("previous deployment %s", got)
	}
}

func TestClusterMongoPromoteFailsKeepsPrimary(t *testing.T) {
	e := newTestEnv(t, 3)
	mongoCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q == nil || q.GetOp() != "promote" {
			return nil, nil, false
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: true}}}, nil, true
	})
	d2 := e.queue("svc_x", nil)
	got := e.wait(d2.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "still replica after the promotion") {
		t.Fatalf("error %q", got.Error)
	}
	if p := e.primaryOf("svc_x"); p != 0 {
		t.Fatalf("primary %d", p)
	}
	if live := e.live("svc_x"); len(live[0]) != 1 || live[0][0].DeploymentID != d1.ID {
		t.Fatalf("the old primary was not left running: %+v", live[0])
	}
}

func TestClusterMongoScaleDownShrinksMembership(t *testing.T) {
	e := newTestEnv(t, 3)
	mongoCluster(e, "svc_x", 3)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	if err := e.st.Org(e.org).UpdateService(context.Background(), func() *core.Service {
		s, _ := e.st.Org(e.org).Service(context.Background(), "svc_x")
		s.Replicas = 1
		return s
	}()); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if ms := e.members("svc_x"); len(ms) != 1 || ms[0].Ordinal != 0 || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v", ms)
	}
	// Leaving members are dropped from the set before they stop; the last sync restarts member 0.
	var lists [][]string
	for _, q := range rsSyncs(e) {
		lists = append(lists, q.GetMembers())
	}
	want := [][]string{{"x--m0", "x--m1"}, {"x--m0"}, {"x--m0"}}
	if !slices.EqualFunc(lists, want, slices.Equal[[]string]) {
		t.Fatalf("rs_sync members %v, want %v", lists, want)
	}
	if got, want := e.controls(), []string{"rs_sync>x--m0", "rs_sync>x--m0", "rs_sync>x--m0"}; !slices.Equal(got, want) {
		t.Fatalf("controls %v", got)
	}
}

func TestClusterMongoSingleMemberRedeploy(t *testing.T) {
	e := newTestEnv(t, 1)
	mongoCluster(e, "svc_x", 1)
	d1 := e.queue("svc_x", nil)
	e.wait(d1.ID, core.DeployLive)
	e.agents.reset()
	d2 := e.queue("svc_x", nil)
	e.wait(d2.ID, core.DeployLive)
	if got, want := e.controls(), []string{"rs_sync>x--m0"}; !slices.Equal(got, want) {
		t.Fatalf("controls %v, want %v", got, want)
	}
	if live := e.live("svc_x"); len(live[0]) != 1 || live[0][0].DeploymentID != d2.ID {
		t.Fatalf("live %+v", live)
	}
}

// The agent reports only "client exited with status N", so that is what rs_sync retries; a
// timeout, an old agent and a cancelled call are final.
func TestRsSyncRetryable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{errors.New("rs_sync on instance ins_1: client exited with status 1"), true},
		{errors.New("rs_sync on instance ins_1: database client unavailable"), true},
		{errors.New("rs_sync on instance ins_1: timed out"), false},
		{errors.New("rs_sync on instance ins_1: unsupported database control op"), false},
		{fmt.Errorf("rs_sync: %w", context.Canceled), false},
		{fmt.Errorf("rs_sync: %w", context.DeadlineExceeded), false},
		{nil, false},
	} {
		if got := rsSyncRetryable(tc.err); got != tc.want {
			t.Errorf("rsSyncRetryable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
