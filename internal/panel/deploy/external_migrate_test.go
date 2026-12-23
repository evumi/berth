package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// configDeploys lists the redeploys the panel queued itself (test deployments are "manual").
func (e *tenv) configDeploys(svcID string) []core.Deployment {
	e.t.Helper()
	deps, err := e.st.Org(e.org).Deployments(context.Background(), svcID, e.env, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []core.Deployment
	for _, d := range deps {
		if d.Trigger == "config" {
			out = append(out, d)
		}
	}
	return out
}

// restartStartup restarts the orchestrator and waits until its startup pushed routes, which
// comes after the external access upgrade.
func (e *tenv) restartStartup() {
	e.t.Helper()
	e.stop()
	e.agents.reset()
	e.start()
	deadline := time.Now().Add(10 * time.Second)
	for len(e.agents.cmds("routes")) == 0 {
		if time.Now().After(deadline) {
			e.t.Fatal("startup never pushed routes")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TLS metadata is not proof of publication: a legacy plaintext hold queues the replacement. The
// hold is not closed from here: the container behind it is the one internal clients use, and
// its listener goes when the TLS proxy has replaced it.
func TestStartupQueuesReplacementWithoutClosingPlaintextHold(t *testing.T) {
	e := newTestEnv(t, 1)
	s := dbService(e, "svc_pg")
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	e.stop()
	e.setExternal(&store.ExternalAccess{ServiceID: s.ID, Enabled: true, TLS: true, Port: 25432, NodeID: "node1"})
	i := e.instances(d.ID)[0]
	ctx := context.Background()
	if err := e.st.Org(e.org).HoldExternalPort(ctx, &store.ExternalHold{InstanceID: i.ID, NodeID: "node1", Port: 25432, ContainerPort: 5432}); err != nil {
		t.Fatal(err)
	}
	closed := false
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetExternalAllowlist(); q != nil {
			for _, p := range q.GetExternalPorts() {
				if q.GetInstanceId() == i.ID && p.GetContainerPort() == 5432 && p.GetClosed() {
					closed = true
				}
			}
		}
		return nil, nil, false
	})
	e.o.upgradeExternalTLS(ctx)
	if closed {
		t.Fatal("startup closed the legacy listener before its replacement was live")
	}
	if len(e.agents.cmds("stop")) != 0 {
		t.Fatal("startup stopped a running database container")
	}
	if len(e.configDeploys(s.ID)) != 1 {
		t.Fatal("TLS metadata hid the legacy plaintext publication")
	}
}

// A proxy replacement that cannot start on its node (an agent without container files, an
// allowlist the node cannot enforce) fails the deployment before the old proxy is stopped: the
// database keeps serving instead of going down with nothing to replace it.
func TestReplacementRefusedKeepsProxyRunning(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(e *tenv, a *store.ExternalAccess)
		want  string
	}{
		{"old agent", func(e *tenv, _ *store.ExternalAccess) {
			e.configure(func(o *Orchestrator) {
				o.SetExternalTLSDependencies(filesCapability(false), func(core.Node) string { return "198.51.100.1" }, "", nil)
			})
		}, "upgrade the agent"},
		{"allowlist not enforced", func(e *tenv, a *store.ExternalAccess) {
			a.AllowCIDRs = []string{"203.0.113.0/24"}
			shrinkNode(t, e, "node1", func(n *core.Node) { n.ExternalAllowlist = false })
		}, "allowlist is not enforced"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			s := dbService(e, "svc_pg")
			shrinkNode(t, e, "node1", func(n *core.Node) { n.ExternalAllowlist = true })
			e.setExternal(&store.ExternalAccess{ServiceID: s.ID, Enabled: true, TLS: true, Port: 25432, RequestedPort: 25432, NodeID: "node1"})
			d := e.queue(s.ID, nil)
			e.wait(d.ID, core.DeployLive)
			e.settle()
			var proxy string
			for _, i := range e.instances(d.ID) {
				if i.Member == databases.ProxyMember {
					proxy = i.ContainerID
				}
			}
			if proxy == "" {
				t.Fatal("no proxy instance")
			}
			// The port moves, so the proxy must be replaced; the node cannot take the new one.
			a := e.external(s.ID)
			a.Port, a.RequestedPort = 25433, 25433
			tt.setup(e, a)
			e.setExternal(a)
			f := e.wait(e.queue(s.ID, nil).ID, core.DeployFailed)
			if !strings.Contains(f.Error, tt.want) {
				t.Fatalf("error = %q", f.Error)
			}
			for _, c := range e.agents.cmds("stop") {
				if c.msg.GetStop().GetContainerId() == proxy {
					t.Fatal("the proxy was stopped although its replacement could not start")
				}
			}
			for _, i := range e.instances(d.ID) {
				if i.Member == databases.ProxyMember && i.State != core.InstanceHealthy {
					t.Fatalf("proxy instance is %s", i.State)
				}
			}
		})
	}
}

func TestStartupUpgradesPlaintextExternalAccess(t *testing.T) {
	e := newTestEnv(t, 1)
	dbService(e, "svc_pg")
	e.service("svc_lite", func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 8080, false, true
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql", Image: "ghcr.io/tursodatabase/libsql-server:v0.24.33"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/sqld"}}
	})
	pg, lite := e.queue("svc_pg", nil), e.queue("svc_lite", nil)
	e.wait(pg.ID, core.DeployLive)
	e.wait(lite.ID, core.DeployLive)
	e.settle()
	// What an older panel left: enabled, published in plaintext, TLS never set.
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_pg", Enabled: true, Port: 25432, RequestedPort: 25432, NodeID: "node1"})
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_lite", Enabled: true, Port: 25080, RequestedPort: 25080, NodeID: "node1"})

	e.restartStartup()
	pgUps, liteUps := e.configDeploys("svc_pg"), e.configDeploys("svc_lite")
	if len(pgUps) != 1 || len(liteUps) != 1 {
		t.Fatalf("redeploys queued: postgres %d, libsql %d; want 1 each", len(pgUps), len(liteUps))
	}
	pgUp, liteUp := pgUps[0], liteUps[0]
	e.wait(pgUp.ID, core.DeployLive)
	e.wait(liteUp.ID, core.DeployLive)
	e.settle()

	if a := e.external("svc_pg"); !a.TLS || !a.Enabled {
		t.Fatalf("postgres access after upgrade: %+v", a)
	}
	if p := externalRun(e).msg.GetRun().GetExternalPorts()[0]; p.GetContainerPort() != int32(databases.ExternalTLSPort("postgres")) || p.GetHostPort() != 25432 {
		t.Fatalf("published %d -> %d, want 25432 -> TLS listener", p.GetHostPort(), p.GetContainerPort())
	}
	if a := e.external("svc_lite"); a.Enabled {
		t.Fatal("libsql external access stayed enabled")
	}

	e.restartStartup()
	if n, m := len(e.configDeploys("svc_pg")), len(e.configDeploys("svc_lite")); n != 1 || m != 1 {
		t.Fatalf("queued again after upgrade: postgres %d, libsql %d redeploys", n, m)
	}
}
