package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// alertCrossTenant covers the alert and uptime methods of OrgStore for TestCrossTenant: org B
// never reads, changes or links org A's rules, incidents, monitors or checks.
func alertCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	rule := &store.AlertRule{Kind: "cpu", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Enabled: true, Threshold: 90, WindowSeconds: 600}
	must(t, sa.CreateAlertRule(ctx, rule))
	inc := &store.AlertIncident{RuleID: rule.ID, Kind: "cpu", TargetKey: "svc:x", TargetName: "web", State: store.IncidentFiring, StartedAt: time.Now()}
	must(t, sa.PutAlertIncident(ctx, inc))
	mon := &store.UptimeMonitor{Name: "a", URL: "https://a.example.com/", Method: "GET", IntervalSeconds: 60, TimeoutSeconds: 10,
		StatusMin: 200, StatusMax: 399, FailuresBeforeAlert: 3, Enabled: true, ServiceID: a.service.ID, EnvironmentID: a.prod.ID}
	must(t, sa.CreateUptimeMonitor(ctx, mon))
	must(t, sa.RecordUptimeCheck(ctx, mon.ID, store.UptimeCheck{At: time.Now(), OK: true, StatusCode: 200, LatencyMS: 40}))

	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	ruleIntact := func(t *testing.T) {
		t.Helper()
		r, err := sa.AlertRule(ctx, rule.ID)
		must(t, err)
		if !r.Enabled || r.Threshold != 90 {
			t.Fatalf("A's rule changed: %+v", r)
		}
	}
	monitorIntact := func(t *testing.T) {
		t.Helper()
		m, err := sa.UptimeMonitor(ctx, mon.ID)
		must(t, err)
		if m.URL != "https://a.example.com/" || !m.Enabled || m.ConsecutiveFailures != 0 {
			t.Fatalf("A's monitor changed: %+v", m)
		}
	}
	return map[string]func(*testing.T){
		"AlertRules": func(t *testing.T) {
			l, err := sb.AlertRules(ctx)
			must(t, err)
			for _, r := range l {
				if r.ID == rule.ID || r.OrgID == a.org.ID {
					t.Fatalf("B lists A's rule: %+v", r)
				}
			}
		},
		"AlertRule": func(t *testing.T) { _, err := sb.AlertRule(ctx, rule.ID); notFound(t, err) },
		"CreateAlertRule": func(t *testing.T) {
			for _, r := range []store.AlertRule{
				{Kind: "cpu", ProjectID: a.project.ID},
				{Kind: "cpu", ServiceID: a.service.ID},
				{Kind: "cpu", ServiceID: b.service.ID, EnvironmentID: a.prod.ID},
				{Kind: "cpu", ProjectID: b.project.ID, EnvironmentID: a.prod.ID},
			} {
				notFound(t, sb.CreateAlertRule(ctx, &r))
			}
		},
		"UpdateAlertRule": func(t *testing.T) {
			notFound(t, sb.UpdateAlertRule(ctx, &store.AlertRule{ID: rule.ID, Threshold: 1}))
			ruleIntact(t)
		},
		"DeleteAlertRule": func(t *testing.T) { notFound(t, sb.DeleteAlertRule(ctx, rule.ID)); ruleIntact(t) },
		"EnsureAlertRules": func(t *testing.T) {
			notFound(t, sb.EnsureAlertRules(ctx, []store.AlertRule{{Kind: "oom", ServiceID: a.service.ID}}))
			must(t, sb.EnsureAlertRules(ctx, []store.AlertRule{{Kind: "cpu", ServiceID: b.service.ID, EnvironmentID: b.prod.ID}}))
			ruleIntact(t)
		},
		"OpenAlertIncidents": func(t *testing.T) {
			l, err := sb.OpenAlertIncidents(ctx)
			must(t, err)
			for _, i := range l {
				if i.ID == inc.ID || i.OrgID == a.org.ID {
					t.Fatalf("B lists A's incident: %+v", i)
				}
			}
		},
		"AlertIncidents": func(t *testing.T) {
			l, err := sb.AlertIncidents(ctx, store.AlertIncidentFilter{})
			must(t, err)
			for _, i := range l {
				if i.ID == inc.ID || i.OrgID == a.org.ID {
					t.Fatalf("B lists A's incident: %+v", i)
				}
			}
		},
		"PutAlertIncident": func(t *testing.T) {
			hijack := *inc
			hijack.State = store.IncidentResolved
			notFound(t, sb.PutAlertIncident(ctx, &hijack))
			// The same (kind, target) firing in B is B's own incident, not a conflict with A's.
			own := store.AlertIncident{Kind: inc.Kind, TargetKey: inc.TargetKey, State: store.IncidentFiring, StartedAt: time.Now()}
			must(t, sb.PutAlertIncident(ctx, &own))
			open, err := sa.OpenAlertIncidents(ctx)
			must(t, err)
			if len(open) != 1 || open[0].ID != inc.ID {
				t.Fatalf("A's incidents changed: %+v", open)
			}
		},
		"UptimeMonitors": func(t *testing.T) {
			l, err := sb.UptimeMonitors(ctx)
			must(t, err)
			for _, m := range l {
				if m.ID == mon.ID || m.OrgID == a.org.ID {
					t.Fatalf("B lists A's monitor: %+v", m)
				}
			}
		},
		"UptimeMonitor": func(t *testing.T) { _, err := sb.UptimeMonitor(ctx, mon.ID); notFound(t, err) },
		"CreateUptimeMonitor": func(t *testing.T) {
			m := *mon
			m.ID = ""
			notFound(t, sb.CreateUptimeMonitor(ctx, &m)) // linked to A's service
			m.ServiceID, m.EnvironmentID = b.service.ID, a.prod.ID
			notFound(t, sb.CreateUptimeMonitor(ctx, &m))
			// The same URL in another org is that org's own monitor.
			m.ID, m.ServiceID, m.EnvironmentID = "", "", ""
			must(t, sb.CreateUptimeMonitor(ctx, &m))
		},
		"UpdateUptimeMonitor": func(t *testing.T) {
			m := *mon
			m.URL, m.ServiceID, m.EnvironmentID = "https://evil.example.com/", "", ""
			notFound(t, sb.UpdateUptimeMonitor(ctx, &m))
			monitorIntact(t)
		},
		"DeleteUptimeMonitor": func(t *testing.T) { notFound(t, sb.DeleteUptimeMonitor(ctx, mon.ID)); monitorIntact(t) },
		"RecordUptimeCheck": func(t *testing.T) {
			notFound(t, sb.RecordUptimeCheck(ctx, mon.ID, store.UptimeCheck{At: time.Now().Add(time.Second), ErrorClass: "timeout"}))
			monitorIntact(t)
		},
		"UptimeBuckets": func(t *testing.T) {
			_, err := sb.UptimeBuckets(ctx, mon.ID, time.Time{}, time.Hour)
			notFound(t, err)
		},
		"UptimeChecks": func(t *testing.T) { _, err := sb.UptimeChecks(ctx, mon.ID, 10); notFound(t, err) },
	}
}

