package deploy

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// healthAgent answers RecoverContainer per instance: inspect-only checks report the outcome
// set for the instance, restarts report "started".
type healthAgent struct {
	mu        sync.Mutex
	outcome   map[string]string
	restarts  map[string]int
	threshold map[string]int32 // last inspect-only HealthyThreshold per instance
}

func (h *healthAgent) set(outcome string, ids ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		h.outcome[id] = outcome
	}
}

func (h *healthAgent) hook(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	rc := m.GetRecoverContainer()
	if rc == nil {
		return nil, nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	outcome := h.outcome[rc.InstanceId]
	if rc.InspectOnly {
		h.threshold[rc.InstanceId] = rc.GetHealth().GetHealthyThreshold()
	} else {
		h.restarts[rc.InstanceId]++
		outcome = "started"
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{
		RecoverContainer: &agentpb.RecoverContainerResult{Outcome: outcome}}}, nil, true
}

// liveTwo deploys a two-replica service (Fluxship web in the 2026-11-12 incident) and wires a
// per-instance health hook that starts out healthy.
func liveTwo(t *testing.T, e *tenv, svcID string) (*core.Deployment, []core.Instance, *healthAgent) {
	t.Helper()
	e.service(svcID, func(s *core.Service) {
		s.Replicas = 2
		s.Health.Path = "/healthz"
		s.Health.StartTimeoutSecs = 60
	})
	d := e.queue(svcID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	insts := e.instances(d.ID)
	if len(insts) != 2 {
		t.Fatalf("instances: %+v", insts)
	}
	h := &healthAgent{outcome: map[string]string{}, restarts: map[string]int{}, threshold: map[string]int32{}}
	h.set("healthy", insts[0].ID, insts[1].ID)
	e.agents.setHook(h.hook)
	return d, insts, h
}

// Incident 2026-11-12 03:50 (UTC+8): both Fluxship web replicas stalled for one probe window,
// the panel withdrew both on a single failed check each (03:50:09, 03:50:14), the domain
// rendered the not-ready page (503), and the first one came back only on a later 15 s tick.
func TestRuntimeHealthTwoReplicas(t *testing.T) {
	type step struct {
		outcome [2]string     // per replica; "" keeps the previous one
		advance time.Duration // clock moved before the check
		weights [2]int        // after the check
	}
	cases := []struct {
		name     string
		steps    []step
		restarts int
		event    string
	}{
		{
			name: "both time out once: nothing withdrawn",
			steps: []step{
				{outcome: [2]string{"unhealthy", "unhealthy"}, weights: [2]int{100, 100}},
				{outcome: [2]string{"healthy", "healthy"}, advance: 3 * time.Second, weights: [2]int{100, 100}},
			},
		},
		{
			name: "both stall for two checks: the last replica keeps traffic",
			steps: []step{
				{outcome: [2]string{"unhealthy", "unhealthy"}, weights: [2]int{100, 100}},
				{advance: 3 * time.Second, weights: [2]int{0, 100}},
				{advance: 3 * time.Second, weights: [2]int{0, 100}},
				{outcome: [2]string{"healthy", "healthy"}, advance: 3 * time.Second, weights: [2]int{100, 100}},
			},
			event: "last replica serving traffic",
		},
		{
			name: "one replica fails: withdrawn after confirmation",
			steps: []step{
				{outcome: [2]string{"unhealthy", "healthy"}, weights: [2]int{100, 100}},
				{advance: 3 * time.Second, weights: [2]int{0, 100}},
				{outcome: [2]string{"healthy", ""}, advance: 3 * time.Second, weights: [2]int{100, 100}},
			},
			event: "traffic withdrawn",
		},
		{
			name: "process gone: withdrawn at once",
			steps: []step{
				{outcome: [2]string{"exited", "healthy"}, weights: [2]int{0, 100}},
			},
			event: "failed runtime health checks (exited)",
		},
		{
			name: "sustained failure: everything withdrawn and restarted",
			steps: []step{
				{outcome: [2]string{"unhealthy", "unhealthy"}, weights: [2]int{100, 100}},
				{advance: 3 * time.Second, weights: [2]int{0, 100}},
				{advance: 61 * time.Second, weights: [2]int{0, 0}},
			},
			restarts: 2,
			event:    "Berth restarted it",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 2)
			d, insts, h := liveTwo(t, e, "svc_two")
			now := time.Now()
			e.o.cfg.Now = func() time.Time { return now }
			for n, s := range tc.steps {
				now = now.Add(s.advance)
				for k, i := range insts {
					if s.outcome[k] != "" {
						h.set(s.outcome[k], i.ID)
					}
				}
				for _, i := range insts {
					e.o.checkRuntimeHealth(context.Background(), i)
				}
				e.o.bg.Wait()
				for k, i := range e.instances(d.ID) {
					if i.Weight != s.weights[k] {
						t.Fatalf("step %d: replica %d weight %d, want %d\n%s", n, k, i.Weight, s.weights[k], e.events(d.ID))
					}
				}
			}
			if got := h.restarts[insts[0].ID] + h.restarts[insts[1].ID]; got != tc.restarts {
				t.Fatalf("restarts = %d, want %d", got, tc.restarts)
			}
			if ev := e.events(d.ID); tc.event != "" && !strings.Contains(ev, tc.event) {
				t.Fatalf("timeline lacks %q:\n%s", tc.event, ev)
			}
		})
	}
}

