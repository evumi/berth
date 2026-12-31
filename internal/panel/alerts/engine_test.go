package alerts

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

// clock is a fake clock tests move by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time                  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration)             { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }
func newClock() *clock                           { return &clock{t: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)} }
func (c *clock) since(d time.Duration) time.Time { return c.Now().Add(-d) }

// sink records notifications.
type sink struct {
	mu     sync.Mutex
	events []notify.Event
}

func (s *sink) Notify(e notify.Event) { s.mu.Lock(); s.events = append(s.events, e); s.mu.Unlock() }
func (s *sink) take() []notify.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.events
	s.events = nil
	return out
}

type world struct {
	t                *testing.T
	ms               *memstore.Store
	clk              *clock
	sink             *sink
	org, other       string
	project, service string
	prod, preview    string
	inst             *core.Instance
	unhealthy        map[string]time.Time
	disk             map[string]float64
	clusters         map[string][]StorageHealth // by org
	storageReady     bool
	edge             []EdgeOutage
	reporting        map[string]bool // nil: every ingress node reports
	mesh             []MeshCondition
	m                *Manager
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	w := &world{t: t, ms: memstore.New(), clk: newClock(), sink: &sink{}, unhealthy: map[string]time.Time{}, disk: map[string]float64{}, clusters: map[string][]StorageHealth{}, storageReady: true}
	mkOrg := func(id string, created time.Time) {
		must(t, w.ms.System().CreateOrg(ctx, &core.Org{ID: id, Slug: id, Name: id, CreatedAt: created}, "usr_x", &core.OrgKey{}))
	}
	w.org, w.other = "org_platform", "org_tenant"
	mkOrg(w.org, w.clk.Now().Add(-time.Hour))
	mkOrg(w.other, w.clk.Now())
	os := w.ms.Org(w.org)
	p := &core.Project{ID: "prj_shop", Name: "shop", Slug: "shop"}
	env, err := os.CreateProject(ctx, p)
	must(t, err)
	w.project, w.prod = p.ID, env.ID
	prev := &core.Environment{ID: "env_pr7", ProjectID: p.ID, Kind: core.EnvPreview, Name: "pr-7"}
	must(t, os.CreateEnvironment(ctx, prev))
	w.preview = prev.ID
	svc := &core.Service{ID: "svc_web", ProjectID: p.ID, Name: "web", Slug: "web"}
	must(t, os.CreateService(ctx, svc))
	w.service = svc.ID
	w.inst = w.addInstance("ins_1", w.prod)
	w.m = w.manager()
	must(t, w.m.ensure(ctx, w.org))
	return w
}

func (w *world) manager() *Manager {
	return New(Config{Store: w.ms, Notify: w.sink.Notify, Now: w.clk.Now, Log: slog.New(slog.DiscardHandler),
		Health: func() map[string]time.Time { return w.unhealthy },
		NodeDisk: func(id string) (float64, bool) {
			v, ok := w.disk[id]
			return v, ok
		},
		Storage:       func(_ context.Context, org string) ([]StorageHealth, bool) { return w.clusters[org], w.storageReady },
		EdgeOutages:   func() []EdgeOutage { return w.edge },
		EdgeReporting: func() map[string]bool { return w.reporting },
		Mesh:          func() []MeshCondition { return w.mesh }})
}

func (w *world) addInstance(id, env string) *core.Instance {
	i := &core.Instance{ID: id, DeploymentID: "dep_1", ServiceID: w.service, EnvironmentID: env, NodeID: "nod_1",
		State: core.InstanceHealthy, Weight: 100, Resources: &core.Resources{CPUMilli: 1000, MemoryMB: 512}}
	must(w.t, w.ms.Org(w.org).CreateInstance(context.Background(), i))
	return i
}

func (w *world) eval() []notify.Event {
	w.t.Helper()
	must(w.t, w.m.Evaluate(context.Background()))
	return w.sink.take()
}

func (w *world) rule(kind string) *store.AlertRule {
	w.t.Helper()
	rules, err := w.ms.Org(w.org).AlertRules(context.Background())
	must(w.t, err)
	for _, r := range rules {
		if r.Kind == kind && r.Builtin {
			return &r
		}
	}
	w.t.Fatalf("no %s rule", kind)
	return nil
}

