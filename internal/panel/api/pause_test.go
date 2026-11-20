package api

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/store"
)

// fakePauser marks the service like the orchestrator does and records who asked.
type fakePauser struct {
	st    store.Store
	mu    sync.Mutex
	calls []string // "pause org svc", "resume org svc by"
	// notStarted makes the next resume report these environments as left stopped.
	notStarted []deploy.ResumeFailure
}

func (f *fakePauser) PauseService(ctx context.Context, orgID, serviceID string) (*core.Service, *deploy.PauseReport, error) {
	f.mu.Lock()
	f.calls = append(f.calls, "pause "+orgID+" "+serviceID)
	f.mu.Unlock()
	os := f.st.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, err
	}
	rep := &deploy.PauseReport{}
	if !svc.Paused {
		rep.ContainersStopped = 1
		if err := os.SetServicePaused(ctx, serviceID, time.Now()); err != nil {
			return nil, nil, err
		}
	}
	svc, err = os.Service(ctx, serviceID)
	return svc, rep, err
}

func (f *fakePauser) ResumeService(ctx context.Context, orgID, serviceID, by string) (*core.Service, []core.Deployment, error) {
	f.mu.Lock()
	f.calls = append(f.calls, "resume "+orgID+" "+serviceID+" "+by)
	f.mu.Unlock()
	os := f.st.Org(orgID)
	if err := os.SetServicePaused(ctx, serviceID, time.Time{}); err != nil {
		return nil, nil, err
	}
	svc, err := os.Service(ctx, serviceID)
	if err == nil && len(f.notStarted) > 0 {
		err = &deploy.ResumeIncomplete{Environments: f.notStarted}
	}
	return svc, []core.Deployment{{ID: "dep_resume", ServiceID: serviceID, Trigger: core.TriggerResume, Status: core.DeployQueued}}, err
}

// fakeFollowUp is the previews manager's part of a resume; it embeds the real dependency so
// the other preview routes keep working.
type fakeFollowUp struct {
	Previews
	mu    sync.Mutex
	calls []string // "org svc by", with the pause time it was given
	at    []time.Time
}

func (f *fakeFollowUp) ServiceResumed(_ context.Context, orgID, serviceID string, pausedAt time.Time, by string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls, f.at = append(f.calls, orgID+" "+serviceID+" "+by), append(f.at, pausedAt)
	return 0, nil
}