// A failing instance is probed at the recheck cadence, so a withdrawn replica gets its
// traffic back seconds after it answers again; healthy ones keep the normal interval.
func TestRuntimeHealthCheckDue(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop() // nothing else may touch cfg or the recovery map while this test sets them
	e.o.cfg.RuntimeHealthInterval = 15 * time.Second
	now := time.Now()
	e.o.recoverMu.Lock()
	e.o.recoveries["inst_failing"] = &recovery{unhealthySince: now.Add(-time.Second)}
	e.o.recoveries["inst_stopped"] = &recovery{unhealthySince: now.Add(-time.Second), stopped: true}
	e.o.recoveries["inst_exhausted"] = &recovery{unhealthySince: now.Add(-time.Hour), exhausted: true}
	e.o.recoveries["inst_ok"] = &recovery{}
	e.o.recoveries["withdrawn_started_again"] = &recovery{} // its start cleared the failure
	e.o.recoveries["withdrawn_stopped"] = &recovery{stopped: true}
	e.o.recoverMu.Unlock()
	cases := []struct {
		id   string
		last time.Time
		want bool
	}{
		{"withdrawn_started_again", now.Add(-3 * time.Second), true},
		{"withdrawn_stopped", now.Add(-3 * time.Second), false},
		{"inst_new", time.Time{}, true},
		{"inst_ok", now.Add(-3 * time.Second), false},
		{"inst_ok", now.Add(-15 * time.Second), true},
		{"inst_failing", now.Add(-3 * time.Second), true},
		{"inst_stopped", now.Add(-3 * time.Second), false},
		{"inst_exhausted", now.Add(-3 * time.Second), false},
		{"inst_exhausted", now.Add(-15 * time.Second), true},
	}
	for _, tc := range cases {
		i := core.Instance{ID: tc.id, State: core.InstanceHealthy, BackendAddr: "127.0.0.1:1", Weight: 100}
		if strings.HasPrefix(tc.id, "withdrawn") {
			i.Weight = 0
		}
		if got := e.o.healthCheckDue(i, tc.last, now); got != tc.want {
			t.Errorf("%s last=%s: due=%v, want %v", tc.id, now.Sub(tc.last), got, tc.want)
		}
	}
	for _, c := range []struct{ interval, recheck, want time.Duration }{
		{0, 0, 3 * time.Second},
		{2 * time.Second, 0, 2 * time.Second},
		{-1, 0, 3 * time.Second},
	} {
		cfg := Config{RuntimeHealthInterval: c.interval, RuntimeHealthRecheck: c.recheck}
		cfg.defaults()
		if cfg.RuntimeHealthRecheck != c.want {
			t.Errorf("interval %s: recheck = %s, want %s", c.interval, cfg.RuntimeHealthRecheck, c.want)
		}
	}
}

