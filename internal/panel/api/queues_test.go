package api

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
)

// The queue routes without agents: definitions are stored and validated, message routes
// answer 503 while the project's Valkey is not running.
func TestQueuesAPI(t *testing.T) {
	h := newHarness(t, func(d *Deps) {
		m := &capabilities.Manager{Store: d.Store, Box: d.Secrets.(capabilities.Sealer), Teardown: capTeardown{d.Store}}
		d.Capabilities, d.Queues = m, m
	})
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project
	q := base + "/environments/" + w.prod + "/queues"
	if r := w.owner.do("GET", q, nil); r.status != 404 || r.errCode() != "capability_disabled" {
		t.Fatalf("queues off: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", base+"/capabilities/queues", map[string]any{"enabled": true}, nil)

	var made capabilities.QueueView
	w.owner.must(201, "POST", q, map[string]any{"name": "emails", "consumer_service_id": w.svc, "path": "/jobs/email", "max_batch_size": 25}, &made)
	if made.Mode != "push" || made.MaxBatchSize != 25 || made.MaxBatchTimeout != 5 || made.ConsumerServiceID != w.svc || made.Stats != nil {
		t.Fatalf("created %+v", made)
	}
	// The raw shape the web client reads.
	var raw map[string]any
	w.owner.must(200, "GET", q+"/emails", nil, &raw)
	for _, k := range []string{"name", "mode", "consumer_service_id", "consumer_service_name", "path", "max_batch_size", "max_batch_timeout",
		"concurrency", "max_attempts", "timeout_seconds", "retention_seconds", "created_at", "updated_at", "stats"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("%s missing: %v", k, raw)
		}
	}
	var l list[capabilities.QueueView]
	w.owner.must(200, "GET", q, nil, &l)
	if len(l.Items) != 1 || l.Items[0].Name != "emails" {
		t.Fatalf("list %+v", l)
	}
	for _, tc := range []struct {
		body  map[string]any
		code  int
		field string
	}{
		{map[string]any{"name": "emails"}, 409, "name"},
		{map[string]any{"name": "Nope!"}, 422, "name"},
		{map[string]any{"name": "x", "mode": "push", "path": "/x"}, 422, "consumer_service_id"},
		{map[string]any{"name": "x", "consumer_service_id": "svc_other", "path": "/x"}, 422, "consumer_service_id"},
		{map[string]any{"name": "x", "concurrency": 0}, 422, "concurrency"},
		{map[string]any{"name": "_alarms"}, 422, "name"},
	} {
		r := w.owner.do("POST", q, tc.body)
		if r.status != tc.code || !strings.Contains(string(r.body), `"field":"`+tc.field+`"`) {
			t.Errorf("%v: %d %s", tc.body, r.status, r.body)
		}
	}
	w.owner.must(200, "PATCH", q+"/emails", map[string]any{"concurrency": 4}, &made)
	if made.Concurrency != 4 {
		t.Fatalf("patched %+v", made)
	}
	if r := w.owner.do("PATCH", q+"/emails", map[string]any{"name": "other"}); r.status != 422 {
		t.Fatalf("rename: %d", r.status)
	}
	if r := w.owner.do("GET", q+"/_alarms", nil); r.status != 404 {
		t.Fatalf("the alarm queue as a queue: %d", r.status)
	}
	// Messages need the running Valkey.
	for _, p := range []string{q + "/emails/deliveries", q + "/emails/dlq"} {
		if r := w.owner.do("GET", p, nil); r.status != 503 || r.errCode() != "unavailable" {
			t.Fatalf("%s: %d %s", p, r.status, r.body)
		}
	}
	if r := w.owner.do("POST", q+"/emails/messages", map[string]any{"body": map[string]int{"n": 1}}); r.status != 503 {
		t.Fatalf("send without Valkey: %d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", q+"/emails/messages", map[string]any{"body": 1, "content_type": "v8"}); r.status != 422 || r.errCode() != "invalid" {
		t.Fatalf("bad content type: %d %s", r.status, r.body)
	}

	// Alarms: their own capability; the target is validated.
	a := base + "/environments/" + w.prod + "/alarms"
	if r := w.owner.do("GET", a, nil); r.status != 404 || r.errCode() != "capability_disabled" {
		t.Fatalf("alarms off: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", base+"/capabilities/alarms", map[string]any{"enabled": true}, nil)
	var av capabilities.AlarmsView
	w.owner.must(200, "GET", a, nil, &av)
	if av.Target != nil || av.Stats != nil || av.Items == nil {
		t.Fatalf("alarms %+v", av)
	}
	if r := w.owner.do("PUT", a+"/target", map[string]any{"consumer_service_id": w.svc, "path": "x"}); r.status != 422 {
		t.Fatalf("bad target: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", a+"/target", map[string]any{"consumer_service_id": w.svc, "path": "/alarm"}, &av)
	if av.Target == nil || av.Target.Path != "/alarm" || av.Target.TimeoutSeconds != 30 {
		t.Fatalf("target %+v", av)
	}
	w.owner.must(200, "GET", q, nil, &l)
	if len(l.Items) != 1 {
		t.Fatalf("the alarm target is listed as a queue: %+v", l)
	}

	// Another org's ids are not found; a preview has its own (empty) queues.
	var pl list[capabilities.QueueView]
	w.owner.must(200, "GET", base+"/environments/"+w.preview+"/queues", nil, &pl)
	if len(pl.Items) != 0 {
		t.Fatalf("preview queues %+v", pl)
	}

	// Viewers read; writes need a member and the CSRF token.
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	viewer := h.login("member@example.com", "member password")
	viewer.must(200, "GET", q, nil, nil)
	for _, r := range []struct{ method, path string }{
		{"POST", q}, {"PATCH", q + "/emails"}, {"DELETE", q + "/emails"}, {"POST", q + "/emails/messages"},
		{"GET", q + "/emails/messages/msg_aaaaaaaaaaaaaaaaaaaaaaaaaa"}, {"POST", q + "/emails/dlq/replay"}, {"POST", q + "/emails/dlq/purge"},
		{"PUT", a + "/target"}, {"DELETE", a + "/k"},
	} {
		if res := viewer.do(r.method, r.path, map[string]any{}); res.status != 403 {
			t.Errorf("viewer %s %s: %d", r.method, r.path, res.status)
		}
	}
	nc := *w.owner
	nc.noCSRF = true
	if r := nc.do("POST", q, map[string]any{"name": "x"}); r.status != 403 {
		t.Fatalf("no CSRF: %d", r.status)
	}

	w.owner.must(204, "DELETE", q+"/emails", nil, nil)
	w.owner.must(204, "DELETE", a+"/target", nil, nil)
	var audit list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	seen := map[string]bool{}
	for _, e := range audit.Items {
		seen[e.Action] = true
		if strings.HasPrefix(e.Action, "queue.") && e.Target != "environment:"+w.prod {
			t.Fatalf("audit %+v", e)
		}
	}
	for _, act := range []string{"queue.create", "queue.update", "queue.delete", "alarm.target"} {
		if !seen[act] {
			t.Errorf("no %s audit entry", act)
		}
	}
}

// ?region= picks the Valkey cell of the queue routes: a malformed name is a 422 on the field, a
// region the project has no cell in is a 404, the alarm routes take no region (alarms live in
// the home cell), and a send to a region is audited with it.
func TestQueueRegionParam(t *testing.T) {
	h := newHarness(t, func(d *Deps) {
		m := &capabilities.Manager{Store: d.Store, Box: d.Secrets.(capabilities.Sealer), Teardown: capTeardown{d.Store}}
		d.Capabilities, d.Queues = m, m
	})
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project
	q := base + "/environments/" + w.prod + "/queues"
	w.owner.must(200, "PUT", base+"/capabilities/queues", map[string]any{"enabled": true}, nil)
	w.owner.must(200, "PUT", base+"/capabilities/alarms", map[string]any{"enabled": true}, nil)
	w.owner.must(201, "POST", q, map[string]any{"name": "jobs"}, nil)
	for _, p := range []string{q, q + "/jobs", q + "/jobs/deliveries", q + "/jobs/dlq", q + "/jobs/messages/abc"} {
		if r := w.owner.do("GET", p+"?region=BAD_Region", nil); r.status != 422 || !strings.Contains(string(r.body), `"field":"region"`) {
			t.Errorf("%s with a malformed region: %d %s", p, r.status, r.body)
		}
		if r := w.owner.do("GET", p+"?region=sgp", nil); r.status != 404 {
			t.Errorf("%s with a region the project has no cell in: %d %s", p, r.status, r.body)
		}
	}
	for _, p := range []string{q + "/jobs/dlq/replay", q + "/jobs/dlq/purge"} {
		if r := w.owner.do("POST", p+"?region=sgp", map[string]any{"all": true}); r.status != 404 {
			t.Errorf("POST %s with an unknown region: %d %s", p, r.status, r.body)
		}
	}
	if r := w.owner.do("POST", q+"/jobs/messages?region=sgp", map[string]any{"body": 1}); r.status != 404 {
		t.Errorf("send to an unknown region: %d %s", r.status, r.body)
	}
	// The default is the home cell: still the single project's only Valkey (not running here).
	if r := w.owner.do("GET", q+"/jobs/dlq", nil); r.status != 503 {
		t.Errorf("home cell: %d %s", r.status, r.body)
	}
	// Alarms ignore the parameter.
	a := base + "/environments/" + w.prod + "/alarms"
	if r := w.owner.do("GET", a+"/dead?region=sgp", nil); r.status != 503 {
		t.Errorf("alarms take no region: %d %s", r.status, r.body)
	}
}
