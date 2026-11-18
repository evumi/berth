package deploy

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// scaleRecorder records which deployments the hooks were told about.
type scaleRecorder struct {
	mu                                      sync.Mutex
	finished, progressed, admitted, release []string
}

func (s *scaleRecorder) note(list *[]string, id string) {
	s.mu.Lock()
	*list = append(*list, id)
	s.mu.Unlock()
}

func (s *scaleRecorder) seen(list *[]string, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range *list {
		if x == id {
			return true
		}
	}
	return false
}

// hooked restarts the environment with hooks that record every deployment they are called for.
func hooked(e *tenv) *scaleRecorder {
	rec := &scaleRecorder{}
	e.stop()
	e.hooks = Hooks{
		Finished: func(_ string, d core.Deployment, _ core.Service, _ core.Environment, _ core.DeployStatus, _ string) {
			rec.note(&rec.finished, d.ID)
		},
		Progress: func(_ string, d core.Deployment, _ core.Service, _ core.Environment, _ core.DeployStatus) {
			rec.note(&rec.progressed, d.ID)
		},
		Admission: func(_ context.Context, _ store.OrgStore, d *core.Deployment, _ *core.Service, _ *core.Environment) error {
			rec.note(&rec.admitted, d.ID)
			return nil
		},
		Release: func(_ context.Context, _ store.OrgStore, d *core.Deployment, _ *core.Service, _ *core.Environment) (string, error) {
			rec.note(&rec.release, d.ID)
			return "", nil
		},
	}
	e.start()
	return rec
}

// queueScale saves replicas on the service and queues an in-place scale of it.
func (e *tenv) queueScale(svcID string, replicas int) (*core.Deployment, error) {
	e.t.Helper()
	ctx := context.Background()
	os := e.st.Org(e.org)
	if err := os.SetServiceReplicas(ctx, svcID, replicas); err != nil {
		e.t.Fatal(err)
	}
	svc, err := os.Service(ctx, svcID)
	if err != nil {
		e.t.Fatal(err)
	}
	env, err := os.Environment(ctx, e.env)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.o.QueueScale(ctx, os, svc, env, "usr1")
}