// Stopping the service while one replica is withdrawn and the other is held: the stop wins,
// and a later check neither restores traffic nor restarts anything.
func TestRuntimeHealthWithdrawnThenStopped(t *testing.T) {
	e := newTestEnv(t, 2)
	d, insts, h := liveTwo(t, e, "svc_two_stop")
	now := time.Now()
	e.o.cfg.Now = func() time.Time { return now }
	h.set("unhealthy", insts[0].ID, insts[1].ID)
	for range 2 {
		for _, i := range insts {
			e.o.checkRuntimeHealth(context.Background(), i)
		}
		now = now.Add(3 * time.Second)
	}
	e.o.bg.Wait()
	if is := e.instances(d.ID); is[0].Weight != 0 || is[1].Weight != 100 {
		t.Fatalf("before stop: %+v", is)
	}
	if err := e.o.StopService(context.Background(), e.org, "svc_two_stop"); err != nil {
		t.Fatal(err)
	}
	h.set("healthy", insts[0].ID, insts[1].ID)
	now = now.Add(2 * time.Minute)
	for _, i := range insts {
		e.o.checkRuntimeHealth(context.Background(), i)
	}
	e.o.bg.Wait()
	for _, i := range e.instances(d.ID) {
		if i.State == core.InstanceHealthy || i.Weight != 0 {
			t.Fatalf("health check revived a stopped instance: %+v", i)
		}
	}
	if h.restarts[insts[0].ID]+h.restarts[insts[1].ID] != 0 {
		t.Fatalf("stopped service restarted: %v", h.restarts)
	}
}

// A routed replica only has to answer once per probe window; a withdrawn one has to answer
// twice in a row to get its traffic back.
func TestRuntimeHealthProbeThreshold(t *testing.T) {
	e := newTestEnv(t, 2)
	_, insts, h := liveTwo(t, e, "svc_threshold")
	h.set("exited", insts[0].ID)
	for range 2 {
		e.o.checkRuntimeHealth(context.Background(), insts[0])
		e.o.checkRuntimeHealth(context.Background(), insts[1])
	}
	e.o.bg.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	if got := h.threshold[insts[0].ID]; got != 2 {
		t.Errorf("withdrawn replica threshold = %d, want 2", got)
	}
	if got := h.threshold[insts[1].ID]; got != 1 {
		t.Errorf("routed replica threshold = %d, want 1", got)
	}
}

// A sibling the router no longer serves (its node is out of service) is not a reason to
// withdraw the replica that is still answering some requests.
func TestRuntimeHealthIgnoresOfflineSibling(t *testing.T) {
	e := newTestEnv(t, 2)
	d, insts, h := liveTwo(t, e, "svc_offline_sib")
	ctx := context.Background()
	n, err := e.st.System().Node(ctx, insts[1].NodeID)
	if err != nil {
		t.Fatal(err)
	}
	n.Status = core.NodeOffline
	if err := e.st.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	h.set("unhealthy", insts[0].ID)
	for range 2 {
		e.o.checkRuntimeHealth(ctx, insts[0])
	}
	e.o.bg.Wait()
	if got := e.instances(d.ID)[0]; got.Weight != 100 {
		t.Fatalf("withdrew the only replica on a serving node: %+v\n%s", got, e.events(d.ID))
	}
	if !strings.Contains(e.events(d.ID), "last replica serving traffic") {
		t.Fatalf("missing hold event:\n%s", e.events(d.ID))
	}
}

// failingInstances is an org store whose sibling lookup fails.
type failingInstances struct{ store.OrgStore }

func (failingInstances) ServiceInstances(context.Context, string, string) ([]core.Instance, error) {
	return nil, errors.New("database is locked")
}

func TestShouldWithdraw(t *testing.T) {
	e := newTestEnv(t, 2)
	_, insts, _ := liveTwo(t, e, "svc_should")
	org := e.st.Org(e.org)
	cases := []struct {
		name           string
		os             store.OrgStore
		outcome        string
		failures       int
		due            bool
		withdraw, last bool
	}{
		{"exited", org, "exited", 1, false, true, false},
		{"restart due", org, "unhealthy", 1, true, true, false},
		{"unconfirmed", org, "unhealthy", 1, false, false, false},
		{"confirmed with a serving sibling", org, "unhealthy", 2, false, true, false},
		{"lookup failed: kept, not reported as last", failingInstances{org}, "unhealthy", 2, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, l := e.o.shouldWithdraw(context.Background(), tc.os, insts[0], tc.outcome, tc.failures, tc.due)
			if w != tc.withdraw || l != tc.last {
				t.Fatalf("withdraw=%v last=%v, want %v %v", w, l, tc.withdraw, tc.last)
			}
		})
	}
}
