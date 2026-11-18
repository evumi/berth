package autoscale

import (
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func cpuLoad(p float64) Load { return Load{CPUPercent: p, HaveCPU: true, Complete: true} }

func TestDecideImmediate(t *testing.T) {
	cpu := core.Autoscale{Min: 1, Max: 10, CPUPercent: 50}
	mem := core.Autoscale{Min: 1, Max: 10, CPUPercent: 50, MemoryPercent: 80}
	qps := core.Autoscale{Min: 1, Max: 10, QPSPerReplica: 100}
	tests := []struct {
		name       string
		spec       core.Autoscale
		current    int
		load       Load
		wantTarget int
		wantReason string // substring; "" means no reason
		wantDemand int    // 0: not checked
	}{
		{"no data holds", cpu, 3, Load{}, 3, "", 0},
		{"within tolerance holds", cpu, 4, cpuLoad(54), 4, "", 0},
		{"below tolerance edge holds", cpu, 4, cpuLoad(46), 4, "", 0},
		{"cpu over target scales by ceil", cpu, 2, cpuLoad(60), 3, "CPU", 3},
		{"cpu doubling", cpu, 2, cpuLoad(100), 4, "CPU", 4},
		{"capped at double per step", cpu, 3, cpuLoad(300), 6, "CPU", 18},
		{"capped at max", cpu, 6, cpuLoad(150), 10, "CPU", 18},
		{"demand above max is unclamped", cpu, 10, cpuLoad(100), 10, "", 20},
		{"largest demand wins and is reported", mem, 2, Load{CPUPercent: 60, HaveCPU: true, MemoryPercent: 160, HaveMemory: true, Complete: true}, 4, "memory", 4},
		{"cpu wins when larger", mem, 2, Load{CPUPercent: 100, HaveCPU: true, MemoryPercent: 85, HaveMemory: true, Complete: true}, 4, "CPU", 4},
		{"qps demand", qps, 2, Load{QPS: 350, HaveQPS: true}, 4, "requests/s", 4},
		{"qps capped at double", qps, 2, Load{QPS: 450, HaveQPS: true}, 4, "requests/s", 5},
		{"qps unknown holds", qps, 2, Load{QPS: 900}, 2, "", 0},
		{"qps in tolerance holds", qps, 2, Load{QPS: 205, HaveQPS: true}, 2, "", 0},
		{"below min is pulled up", cpu, 0, Load{}, 1, "outside", 0},
		{"above max is pulled down", cpu, 12, Load{}, 10, "outside", 0},
		{"above max pulled down even with load", cpu, 12, cpuLoad(10), 10, "outside", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Decide(tt.spec, tt.current, tt.load, &State{}, t0)
			if d.Target != tt.wantTarget {
				t.Errorf("Target = %d, want %d (%+v)", d.Target, tt.wantTarget, d)
			}
			if (tt.wantReason == "") != (d.Reason == "") || !strings.Contains(d.Reason, tt.wantReason) {
				t.Errorf("Reason = %q, want it to contain %q", d.Reason, tt.wantReason)
			}
			if tt.wantDemand != 0 && d.Demand != tt.wantDemand {
				t.Errorf("Demand = %d, want %d", d.Demand, tt.wantDemand)
			}
		})
	}
}

func TestDecideUpCooldown(t *testing.T) {
	spec := core.Autoscale{Min: 1, Max: 10, CPUPercent: 50}
	st := &State{}
	if d := Decide(spec, 2, cpuLoad(100), st, t0); d.Target != 4 {
		t.Fatalf("first: %+v", d)
	}
	st.Scaled(t0, true)
	if d := Decide(spec, 4, cpuLoad(100), st, t0.Add(29*time.Second)); d.Target != 4 {
		t.Fatalf("inside the up cooldown: %+v", d)
	}
	if d := Decide(spec, 4, cpuLoad(100), st, t0.Add(31*time.Second)); d.Target != 8 {
		t.Fatalf("after the up cooldown: %+v", d)
	}
}

// lowFor feeds low load every 10 s from from until to (inclusive) and returns the last decision.
func lowFor(spec core.Autoscale, current int, load Load, st *State, from, to time.Time) Decision {
	var d Decision
	for now := from; !now.After(to); now = now.Add(10 * time.Second) {
		d = Decide(spec, current, load, st, now)
	}
	return d
}

