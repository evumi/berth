package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/telemetry"
)

type fakeBeats map[string]*agentpb.Heartbeat

func (f fakeBeats) LastHeartbeat(id string) (*agentpb.Heartbeat, bool) { h, ok := f[id]; return h, ok }

func TestNodeDisk(t *testing.T) {
	disk := nodeDisk(fakeBeats{
		"new":  {DiskTotalMb: 1000, DiskFreeMb: 150},
		"old":  {DiskFreeMb: 150}, // an agent that does not send the size
		"full": {DiskTotalMb: 1000, DiskFreeMb: 0},
	})
	tests := []struct {
		node string
		pct  float64
		ok   bool
	}{
		{"new", 85, true},
		{"full", 100, true},
		{"old", 0, false},
		{"missing", 0, false},
	}
	for _, tc := range tests {
		pct, ok := disk(tc.node)
		if pct != tc.pct || ok != tc.ok {
			t.Errorf("%s: %v %v", tc.node, pct, ok)
		}
	}
}

// alertWorld is a panel's stores as main.go wires them: the main store for rules, incidents and
// the service graph, and the telemetry store that agentsrv writes minute metrics to.
type alertWorld struct {
	t        *testing.T
	db       *sqlite.DB
	tel      *telemetry.Store
	now      time.Time
	org      *core.Org
	service  string
	env      string
	instance string
	events   []notify.Event
	m        *alerts.Manager
}

