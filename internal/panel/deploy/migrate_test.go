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
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/store"
)

// joinMesh gives every node a mesh backend address, like a Hello after --backend-ip was set.
func joinMesh(e *tenv) {
	ctx := context.Background()
	nodes, _ := e.st.System().ListNodes(ctx)
	for i, n := range nodes {
		n.BackendIP = fmt.Sprintf("100.64.0.%d", i+1)
		if err := e.st.System().UpsertNode(ctx, &n); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *tenv) migrate(svcID string) *core.Deployment {
	live, err := e.st.Org(e.org).LiveDeployment(context.Background(), svcID, e.env)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.queue(svcID, func(d *core.Deployment) { d.Trigger = core.TriggerMigrate; d.Image = live.Image })
}

func (e *tenv) healthyInstances(svcID string) []core.Instance {
	is, _ := e.st.Org(e.org).ServiceInstances(context.Background(), svcID, e.env)
	var out []core.Instance
	for _, i := range is {
		if i.State == core.InstanceHealthy && i.Weight > 0 {
			out = append(out, i)
		}
	}
	return out
}

func TestNeedsMigration(t *testing.T) {
	mesh := &core.Node{BackendIP: "100.64.0.2"}
	local := &core.Node{BackendIP: "127.0.0.1"}
	for _, tc := range []struct {
		addr string
		node *core.Node
		want bool
	}{
		{"127.0.0.1:32001", mesh, true},
		{"[::1]:32001", mesh, true},
		{"100.64.0.2:32001", mesh, false},
		{"127.0.0.1:32001", local, false}, // nothing to gain: the node publishes on loopback
		{"127.0.0.1:32001", &core.Node{}, false},
		{"127.0.0.1:32001", nil, false},
		{"", mesh, false},
	} {
		if got := NeedsMigration(core.Instance{BackendAddr: tc.addr}, tc.node); got != tc.want {
			t.Errorf("NeedsMigration(%q, %+v) = %v", tc.addr, tc.node, got)
		}
	}
}

func TestMigrateMode(t *testing.T) {
	for name, tc := range map[string]struct {
		mut  func(*core.Service)
		want string
	}{
		"stateless":    {func(s *core.Service) {}, core.MigrateRolling},
		"two replicas": {func(s *core.Service) { s.Replicas = 3; s.Strategy = core.StrategyRolling }, core.MigrateRolling},
		"shared volumes": {func(s *core.Service) {
			s.Volumes = []core.Volume{{Name: "cache", MountPath: "/cache"}}
			s.VolumeOverlap = true
		}, core.MigrateRolling},
		"volumes":       {func(s *core.Service) { s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}} }, core.MigrateRestart},
		"stateful flag": {func(s *core.Service) { s.Stateful = true }, core.MigrateRestart},
		"recreate":      {func(s *core.Service) { s.Strategy = core.StrategyRecreate }, core.MigrateRestart},
		"database": {func(s *core.Service) {
			s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}
			s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/postgresql"}}
		}, core.MigrateRestart},
	} {
		svc := &core.Service{ID: "svc", Port: 8080, Source: core.Source{Type: core.SourceImage, Image: "nginx"}}
		tc.mut(svc)
		if got := MigrateMode(svc); got != tc.want {
			t.Errorf("%s: MigrateMode = %q, want %q", name, got, tc.want)
		}
	}
}