func (w *world) setRule(kind string, f func(*store.AlertRule)) {
	w.t.Helper()
	r := w.rule(kind)
	f(r)
	must(w.t, w.ms.Org(w.org).UpdateAlertRule(context.Background(), r))
}

func (w *world) die(n int, inst string) {
	for range n {
		w.m.ContainerEvent("nod_1", &agentpb.ContainerEvent{InstanceId: inst, ContainerId: "c1", Action: "die", ExitCode: 1})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func expect(t *testing.T, got []notify.Event, want ...string) {
	t.Helper()
	var g []string
	for _, e := range got {
		g = append(g, e.Kind+"/"+e.State)
	}
	if strings.Join(g, ",") != strings.Join(want, ",") {
		t.Fatalf("notifications %v, want %v", g, want)
	}
}

func TestCrashLoopFiresOnceAndResolves(t *testing.T) {
	w := newWorld(t)
	expect(t, w.eval()) // defaults inserted, nothing to say
	w.die(2, w.inst.ID)
	expect(t, w.eval())
	w.die(1, w.inst.ID)
	got := w.eval()
	expect(t, got, "container.crash_loop/firing")
	if got[0].Service != "web" || got[0].Project != "shop" || got[0].Count != 3 || got[0].IncidentID == "" {
		t.Fatalf("event %+v", got[0])
	}
	w.die(5, w.inst.ID)
	expect(t, w.eval()) // still firing: no repeat by default
	w.clk.Add(6 * time.Minute)
	expect(t, w.eval(), "container.crash_loop/resolved")
	expect(t, w.eval())

	hist, err := w.ms.Org(w.org).AlertIncidents(context.Background(), store.AlertIncidentFilter{})
	must(t, err)
	if len(hist) != 1 || hist[0].State != store.IncidentResolved || hist[0].ResolvedAt.IsZero() || hist[0].TargetName != "shop / web (production)" {
		t.Fatalf("history %+v", hist)
	}
}

func TestStopAfterExitIsNotACrash(t *testing.T) {
	w := newWorld(t)
	for range 4 {
		w.die(1, w.inst.ID)
		w.m.ContainerEvent("nod_1", &agentpb.ContainerEvent{InstanceId: w.inst.ID, ContainerId: "c1", Action: "stop"})
	}
	expect(t, w.eval())
}

// Restarts of the container engine take every container down; none of them crashed.
func TestEngineRestartsAreNoCrashLoop(t *testing.T) {
	w := newWorld(t)
	for range 5 {
		w.m.ContainerEvent("nod_1", &agentpb.ContainerEvent{InstanceId: w.inst.ID, ContainerId: "c1", Action: "die", ExitCode: 137, Missed: true})
	}
	expect(t, w.eval())
}

func TestRestartDoesNotRepeatOrFalselyResolve(t *testing.T) {
	w := newWorld(t)
	w.die(3, w.inst.ID)
	expect(t, w.eval(), "container.crash_loop/firing")
	// A new process: its event memory is empty, the incident is in the store.
	w.m = w.manager()
	w.clk.Add(time.Minute)
	expect(t, w.eval()) // neither a second firing notice nor a resolution without history
	w.die(3, w.inst.ID)
	expect(t, w.eval()) // still the same incident
	w.clk.Add(6 * time.Minute)
	expect(t, w.eval(), "container.crash_loop/resolved")
}

func TestReminder(t *testing.T) {
	w := newWorld(t)
	w.setRule(KindHealthCheck, func(r *store.AlertRule) { r.RepeatSeconds = 3600 })
	w.unhealthy[w.inst.ID] = w.clk.since(time.Minute)
	expect(t, w.eval())
	w.clk.Add(2 * time.Minute)
	expect(t, w.eval(), "service.health_failing/firing")
	w.clk.Add(30 * time.Minute)
	expect(t, w.eval())
	w.clk.Add(31 * time.Minute)
	expect(t, w.eval(), "service.health_failing/reminder")
	w.clk.Add(time.Minute)
	expect(t, w.eval())
	delete(w.unhealthy, w.inst.ID)
	expect(t, w.eval(), "service.health_failing/resolved")
}

// A disabled rule closes its incident with a card-only "closed" notice (it settles Telegram
// widget cards; text channels never see it).
func TestDisabledRuleClosesQuietly(t *testing.T) {
	w := newWorld(t)
	w.m.ContainerEvent("nod_1", &agentpb.ContainerEvent{InstanceId: w.inst.ID, ContainerId: "c1", Action: "oom"})
	fired := w.eval()
	expect(t, fired, "container.oom/firing")
	w.setRule(KindOOM, func(r *store.AlertRule) { r.Enabled = false })
	got := w.eval()
	expect(t, got, "container.oom/closed")
	if got[0].IncidentID != fired[0].IncidentID || got[0].Service != "web" || got[0].Project != "shop" {
		t.Fatalf("closed notice %+v", got[0])
	}
	expect(t, w.eval())
	open, err := w.ms.Org(w.org).OpenAlertIncidents(context.Background())
	must(t, err)
	if len(open) != 0 {
		t.Fatalf("open %+v", open)
	}
}

func TestTargetGoneClosesQuietly(t *testing.T) {
	w := newWorld(t)
	w.die(3, w.inst.ID)
	fired := w.eval()
	expect(t, fired, "container.crash_loop/firing")
	w.inst.State = core.InstanceStopped
	must(t, w.ms.Org(w.org).UpdateInstance(context.Background(), w.inst))
	got := w.eval()
	expect(t, got, "container.crash_loop/closed")
	if got[0].IncidentID != fired[0].IncidentID || !strings.Contains(got[0].Service, "web") {
		t.Fatalf("closed notice %+v", got[0])
	}
	expect(t, w.eval())
	open, _ := w.ms.Org(w.org).OpenAlertIncidents(context.Background())
	if len(open) != 0 {
		t.Fatalf("open %+v", open)
	}
}

func TestScopedOverrides(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		rules func(w *world) []RuleInput
		fires bool
	}{
		{"defaults", func(*world) []RuleInput { return nil }, true},
		{"service off", func(w *world) []RuleInput {
			return []RuleInput{{Kind: KindCrashLoop, ServiceID: w.service, Enabled: new(false)}}
		}, false},
		{"project off", func(w *world) []RuleInput {
			return []RuleInput{{Kind: KindCrashLoop, ProjectID: w.project, Enabled: new(false)}}
		}, false},
		{"higher threshold for the environment", func(w *world) []RuleInput {
			return []RuleInput{{Kind: KindCrashLoop, ServiceID: w.service, EnvironmentID: w.prod, Threshold: new(10.0)}}
		}, false},
		{"service on beats project off", func(w *world) []RuleInput {
			return []RuleInput{{Kind: KindCrashLoop, ProjectID: w.project, Enabled: new(false)}, {Kind: KindCrashLoop, ServiceID: w.service}}
		}, true},
		{"environment off beats service on", func(w *world) []RuleInput {
			return []RuleInput{{Kind: KindCrashLoop, ServiceID: w.service}, {Kind: KindCrashLoop, ServiceID: w.service, EnvironmentID: w.prod, Enabled: new(false)}}
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			for _, in := range tc.rules(w) {
				_, err := w.m.CreateRule(ctx, w.org, in)
				must(t, err)
			}
			w.die(3, w.inst.ID)
			if tc.fires {
				expect(t, w.eval(), "container.crash_loop/firing")
			} else {
				expect(t, w.eval())
			}
		})
	}
}

func TestPreviewOnlyWithEnvironmentRule(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	pi := w.addInstance("ins_prev", w.preview)
	w.die(3, pi.ID)
	expect(t, w.eval())
	_, err := w.m.CreateRule(ctx, w.org, RuleInput{Kind: KindCrashLoop, ServiceID: w.service, EnvironmentID: w.preview})
	must(t, err)
	got := w.eval()
	expect(t, got, "container.crash_loop/firing")
	if got[0].Environment != "pr-7" {
		t.Fatalf("event %+v", got[0])
	}
}

func TestHTTP5xxNeedsMinimumRequests(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	os := w.ms.Org(w.org)
	must(t, os.CreateDomain(ctx, &core.Domain{ID: "dom_1", ServiceID: w.service, EnvironmentID: w.prod, Hostname: "shop.example.com"}))
	w.setRule(KindHTTP5xx, func(r *store.AlertRule) { r.Enabled = true })
	put := func(ok, bad int64) {
		w.clk.Add(time.Minute)
		must(t, os.PutHTTPMetrics(ctx, []store.HTTPMetric{{ServiceID: w.service, EnvironmentID: w.prod, NodeID: "nod_1", Router: "r",
			At: w.clk.Now().Truncate(time.Minute), LastSample: w.clk.Now(), Seconds: 60, Statuses: map[int]int64{200: ok, 503: bad}}}))
	}
	put(5, 5) // 50% of 10 requests: below the 100-request minimum
	expect(t, w.eval())
	put(150, 50)
	got := w.eval()
	expect(t, got, "service.http_errors/firing")
	if got[0].Value < 20 || got[0].Threshold != 5 {
		t.Fatalf("event %+v", got[0])
	}
	w.clk.Add(10 * time.Minute) // the window slides past the errors: idle resolves
	expect(t, w.eval(), "service.http_errors/resolved")
}

func TestResourceSustainedOverWindow(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.setRule(KindMemory, func(r *store.AlertRule) { r.Enabled, r.WindowSeconds, r.Threshold = true, 300, 80 })
	point := func(mb int) {
		w.clk.Add(time.Minute)
		must(t, w.ms.System().PutMetrics(ctx, []store.MetricPoint{{OrgID: w.org, InstanceID: w.inst.ID, At: w.clk.Now(), MemoryMB: mb, CPUMilli: 10}}))
	}
	for _, mb := range []int{480, 490, 200, 495, 500} { // one dip below 80% inside the window
		point(mb)
	}
	expect(t, w.eval())
	for _, mb := range []int{480, 490, 470} {
		point(mb)
	}
	got := w.eval()
	expect(t, got, "service.memory_high/firing")
	if got[0].Value < 91 || got[0].Value > 92 { // the lowest point: 470 of 512 MB
		t.Fatalf("value %v", got[0].Value)
	}
	point(100)
	expect(t, w.eval(), "service.memory_high/resolved")
}

func TestResourceGapDoesNotResolve(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.setRule(KindMemory, func(r *store.AlertRule) { r.Enabled, r.WindowSeconds, r.Threshold = true, 300, 80 })
	for range 5 {
		w.clk.Add(time.Minute)
		must(t, w.ms.System().PutMetrics(ctx, []store.MetricPoint{{OrgID: w.org, InstanceID: w.inst.ID, At: w.clk.Now(), MemoryMB: 500, CPUMilli: 10}}))
	}
	expect(t, w.eval(), "service.memory_high/firing")
	// The agent stops sending metrics: no data is not a recovery.
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
}

func TestHealthRestartDoesNotResolve(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute) // past the post-start window
	w.unhealthy[w.inst.ID] = w.clk.since(4 * time.Minute)
	expect(t, w.eval(), "service.health_failing/firing")
	// Berth's recovery restarts the container: the failing clock starts over, the failure does not.
	w.unhealthy[w.inst.ID] = w.clk.Now()
	expect(t, w.eval())
	w.clk.Add(time.Minute)
	expect(t, w.eval())
	// A panel restart forgets the clock as well.
	w.m = w.manager()
	w.clk.Add(4 * time.Minute)
	w.unhealthy[w.inst.ID] = w.clk.since(time.Minute)
	expect(t, w.eval())
	delete(w.unhealthy, w.inst.ID)
	expect(t, w.eval(), "service.health_failing/resolved")
}