func newAlertWorld(t *testing.T, start time.Time) *alertWorld {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	w := &alertWorld{t: t, now: start}
	db, err := sqlite.Open(freshTestDB(t, filepath.Join(dir, "berth.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tel, err := telemetry.Open(dir, telemetry.Options{Now: func() time.Time { return w.now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Close() })
	w.db, w.tel = db, tel
	w.org = &core.Org{ID: "org_evumi", Slug: "evumi", Name: "evumi"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	user := &core.User{Email: "owner@example.com"}
	must(db.System().CreateUser(ctx, user))
	must(db.System().CreateOrg(ctx, w.org, user.ID, &core.OrgKey{WrappedDEK: []byte("k"), KEKVersion: 1}))
	os := db.Org(w.org.ID)
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj_evumi", Name: "evumi", Slug: "evumi"})
	must(err)
	svc := &core.Service{ID: "svc_evumi", ProjectID: "prj_evumi", Name: "evumi", Slug: "evumi"}
	must(os.CreateService(ctx, svc))
	dep := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID}
	must(os.CreateDeployment(ctx, dep))
	inst := &core.Instance{DeploymentID: dep.ID, NodeID: "node_seoul", State: core.InstanceHealthy, Weight: 100,
		Resources: &core.Resources{CPUMilli: 1000, MemoryMB: 512}}
	must(os.CreateInstance(ctx, inst))
	must(os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "evumi.example.com"}))
	w.service, w.env, w.instance = svc.ID, env.ID, inst.ID
	w.m = alerts.New(alerts.Config{Store: db, Now: func() time.Time { return w.now }, Log: slog.New(slog.DiscardHandler),
		Notify:  func(e notify.Event) { w.events = append(w.events, e) },
		Metrics: newAlertMetrics(db, tel, func() bool { return true })})
	must(w.m.Evaluate(ctx)) // inserts the built-in rules
	return w
}

func (w *alertWorld) enable(kind string, edit func(*store.AlertRule)) {
	w.t.Helper()
	ctx := context.Background()
	os := w.db.Org(w.org.ID)
	rules, err := os.AlertRules(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	for i := range rules {
		if rules[i].Kind == kind {
			rules[i].Enabled = true
			if edit != nil {
				edit(&rules[i])
			}
			rules[i].UpdatedAt = time.Time{}
			if err := os.UpdateAlertRule(ctx, &rules[i]); err != nil {
				w.t.Fatal(err)
			}
			return
		}
	}
	w.t.Fatalf("no %s rule", kind)
}

// minute stores one minute of edge status counts the way agentsrv does (telemetry store only),
// then evaluates half a minute after the bucket closed, which is about when it lands.
func (w *alertWorld) minute(at time.Time, ok, bad503, bad504 int64) []string {
	w.t.Helper()
	ctx := context.Background()
	w.now = at.Add(90 * time.Second)
	st := map[int]int64{200: ok}
	if bad503 > 0 {
		st[503] = bad503
	}
	if bad504 > 0 {
		st[504] = bad504
	}
	if err := w.tel.PutHTTPMetrics(ctx, w.org.ID, w.org.Slug, []store.HTTPMetric{{ServiceID: w.service, EnvironmentID: w.env,
		NodeID: "node_uswest", Router: "r", At: at, LastSample: at.Add(time.Minute), Seconds: 60, Statuses: st}}); err != nil {
		w.t.Fatal(err)
	}
	return w.eval()
}

func (w *alertWorld) eval() []string {
	w.t.Helper()
	w.events = nil
	if err := w.m.Evaluate(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, e := range w.events {
		out = append(out, e.Kind+"/"+e.State)
	}
	return out
}

// The two production bursts that raised no incident (2026-12-17 and 2026-12-20), replayed with
// the minute counts from the org's hot.db. Before the fix the evaluator read berth.db's
// http_metrics, which agentsrv stops writing once a telemetry store is set.
func TestHTTP5xxAlertReadsTelemetryStore(t *testing.T) {
	type min struct{ ok, e503, e504 int64 }
	tests := []struct {
		name   string
		start  time.Time
		quiet  []min // minutes before the burst
		burst  []min
		fireAt int // index into burst after which the incident must be open
	}{
		// 14:33 35/45 and 14:34 70/91; the five-minute total is 105/172.
		{"dec 17, two minutes at 77%", time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC),
			[]min{{12, 0, 0}, {12, 0, 0}, {12, 0, 0}}, []min{{10, 25, 10}, {21, 50, 20}}, 1},
		// 03:25 24/53 (17x503, 7x504) in a window of about 113 requests: it reaches the
		// 100-request minimum only when the window counts five whole minutes.
		{"dec 20, one minute at 45%", time.Date(2026, 12, 20, 3, 21, 0, 0, time.UTC),
			[]min{{15, 0, 0}, {15, 0, 0}, {15, 0, 0}, {15, 0, 0}}, []min{{29, 17, 7}}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newAlertWorld(t, tc.start)
			w.enable(alerts.KindHTTP5xx, func(r *store.AlertRule) { r.Threshold, r.WindowSeconds, r.MinRequests = 5, 300, 100 })
			at := tc.start
			for _, q := range tc.quiet {
				if got := w.minute(at, q.ok, 0, 0); len(got) != 0 {
					t.Fatalf("quiet minute %s: %v", at.Format("15:04"), got)
				}
				at = at.Add(time.Minute)
			}
			var fired bool
			for i, b := range tc.burst {
				got := w.minute(at, b.ok, b.e503, b.e504)
				if slices.Contains(got, "service.http_errors/firing") {
					fired = true
				}
				if i == tc.fireAt && !fired {
					t.Fatalf("no incident by %s: %v", at.Format("15:04"), got)
				}
				at = at.Add(time.Minute)
			}
			open, err := w.db.Org(w.org.ID).OpenAlertIncidents(context.Background())
			if err != nil || len(open) != 1 || open[0].Kind != alerts.KindHTTP5xx || open[0].Value < 15 {
				t.Fatalf("open incidents %+v %v", open, err)
			}
			// The legacy table is empty, as in production: it is not what fired.
			legacy, err := w.db.Org(w.org.ID).HTTPMetrics(context.Background(), w.service, w.env, tc.start.Add(-time.Hour), time.Minute)
			if err != nil || len(legacy) != 0 {
				t.Fatalf("legacy http_metrics %v %v", legacy, err)
			}
			// The burst leaves the window: the incident resolves.
			for range 6 {
				w.minute(at, 15, 0, 0)
				at = at.Add(time.Minute)
			}
			if open, _ := w.db.Org(w.org.ID).OpenAlertIncidents(context.Background()); len(open) != 0 {
				t.Fatalf("still open: %+v", open)
			}
		})
	}
}

// The evaluator without the telemetry reader is what production ran: the same burst, no incident.
func TestHTTP5xxAlertWithoutTelemetryReaderIsBlind(t *testing.T) {
	start := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	w := newAlertWorld(t, start)
	w.m = alerts.New(alerts.Config{Store: w.db, Now: func() time.Time { return w.now }, Log: slog.New(slog.DiscardHandler),
		Notify: func(e notify.Event) { w.events = append(w.events, e) }})
	w.enable(alerts.KindHTTP5xx, nil)
	for i := range 5 {
		if got := w.minute(start.Add(time.Duration(i)*time.Minute), 20, 60, 20); len(got) != 0 {
			t.Fatalf("minute %d: %v", i, got)
		}
	}
}

func TestResourceAlertReadsTelemetryStore(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	w := newAlertWorld(t, start)
	w.enable(alerts.KindMemory, func(r *store.AlertRule) { r.Threshold, r.WindowSeconds = 80, 300 })
	var got []string
	for i := range 6 {
		at := start.Add(time.Duration(i) * time.Minute)
		w.now = at.Add(90 * time.Second)
		if err := w.tel.PutServiceMetrics(ctx, w.org.ID, w.org.Slug, []telemetry.ServiceMetricSample{{InstanceID: w.instance,
			ServiceID: w.service, EnvironmentID: w.env, NodeID: "node_seoul", At: at, CPUMilli: 10, MemoryMB: 500}}); err != nil {
			t.Fatal(err)
		}
		got = append(got, w.eval()...)
	}
	if !slices.Contains(got, "service.memory_high/firing") {
		t.Fatalf("events %v", got)
	}
}

// The incident behind the acknowledge button, on the real store: a node was moved and has been
// steady since, but 14 old drops keep node_flapping (threshold 3 in 24 h) open. Acknowledged,
// it stays quiet through later rounds and a restart of the panel (the database is reopened); a
// new drop brings it back, orderly closes do not.
func TestAcknowledgedFlappingSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := freshTestDB(t, filepath.Join(t.TempDir(), "berth.db"))
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var events []string
	var db *sqlite.DB
	var m *alerts.Manager
	open := func() {
		var err error
		db, err = sqlite.Open(path)
		must(err)
		m = alerts.New(alerts.Config{Store: db, Now: func() time.Time { return now }, Log: slog.New(slog.DiscardHandler),
			Notify: func(e notify.Event) { events = append(events, e.Kind+"/"+e.State) }})
	}
	open()
	t.Cleanup(func() { _ = db.Close() })
	user := &core.User{Email: "owner@example.com", Name: "Owner"}
	must(db.System().CreateUser(ctx, user))
	must(db.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "a", Name: "A"}, user.ID, &core.OrgKey{WrappedDEK: []byte("k"), KEKVersion: 1}))
	must(db.System().UpsertNode(ctx, &core.Node{ID: "node_a", Name: "edge-a", Status: core.NodeOnline, LastSeen: now}))
	drop := func(at time.Time, clean bool) {
		must(db.System().AddNodeDisconnect(ctx, store.NodeDisconnect{NodeID: "node_a", LeftAt: at, BackAt: at.Add(5 * time.Second), Clean: clean}))
	}
	for i := range 14 {
		drop(now.Add(-time.Duration(i+5)*time.Hour), false)
	}
	round := func(want ...string) {
		t.Helper()
		events = nil
		must(m.Evaluate(ctx))
		if !slices.Equal(events, want) {
			t.Fatalf("notices %v, want %v", events, want)
		}
		now = now.Add(30 * time.Second)
	}
	firing := func() []alerts.Incident {
		t.Helper()
		l, err := m.Incidents(ctx, "org_a", store.IncidentFiring, 50, time.Time{}, "")
		must(err)
		return l
	}
	round("node.flapping/firing")
	l := firing()
	if len(l) != 1 || l[0].Value != 14 || l[0].Threshold != 3 {
		t.Fatalf("firing %+v", l)
	}
	_, changed, err := m.AcknowledgeIncident(ctx, "org_a", l[0].ID, user, *l[0].EvidenceAt)
	must(err)
	round()
	if !changed || len(firing()) != 0 {
		t.Fatalf("still firing after the acknowledgement: %+v", firing())
	}
	must(db.Close())
	open()
	drop(now.Add(-time.Second), true)
	round()
	round()
	if len(firing()) != 0 {
		t.Fatalf("the same drops came back after a restart: %+v", firing())
	}
	drop(now.Add(-time.Second), false)
	round("node.flapping/firing")
	round()
	if l = firing(); len(l) != 1 || l[0].Value != 15 || l[0].Acknowledgement == nil || l[0].Acknowledgement.UserName != "Owner" || l[0].Acknowledgement.ReopenedAt == nil {
		t.Fatalf("after a new drop %+v", l)
	}
}