func TestAlertRulesCRUD(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	defaults := []store.AlertRule{
		{Kind: "crash_loop", Enabled: true, Builtin: true, Threshold: 3, WindowSeconds: 300},
		{Kind: "cpu", Enabled: false, Builtin: true, Threshold: 90, WindowSeconds: 600},
	}
	must(t, os.EnsureAlertRules(ctx, defaults))
	l, err := os.AlertRules(ctx)
	must(t, err)
	if len(l) != 2 {
		t.Fatalf("rules %+v", l)
	}
	// An edit survives the next EnsureAlertRules.
	r := l[0]
	r.Threshold, r.Enabled = 5, false
	must(t, os.UpdateAlertRule(ctx, &r))
	must(t, os.EnsureAlertRules(ctx, defaults))
	got, err := os.AlertRule(ctx, r.ID)
	must(t, err)
	if got.Threshold != 5 || got.Enabled || !got.Builtin {
		t.Fatalf("edit lost: %+v", got)
	}
	if l, _ = os.AlertRules(ctx); len(l) != 2 {
		t.Fatalf("ensure duplicated rules: %d", len(l))
	}

	tests := []struct {
		name string
		rule store.AlertRule
		want error
	}{
		{"project scope", store.AlertRule{Kind: "cpu", ProjectID: g.project.ID}, nil},
		{"service scope", store.AlertRule{Kind: "cpu", ServiceID: g.service.ID}, nil},
		{"service and environment", store.AlertRule{Kind: "cpu", ServiceID: g.service.ID, EnvironmentID: g.prod.ID}, nil},
		{"duplicate scope", store.AlertRule{Kind: "cpu", ServiceID: g.service.ID, EnvironmentID: g.prod.ID}, core.ErrConflict},
		{"environment without project", store.AlertRule{Kind: "oom", EnvironmentID: g.prod.ID}, core.ErrNotFound},
		{"unknown service", store.AlertRule{Kind: "oom", ServiceID: "svc_missing"}, core.ErrNotFound},
		{"service outside project", store.AlertRule{Kind: "oom", ProjectID: "prj_other", ServiceID: g.service.ID}, core.ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.rule
			err := os.CreateAlertRule(ctx, &r)
			if tc.want == nil {
				must(t, err)
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}

	// Scoped rules go with the service they scope.
	must(t, os.DeleteService(ctx, g.service.ID))
	l, err = os.AlertRules(ctx)
	must(t, err)
	for _, r := range l {
		if r.ServiceID != "" {
			t.Fatalf("rule of a deleted service kept: %+v", r)
		}
	}
}

func TestAlertIncidents(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := &store.AlertIncident{RuleID: "alr_1", Kind: "oom", TargetKey: "svc:a:b", TargetName: "web", State: store.IncidentFiring, StartedAt: base}
	must(t, os.PutAlertIncident(ctx, first))
	dup := &store.AlertIncident{RuleID: "alr_1", Kind: "oom", TargetKey: "svc:a:b", TargetName: "web", State: store.IncidentFiring, StartedAt: base.Add(time.Minute)}
	if err := os.PutAlertIncident(ctx, dup); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second firing incident: %v", err)
	}
	first.State, first.ResolvedAt = store.IncidentResolved, base.Add(time.Hour)
	must(t, os.PutAlertIncident(ctx, first))
	dup.ID = ""
	must(t, os.PutAlertIncident(ctx, dup)) // a new firing period after the resolution
	open, err := os.OpenAlertIncidents(ctx)
	must(t, err)
	if len(open) != 1 || open[0].ID != dup.ID {
		t.Fatalf("open %+v", open)
	}
	all, err := os.AlertIncidents(ctx, store.AlertIncidentFilter{})
	must(t, err)
	if len(all) != 2 || all[0].ID != dup.ID {
		t.Fatalf("history %+v", all)
	}
	resolved, err := os.AlertIncidents(ctx, store.AlertIncidentFilter{State: store.IncidentResolved})
	must(t, err)
	if len(resolved) != 1 || !resolved[0].ResolvedAt.Equal(base.Add(time.Hour)) {
		t.Fatalf("resolved %+v", resolved)
	}
	page, err := os.AlertIncidents(ctx, store.AlertIncidentFilter{Before: dup.StartedAt})
	must(t, err)
	if len(page) != 1 || page[0].ID != first.ID {
		t.Fatalf("page %+v", page)
	}
	// The detail is stored with the incident and replaced on every write; most kinds have none.
	if !page[0].Detail.Empty() {
		t.Fatalf("detail of an incident without one: %+v", page[0].Detail)
	}
	dup.Detail = store.AlertIncidentDetail{IngressNodes: []store.AlertIncidentNode{{ID: "nod_1", Name: "us-west-1"}}, Host: "a.example.com", Reason: "connect", Responses: 7}
	must(t, os.PutAlertIncident(ctx, dup))
	open, err = os.OpenAlertIncidents(ctx)
	must(t, err)
	if d := open[0].Detail; len(d.IngressNodes) != 1 || d.IngressNodes[0] != dup.Detail.IngressNodes[0] || d.Host != "a.example.com" || d.Reason != "connect" || d.Responses != 7 {
		t.Fatalf("stored detail %+v", d)
	}
	// Retention drops resolved incidents only.
	must(t, db.System().PruneAlertData(ctx, time.Time{}, base.Add(2*time.Hour)))
	all, err = os.AlertIncidents(ctx, store.AlertIncidentFilter{})
	must(t, err)
	if len(all) != 1 || all[0].State != store.IncidentFiring {
		t.Fatalf("after prune %+v", all)
	}
	// One evaluation round opens many incidents at the same instant: paging on the time alone
	// would skip the rest of them.
	same := base.Add(3 * time.Hour)
	for _, key := range []string{"svc:x:1", "svc:x:2", "svc:x:3"} {
		must(t, os.PutAlertIncident(ctx, &store.AlertIncident{RuleID: "alr_1", Kind: "oom", TargetKey: key, TargetName: key,
			State: store.IncidentResolved, StartedAt: same, ResolvedAt: same.Add(time.Minute)}))
	}
	p1, err := os.AlertIncidents(ctx, store.AlertIncidentFilter{Limit: 2})
	must(t, err)
	if len(p1) != 2 || !p1[1].StartedAt.Equal(same) {
		t.Fatalf("page 1 %+v", p1)
	}
	p2, err := os.AlertIncidents(ctx, store.AlertIncidentFilter{Limit: 2, Before: p1[1].StartedAt, BeforeID: p1[1].ID})
	must(t, err)
	if len(p2) != 2 || !p2[0].StartedAt.Equal(same) || p2[0].ID == p1[0].ID || p2[0].ID == p1[1].ID {
		t.Fatalf("page 2 %+v", p2)
	}
	for _, key := range []string{"svc:x:1", "svc:x:2", "svc:x:3"} {
		for _, i := range append(p1, p2...) {
			if i.TargetKey == key {
				goto found
			}
		}
		t.Fatalf("incident %s missing from pages", key)
	found:
	}
}

func TestUptimeMonitorsAndChecks(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	m := &store.UptimeMonitor{Name: "shop", URL: "https://shop.example.com/", Method: "GET", IntervalSeconds: 60, TimeoutSeconds: 10,
		StatusMin: 200, StatusMax: 399, FailuresBeforeAlert: 2, Enabled: true, ServiceID: g.service.ID, EnvironmentID: g.prod.ID}
	must(t, os.CreateUptimeMonitor(ctx, m))
	again := *m
	again.ID = ""
	if err := os.CreateUptimeMonitor(ctx, &again); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("same URL twice: %v", err)
	}
	half := store.UptimeMonitor{Name: "x", URL: "https://x.example.com/", Method: "GET", ServiceID: g.service.ID}
	if err := os.CreateUptimeMonitor(ctx, &half); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("service without environment: %v", err)
	}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	steps := []struct {
		check    store.UptimeCheck
		status   string
		failures int
	}{
		{store.UptimeCheck{At: base, OK: true, StatusCode: 200, LatencyMS: 100}, "up", 0},
		{store.UptimeCheck{At: base.Add(time.Minute), StatusCode: 503, LatencyMS: 50, ErrorClass: "status"}, "degraded", 1},
		{store.UptimeCheck{At: base.Add(2 * time.Minute), ErrorClass: "timeout"}, "down", 2},
		{store.UptimeCheck{At: base.Add(3 * time.Minute), ErrorClass: "timeout"}, "down", 3},
		{store.UptimeCheck{At: base.Add(4 * time.Minute), OK: true, StatusCode: 204, LatencyMS: 300}, "up", 0},
	}
	for i, s := range steps {
		must(t, os.RecordUptimeCheck(ctx, m.ID, s.check))
		got, err := os.UptimeMonitor(ctx, m.ID)
		must(t, err)
		if got.Status != s.status || got.ConsecutiveFailures != s.failures || !got.LastCheckedAt.Equal(s.check.At) || got.LastError != s.check.ErrorClass {
			t.Fatalf("step %d: %+v", i, got)
		}
	}
	// A configuration update never resets the prober's state.
	cfg, err := os.UptimeMonitor(ctx, m.ID)
	must(t, err)
	cfg.Name, cfg.ConsecutiveFailures, cfg.Status = "renamed", 9, "down"
	must(t, os.UpdateUptimeMonitor(ctx, cfg))
	got, err := os.UptimeMonitor(ctx, m.ID)
	must(t, err)
	if got.Name != "renamed" || got.Status != "up" || got.ConsecutiveFailures != 0 {
		t.Fatalf("update %+v", got)
	}

	buckets, err := os.UptimeBuckets(ctx, m.ID, base, time.Hour)
	must(t, err)
	if len(buckets) != 1 || buckets[0].Total != 5 || buckets[0].OK != 2 || buckets[0].AvgLatencyMS != 200 {
		t.Fatalf("buckets %+v", buckets)
	}
	recent, err := os.UptimeChecks(ctx, m.ID, 2)
	must(t, err)
	if len(recent) != 2 || !recent[0].OK || recent[1].ErrorClass != "timeout" {
		t.Fatalf("recent %+v", recent)
	}
	enabled, err := db.System().EnabledUptimeMonitors(ctx)
	must(t, err)
	if len(enabled) != 1 || enabled[0].OrgID != g.org.ID {
		t.Fatalf("enabled %+v", enabled)
	}

	must(t, db.System().PruneAlertData(ctx, base.Add(150*time.Second), time.Time{}))
	if buckets, _ = os.UptimeBuckets(ctx, m.ID, time.Time{}, time.Hour); len(buckets) != 1 || buckets[0].Total != 2 {
		t.Fatalf("after prune %+v", buckets)
	}

	// Deleting the linked service keeps the monitor without its link.
	must(t, os.DeleteService(ctx, g.service.ID))
	got, err = os.UptimeMonitor(ctx, m.ID)
	must(t, err)
	if got.ServiceID != "" || got.EnvironmentID != "" {
		t.Fatalf("link kept: %+v", got)
	}
	must(t, os.DeleteUptimeMonitor(ctx, m.ID))
	if _, err := os.UptimeChecks(ctx, m.ID, 10); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("checks of a deleted monitor: %v", err)
	}
}