func TestNodeDiskOnlyForPlatformOrg(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	must(t, w.ms.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Name: "edge-1", Status: core.NodeOnline}))
	w.eval()
	w.setRule(KindNodeDisk, func(r *store.AlertRule) { r.Enabled = true })
	if rules, _ := w.m.Rules(ctx, w.other); len(rules) == 0 {
		t.Fatal("tenant has no rules")
	} else {
		for _, r := range rules {
			if r.Kind == KindNodeDisk {
				t.Fatal("tenant org has a node disk rule")
			}
		}
	}
	w.disk["nod_1"] = 95
	got := w.eval()
	expect(t, got, "node.disk_high/firing")
	if got[0].OrgID != w.org || got[0].Node != "edge-1" {
		t.Fatalf("event %+v", got[0])
	}
	delete(w.disk, "nod_1") // unknown (agent gone): keep the incident
	expect(t, w.eval())
	w.disk["nod_1"] = 40
	expect(t, w.eval(), "node.disk_high/resolved")
}

func TestUptimeFailuresBeforeAlert(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	os := w.ms.Org(w.org)
	mon := &store.UptimeMonitor{Name: "Shop", URL: "https://shop.example.com/health?token=secret", Method: "GET", IntervalSeconds: 60,
		TimeoutSeconds: 10, StatusMin: 200, StatusMax: 399, FailuresBeforeAlert: 3, Enabled: true}
	must(t, os.CreateUptimeMonitor(ctx, mon))
	check := func(ok bool) {
		w.clk.Add(time.Minute)
		c := store.UptimeCheck{At: w.clk.Now(), OK: ok}
		if !ok {
			c.ErrorClass = "timeout"
		}
		must(t, os.RecordUptimeCheck(ctx, mon.ID, c))
	}
	expect(t, w.eval()) // never checked
	check(false)
	check(false)
	expect(t, w.eval())
	check(false)
	got := w.eval()
	expect(t, got, "uptime.down/firing")
	if got[0].Monitor != "Shop" || got[0].Hostname != "shop.example.com" {
		t.Fatalf("event %+v", got[0])
	}
	title, text := notify.Render("en", got[0])
	if strings.Contains(title+text, "secret") {
		t.Fatalf("message leaks the URL query: %s %s", title, text)
	}
	check(false)
	expect(t, w.eval())
	check(true)
	expect(t, w.eval(), "uptime.down/resolved")
}