func (e *tenv) deployLive(svcID string, mut func(*core.Service)) *core.Deployment {
	e.t.Helper()
	e.service(svcID, mut)
	d := e.queue(svcID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	return d
}

func instIDs(is []core.Instance) []string {
	var out []string
	for _, i := range is {
		out = append(out, i.ID)
	}
	sort.Strings(out)
	return out
}

func TestScaleUpAddsInstancesToTheLiveDeployment(t *testing.T) {
	e := newTestEnv(t, 2)
	rec := hooked(e)
	live := e.deployLive("svc_web", func(s *core.Service) { s.Replicas = 2 })
	before := e.healthyInstances("svc_web")
	if len(before) != 2 {
		t.Fatalf("precondition: %+v", before)
	}
	sc, err := e.queueScale("svc_web", 4)
	if err != nil {
		t.Fatal(err)
	}
	if sc.Trigger != core.TriggerScale || sc.CreatedBy != "usr1" {
		t.Fatalf("scale deployment: %+v", sc)
	}
	got := e.wait(sc.ID, core.DeploySuperseded)
	e.settle()
	if got.Error != "" {
		t.Fatalf("error %q", got.Error)
	}
	after := e.healthyInstances("svc_web")
	if len(after) != 4 {
		t.Fatalf("serving after scale-up: %+v", after)
	}
	byID := map[string]core.Instance{}
	for _, i := range after {
		byID[i.ID] = i
		if i.DeploymentID != live.ID {
			t.Errorf("instance %s belongs to %s, want the live deployment %s", i.ID, i.DeploymentID, live.ID)
		}
	}
	for _, b := range before {
		a, ok := byID[b.ID]
		if !ok || a.ContainerID != b.ContainerID || a.NodeID != b.NodeID || a.Weight != b.Weight || a.State != b.State {
			t.Errorf("original instance changed: before %+v after %+v", b, a)
		}
	}
	for _, i := range after {
		if i.Weight != before[0].Weight {
			t.Errorf("new instance weight %d, want %d", i.Weight, before[0].Weight)
		}
	}
	if n := len(e.instances(sc.ID)); n != 0 {
		t.Errorf("%d instance(s) still recorded under the scale deployment", n)
	}
	healthyUnderLive := 0
	for _, i := range e.instances(live.ID) {
		if i.State == core.InstanceHealthy && i.Weight > 0 {
			healthyUnderLive++
		}
	}
	if healthyUnderLive != 4 {
		t.Errorf("live deployment holds %d serving instances, want 4", healthyUnderLive)
	}
	lv, err := e.st.Org(e.org).LiveDeployment(context.Background(), "svc_web", e.env)
	if err != nil || lv.ID != live.ID {
		t.Fatalf("live deployment = %+v, %v; want %s", lv, err, live.ID)
	}
	if runs := e.agents.cmds("run"); len(runs) != 4 {
		t.Errorf("%d containers started in total, want 4", len(runs))
	}
	if rec.seen(&rec.finished, sc.ID) || rec.seen(&rec.progressed, sc.ID) {
		t.Errorf("a scale told the hooks (finished %v progress %v)", rec.finished, rec.progressed)
	}
	if rec.seen(&rec.admitted, sc.ID) || rec.seen(&rec.release, sc.ID) {
		t.Errorf("a scale was judged by Admission/Release (%v / %v)", rec.admitted, rec.release)
	}
	if !rec.seen(&rec.admitted, live.ID) || !rec.seen(&rec.release, live.ID) {
		t.Errorf("control: the normal deployment should be judged (%v / %v)", rec.admitted, rec.release)
	}
}

func TestScaleDownTakesInstancesOutOfTheRoutes(t *testing.T) {
	e := newTestEnv(t, 1)
	rec := hooked(e)
	live := e.deployLive("svc_web", func(s *core.Service) { s.Replicas = 4 })
	before := e.healthyInstances("svc_web")
	if len(before) != 4 {
		t.Fatalf("precondition: %+v", before)
	}
	sc, err := e.queueScale("svc_web", 2)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(sc.ID, core.DeploySuperseded)
	e.settle()
	serving := e.healthyInstances("svc_web")
	if len(serving) != 2 {
		t.Fatalf("serving after scale-down: %+v", serving)
	}
	keep := map[string]core.Instance{}
	for _, i := range serving {
		keep[i.ID] = i
	}
	var removed []core.Instance
	for _, b := range before {
		if a, ok := keep[b.ID]; ok {
			if a.ContainerID != b.ContainerID || a.Weight != b.Weight {
				t.Errorf("kept instance changed: %+v -> %+v", b, a)
			}
			continue
		}
		cur, err := e.st.Org(e.org).Instance(context.Background(), b.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Weight != 0 || cur.State != core.InstanceStopped {
			t.Errorf("removed instance %s: weight %d state %s, want 0 and stopped after draining", b.ID, cur.Weight, cur.State)
		}
		removed = append(removed, b)
	}
	if len(removed) != 2 {
		t.Fatalf("removed %d instances, want 2", len(removed))
	}
	stopped := map[string]bool{}
	for _, c := range e.agents.cmds("stop") {
		stopped[c.msg.GetStop().GetContainerId()] = true
	}
	for _, r := range removed {
		if !stopped[r.ContainerID] {
			t.Errorf("container %s of a removed instance was never stopped (stops: %v)", r.ContainerID, stopped)
		}
	}
	for _, k := range serving {
		if stopped[k.ContainerID] {
			t.Errorf("container of kept instance %s was stopped", k.ID)
		}
	}
	if d := e.dep(live.ID); d.Status != core.DeployLive {
		t.Errorf("live deployment is %s", d.Status)
	}
	if rec.seen(&rec.finished, sc.ID) || rec.seen(&rec.progressed, sc.ID) {
		t.Errorf("a scale told the hooks")
	}
	// Scaling to the number that already serves changes nothing and still ends superseded.
	noop, err := e.queueScale("svc_web", 2)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(noop.ID, core.DeploySuperseded)
	if len(e.healthyInstances("svc_web")) != 2 {
		t.Fatal("no-op scale changed the instances")
	}
}

func TestScaleDownVictims(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(id, node string, age int) *core.Instance {
		return &core.Instance{ID: id, NodeID: node, CreatedAt: base.Add(time.Duration(age) * time.Minute)}
	}
	a, b, c, d := mk("a", "n1", 1), mk("b", "n1", 2), mk("c", "n2", 3), mk("d", "n1", 4)
	tests := []struct {
		name   string
		routed []*core.Instance
		n      int
		want   []string
	}{
		{"newest on the fullest node", []*core.Instance{a, b, c, d}, 1, []string{"d"}},
		{"keeps the rest spread", []*core.Instance{a, b, c, d}, 2, []string{"d", "b"}},
		{"never removes the last one", []*core.Instance{a, b}, 5, []string{"b"}},
		{"nothing to remove", []*core.Instance{a, b}, 0, nil},
		{"ties on time break by id, larger first", []*core.Instance{mk("x1", "n1", 1), mk("x2", "n1", 1), mk("x3", "n1", 1)}, 1, []string{"x3"}},
		{"even spread removes the newest overall", []*core.Instance{mk("p", "n1", 1), mk("q", "n2", 2), mk("r", "n1", 3), mk("s", "n2", 4)}, 1, []string{"s"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := append([]*core.Instance(nil), tt.routed...)
			var got []string
			for _, v := range scaleDownVictims(tt.routed, tt.n) {
				got = append(got, v.ID)
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("victims = %v, want %v", got, tt.want)
			}
			for i := range in {
				if in[i] != tt.routed[i] {
					t.Fatal("the input slice was reordered")
				}
			}
		})
	}
}

func TestScaleUpFailureLeavesTheServiceAlone(t *testing.T) {
	e := newTestEnv(t, 1)
	live := e.deployLive("svc_web", func(s *core.Service) { s.Replicas = 2 })
	before := e.healthyInstances("svc_web")
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			res := okRes(m)
			res.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: false, Detail: "GET /: 500"}}
			return res, nil, true
		}
		return nil, nil, false
	})
	sc, err := e.queueScale("svc_web", 4)
	if err != nil {
		t.Fatal(err)
	}
	got := e.wait(sc.ID, core.DeployFailed)
	e.settle()
	if got.Error == "" {
		t.Error("failed without a message")
	}
	after := e.healthyInstances("svc_web")
	if strings.Join(instIDs(after), ",") != strings.Join(instIDs(before), ",") {
		t.Fatalf("serving instances changed: before %v after %v", instIDs(before), instIDs(after))
	}
	for i, a := range after {
		var b core.Instance
		for _, x := range before {
			if x.ID == a.ID {
				b = x
			}
		}
		if a.Weight != b.Weight || a.ContainerID != b.ContainerID || a.DeploymentID != live.ID {
			t.Errorf("instance %d changed: %+v -> %+v", i, b, a)
		}
	}
	all, _ := e.st.Org(e.org).ServiceInstances(context.Background(), "svc_web", e.env)
	for _, i := range all {
		if i.DeploymentID == sc.ID && (i.State == core.InstanceHealthy || i.State == core.InstanceStarting || i.Weight > 0) {
			t.Errorf("new instance was not removed: %+v", i)
		}
	}
	if d := e.dep(live.ID); d.Status != core.DeployLive {
		t.Errorf("live deployment is %s", d.Status)
	}
}

func TestQueueScaleRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("busy while a deployment runs", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.deployLive("svc_web", nil)
		run := &core.Deployment{ID: "dep_running", ProjectID: e.proj, ServiceID: "svc_web", EnvironmentID: e.env, Status: core.DeployStarting, Trigger: "manual", CreatedAt: depCreatedAt()}
		if err := e.st.Org(e.org).CreateDeployment(ctx, run); err != nil {
			t.Fatal(err)
		}
		if _, err := e.queueScale("svc_web", 3); !errors.Is(err, ErrScaleBusy) {
			t.Fatalf("running: %v", err)
		}
		if err := e.st.Org(e.org).UpdateDeploymentStatus(ctx, run.ID, core.DeployStarting, core.DeployFailed, "x", time.Now()); err != nil {
			t.Fatal(err)
		}
		// A queued one (not yet dispatched) counts too.
		q := &core.Deployment{ID: "dep_queued", ProjectID: e.proj, ServiceID: "svc_web", EnvironmentID: e.env, Status: core.DeployQueued, Trigger: "manual", CreatedAt: depCreatedAt(), AwaitingApproval: false}
		if err := e.st.Org(e.org).CreateDeployment(ctx, q); err != nil {
			t.Fatal(err)
		}
		if err := e.st.Org(e.org).UpdateDeploymentStatus(ctx, q.ID, core.DeployQueued, core.DeployStarting, "", time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := e.queueScale("svc_web", 3); !errors.Is(err, ErrScaleBusy) {
			t.Fatalf("second: %v", err)
		}
	})
	t.Run("queued deployment", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.deployLive("svc_web", nil)
		e.stop() // nothing dispatches the queued deployment below
		q := &core.Deployment{ID: "dep_queued", ProjectID: e.proj, ServiceID: "svc_web", EnvironmentID: e.env, Status: core.DeployQueued, Trigger: "manual", CreatedAt: depCreatedAt()}
		if err := e.st.Org(e.org).CreateDeployment(ctx, q); err != nil {
			t.Fatal(err)
		}
		os := e.st.Org(e.org)
		svc, _ := os.Service(ctx, "svc_web")
		env, _ := os.Environment(ctx, e.env)
		if _, err := e.o.QueueScale(ctx, os, svc, env, "usr1"); !errors.Is(err, ErrScaleBusy) {
			t.Fatalf("queued: %v", err)
		}
	})
	t.Run("held for approval does not block", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.deployLive("svc_web", nil)
		e.stop()
		q := &core.Deployment{ID: "dep_held", ProjectID: e.proj, ServiceID: "svc_web", EnvironmentID: e.env, Status: core.DeployQueued, Trigger: "manual", CreatedAt: depCreatedAt()}
		os := e.st.Org(e.org)
		if err := os.CreateDeployment(ctx, q); err != nil {
			t.Fatal(err)
		}
		if err := os.SetDeploymentAwaiting(ctx, q.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
		svc, _ := os.Service(ctx, "svc_web")
		env, _ := os.Environment(ctx, e.env)
		svc.Replicas = 3
		d, err := e.o.QueueScale(ctx, os, svc, env, "usr1")
		if err != nil || d == nil || d.Trigger != core.TriggerScale || d.Status != core.DeployQueued {
			t.Fatalf("held: %+v, %v", d, err)
		}
	})
	t.Run("nothing live", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.service("svc_web", nil)
		if _, err := e.queueScale("svc_web", 3); !errors.Is(err, ErrNothingLive) {
			t.Fatalf("got %v", err)
		}
	})
	for name, mut := range map[string]func(*core.Service){
		"volumes": func(s *core.Service) { s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}} },
		"database": func(s *core.Service) {
			s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}
			s.Port = 5432
		},
		"stateful": func(s *core.Service) { s.Stateful = true },
	} {
		t.Run("conflict "+name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.service("svc_x", mut)
			if _, err := e.queueScale("svc_x", 3); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
		})
	}
}

