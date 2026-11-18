package autoscale

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

var errBusy = errors.New("busy")

type fakeSignals struct {
	usage     map[string]Usage
	rates     map[string]float64
	haveRates bool
}

func (f *fakeSignals) RecentUsage(want map[string]string, _ time.Duration) map[string]Usage {
	out := map[string]Usage{}
	for id := range want {
		if u, ok := f.usage[id]; ok {
			out[id] = u
		}
	}
	return out
}

func (f *fakeSignals) DomainRates(time.Duration) (map[string]float64, bool) {
	return f.rates, f.haveRates
}

type scaleCall struct {
	replicas int
	by       string
}

type fakeScaler struct {
	st    store.Store
	now   func() time.Time
	calls []scaleCall
	err   error
	n     int
}

func (f *fakeScaler) QueueScale(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, by string) (*core.Deployment, error) {
	f.calls = append(f.calls, scaleCall{svc.Replicas, by})
	if f.err != nil {
		return nil, f.err
	}
	f.n++
	d := &core.Deployment{ID: fmt.Sprintf("dep_scale%d", f.n), ProjectID: svc.ProjectID, ServiceID: svc.ID, EnvironmentID: env.ID,
		Status: core.DeployQueued, Trigger: core.TriggerScale, CreatedBy: by, CreatedAt: f.now()}
	if err := os.CreateDeployment(ctx, d); err != nil {
		return nil, err
	}
	return d, nil
}

type fixture struct {
	t      *testing.T
	st     *memstore.Store
	os     store.OrgStore
	sig    *fakeSignals
	scaler *fakeScaler
	c      *Controller
	now    time.Time
	env    string
	svcID  string
}