func TestCreateRuleValidation(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	tests := []struct {
		name  string
		in    RuleInput
		field string
	}{
		{"unknown kind", RuleInput{Kind: "nope", ServiceID: "svc_web"}, "kind"},
		{"org-wide override", RuleInput{Kind: KindCPU}, "service_id"},
		{"environment alone", RuleInput{Kind: KindCPU, ProjectID: "prj_shop", EnvironmentID: "env_pr7"}, "environment_id"},
		{"node disk scoped", RuleInput{Kind: KindNodeDisk, ServiceID: "svc_web"}, "kind"},
		{"threshold range", RuleInput{Kind: KindCPU, ServiceID: "svc_web", Threshold: new(150.0)}, "threshold"},
		{"fractional count", RuleInput{Kind: KindCrashLoop, ServiceID: "svc_web", Threshold: new(2.5)}, "threshold"},
		{"window minutes", RuleInput{Kind: KindCPU, ServiceID: "svc_web", WindowSeconds: new(130)}, "window_seconds"},
		{"oom threshold", RuleInput{Kind: KindOOM, ServiceID: "svc_web", Threshold: new(1.0)}, "threshold"},
		{"min requests", RuleInput{Kind: KindHTTP5xx, ServiceID: "svc_web", MinRequests: new(0)}, "min_requests"},
		{"repeat", RuleInput{Kind: KindCPU, ServiceID: "svc_web", RepeatSeconds: new(60)}, "repeat_seconds"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := w.m.CreateRule(ctx, w.org, tc.in)
			var ie *InputError
			if !errors.As(err, &ie) || ie.Field != tc.field {
				t.Fatalf("want field %s, got %v", tc.field, err)
			}
		})
	}
	// Another org's service is not found, never forbidden.
	if _, err := w.m.CreateRule(ctx, w.other, RuleInput{Kind: KindCPU, ServiceID: w.service}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org scope: %v", err)
	}
	r, err := w.m.CreateRule(ctx, w.org, RuleInput{Kind: KindCPU, ServiceID: w.service, Threshold: new(75.0)})
	must(t, err)
	if r.WindowSeconds != 600 || !r.Enabled || r.Builtin {
		t.Fatalf("override %+v", r)
	}
	if _, err := w.m.CreateRule(ctx, w.org, RuleInput{Kind: KindCPU, ServiceID: w.service}); err == nil {
		t.Fatal("duplicate scope accepted")
	}
	def := w.rule(KindCPU)
	if _, err := w.m.DeleteRule(ctx, w.org, def.ID); !errors.Is(err, ErrBuiltin) {
		t.Fatalf("delete default: %v", err)
	}
	if _, err := w.m.UpdateRule(ctx, w.org, def.ID, RuleInput{Kind: KindMemory}); err == nil {
		t.Fatal("kind change accepted")
	}
	if _, err := w.m.UpdateRule(ctx, w.other, def.ID, RuleInput{Enabled: new(true)}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org update: %v", err)
	}
}

//go:fix inline
func ptr[T any](v T) *T { return new(v) }