// TestMigrateRollsReplicaByReplica: a two-replica stateless service whose containers were
// published on loopback before the node joined the mesh is migrated one instance at a time: at
// every route push at least one instance stays routed, the new copies run on the same nodes
// and publish on the mesh address, and the old copies are stopped afterwards.
func TestMigrateRollsReplicaByReplica(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_web", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_web", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	before := e.healthyInstances("svc_web")
	if len(before) != 2 || !core.LoopbackBackend(before[0].BackendAddr) {
		t.Fatalf("precondition: %+v", before)
	}
	joinMesh(e)
	plan, err := PlanMigration(context.Background(), e.st.System(), e.st.Org(e.org), &core.Service{ID: "svc_web", Port: 8080}, e.env)
	if err != nil || plan.Mode != core.MigrateRolling || len(plan.Instances) != 2 || plan.Total != 2 {
		t.Fatalf("plan %+v %v", plan, err)
	}
	minRouted := 99
	e.agents.setOnRoutes(func() {
		if n := len(e.healthyInstances("svc_web")); n < minRouted {
			minRouted = n
		}
	})
	e.agents.reset()
	m := e.migrate("svc_web")
	got := e.wait(m.ID, core.DeployLive)
	e.settle()
	if got.Trigger != core.TriggerMigrate || got.Image != e.dep(d.ID).Image {
		t.Fatalf("migration deployment %+v", got)
	}
	after := e.healthyInstances("svc_web")
	if len(after) != 2 {
		t.Fatalf("routed after migration: %+v", after)
	}
	for _, i := range after {
		if i.DeploymentID != m.ID || i.NodeID != "node1" || !strings.HasPrefix(i.BackendAddr, "100.64.0.1:") {
			t.Fatalf("migrated instance %+v", i)
		}
	}
	if minRouted < 1 {
		t.Fatalf("the service lost every routed instance during the migration (min routed %d)", minRouted)
	}
	// Replica by replica: the second container starts only after the first one is routed, so
	// the command log alternates run/health/routes rather than two runs up front.
	kinds := e.agents.kinds()
	firstRoutes, secondRun := -1, -1
	runs := 0
	for i, k := range kinds {
		switch k {
		case "run":
			runs++
			if runs == 2 {
				secondRun = i
			}
		case "routes":
			if firstRoutes < 0 {
				firstRoutes = i
			}
		}
	}
	if runs != 2 || secondRun < firstRoutes {
		t.Fatalf("not one replica at a time: %v", kinds)
	}
	for _, i := range before {
		cur, _ := e.st.Org(e.org).Instance(context.Background(), i.ID)
		if cur.State != core.InstanceStopped {
			t.Fatalf("old instance %s still %s", i.ID, cur.State)
		}
	}
	if dep := e.dep(d.ID); dep.Status != core.DeploySuperseded {
		t.Fatalf("previous deployment %s, want superseded (every instance replaced)", dep.Status)
	}
	if ev := e.events(m.ID); !strings.Contains(ev, "one at a time") || !strings.Contains(ev, "now serves on 100.64.0.1:") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// TestMigrateLeavesMeshInstancesAlone: one replica already publishes on the mesh address (it
// was created after the node joined); only the loopback one is recreated, and the deployment
// that owns the untouched instance stays live next to the migration.
func TestMigrateLeavesMeshInstancesAlone(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_web", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_web", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	before := e.healthyInstances("svc_web")
	joinMesh(e)
	fine := before[0]
	if err := e.st.Org(e.org).UpdateInstanceAddr(context.Background(), fine.ID, fine.ContainerID, "100.64.0.1:39000"); err != nil {
		t.Fatal(err)
	}
	plan, _ := PlanMigration(context.Background(), e.st.System(), e.st.Org(e.org), &core.Service{ID: "svc_web", Port: 8080}, e.env)
	if len(plan.Instances) != 1 || plan.Instances[0].ID != before[1].ID {
		t.Fatalf("plan %+v", plan)
	}
	e.agents.reset()
	m := e.migrate("svc_web")
	e.wait(m.ID, core.DeployLive)
	e.settle()
	if runs := e.agents.cmds("run"); len(runs) != 1 {
		t.Fatalf("recreated %d instance(s), want 1", len(runs))
	}
	after := e.healthyInstances("svc_web")
	ids := map[string]string{}
	for _, i := range after {
		ids[i.ID] = i.DeploymentID
	}
	if len(after) != 2 || ids[fine.ID] != d.ID {
		t.Fatalf("routed after migration: %+v", after)
	}
	if cur, _ := e.st.Org(e.org).Instance(context.Background(), before[1].ID); cur.State != core.InstanceStopped {
		t.Fatalf("loopback instance still %s", cur.State)
	}
	if dep := e.dep(d.ID); dep.Status != core.DeployLive {
		t.Fatalf("deployment with an untouched routed instance is %s, want live", dep.Status)
	}
}

// TestMigrateStatefulRecreates: a single-copy stateful service (volumes) is migrated through
// recreate: the old copy is stopped before the new one starts, on the same node.
func TestMigrateStatefulRecreates(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", func(s *core.Service) { s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}} })
	d := e.queue("svc_db", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	before := e.healthyInstances("svc_db")
	joinMesh(e)
	plan, _ := PlanMigration(context.Background(), e.st.System(), e.st.Org(e.org), &core.Service{ID: "svc_db", Port: 8080, Volumes: []core.Volume{{Name: "data", MountPath: "/data"}}}, e.env)
	if plan.Mode != core.MigrateRestart || len(plan.Instances) != 1 {
		t.Fatalf("plan %+v", plan)
	}
	e.agents.reset()
	m := e.migrate("svc_db")
	e.wait(m.ID, core.DeployLive)
	e.settle()
	kinds := e.agents.kinds()
	stop, run := -1, -1
	for i, k := range kinds {
		if k == "stop" || k == "remove" {
			if stop < 0 {
				stop = i
			}
		}
		if k == "run" && run < 0 {
			run = i
		}
	}
	if stop < 0 || run < 0 || stop > run {
		t.Fatalf("stateful migration did not stop the old copy first: %v", kinds)
	}
	after := e.healthyInstances("svc_db")
	if len(after) != 1 || after[0].NodeID != before[0].NodeID || !strings.HasPrefix(after[0].BackendAddr, "100.64.0.1:") {
		t.Fatalf("after %+v", after)
	}
	if ev := e.events(m.ID); !strings.Contains(ev, "stopped and started once") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// TestMigrateFailureKeepsOldServing: the new copy fails its start; the old loopback copy keeps
// its routes and the migration deployment fails.
func TestMigrateFailureKeepsOldServing(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_web", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_web", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	before := e.healthyInstances("svc_web")
	joinMesh(e)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil {
			return nil, errors.New("image pull failed"), true
		}
		return nil, nil, false
	})
	m := e.migrate("svc_web")
	e.wait(m.ID, core.DeployFailed)
	e.settle()
	after := e.healthyInstances("svc_web")
	if len(after) != 2 {
		t.Fatalf("old instances lost their routes: %+v", after)
	}
	for i, x := range after {
		if x.ID != before[i].ID || x.Weight != before[i].Weight {
			t.Fatalf("old instance changed: %+v vs %+v", x, before[i])
		}
	}
	if dep := e.dep(d.ID); dep.Status != core.DeployLive {
		t.Fatalf("previous deployment %s, want live", dep.Status)
	}
}

// TestMigrateNothingToDo: every instance already publishes on the mesh address, so the
// migration refuses instead of recreating anything.
func TestMigrateNothingToDo(t *testing.T) {
	e := newTestEnv(t, 1)
	joinMesh(e)
	e.service("svc_web", nil)
	d := e.queue("svc_web", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	m := e.migrate("svc_web")
	got := e.wait(m.ID, core.DeployFailed)
	if !strings.Contains(strings.ToLower(got.Error), "nothing to migrate") || len(e.agents.cmds("run")) != 0 {
		t.Fatalf("%+v runs=%d", got, len(e.agents.cmds("run")))
	}
	if dep := e.dep(d.ID); dep.Status != core.DeployLive {
		t.Fatalf("previous deployment %s, want live", dep.Status)
	}
}

// TestClusterReplacesLoopbackProxy: a Redis proxy created before its node joined the mesh is
// published on loopback, which the east-west proxies of other nodes skip, so the slug does not
// resolve there. Both a migration and an ordinary deployment replace it on the mesh address,
// although its configuration and port bindings are current.
func TestClusterReplacesLoopbackProxy(t *testing.T) {
	for name, deploy := range map[string]func(*tenv) *core.Deployment{
		"migrate": func(e *tenv) *core.Deployment { return e.migrate("svc_db") },
		"deploy": func(e *tenv) *core.Deployment {
			return e.queue("svc_db", func(d *core.Deployment) { d.Trigger = "config" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			redisCluster(e, "svc_db", 1)
			e.wait(e.queue("svc_db", nil).ID, core.DeployLive)
			e.settle()
			proxies := e.live("svc_db")[databases.ProxyMember]
			if len(proxies) == 0 || !core.LoopbackBackend(proxies[0].BackendAddr) {
				t.Fatalf("precondition: %+v", proxies)
			}
			joinMesh(e)
			d := deploy(e)
			e.wait(d.ID, core.DeployLive)
			e.settle()
			after := e.live("svc_db")[databases.ProxyMember]
			if len(after) != len(proxies) {
				t.Fatalf("proxies after: %+v", after)
			}
			for _, p := range after {
				if core.LoopbackBackend(p.BackendAddr) {
					t.Fatalf("proxy %s still on %s", p.ID, p.BackendAddr)
				}
			}
			if ev := e.events(d.ID); !strings.Contains(ev, "which other nodes cannot reach") {
				t.Fatalf("timeline:\n%s", ev)
			}
		})
	}
}

// leaseFor resolves EVUMI_OWNERSHIP=redis for the named services only.
type leaseFor struct {
	fakeSecrets
	services []string
}

func (l leaseFor) Resolve(ctx context.Context, os store.OrgStore, env, svc string) (map[string]string, []string, error) {
	if slices.Contains(l.services, svc) {
		return map[string]string{duckdb.OwnershipKey: "redis"}, nil, nil
	}
	return map[string]string{}, nil, nil
}

// Without the lease, a volume-less app on a multi-node image would give every replica its own
// control database on the container filesystem.
func TestEvumiAppWithoutVolumeNeedsLease(t *testing.T) {
	const image = "ghcr.io/evumi/evumi@sha256:aa"
	prev := duckdb.InstanceAliasImages
	duckdb.InstanceAliasImages = []string{image}
	t.Cleanup(func() { duckdb.InstanceAliasImages = prev })
	e := newTestEnv(t, 1)
	e.service("svc_app", func(s *core.Service) { s.Integration, s.Source.Image, s.Replicas = "evumi", image, 2 })
	d := e.wait(e.queue("svc_app", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "EVUMI_OWNERSHIP") || len(e.agents.cmds("run")) != 0 {
		t.Fatalf("deployed without the lease: %q", d.Error)
	}
}

// TestPeerAddressedInstanceAlias: an Evumi lease peer on a reviewed image is started with its
// instance alias as a network alias and as EVUMI_HANDOFF_HOST, so the address it advertises
// resolves on every node. Other services, and Evumi releases that would refuse the alias, get
// neither.
func TestPeerAddressedInstanceAlias(t *testing.T) {
	const image = "ghcr.io/evumi/evumi@sha256:aa"
	prev := duckdb.InstanceAliasImages
	duckdb.InstanceAliasImages = []string{image}
	t.Cleanup(func() { duckdb.InstanceAliasImages = prev })
	e := newTestEnv(t, 1)
	e.stop()
	// The lease is on for the reviewed app; the older app runs single-node.
	e.secrets = leaseFor{services: []string{"svc_app"}}
	e.start()
	e.service("svc_app", func(s *core.Service) { s.Integration, s.Source.Image, s.Replicas = "evumi", image, 2 })
	e.service("svc_old", func(s *core.Service) { s.Integration, s.Source.Image = "evumi", "ghcr.io/evumi/evumi@sha256:bb" })
	e.service("svc_web", nil)
	for _, id := range []string{"svc_app", "svc_old", "svc_web"} {
		e.wait(e.queue(id, nil).ID, core.DeployLive)
	}
	runs := e.agents.cmds("run")
	if len(runs) != 4 {
		t.Fatalf("runs: %d", len(runs))
	}
	for _, s := range runs {
		run := s.msg.GetRun()
		host := run.GetEnv()[duckdb.HandoffHostKey]
		if svc := run.GetLabels()["berth.service"]; svc != "svc_app" {
			if host != "" || len(run.GetNetworkAliases()) == 0 || slices.ContainsFunc(run.GetNetworkAliases(), func(a string) bool { return strings.Contains(a, "--i") }) {
				t.Fatalf("%s got an instance alias: %v %q", svc, run.GetNetworkAliases(), host)
			}
			continue
		}
		if want := duckdb.InstanceAlias("app", run.GetInstanceId()); host != want || !slices.Contains(run.GetNetworkAliases(), want) {
			t.Fatalf("instance %s: host %q, aliases %v", run.GetInstanceId(), host, run.GetNetworkAliases())
		}
	}
}