// scaleRows counts the scale deployments of a service.
func (e *tenv) scaleRows(svcID string) int {
	e.t.Helper()
	ds, err := e.st.Org(e.org).Deployments(context.Background(), svcID, e.env, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, d := range ds {
		if d.Trigger == core.TriggerScale {
			n++
		}
	}
	return n
}

func TestQueueScaleRefusesWhileTwoVersionsServe(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_c", func(s *core.Service) { s.Strategy = core.StrategyCanary; s.Canary = 20; s.Replicas = 2 })
	d1 := e.queue("svc_c", nil)
	e.wait(d1.ID, core.DeployLive)
	os := e.st.Org(e.org)
	svc, _ := os.Service(context.Background(), "svc_c")
	svc.Source.Image = "nginx:1.28" // a different version for the canary
	if err := os.UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	d2 := e.queue("svc_c", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	before, _ := os.ServiceInstances(context.Background(), "svc_c", e.env)
	e.agents.reset()

	// Asked again and again (the autoscaler does), it is refused at the queue: no failed
	// deployment is left behind each time.
	for range 3 {
		d, err := e.queueScale("svc_c", 4)
		if !errors.Is(err, ErrScaleCanary) || d != nil {
			t.Fatalf("got %+v, %v; want ErrScaleCanary", d, err)
		}
	}
	if !strings.Contains(ErrScaleCanary.Error(), "canary") {
		t.Fatalf("message %q", ErrScaleCanary)
	}
	if n := e.scaleRows("svc_c"); n != 0 {
		t.Fatalf("%d scale deployment(s) created for a refused scale", n)
	}
	after, _ := os.ServiceInstances(context.Background(), "svc_c", e.env)
	if len(after) != len(before) {
		t.Fatalf("instances changed: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i].ID != after[i].ID || before[i].Weight != after[i].Weight || before[i].State != after[i].State {
			t.Fatalf("instance changed: %+v -> %+v", before[i], after[i])
		}
	}
	if n := len(e.agents.cmds("run")) + len(e.agents.cmds("stop")); n != 0 {
		t.Fatalf("%d run/stop commands sent: %v", n, e.agents.kinds())
	}
}

// A canary that began after the scale was queued is still refused, by the run.
func TestScaleRunRefusesCanaryThatBeganAfterQueueing(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, 1)
	e.deployLive("svc_web", nil)
	e.stop() // the scale stays queued while the canary appears
	sc, err := e.queueScale("svc_web", 3)
	if err != nil {
		t.Fatal(err)
	}
	os := e.st.Org(e.org)
	other := &core.Deployment{ID: "dep_canary", ProjectID: e.proj, ServiceID: "svc_web", EnvironmentID: e.env, Status: core.DeploySuperseded,
		Trigger: "manual", Image: "nginx:1.28", CreatedAt: depCreatedAt()}
	if err := os.CreateDeployment(ctx, other); err != nil {
		t.Fatal(err)
	}
	insts, _ := os.ServiceInstances(ctx, "svc_web", e.env)
	if len(insts) == 0 {
		t.Fatal("no instance of the live deployment")
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "inst_canary", DeploymentID: other.ID, ServiceID: "svc_web", EnvironmentID: e.env,
		NodeID: insts[0].NodeID, State: core.InstanceHealthy, Weight: 20, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	e.start()
	got := e.wait(sc.ID, core.DeployFailed)
	e.settle()
	if !strings.Contains(strings.ToLower(got.Error), ErrScaleCanary.Error()) { // the run capitalizes and ends the sentence
		t.Fatalf("error %q", got.Error)
	}
	if n := len(e.agents.cmds("run")) + len(e.agents.cmds("stop")); n != 0 {
		t.Fatalf("%d run/stop commands sent: %v", n, e.agents.kinds())
	}
}

func TestAutoscaledPreviewRunsOneInstance(t *testing.T) {
	for _, tc := range []struct {
		name      string
		autoscale *core.Autoscale
		want      int
	}{
		{"autoscaled", &core.Autoscale{Min: 1, Max: 5, CPUPercent: 60}, 1},
		{"fixed replicas", nil, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			env := &core.Environment{ID: "env_pr1", ProjectID: e.proj, Kind: core.EnvPreview, Name: "pr-1", Status: core.EnvActive}
			if err := e.st.Org(e.org).CreateEnvironment(context.Background(), env); err != nil {
				t.Fatal(err)
			}
			e.service("svc_app", func(s *core.Service) {
				s.Replicas = 3
				s.Autoscale = tc.autoscale
				if tc.autoscale != nil {
					s.Resources = core.Resources{CPUMilli: 500, MemoryMB: 256}
				}
			})
			d := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = env.ID })
			e.wait(d.ID, core.DeployLive)
			e.settle()
			n := 0
			for _, i := range e.instances(d.ID) {
				if i.State == core.InstanceHealthy {
					n++
				}
			}
			if n != tc.want {
				t.Fatalf("%d instances in the preview, want %d", n, tc.want)
			}
		})
	}
	svc := &core.Service{Replicas: 4, Autoscale: &core.Autoscale{Min: 1, Max: 5, CPUPercent: 50}}
	if got := svc.ReplicasIn(core.EnvPreview); got != 1 {
		t.Errorf("ReplicasIn(preview) = %d", got)
	}
	if got := svc.ReplicasIn(core.EnvProduction); got != 4 {
		t.Errorf("ReplicasIn(production) = %d", got)
	}
}
