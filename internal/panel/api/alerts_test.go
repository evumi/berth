package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/uptime"
)

func TestAlertRulesAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	o := "/orgs/" + w.orgA
	var kinds list[alerts.KindInfo]
	w.owner.must(200, "GET", o+"/alerts/kinds", nil, &kinds)
	if len(kinds.Items) != 30 || kinds.Items[0].Kind != alerts.KindCrashLoop || kinds.Items[0].Threshold.Unit != "count" {
		t.Fatalf("kinds %+v", kinds.Items) // the setup org is the platform org: the node kinds included
	}
	var rules list[alerts.Rule]
	w.owner.must(200, "GET", o+"/alerts/rules", nil, &rules)
	byKind := map[string]alerts.Rule{}
	for _, r := range rules.Items {
		byKind[r.Kind] = r
	}
	if len(rules.Items) != 30 || !byKind["waf_ban"].Enabled || byKind["waf_ban"].Threshold != 1 || !byKind["node_offline"].Enabled || !byKind["node_flapping"].Enabled || !byKind["mesh_control_down"].Enabled || byKind["mesh_cert_expiring"].Threshold != 14 || !byKind["edge_no_backend"].Enabled || !byKind["crash_loop"].Enabled || !byKind["uptime"].Enabled || !byKind["autoscale_blocked"].Enabled || !byKind["autoscale_at_max"].Enabled || byKind["cpu"].Enabled || !byKind["cpu"].Builtin || byKind["otel_error_rate"].Enabled || !byKind["otel_error_rate"].Builtin || byKind["error_new"].Enabled || !byKind["error_new"].Builtin || byKind["error_spike"].Enabled || !byKind["error_spike"].Builtin {
		t.Fatalf("defaults %+v", rules.Items)
	}

	var created alerts.Rule
	w.owner.must(201, "POST", o+"/alerts/rules", map[string]any{"kind": "cpu", "service_id": w.svc, "environment_id": w.prod, "threshold": 75}, &created)
	if created.Threshold != 75 || created.WindowSeconds != 600 || !created.Enabled || created.Event != "service.cpu_high" {
		t.Fatalf("created %+v", created)
	}
	if r := w.owner.do("POST", o+"/alerts/rules", map[string]any{"kind": "cpu", "service_id": w.svc, "environment_id": w.prod}); r.status != 422 || r.errField() != "service_id" {
		t.Fatalf("duplicate: %d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", o+"/alerts/rules", map[string]any{"kind": "cpu", "service_id": w.svc, "threshold": 500}); r.status != 422 || r.errField() != "threshold" {
		t.Fatalf("threshold: %d %s", r.status, r.body)
	}
	var patched alerts.Rule
	w.owner.must(200, "PATCH", o+"/alerts/rules/"+byKind["crash_loop"].ID, map[string]any{"threshold": 5, "repeat_seconds": 3600}, &patched)
	if patched.Threshold != 5 || patched.RepeatSeconds != 3600 || !patched.Enabled {
		t.Fatalf("patched %+v", patched)
	}
	if r := w.owner.do("DELETE", o+"/alerts/rules/"+byKind["crash_loop"].ID, nil); r.status != 409 || r.errCode() != "conflict" {
		t.Fatalf("delete default: %d %s", r.status, r.body)
	}
	w.owner.must(204, "DELETE", o+"/alerts/rules/"+created.ID, nil, nil)

	// Members read rules but only owners change them.
	member := h.login("member@example.com", "member password")
	member.must(200, "GET", o+"/alerts/rules", nil, nil)
	if r := member.do("PATCH", o+"/alerts/rules/"+byKind["cpu"].ID, map[string]any{"enabled": true}); r.status != 403 {
		t.Fatalf("member patch: %d", r.status)
	}

	// Incidents page newest first with a cursor.
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	for i := range 3 {
		inc := &store.AlertIncident{RuleID: byKind["oom"].ID, Kind: "oom", TargetKey: "svc:" + string(rune('a'+i)), TargetName: "web",
			State: store.IncidentResolved, StartedAt: h.s.now().Add(-timeHours(3 - i)), ResolvedAt: h.s.now()}
		if err := os.PutAlertIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	var page list[alerts.Incident]
	w.owner.must(200, "GET", o+"/alerts/incidents?limit=2", nil, &page)
	if len(page.Items) != 2 || page.Next == "" || page.Items[0].ResolvedAt == nil {
		t.Fatalf("page %+v", page)
	}
	var rest list[alerts.Incident]
	w.owner.must(200, "GET", o+"/alerts/incidents?limit=2&before="+page.Next, nil, &rest)
	if len(rest.Items) != 1 || rest.Next != "" {
		t.Fatalf("rest %+v", rest)
	}
	if r := w.owner.do("GET", o+"/alerts/incidents?state=open", nil); r.status != 422 || r.errField() != "state" {
		t.Fatalf("bad state: %d %s", r.status, r.body)
	}

	var log list[core.AuditEntry]
	w.owner.must(200, "GET", o+"/audit", nil, &log)
	seen := map[string]bool{}
	for _, e := range log.Items {
		seen[e.Action] = true
	}
	for _, a := range []string{"alerts.rule_create", "alerts.rule_update", "alerts.rule_delete"} {
		if !seen[a] {
			t.Errorf("no %s audit entry", a)
		}
	}
}

func TestUptimeMonitorsAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	o := "/orgs/" + w.orgA
	var m uptime.Monitor
	w.owner.must(201, "POST", o+"/uptime/monitors", map[string]any{"url": "https://status.example.com/health?token=hunter2", "keyword": "ok"}, &m)
	if m.Status != "pending" || m.IntervalSeconds != 60 || m.StatusMin != 200 || m.StatusMax != 399 || m.Name != "status.example.com" || m.Series == nil {
		t.Fatalf("monitor %+v", m)
	}
	for _, tc := range []struct {
		body  map[string]any
		field string
	}{
		{map[string]any{"url": "http://169.254.169.254/latest/meta-data"}, "url"},
		{map[string]any{"url": "http://127.0.0.1:7000/"}, "url"},
		{map[string]any{"url": "https://status.example.com/health?token=hunter2"}, "url"}, // duplicate
		{map[string]any{"url": "https://x.example.com/", "interval_seconds": 45}, "interval_seconds"},
	} {
		if r := w.owner.do("POST", o+"/uptime/monitors", tc.body); r.status != 422 || r.errField() != tc.field {
			t.Fatalf("%v: %d %s", tc.body, r.status, r.body)
		}
	}
	var one uptime.MonitorDetail
	w.owner.must(200, "GET", o+"/uptime/monitors/"+m.ID, nil, &one)
	if one.Checks == nil {
		t.Fatalf("detail without checks %+v", one)
	}
	var patched uptime.Monitor
	w.owner.must(200, "PATCH", o+"/uptime/monitors/"+m.ID, map[string]any{"enabled": false, "interval_seconds": 300}, &patched)
	if patched.Status != "paused" || patched.IntervalSeconds != 300 || patched.Keyword != "ok" {
		t.Fatalf("patched %+v", patched)
	}

	// One click on a production domain of the service; the service tab lists it.
	var one2 uptime.Monitor
	w.owner.must(201, "POST", o+"/services/"+w.svc+"/uptime", map[string]any{"domain_id": w.domain}, &one2)
	if one2.URL != "https://shop.example.com/" || one2.ServiceID != w.svc || one2.EnvironmentID != w.prod {
		t.Fatalf("one-click %+v", one2)
	}
	var svcMons list[uptime.Monitor]
	w.owner.must(200, "GET", o+"/services/"+w.svc+"/uptime?environment="+w.prod, nil, &svcMons)
	if len(svcMons.Items) != 1 || svcMons.Items[0].ID != one2.ID {
		t.Fatalf("service monitors %+v", svcMons.Items)
	}

	viewer := h.login("member@example.com", "member password")
	w.owner.must(200, "PATCH", o+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	viewer.must(200, "GET", o+"/uptime/monitors", nil, nil)
	if r := viewer.do("DELETE", o+"/uptime/monitors/"+m.ID, nil); r.status != 403 {
		t.Fatalf("viewer delete: %d", r.status)
	}
	w.owner.must(204, "DELETE", o+"/uptime/monitors/"+m.ID, nil, nil)
	w.owner.must(404, "GET", o+"/uptime/monitors/"+m.ID, nil, nil)

	var log list[core.AuditEntry]
	w.owner.must(200, "GET", o+"/audit", nil, &log)
	n := 0
	for _, e := range log.Items {
		if strings.HasPrefix(e.Action, "uptime.monitor_") {
			n++
			if strings.Contains(e.Meta, "hunter2") || strings.Contains(e.Meta, "/health") {
				t.Fatalf("audit holds the URL path: %s", e.Meta)
			}
		}
	}
	if n != 4 {
		t.Fatalf("%d uptime audit entries", n)
	}
	if h.rec.contains("hunter2") {
		// The URL is the monitor's configuration and is returned to members; it must still never be logged.
		t.Log("URL appears in recorded responses (expected: it is the monitor's own configuration)")
	}
}

func (r resp) errField() string {
	var e errorBody
	_ = json.Unmarshal(r.body, &e)
	return e.Error.Field
}

func timeHours(n int) time.Duration { return time.Duration(n) * time.Hour }
