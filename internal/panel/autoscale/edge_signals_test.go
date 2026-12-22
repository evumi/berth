package autoscale

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type fakeEdgeSignals struct {
	fakeSignals
	edge     map[[2]string]EdgeLoad
	haveEdge bool
}

func (f *fakeEdgeSignals) EdgeLoad(time.Duration) (map[[2]string]EdgeLoad, bool) {
	return f.edge, f.haveEdge
}

func TestDecideP95LatencyAndInFlight(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("scales up on P95 latency target", func(t *testing.T) {
		spec := core.Autoscale{Min: 1, Max: 8, P95LatencyMS: 200}
		// 2 replicas running, P95 = 600ms -> demand = 6, single step capped at 2x current = 4
		var st State
		d := Decide(spec, 2, Load{P95LatencyMS: 600, HaveP95: true}, &st, t0)
		if d.Target != 4 || d.Demand != 6 || d.Reason == "" {
			t.Fatalf("got %+v, want Target=4 Demand=6", d)
		}
	})

	t.Run("scales up on in-flight per replica target", func(t *testing.T) {
		spec := core.Autoscale{Min: 1, Max: 8, InFlightPerReplica: 10}
		// 2 replicas running, avg in-flight = 45 -> demand = 5, single step capped at 2x current = 4
		var st State
		d := Decide(spec, 2, Load{InFlight: 45, HaveInFlight: true}, &st, t0)
		if d.Target != 4 || d.Demand != 5 || d.Reason == "" {
			t.Fatalf("got %+v, want Target=4 Demand=5", d)
		}
	})

	t.Run("highest demand wins across cpu, p95, and in-flight", func(t *testing.T) {
		spec := core.Autoscale{Min: 1, Max: 10, CPUPercent: 70, P95LatencyMS: 200, InFlightPerReplica: 20}
		// CPU 70% -> 2, P95 400ms -> 4, InFlight 120 -> 6 (step capped at 4, Demand=6)
		var st State
		load := Load{
			CPUPercent: 70, HaveCPU: true,
			P95LatencyMS: 400, HaveP95: true,
			InFlight: 120, HaveInFlight: true,
		}
		d := Decide(spec, 2, load, &st, t0)
		if d.Target != 4 || d.Demand != 6 {
			t.Fatalf("got %+v, want Target=4 Demand=6", d)
		}
	})

	t.Run("missing edge signal does not scale down blindly", func(t *testing.T) {
		spec := core.Autoscale{Min: 1, Max: 8, P95LatencyMS: 200}
		var st State
		d := Decide(spec, 4, Load{HaveP95: false}, &st, t0)
		if d.Target != 4 {
			t.Fatalf("missing signal changed replicas: %+v", d)
		}
		d = Decide(spec, 4, Load{HaveP95: false}, &st, t0.Add(10*time.Minute))
		if d.Target != 4 {
			t.Fatalf("missing signal scaled down: %+v", d)
		}
	})
}

