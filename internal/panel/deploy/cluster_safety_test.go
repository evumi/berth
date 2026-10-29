package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

func TestPromotionLostReply(t *testing.T) {
	for _, kind := range []string{"postgres", "mysql"} {
		for _, confirmed := range []bool{false, true} {
			t.Run(kind+"/"+map[bool]string{false: "unknown", true: "confirmed"}[confirmed], func(t *testing.T) {
				e := newTestEnv(t, 2)
				if kind == "postgres" {
					pgCluster(e, "svc_db", 2)
				} else {
					mysqlCluster(e, "svc_db", 2)
				}
				e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
				old := e.live("svc_db")[0][0].ContainerID
				e.agents.reset()
				e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
					q := m.GetDatabaseControl()
					if q == nil {
						return nil, nil, false
					}
					if q.GetOp() == "promote" && q.GetContainerId() != old {
						if confirmed {
							e.agents.mu.Lock()
							e.agents.primaries[q.GetContainerId()] = true
							e.agents.mu.Unlock()
						}
						return nil, errors.New("reply lost"), true
					}
					return nil, nil, false
				})
				d := e.queue("svc_db", nil)
				if confirmed {
					e.wait(d.ID, core.DeployLive)
					if e.primaryOf("svc_db") != 1 {
						t.Fatal("confirmed primary not recorded")
					}
				} else {
					e.wait(d.ID, core.DeployFailed)
					ms := e.members("svc_db")
					if !ms[1].PromotionPending {
						t.Fatal("uncertain outcome not persisted")
					}
					for _, op := range e.controls() {
						if strings.HasPrefix(op, "proxy_resume") {
							t.Fatal("resumed unresolved promotion")
						}
					}
					e.agents.reset()
					e.wait(e.queue("svc_db", nil).ID, core.DeployFailed)
					if len(e.agents.cmds("run")) != 0 {
						t.Fatal("restarted a member with unresolved promotion")
					}
				}
			})
		}
	}
}

func TestClusterRecoversStoppedPrimary(t *testing.T) {
	e := newTestEnv(t, 2)
	pgCluster(e, "svc_db", 2)
	e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
	old := e.live("svc_db")[0][0]
	if err := e.st.Org(e.org).UpdateInstanceRouting(context.Background(), old.ID, "", core.InstanceStopped, 0); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
	runs := e.agents.cmds("run")
	if len(runs) == 0 || runs[0].msg.GetRun().GetEnv()[databases.EnvRole] != "primary" {
		t.Fatal("did not restore primary before replacing replicas")
	}
}

func TestClusterKeepsProxyConnections(t *testing.T) {
	e := newTestEnv(t, 3)
	pgCluster(e, "svc_db", 3)
	e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
	proxies := e.live("svc_db")[databases.ProxyMember]
	e.agents.reset()
	e.wait(e.queue("svc_db", func(d *core.Deployment) { d.Trigger = "config" }).ID, core.DeployLive)
	for _, p := range proxies {
		if slices.ContainsFunc(e.agents.cmds("stop"), func(s sent) bool { return s.msg.GetStop().GetContainerId() == p.ContainerID }) {
			t.Fatal("stopped existing proxy")
		}
	}
	for _, s := range e.agents.cmds("run") {
		if s.msg.GetRun().GetImage() == databases.PgBouncerImage {
			t.Fatal("replaced stable proxy")
		}
	}
}

func TestClusterRejectsTwoMongoVotersBeforeStopping(t *testing.T) {
	e := newTestEnv(t, 2)
	mongoCluster(e, "svc_db", 2)
	e.wait(e.queue("svc_db", nil).ID, core.DeployFailed)
	if len(e.agents.cmds("stop")) != 0 {
		t.Fatal("stopped member before quorum validation")
	}
}

func TestCloneControlTimeout(t *testing.T) {
	for _, tc := range []struct {
		op      string
		minimum time.Duration
	}{{"clone", 2 * time.Hour}, {"rs_sync", 5 * time.Minute}, {"status", time.Minute}} {
		t.Run(tc.op, func(t *testing.T) {
			if got := databaseControlTimeout(tc.op); got < tc.minimum {
				t.Fatalf("timeout %s", got)
			}
		})
	}
}

func TestMongoReconcilesAutonomousElection(t *testing.T) {
	e := newTestEnv(t, 3)
	mongoCluster(e, "svc_db", 3)
	e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
	live := e.live("svc_db")
	elected := live[1][0].ContainerID
	e.agents.mu.Lock()
	e.agents.primaries[live[0][0].ContainerID] = false
	e.agents.primaries[elected] = true
	e.agents.mu.Unlock()
	e.agents.reset()
	e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
	// The elected primary must survive every replica replacement until the planned step-up.
	promoted := false
	for _, s := range e.agents.log {
		if q := s.msg.GetDatabaseControl(); q != nil && q.GetOp() == "promote" {
			promoted = true
		}
		if q := s.msg.GetStop(); q != nil && q.GetContainerId() == elected && !promoted {
			t.Fatal("stopped elected primary as a replica")
		}
	}
}

func TestClusterKeepsExternalProxyConnections(t *testing.T) {
	e := newTestEnv(t, 2)
	pgCluster(e, "svc_db", 2)
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_db", Enabled: true, RequestedPort: 25432, Port: 25432})
	e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
	old := externalRun(e)
	ctr := "ctr-" + old.msg.GetRun().GetInstanceId()
	e.agents.reset()
	e.wait(e.queue("svc_db", func(d *core.Deployment) { d.Trigger = "config" }).ID, core.DeployLive)
	for _, s := range e.agents.cmds("stop") {
		if s.msg.GetStop().GetContainerId() == ctr {
			t.Fatal("stopped proxy with unchanged external port")
		}
	}
}

func TestMySQLRecoversReadOnlyPrimary(t *testing.T) {
	e := newTestEnv(t, 2)
	mysqlCluster(e, "svc_db", 2)
	e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
	old := e.live("svc_db")[0][0].ContainerID
	e.agents.mu.Lock()
	e.agents.primaries[old] = false
	e.agents.mu.Unlock()
	e.agents.reset()
	e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
	ops := e.agents.cmds("dbcontrol")
	for _, s := range ops {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == "promote" {
			if q.GetContainerId() != old {
				t.Fatal("did not reopen recorded primary before rolling replicas")
			}
			return
		}
	}
	t.Fatal("primary recovery not requested")
}