// newFixture: one org/project, a production environment, an autoscaled service (min 1, max 10,
// CPU target 50%, 1000m limit) running `n` healthy routed instances.
func newFixture(t *testing.T, n int, spec core.Autoscale) *fixture {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org1"}, "usr1", nil); err != nil {
		t.Fatal(err)
	}
	os := st.Org("org1")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj1"})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, st: st, os: os, env: env.ID, now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), svcID: "svc1",
		sig: &fakeSignals{usage: map[string]Usage{}}}
	svc := &core.Service{ID: "svc1", ProjectID: "prj1", Slug: "web", Port: 8080, Replicas: n, Autoscale: &spec,
		Resources: core.Resources{CPUMilli: 1000, MemoryMB: 1000}}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep_live", ProjectID: "prj1", ServiceID: "svc1", EnvironmentID: env.ID,
		Status: core.DeployLive, Trigger: "manual", CreatedAt: f.now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		f.addInstance(fmt.Sprintf("i%d", i+1), core.InstanceHealthy, 100)
	}
	f.scaler = &fakeScaler{st: st, now: func() time.Time { return f.now }}
	f.c = New(Config{Store: st, Signals: f.sig, Scaler: f.scaler, Busy: func(err error) bool { return errors.Is(err, errBusy) },
		Now: func() time.Time { return f.now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	return f
}

func (f *fixture) addInstance(id string, state core.InstanceState, weight int) {
	f.t.Helper()
	if err := f.os.CreateInstance(context.Background(), &core.Instance{ID: id, DeploymentID: "dep_live", ServiceID: "svc1", EnvironmentID: f.env,
		NodeID: "node1", State: state, Weight: weight, CreatedAt: f.now.Add(-time.Hour)}); err != nil {
		f.t.Fatal(err)
	}
}

// cpu makes every instance report milli CPU.
func (f *fixture) cpu(milli float64, ids ...string) {
	for _, id := range ids {
		f.sig.usage[id] = Usage{CPUMilli: milli}
	}
}

func (f *fixture) tick(after time.Duration) {
	f.t.Helper()
	f.now = f.now.Add(after)
	f.c.Tick(context.Background())
}

func (f *fixture) replicas() int {
	svc, err := f.os.Service(context.Background(), f.svcID)
	if err != nil {
		f.t.Fatal(err)
	}
	return svc.Replicas
}

func (f *fixture) events() []core.ScaleEvent {
	ev, err := f.os.ScaleEvents(context.Background(), f.svcID, 100)
	if err != nil {
		f.t.Fatal(err)
	}
	return ev
}

func (f *fixture) setStatus(id string, from, to core.DeployStatus, msg string) {
	f.t.Helper()
	if err := f.os.UpdateDeploymentStatus(context.Background(), id, from, to, msg, f.now); err != nil {
		f.t.Fatal(err)
	}
}

func cpuSpec() core.Autoscale { return core.Autoscale{Min: 1, Max: 10, CPUPercent: 50} }

func TestTickScalesUp(t *testing.T) {
	f := newFixture(t, 2, cpuSpec())
	f.cpu(1000, "i1", "i2") // 100% of the limit
	f.tick(0)
	if got := f.replicas(); got != 4 {
		t.Fatalf("saved replicas = %d, want 4", got)
	}
	if len(f.scaler.calls) != 1 || f.scaler.calls[0] != (scaleCall{4, core.ScaleActorAutoscale}) {
		t.Fatalf("QueueScale calls: %+v", f.scaler.calls)
	}
	ev := f.events()
	if len(ev) != 1 {
		t.Fatalf("events: %+v", ev)
	}
	e := ev[0]
	if e.DeploymentID != "dep_scale1" || e.From != 2 || e.To != 4 || e.Actor != core.ScaleActorAutoscale || e.Blocked || e.Reason == "" {
		t.Fatalf("event: %+v", e)
	}
	// The scale deployment is still queued: the next look does nothing.
	f.tick(40 * time.Second)
	if len(f.scaler.calls) != 1 || len(f.events()) != 1 {
		t.Fatalf("scaled again while a scale deployment was running: %+v", f.scaler.calls)
	}
}

func TestTickBusyIsNotAnEvent(t *testing.T) {
	f := newFixture(t, 2, cpuSpec())
	f.cpu(1000, "i1", "i2")
	f.scaler.err = fmt.Errorf("wrapped: %w", errBusy)
	f.tick(0)
	if len(f.scaler.calls) != 1 {
		t.Fatalf("calls: %+v", f.scaler.calls)
	}
	if got := f.replicas(); got != 2 {
		t.Fatalf("saved replicas = %d, want the old 2 restored", got)
	}
	if ev := f.events(); len(ev) != 0 {
		t.Fatalf("events: %+v", ev)
	}
	// No backoff for busy: the very next look tries again.
	f.tick(10 * time.Second)
	if len(f.scaler.calls) != 2 {
		t.Fatalf("busy must not back off: %+v", f.scaler.calls)
	}
}

func TestTickQueueErrorBlocksAndBacksOff(t *testing.T) {
	f := newFixture(t, 2, cpuSpec())
	f.cpu(1000, "i1", "i2")
	f.scaler.err = errors.New("no node has room")
	f.tick(0)
	if got := f.replicas(); got != 2 {
		t.Fatalf("saved replicas = %d, want 2 restored", got)
	}
	ev := f.events()
	if len(ev) != 1 || !ev[0].Blocked || ev[0].DeploymentID != "" || !strings.Contains(ev[0].Reason, "no node has room") {
		t.Fatalf("events: %+v", ev)
	}
	// Backing off: nothing is queued during the backoff.
	f.tick(10 * time.Second)
	f.tick(20 * time.Second)
	if len(f.scaler.calls) != 1 {
		t.Fatalf("queued during backoff: %+v", f.scaler.calls)
	}
	// Later the attempt is repeated; the failure is not noted again (rate limited).
	f.tick(40 * time.Second)
	if len(f.scaler.calls) != 2 {
		t.Fatalf("no retry after backoff: %+v", f.scaler.calls)
	}
	if ev := f.events(); len(ev) != 1 {
		t.Fatalf("repeated failure noted again: %+v", ev)
	}
}

func TestTickFailedScaleDeployment(t *testing.T) {
	f := newFixture(t, 2, cpuSpec())
	f.cpu(1000, "i1", "i2")
	f.tick(0)
	if f.replicas() != 4 {
		t.Fatalf("replicas = %d", f.replicas())
	}
	f.setStatus("dep_scale1", core.DeployQueued, core.DeployFailed, "no node has room")
	f.tick(10 * time.Second)
	if got := f.replicas(); got != 2 {
		t.Fatalf("saved replicas = %d, want the 2 serving instances", got)
	}
	var blocked []core.ScaleEvent
	for _, e := range f.events() {
		if e.Blocked {
			blocked = append(blocked, e)
		}
	}
	if len(blocked) != 1 || !strings.Contains(blocked[0].Reason, "no node has room") {
		t.Fatalf("blocked events: %+v", blocked)
	}
	// Past the up cooldown but inside the backoff: still no new attempt.
	f.tick(25 * time.Second) // 35 s after the first scale
	if len(f.scaler.calls) != 1 {
		t.Fatalf("retried inside the backoff: %+v", f.scaler.calls)
	}
	f.tick(40 * time.Second)
	if len(f.scaler.calls) != 2 {
		t.Fatalf("no retry after the backoff: %+v", f.scaler.calls)
	}
}

func TestTickDeploymentInProgress(t *testing.T) {
	f := newFixture(t, 2, cpuSpec())
	f.cpu(1000, "i1", "i2")
	d := &core.Deployment{ID: "dep_run", ProjectID: "prj1", ServiceID: "svc1", EnvironmentID: f.env, Status: core.DeployStarting, Trigger: "manual", CreatedAt: f.now}
	if err := f.os.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	f.tick(0)
	if len(f.scaler.calls) != 0 || f.replicas() != 2 {
		t.Fatalf("acted during a deployment: %+v", f.scaler.calls)
	}
	// Held for approval: only queued, may wait for hours, does not block.
	f.setStatus("dep_run", core.DeployStarting, core.DeployFailed, "x")
	q := &core.Deployment{ID: "dep_held", ProjectID: "prj1", ServiceID: "svc1", EnvironmentID: f.env, Status: core.DeployQueued, Trigger: "manual", CreatedAt: f.now}
	if err := f.os.CreateDeployment(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	f.tick(time.Second)
	if len(f.scaler.calls) != 0 {
		t.Fatalf("acted while another deployment was queued: %+v", f.scaler.calls)
	}
	if err := f.os.SetDeploymentAwaiting(context.Background(), "dep_held", f.now); err != nil {
		t.Fatal(err)
	}
	f.tick(time.Second)
	if len(f.scaler.calls) != 1 {
		t.Fatalf("a deployment held for approval blocked autoscaling: %+v", f.scaler.calls)
	}
}

func TestTickNothingToScale(t *testing.T) {
	t.Run("no serving instance", func(t *testing.T) {
		f := newFixture(t, 0, cpuSpec())
		f.addInstance("s1", core.InstanceStarting, 100)
		f.addInstance("d1", core.InstanceDraining, 0)
		f.addInstance("z1", core.InstanceHealthy, 0) // healthy but not routed
		f.cpu(1000, "s1", "d1", "z1")
		f.tick(0)
		if len(f.scaler.calls) != 0 || len(f.events()) != 0 {
			t.Fatalf("calls %+v events %+v", f.scaler.calls, f.events())
		}
	})
	t.Run("sleeping environment", func(t *testing.T) {
		f := newFixture(t, 2, cpuSpec())
		f.cpu(1000, "i1", "i2")
		if err := f.os.UpdateEnvironmentStatus(context.Background(), f.env, core.EnvActive, core.EnvSleeping, "", f.now); err != nil {
			t.Fatal(err)
		}
		f.tick(0)
		if len(f.scaler.calls) != 0 {
			t.Fatalf("scaled a sleeping environment: %+v", f.scaler.calls)
		}
	})
	t.Run("only healthy routed instances count", func(t *testing.T) {
		f := newFixture(t, 2, cpuSpec())
		f.addInstance("s1", core.InstanceStarting, 100)
		f.addInstance("d1", core.InstanceDraining, 0)
		f.addInstance("z1", core.InstanceHealthy, 0)
		f.cpu(1000, "i1", "i2", "s1", "d1", "z1")
		f.tick(0)
		ev := f.events()
		if len(ev) != 1 || ev[0].From != 2 || ev[0].To != 4 {
			t.Fatalf("events: %+v", ev)
		}
	})
}

func TestTickCPUMeasurement(t *testing.T) {
	t.Run("instance limits win over the service's", func(t *testing.T) {
		f := newFixture(t, 2, cpuSpec())
		for _, id := range []string{"i1", "i2"} {
			i, _ := f.os.Instance(context.Background(), id)
			i.Resources = &core.Resources{CPUMilli: 2000, MemoryMB: 1000}
			if err := f.os.UpdateInstance(context.Background(), i); err != nil {
				t.Fatal(err)
			}
		}
		f.cpu(1000, "i1", "i2") // 50% of the instances' 2000m; 100% of the service's 1000m
		f.tick(0)
		if len(f.scaler.calls) != 0 {
			t.Fatalf("used the service limit instead of the instance's: %+v", f.events())
		}
	})
	t.Run("service limit when the instance has none", func(t *testing.T) {
		f := newFixture(t, 2, cpuSpec())
		f.cpu(1000, "i1", "i2")
		f.tick(0)
		if len(f.scaler.calls) != 1 {
			t.Fatalf("calls: %+v", f.scaler.calls)
		}
	})
	t.Run("too few reporting instances", func(t *testing.T) {
		f := newFixture(t, 3, cpuSpec())
		f.cpu(1000, "i1") // 1 of 3 = 33%
		f.tick(0)
		if len(f.scaler.calls) != 0 {
			t.Fatalf("decided on %d of 3 instances: %+v", 1, f.scaler.calls)
		}
	})
	t.Run("enough reporting instances", func(t *testing.T) {
		f := newFixture(t, 3, cpuSpec())
		f.cpu(1000, "i1", "i2") // 2 of 3 = 67%
		f.tick(0)
		ev := f.events()
		if len(ev) != 1 || ev[0].To != 6 {
			t.Fatalf("events: %+v", ev)
		}
	})
}

func TestTickQPS(t *testing.T) {
	spec := core.Autoscale{Min: 1, Max: 10, QPSPerReplica: 100}
	setup := func(t *testing.T) *fixture {
		f := newFixture(t, 2, spec)
		ctx := context.Background()
		for _, d := range []core.Domain{
			{ID: "d1", ServiceID: "svc1", EnvironmentID: f.env, Hostname: "a.example.org"},
			{ID: "d2", ServiceID: "svc1", EnvironmentID: f.env, Hostname: "b.example.org"},
		} {
			if err := f.os.CreateDomain(ctx, &d); err != nil {
				t.Fatal(err)
			}
		}
		return f
	}
	t.Run("sums the service's domains", func(t *testing.T) {
		f := setup(t)
		f.sig.rates, f.sig.haveRates = map[string]float64{"d1": 150, "d2": 100, "other": 999}, true
		f.tick(0)
		ev := f.events()
		if len(ev) != 1 || ev[0].To != 3 { // 250 req/s / 100 = 2.5 -> 3
			t.Fatalf("events: %+v", ev)
		}
	})
	t.Run("rates unknown", func(t *testing.T) {
		f := setup(t)
		f.sig.rates, f.sig.haveRates = map[string]float64{"d1": 900}, false
		f.tick(0)
		if len(f.scaler.calls) != 0 {
			t.Fatalf("acted on unknown rates: %+v", f.scaler.calls)
		}
	})
	const noDomainReason = "the request-rate target cannot be measured: the service has no domain in production"
	t.Run("no domain: one blocked event, no action", func(t *testing.T) {
		for _, haveRates := range []bool{true, false} {
			f := newFixture(t, 2, spec) // no domains created
			f.sig.rates, f.sig.haveRates = map[string]float64{"other": 900}, haveRates
			f.tick(0)
			ev := f.events()
			if len(ev) != 1 || !ev[0].Blocked || ev[0].Reason != noDomainReason || ev[0].From != 2 || ev[0].To != 2 || ev[0].DeploymentID != "" {
				t.Fatalf("haveRates %v: events %+v", haveRates, ev)
			}
			if len(f.scaler.calls) != 0 || f.replicas() != 2 {
				t.Fatalf("haveRates %v: scaled without a measurable rate: %+v", haveRates, f.scaler.calls)
			}
			// Rate limited like the other blocked events: ticking again soon adds nothing,
			// and it is noted again after the interval.
			f.tick(10 * time.Second)
			if ev := f.events(); len(ev) != 1 {
				t.Fatalf("haveRates %v: noted again at once: %+v", haveRates, ev)
			}
			f.tick(noteEvery)
			if ev := f.events(); len(ev) != 2 || ev[0].Reason != noDomainReason {
				t.Fatalf("haveRates %v: not noted again after %s: %+v", haveRates, noteEvery, ev)
			}
		}
	})
	t.Run("a domain of another environment does not count", func(t *testing.T) {
		f := newFixture(t, 2, spec)
		if err := f.os.CreateDomain(context.Background(), &core.Domain{ID: "d9", ServiceID: "svc1", EnvironmentID: "env_preview", Hostname: "pr.example.org"}); err != nil {
			t.Fatal(err)
		}
		f.sig.rates, f.sig.haveRates = map[string]float64{"d9": 900}, true
		f.tick(0)
		if ev := f.events(); len(ev) != 1 || ev[0].Reason != noDomainReason || len(f.scaler.calls) != 0 {
			t.Fatalf("events %+v calls %+v", ev, f.scaler.calls)
		}
	})
	t.Run("no domain with a CPU target too: the CPU still scales, the gap is noted", func(t *testing.T) {
		both := core.Autoscale{Min: 1, Max: 10, CPUPercent: 50, QPSPerReplica: 100}
		f := newFixture(t, 2, both)
		f.cpu(1000, "i1", "i2")
		f.sig.rates, f.sig.haveRates = map[string]float64{}, true
		f.tick(0)
		var blocked, scaled int
		for _, e := range f.events() {
			switch {
			case e.Blocked && e.Reason == noDomainReason:
				blocked++
			case !e.Blocked && e.To > e.From:
				scaled++
			}
		}
		if blocked != 1 || scaled != 1 {
			t.Fatalf("blocked %d scaled %d: %+v", blocked, scaled, f.events())
		}
	})
	t.Run("a CPU-only target never notes a missing domain", func(t *testing.T) {
		f := newFixture(t, 2, cpuSpec())
		f.cpu(500, "i1", "i2")
		f.tick(0)
		for _, e := range f.events() {
			if strings.Contains(e.Reason, "no domain") {
				t.Fatalf("noted a missing domain for a CPU target: %+v", e)
			}
		}
	})
	t.Run("none of its domains reported", func(t *testing.T) {
		f := setup(t)
		f.sig.rates, f.sig.haveRates = map[string]float64{"other": 900}, true
		f.tick(0)
		if len(f.scaler.calls) != 0 {
			t.Fatalf("acted without a rate for the service: %+v", f.scaler.calls)
		}
	})
}

func TestTickAtMaximum(t *testing.T) {
	f := newFixture(t, 2, core.Autoscale{Min: 1, Max: 2, CPUPercent: 50})
	f.cpu(1000, "i1", "i2")
	f.tick(0)
	f.tick(14 * time.Minute)
	if len(f.events()) != 0 || len(f.scaler.calls) != 0 {
		t.Fatalf("noted too early: %+v", f.events())
	}
	f.tick(time.Minute + time.Second)
	ev := f.events()
	if len(ev) != 1 || !ev[0].Blocked || !strings.Contains(ev[0].Reason, "maximum") {
		t.Fatalf("events: %+v", ev)
	}
	f.tick(time.Minute)
	if len(f.events()) != 1 {
		t.Fatalf("noted again: %+v", f.events())
	}
	if len(f.scaler.calls) != 0 {
		t.Fatalf("scaled past the maximum: %+v", f.scaler.calls)
	}
}

func TestTickScaleDownWaitsAWindow(t *testing.T) {
	setup := func(t *testing.T) *fixture {
		f := newFixture(t, 4, cpuSpec())
		f.cpu(100, "i1", "i2", "i3", "i4") // 10%
		return f
	}
	t.Run("control: shrinks after a window", func(t *testing.T) {
		f := setup(t)
		f.tick(0)
		f.tick(DownWindow + time.Second)
		ev := f.events()
		if len(ev) != 1 || ev[0].To != 3 || ev[0].From != 4 {
			t.Fatalf("events: %+v", ev)
		}
	})
	t.Run("state is dropped when autoscale is removed", func(t *testing.T) {
		f := setup(t)
		ctx := context.Background()
		f.tick(0)
		svc, _ := f.os.Service(ctx, "svc1")
		spec := svc.Autoscale
		svc.Autoscale = nil
		if err := f.os.UpdateService(ctx, svc); err != nil {
			t.Fatal(err)
		}
		f.tick(4 * time.Minute)
		svc.Autoscale = spec
		if err := f.os.UpdateService(ctx, svc); err != nil {
			t.Fatal(err)
		}
		f.tick(time.Minute + 2*time.Second) // more than DownWindow after the first look
		if len(f.scaler.calls) != 0 {
			t.Fatalf("scaled down on stale state: %+v", f.events())
		}
		f.tick(DownWindow + time.Second)
		if len(f.scaler.calls) != 1 {
			t.Fatalf("no scale-down after a full window: %+v", f.events())
		}
	})
}