func TestControllerEdgeSignalsAndAtMaxStatus(t *testing.T) {
	spec := core.Autoscale{Min: 1, Max: 3, P95LatencyMS: 200, InFlightPerReplica: 10}
	f := newFixture(t, 2, spec)
	if err := f.os.CreateDomain(context.Background(), &core.Domain{
		ID: "dom_edge1", ServiceID: f.svcID, EnvironmentID: f.env, Hostname: "edge.example.com",
	}); err != nil {
		t.Fatal(err)
	}
	edgeSig := &fakeEdgeSignals{
		fakeSignals: fakeSignals{usage: map[string]Usage{}},
		edge: map[[2]string]EdgeLoad{
			{f.svcID, f.env}: {P95LatencyMS: 600, HaveP95: true, AvgInFlight: 60, HaveInFlight: true},
		},
		haveEdge: true,
	}
	f.c = New(Config{
		Store:   f.st,
		Signals: edgeSig,
		Scaler:  f.scaler,
		Now:     func() time.Time { return f.now },
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	ctx := context.Background()
	f.c.Tick(ctx)
	if len(f.scaler.calls) != 1 || f.scaler.calls[0].replicas != 3 {
		t.Fatalf("expected scale up to max=3, calls=%+v", f.scaler.calls)
	}

	// Mark the scale deployment finished and bring running instances to 3 replicas.
	f.finishScale(3)
	// Continue reporting load demanding 6 replicas while running at max=3.
	f.now = f.now.Add(1 * time.Minute)
	f.c.Tick(ctx)
	atMax := f.c.AtMaxStatus()
	key := f.svcID + "|" + f.env
	info, ok := atMax[key]
	if !ok || info.Max != 3 || info.Demand <= 3 {
		t.Fatalf("expected AtMaxStatus entry for %s with demand>3, got %+v", key, atMax)
	}

	// Once edge load subsides below max, AtMaxStatus clears.
	edgeSig.edge[[2]string{f.svcID, f.env}] = EdgeLoad{P95LatencyMS: 100, HaveP95: true, AvgInFlight: 10, HaveInFlight: true}
	f.now = f.now.Add(1 * time.Minute)
	f.c.Tick(ctx)
	if len(f.c.AtMaxStatus()) != 0 {
		t.Fatalf("expected AtMaxStatus to clear when load drops, got %+v", f.c.AtMaxStatus())
	}
}

func TestControllerIdleEdgeServiceScalesDown(t *testing.T) {
	spec := core.Autoscale{Min: 1, Max: 4, P95LatencyMS: 200, InFlightPerReplica: 10}
	f := newFixture(t, 3, spec)
	ctx := context.Background()
	if err := f.os.CreateDomain(ctx, &core.Domain{
		ID: "dom_idle1", ServiceID: f.svcID, EnvironmentID: f.env, Hostname: "idle.example.com",
	}); err != nil {
		t.Fatal(err)
	}
	// Edge tracker is healthy (haveEdge: true) but has NO entry for this idle service (0 traffic).
	edgeSig := &fakeEdgeSignals{
		fakeSignals: fakeSignals{usage: map[string]Usage{}},
		edge:        map[[2]string]EdgeLoad{},
		haveEdge:    true,
	}
	f.c = New(Config{
		Store:   f.st,
		Signals: edgeSig,
		Scaler:  f.scaler,
		Now:     func() time.Time { return f.now },
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	// First tick starts the scale-down window; advancing past DownWindow scales down toward Min.
	f.c.Tick(ctx)
	f.now = f.now.Add(DownWindow + time.Minute)
	f.c.Tick(ctx)
	if len(f.scaler.calls) == 0 || f.scaler.calls[len(f.scaler.calls)-1].replicas >= 3 {
		t.Fatalf("expected idle edge service to scale down from 3, calls=%+v", f.scaler.calls)
	}
}

func (f *fixture) finishScale(n int) {
	f.t.Helper()
	ctx := context.Background()
	deps, _ := f.os.Deployments(ctx, f.svcID, f.env, 10)
	for _, d := range deps {
		if d.Trigger == core.TriggerScale && d.Status == core.DeployQueued {
			_ = f.os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeploySuperseded, "", f.now)
		}
	}
	ins, _ := f.os.ServiceInstances(ctx, f.svcID, f.env)
	for i := len(ins); i < n; i++ {
		_ = f.os.CreateInstance(ctx, &core.Instance{
			ID:            "ins_extra_" + string(rune('a'+i)),
			DeploymentID:  "dep_live",
			ServiceID:     f.svcID,
			EnvironmentID: f.env,
			NodeID:        "nod1",
			State:         core.InstanceHealthy,
			Weight:        100,
		})
	}
}

// On a quiet service one slow request, a cold cache say, is the P95.
func TestFewSlowRequestsAddNoReplicas(t *testing.T) {
	for _, tt := range []struct {
		name     string
		load     EdgeLoad
		later    time.Duration
		replicas int // 0: nothing changes
	}{
		{name: "one slow request", load: EdgeLoad{P95LatencyMS: 5000, HaveP95: true, Requests: 1, HaveInFlight: true}},
		{name: "enough slow requests", load: EdgeLoad{P95LatencyMS: 5000, HaveP95: true, Requests: MinP95Requests, HaveInFlight: true}, replicas: 4},
		{name: "a few slow requests keep the replicas", load: EdgeLoad{P95LatencyMS: 5000, HaveP95: true, Requests: 3, HaveInFlight: true}, later: 2 * DownWindow},
		{name: "a few fast requests let them go", load: EdgeLoad{P95LatencyMS: 20, HaveP95: true, Requests: 3, HaveInFlight: true}, later: 2 * DownWindow, replicas: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, 2, core.Autoscale{Min: 1, Max: 8, P95LatencyMS: 200})
			ctx := context.Background()
			if err := f.os.CreateDomain(ctx, &core.Domain{ID: "dom_1", ServiceID: f.svcID, EnvironmentID: f.env, Hostname: "quiet.example.com"}); err != nil {
				t.Fatal(err)
			}
			f.c = New(Config{
				Store: f.st, Scaler: f.scaler, Now: func() time.Time { return f.now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				Signals: &fakeEdgeSignals{fakeSignals: fakeSignals{usage: map[string]Usage{}}, haveEdge: true,
					edge: map[[2]string]EdgeLoad{{f.svcID, f.env}: tt.load}},
			})
			f.c.Tick(ctx)
			if tt.later > 0 {
				f.now = f.now.Add(tt.later)
				f.c.Tick(ctx)
			}
			got := 0
			if n := len(f.scaler.calls); n > 0 {
				got = f.scaler.calls[n-1].replicas
			}
			if got != tt.replicas {
				t.Fatalf("scaled to %d, want %d (0: not at all)", got, tt.replicas)
			}
		})
	}
}
