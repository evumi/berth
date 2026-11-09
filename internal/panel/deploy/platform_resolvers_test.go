package deploy

import (
	"context"
	"reflect"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func TestPlatformResolverMigrationRetiresHAProxy(t *testing.T) {
	fw := newFakeForwarder()
	e, _ := fwEnv(t, 1, fw)
	s := e.service("svc_storage", func(s *core.Service) {
		statefulVol(s)
		s.Platform = core.PlatformStorage
		s.Source.Image = "example.org/storage@sha256:1234"
	})
	redisCluster(e, "svc_redis", 1)
	u := newUpgradeSim(e, fw, s.ID, "svc_redis")
	e.agents.setHook(u.hook("svc_redis"))
	u.deploy(s.ID)
	u.deploy("svc_redis")
	first := runsOf(e, s.Source.Image)[0]
	changed := *s
	changed.Source.Image = "example.org/storage:newer"
	if err := e.st.Org(e.org).UpdateService(context.Background(), &changed); err != nil {
		t.Fatal(err)
	}
	u.upgrade()
	e.o.forwarderPass(context.Background())
	deps, err := e.st.Org(e.org).Deployments(context.Background(), s.ID, e.env, 1)
	if err != nil || len(deps) != 1 || deps[0].Trigger != "config" || deps[0].Image != s.Source.Image {
		t.Fatalf("migration: %+v, %v", deps, err)
	}
	e.wait(deps[0].ID, core.DeployLive)
	e.settle()
	u.heartbeat()
	e.o.forwarderPass(context.Background())
	if got := len(e.live("svc_redis")[databases.ProxyMember]); got != 0 {
		t.Fatalf("%d HAProxy proxies remain after the managed service migrated", got)
	}
	runs := runsOf(e, s.Source.Image)
	if len(runs) != 2 || !reflect.DeepEqual(first.GetVolumes(), runs[1].GetVolumes()) || !reflect.DeepEqual(first.GetCommand(), runs[1].GetCommand()) {
		t.Fatalf("migration must reuse image, volumes and command: %+v", runs)
	}
	e.o.forwarderPass(context.Background())
	deps2, _ := e.st.Org(e.org).Deployments(context.Background(), s.ID, e.env, 2)
	if len(deps2) != 2 || deps2[0].ID != deps[0].ID {
		t.Fatalf("repeated migration: %+v", deps2)
	}
	// A healthy replacement that still lacks a resolver must not restart forever, even
	// after the in-memory reconciler is replaced by a panel restart.
	u.upgrade()
	e.stop()
	e.start()
	e.o.forwarderPass(context.Background())
	deps3, _ := e.st.Org(e.org).Deployments(context.Background(), s.ID, e.env, 3)
	if len(deps3) != 2 || deps3[0].ID != deps[0].ID {
		t.Fatalf("restarted an already attempted resolver migration: %+v", deps3)
	}
}

func TestPlatformResolverMigrationGates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform string
		setup    func(*tenv, *fakeForwarder, core.Instance)
		want     bool
	}{
		{name: "storage", platform: core.PlatformStorage, want: true},
		{name: "valkey", platform: core.PlatformValkey, want: true},
		{name: "application"},
		{name: "visible d2", platform: core.PlatformD2},
		{name: "old agent", platform: core.PlatformStorage, setup: func(_ *tenv, f *fakeForwarder, _ core.Instance) { f.set("node1", false) }},
		{name: "unknown heartbeat", platform: core.PlatformStorage, setup: func(_ *tenv, f *fakeForwarder, _ core.Instance) { f.unknown["node1"] = true }},
		{name: "dataplane down", platform: core.PlatformStorage, setup: func(_ *tenv, f *fakeForwarder, _ core.Instance) { f.down["node1"] = true }},
		{name: "another environment", platform: core.PlatformStorage, setup: func(_ *tenv, f *fakeForwarder, _ core.Instance) { f.legacy["node1"][0].EnvId = "env_other" }},
		{name: "another instance", platform: core.PlatformStorage, setup: func(_ *tenv, f *fakeForwarder, _ core.Instance) {
			f.legacy["node1"][0].InstanceIds = []string{"ins_other"}
		}},
		{name: "failed newer deployment", platform: core.PlatformStorage, setup: func(e *tenv, _ *fakeForwarder, _ core.Instance) {
			d := e.queue("svc_managed", nil)
			if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), d.ID, core.DeployQueued, core.DeployFailed, "migration failed", e.o.cfg.Now()); err != nil {
				e.t.Fatal(err)
			}
		}},
		{name: "pending deployment", platform: core.PlatformStorage, setup: func(e *tenv, _ *fakeForwarder, _ core.Instance) { e.queue("svc_managed", nil) }},
		{name: "stale running snapshot", platform: core.PlatformStorage, setup: func(e *tenv, _ *fakeForwarder, i core.Instance) {
			if err := e.st.Org(e.org).UpdateInstanceRouting(context.Background(), i.ID, core.InstanceHealthy, core.InstanceDraining, 0); err != nil {
				e.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fw := newFakeForwarder("node1")
			e, _ := fwEnv(t, 1, fw)
			e.service("svc_managed", func(s *core.Service) { statefulVol(s); s.Platform = tc.platform })
			d := e.queue("svc_managed", nil)
			e.wait(d.ID, core.DeployLive)
			e.settle()
			e.stop()
			i := e.instances(d.ID)[0]
			fw.legacy["node1"] = []*agentpb.LegacyResolverEnv{{EnvId: e.env, InstanceIds: []string{i.ID}, Containers: 1}}
			if tc.setup != nil {
				tc.setup(e, fw, i)
			}
			before, _ := e.st.Org(e.org).Deployments(context.Background(), i.ServiceID, e.env, 20)
			e.o.migratePlatformResolvers(context.Background(), []core.Instance{i})
			after, _ := e.st.Org(e.org).Deployments(context.Background(), i.ServiceID, e.env, 20)
			if got := len(after) > len(before); got != tc.want {
				t.Fatalf("queued = %v, want %v: %+v", got, tc.want, after)
			}
			e.o.migratePlatformResolvers(context.Background(), []core.Instance{i})
			again, _ := e.st.Org(e.org).Deployments(context.Background(), i.ServiceID, e.env, 20)
			if len(again) != len(after) {
				t.Fatal("migration queued twice")
			}
		})
	}
}
