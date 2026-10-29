package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cron"
)

func TestCronAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/cron"
	job := map[string]any{"service_id": w.svc, "name": "cleanup", "schedule": "0 3 * * *",
		"target": map[string]any{"kind": "command", "command": []string{"node", "scripts/cleanup.js"}}}

	// cron off: listing works, writes are 404 capability_disabled
	var jobs list[cron.Job]
	w.owner.must(200, "GET", base+"/jobs", nil, &jobs)
	if len(jobs.Items) != 0 {
		t.Fatalf("jobs: %+v", jobs)
	}
	if r := w.owner.do("POST", base+"/jobs", job); r.status != 404 || r.errCode() != "capability_disabled" {
		t.Fatalf("create while off: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", "/orgs/"+w.orgA+"/projects/"+w.project+"/capabilities/cron", map[string]any{"enabled": true}, nil)

	var j cron.Job
	w.owner.must(201, "POST", base+"/jobs", job, &j)
	if j.Name != "cleanup" || j.Source != "ui" || j.ServiceName != "Web Frontend" || j.TimeoutSeconds != 3600 || j.PausedReason != cron.PausedNoDeploy ||
		j.Target.Kind != "command" || len(j.Target.Command) != 2 || j.EnvironmentID == "" || j.LastRun != nil {
		t.Fatalf("created: %+v", j)
	}
	// raw shape the web reads
	r := w.owner.do("GET", base+"/jobs", nil)
	for _, k := range []string{`"paused_reason":"no_deployment"`, `"last_run":null`, `"target":{"kind":"command","command":["node","scripts/cleanup.js"]}`, `"previews":false`} {
		if !strings.Contains(string(r.body), k) {
			t.Fatalf("list lacks %s: %s", k, r.body)
		}
	}
	if r := w.owner.do("POST", base+"/jobs", job); r.status != 409 || r.errCode() != "conflict" {
		t.Fatalf("duplicate: %d %s", r.status, r.body)
	}
	bad := map[string]any{"service_id": w.svc, "name": "x", "schedule": "* * *", "target": map[string]any{"kind": "command", "command": []string{"a"}}}
	if r := w.owner.do("POST", base+"/jobs", bad); r.status != 422 || !strings.Contains(string(r.body), `"field":"schedule"`) {
		t.Fatalf("bad schedule: %d %s", r.status, r.body)
	}
	// a stateful service with volumes cannot run command jobs
	if err := h.db.Org(w.orgA).UpdateService(context.Background(), func() *core.Service {
		s, _ := h.db.Org(w.orgA).Service(context.Background(), w.svc2)
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		s.Stateful = true
		return s
	}()); err != nil {
		t.Fatal(err)
	}
	st := map[string]any{"service_id": w.svc2, "name": "m", "schedule": "@daily", "target": map[string]any{"kind": "command", "command": []string{"m"}}}
	if r := w.owner.do("POST", base+"/jobs", st); r.status != 422 || !strings.Contains(string(r.body), `"field":"target.kind"`) || !strings.Contains(string(r.body), "HTTP job") {
		t.Fatalf("stateful: %d %s", r.status, r.body)
	}

	w.owner.must(200, "PATCH", base+"/jobs/"+j.ID, map[string]any{"schedule": "*/10 * * * *", "previews": true}, &j)
	if j.Schedule != "*/10 * * * *" || j.Previews {
		t.Fatalf("patched: %+v", j)
	}
	// Scope does not change when a legacy client sends previews=true.
	w.owner.must(200, "GET", base+"/jobs?environment="+w.preview, nil, &jobs)
	if len(jobs.Items) != 0 {
		t.Fatalf("preview jobs: %+v", jobs)
	}
	// run now without a deployment: 409 with the reason
	if r := w.owner.do("POST", base+"/jobs/"+j.ID+"/run", nil); r.status != 409 || !strings.Contains(string(r.body), "no running deployment") {
		t.Fatalf("run now: %d %s", r.status, r.body)
	}
	var runs list[cron.Run]
	w.owner.must(200, "GET", base+"/jobs/"+j.ID+"/runs", nil, &runs)
	if len(runs.Items) != 0 {
		t.Fatalf("runs: %+v", runs)
	}
	var next struct {
		Next []string `json:"next"`
	}
	w.owner.must(200, "GET", base+"/schedule?expr=@hourly&count=3", nil, &next)
	if len(next.Next) != 3 {
		t.Fatalf("next: %+v", next)
	}
	if r := w.owner.do("GET", base+"/schedule?expr=nope", nil); r.status != 422 || !strings.Contains(string(r.body), `"field":"expr"`) {
		t.Fatalf("bad expr: %d %s", r.status, r.body)
	}
	if r := w.owner.do("GET", base+"/runs/run_nope", nil); r.status != 404 {
		t.Fatalf("unknown run: %d", r.status)
	}
	// file jobs are read-only
	if _, err := h.db.Org(w.orgA).SyncFileCronJobs(context.Background(), w.svc, w.prod, "berth.json", nil, j.CreatedAt); err != nil {
		t.Fatal(err)
	}
	w.owner.must(204, "DELETE", base+"/jobs/"+j.ID, nil, nil)

	var audit list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	seen := map[string]bool{}
	for _, e := range audit.Items {
		if strings.HasPrefix(e.Action, "cron.") {
			seen[e.Action] = true
		}
	}
	for _, a := range []string{"cron.job_create", "cron.job_update", "cron.job_delete"} {
		if !seen[a] {
			t.Fatalf("audit lacks %s: %v", a, seen)
		}
	}
}