// A resume that leaves environments stopped is still a 200: the response and the audit record
// name them, and the previews manager is told when the service had been paused.
func TestResumeReportsWhatDidNotStart(t *testing.T) {
	sw := newScaleWorld(t)
	p := &fakePauser{st: sw.h.db}
	follow := &fakeFollowUp{Previews: sw.h.s.d.Previews}
	sw.h.s.d.Pauser, sw.h.s.d.Previews = p, follow
	id := sw.newSvc(t, "half-resumed", nil)
	sw.member.must(200, "POST", sw.o+"/services/"+id+"/pause", nil, nil)
	pausedAt := sw.stored(t, id).PausedAt

	var out struct {
		Service     core.Service           `json:"service"`
		Deployments []core.Deployment      `json:"deployments"`
		NotStarted  []deploy.ResumeFailure `json:"not_started"`
	}
	p.notStarted = []deploy.ResumeFailure{{EnvironmentID: "env_x", Name: "production"}}
	r := sw.member.must(200, "POST", sw.o+"/services/"+id+"/resume", nil, &out)
	if out.Service.Paused || len(out.Deployments) != 1 || len(out.NotStarted) != 1 || out.NotStarted[0].Name != "production" {
		t.Fatalf("resume response: %s", r.body)
	}
	if len(follow.calls) != 1 || follow.calls[0] != sw.w.orgA+" "+id+" "+sw.w.member || !follow.at[0].Equal(pausedAt) || pausedAt.IsZero() {
		t.Fatalf("follow-up calls: %v %v (paused at %v)", follow.calls, follow.at, pausedAt)
	}
	log, err := sw.h.db.Org(sw.w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range log {
		found = found || e.Action == "service.resume" && strings.Contains(e.Meta, "env_x")
	}
	if !found {
		t.Fatal("the audit record does not name the environment left stopped")
	}

	// Nothing left stopped: the field is an empty list, never null.
	p.notStarted = nil
	sw.member.must(200, "POST", sw.o+"/services/"+id+"/pause", nil, nil)
	r = sw.member.must(200, "POST", sw.o+"/services/"+id+"/resume", nil, nil)
	if !strings.Contains(string(r.body), `"not_started":[]`) {
		t.Fatalf("resume response: %s", r.body)
	}
}

func (f *fakePauser) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func TestPauseAndResumeService(t *testing.T) {
	sw := newScaleWorld(t)
	p := &fakePauser{st: sw.h.db}
	sw.h.s.d.Pauser = p
	id := sw.newSvc(t, "pausable", nil)
	pause, resume := sw.o+"/services/"+id+"/pause", sw.o+"/services/"+id+"/resume"

	// The pause has its own endpoints: a body that names it changes and echoes nothing.
	if r, s := sw.patch(id, map[string]any{"paused": true, "paused_at": "2026-01-01T00:00:00Z"}); r.status != 200 || s.Paused || !s.PausedAt.IsZero() || sw.stored(t, id).Paused {
		t.Fatalf("patch with paused in the body: %d %s", r.status, r.body)
	}
	var born core.Service
	sw.member.must(201, "POST", sw.o+"/projects/"+sw.w.project+"/services", map[string]any{"name": "born-paused", "paused": true,
		"source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80}, &born)
	if born.Paused || sw.stored(t, born.ID).Paused {
		t.Fatalf("created paused: %+v", born)
	}

	// Roles: a viewer changes nothing; resuming what runs is a conflict.
	for _, path := range []string{pause, resume} {
		if r := sw.viewer.do("POST", path, nil); r.status != 403 {
			t.Fatalf("viewer %s: %d %s", path, r.status, r.body)
		}
	}
	if r := sw.member.do("POST", resume, nil); r.status != 409 || r.errCode() != "conflict" {
		t.Fatalf("resume of a running service: %d %s", r.status, r.body)
	}
	if len(p.snapshot()) != 0 {
		t.Fatalf("a refused call reached the orchestrator: %v", p.snapshot())
	}

	var paused struct {
		Service           core.Service `json:"service"`
		ContainersStopped int          `json:"containers_stopped"`
	}
	sw.member.must(200, "POST", pause, nil, &paused)
	if !paused.Service.Paused || paused.Service.PausedAt.IsZero() || paused.ContainersStopped != 1 {
		t.Fatalf("pause response %+v", paused)
	}
	var got core.Service
	sw.viewer.must(200, "GET", sw.o+"/services/"+id, nil, &got)
	if !got.Paused || got.PausedAt.IsZero() {
		t.Fatalf("service view %+v", got)
	}
	var svcs list[core.Service]
	sw.viewer.must(200, "GET", sw.o+"/projects/"+sw.w.project+"/services", nil, &svcs)
	seen := false
	for _, s := range svcs.Items {
		if s.ID == id {
			seen = s.Paused
		} else if s.Paused {
			t.Fatalf("another service is paused: %+v", s)
		}
	}
	if !seen {
		t.Fatal("the service list does not show the pause")
	}

	// Nothing deploys or scales it; a settings save keeps the pause.
	if r := sw.member.do("POST", sw.o+"/services/"+id+"/deployments", map[string]any{}); r.status != 409 || r.errCode() != "service_paused" {
		t.Fatalf("deploy while paused: %d %s", r.status, r.body)
	}
	if r := sw.member.do("POST", sw.o+"/services/"+id+"/scale", map[string]any{"replicas": 2}); r.status != 409 || r.errCode() != "service_paused" {
		t.Fatalf("scale while paused: %d %s", r.status, r.body)
	}
	if len(sw.scaler.snapshot()) != 0 {
		t.Fatal("a scale of a paused service reached the scaler")
	}
	if r, s := sw.patch(id, map[string]any{"replicas": 2}); r.status != 200 || !s.Paused || !sw.stored(t, id).Paused {
		t.Fatalf("patch while paused: %d %s", r.status, r.body)
	}
	// The store refuses too, whoever asks (webhooks, schedulers).
	err := sw.h.db.Org(sw.w.orgA).CreateDeployment(context.Background(), &core.Deployment{ServiceID: id, EnvironmentID: sw.w.prod, Trigger: "push", Status: core.DeployQueued})
	if mapError(err).Code != "service_paused" {
		t.Fatalf("store refusal maps to %+v (%v)", mapError(err), err)
	}

	// A second pause is accepted and not audited again.
	sw.w.owner.must(200, "POST", pause, nil, &paused)
	if paused.ContainersStopped != 0 {
		t.Fatalf("second pause %+v", paused)
	}

	var resumed struct {
		Service     core.Service      `json:"service"`
		Deployments []core.Deployment `json:"deployments"`
	}
	sw.member.must(200, "POST", resume, nil, &resumed)
	if resumed.Service.Paused || len(resumed.Deployments) != 1 || resumed.Deployments[0].Trigger != core.TriggerResume {
		t.Fatalf("resume response %+v", resumed)
	}
	if sw.stored(t, id).Paused {
		t.Fatal("still paused in the store")
	}
	calls := p.snapshot()
	if len(calls) != 3 || calls[2] != "resume "+sw.w.orgA+" "+id+" "+sw.w.member {
		t.Fatalf("calls %v", calls)
	}

	var log list[core.AuditEntry]
	sw.w.owner.must(200, "GET", sw.o+"/audit", nil, &log)
	n := map[string]int{}
	for _, e := range log.Items {
		if e.Target == "service:"+id {
			n[e.Action]++
		}
	}
	if n["service.pause"] != 1 || n["service.resume"] != 1 {
		t.Fatalf("audit entries %v", n)
	}
}

func TestPauseCrossOrgAndUnavailable(t *testing.T) {
	sw := newScaleWorld(t)
	b := newOrgB(t, sw.h)
	p := &fakePauser{st: sw.h.db}
	sw.h.s.d.Pauser = p
	// B's service id under A's org path: not found, whatever the role.
	for _, action := range []string{"pause", "resume"} {
		if r := sw.w.owner.do("POST", sw.o+"/services/"+b.svc+"/"+action, nil); r.status != 404 {
			t.Fatalf("%s: %d %s", action, r.status, r.body)
		}
	}
	if len(p.snapshot()) != 0 {
		t.Fatalf("orchestrator called for another org's service: %v", p.snapshot())
	}
	if s, err := sw.h.db.Org(b.org).Service(context.Background(), b.svc); err != nil || s.Paused {
		t.Fatalf("org B's service: %+v %v", s, err)
	}

	// Without an orchestrator nothing is marked.
	sw.h.s.d.Pauser = nil
	id := sw.newSvc(t, "pausable", nil)
	if r := sw.member.do("POST", sw.o+"/services/"+id+"/pause", nil); r.status != 503 {
		t.Fatalf("no orchestrator: %d %s", r.status, r.body)
	}
	if sw.stored(t, id).Paused {
		t.Fatal("marked paused without an orchestrator")
	}
}