func TestDecideScaleDown(t *testing.T) {
	spec := core.Autoscale{Min: 2, Max: 20, CPUPercent: 50}
	low := cpuLoad(10)

	t.Run("waits for a full window", func(t *testing.T) {
		st := &State{}
		if d := lowFor(spec, 8, low, st, t0, t0.Add(DownWindow-10*time.Second)); d.Target != 8 {
			t.Fatalf("before the window: %+v", d)
		}
		d := Decide(spec, 8, low, st, t0.Add(DownWindow+time.Second))
		if d.Target >= 8 || d.Reason == "" {
			t.Fatalf("after the window: %+v", d)
		}
	})
	t.Run("at most a quarter per step", func(t *testing.T) {
		d := lowFor(core.Autoscale{Min: 1, Max: 20, CPUPercent: 50}, 8, low, &State{}, t0, t0.Add(DownWindow+time.Second))
		if d.Target != 6 {
			t.Fatalf("got %d, want 6", d.Target)
		}
	})
	t.Run("at least one per step", func(t *testing.T) {
		d := lowFor(core.Autoscale{Min: 1, Max: 20, CPUPercent: 50}, 3, low, &State{}, t0, t0.Add(DownWindow+time.Second))
		if d.Target != 2 {
			t.Fatalf("got %d, want 2", d.Target)
		}
	})
	t.Run("never below min", func(t *testing.T) {
		d := lowFor(spec, 2, low, &State{}, t0, t0.Add(DownWindow+time.Second))
		if d.Target != 2 {
			t.Fatalf("got %d, want 2", d.Target)
		}
		s3 := core.Autoscale{Min: 3, Max: 20, CPUPercent: 50}
		d = lowFor(s3, 4, low, &State{}, t0, t0.Add(DownWindow+time.Second))
		if d.Target != 3 {
			t.Fatalf("got %d, want 3", d.Target)
		}
	})
	t.Run("stops at the peak demand of the window", func(t *testing.T) {
		// current 8, load asks for 5 at the peak: a quarter step would go to 6, the peak is 6.
		st := &State{}
		d := lowFor(spec, 8, cpuLoad(30), st, t0, t0.Add(DownWindow+time.Second)) // ceil(8*0.6)=5
		if d.Target != 6 {
			t.Fatalf("got %+v", d)
		}
		// current 5, demand 4 -> step max(1, 1)=1 -> 4
		d = lowFor(spec, 5, cpuLoad(30), &State{}, t0, t0.Add(DownWindow+time.Second)) // ceil(5*.6)=3
		if d.Target != 4 {
			t.Fatalf("got %+v", d)
		}
	})
	t.Run("a spike inside the window blocks a scale-down", func(t *testing.T) {
		st := &State{}
		lowFor(spec, 4, low, st, t0, t0.Add(2*time.Minute))
		Decide(spec, 4, cpuLoad(100), st, t0.Add(2*time.Minute+5*time.Second)) // asks for 8
		d := Decide(spec, 4, low, st, t0.Add(DownWindow+time.Second))
		if d.Target != 4 {
			t.Fatalf("spike 3 minutes ago must block: %+v", d)
		}
		// Once the spike left the window the service may shrink.
		later := t0.Add(2*time.Minute + 5*time.Second + DownWindow + 10*time.Second)
		lowFor(spec, 4, low, st, t0.Add(DownWindow+10*time.Second), later.Add(-10*time.Second))
		if d := Decide(spec, 4, low, st, later); d.Target != 3 {
			t.Fatalf("after the spike aged out: %+v", d)
		}
	})
	t.Run("needs every configured signal", func(t *testing.T) {
		both := core.Autoscale{Min: 1, Max: 20, CPUPercent: 50, QPSPerReplica: 100}
		d := lowFor(both, 8, low, &State{}, t0, t0.Add(DownWindow+time.Second))
		if d.Target != 8 {
			t.Fatalf("QPS unknown: %+v", d)
		}
		l := low
		l.QPS, l.HaveQPS = 10, true
		if d := lowFor(both, 8, l, &State{}, t0, t0.Add(DownWindow+time.Second)); d.Target != 6 {
			t.Fatalf("all known: %+v", d)
		}
	})
	t.Run("needs a complete load for cpu", func(t *testing.T) {
		l := low
		l.Complete = false
		if d := lowFor(spec, 8, l, &State{}, t0, t0.Add(DownWindow+time.Second)); d.Target != 8 {
			t.Fatalf("incomplete: %+v", d)
		}
	})
	t.Run("qps only does not need complete", func(t *testing.T) {
		q := core.Autoscale{Min: 1, Max: 20, QPSPerReplica: 100}
		l := Load{QPS: 10, HaveQPS: true}
		if d := lowFor(q, 8, l, &State{}, t0, t0.Add(DownWindow+time.Second)); d.Target != 6 {
			t.Fatalf("got %+v", d)
		}
	})
	t.Run("down cooldown", func(t *testing.T) {
		st := &State{}
		end := t0.Add(DownWindow + time.Second)
		lowFor(spec, 8, low, st, t0, end)
		st.Scaled(end, false)
		if d := Decide(spec, 6, low, st, end.Add(30*time.Second)); d.Target != 6 {
			t.Fatalf("inside the down cooldown: %+v", d)
		}
		if d := Decide(spec, 6, low, st, end.Add(DownCooldown+time.Second)); d.Target >= 6 {
			t.Fatalf("after the down cooldown: %+v", d)
		}
	})
	t.Run("cooldown after a scale-up", func(t *testing.T) {
		st := &State{}
		end := t0.Add(DownWindow + time.Minute)
		lowFor(spec, 8, low, st, t0, end)
		st.Scaled(end, true)
		if d := Decide(spec, 8, low, st, end.Add(30*time.Second)); d.Target != 8 {
			t.Fatalf("right after a scale-up: %+v", d)
		}
		if d := Decide(spec, 8, low, st, end.Add(DownCooldown+time.Second)); d.Target >= 8 {
			t.Fatalf("a minute after a scale-up: %+v", d)
		}
	})
}
