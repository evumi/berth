package cron

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeBox seals by prefixing the AAD, so a secret opened for another (org, id) fails.
type fakeBox struct{ vars map[string]string }

func (fakeBox) SealOrgSecret(_ context.Context, org, purpose, id string, v []byte) ([]byte, []byte, error) {
	return append([]byte(org+"|"+purpose+"|"+id+"|"), v...), []byte("n"), nil
}

func (fakeBox) OpenOrgSecret(_ context.Context, org, purpose, id string, c, _ []byte) ([]byte, error) {
	p := org + "|" + purpose + "|" + id + "|"
	if !strings.HasPrefix(string(c), p) {
		return nil, errors.New("wrong aad")
	}
	return c[len(p):], nil
}

func (b fakeBox) Resolve(context.Context, store.OrgStore, string, string) (map[string]string, []string, error) {
	return b.vars, nil, nil
}

// fakeAgents plays the node agent: RunJob streams `output` and then answers per `job`, blocking
// until CancelJob when block is set; InvokeHTTP records the request and answers status.
type fakeAgents struct {
	mu        sync.Mutex
	subs      map[string]chan *agentpb.LogChunk
	output    string
	exit      int32
	block     bool
	cancels   map[string]chan struct{}
	started   chan string
	jobs      []*agentpb.RunJob
	invokes   []*agentpb.InvokeHTTP
	status    int32
	cancelled []string
}

func newAgents() *fakeAgents {
	return &fakeAgents{subs: map[string]chan *agentpb.LogChunk{}, cancels: map[string]chan struct{}{}, started: make(chan string, 16), status: 200}
}

func (f *fakeAgents) Subscribe(id string) (<-chan *agentpb.LogChunk, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan *agentpb.LogChunk, 64)
	f.subs[id] = ch
	return ch, func() {}
}

func (f *fakeAgents) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	switch c := cmd.GetCmd().(type) {
	case *agentpb.PanelMessage_RunJob:
		f.mu.Lock()
		f.jobs = append(f.jobs, c.RunJob)
		sub := f.subs[cmd.GetRequestId()]
		cancel := make(chan struct{})
		f.cancels[c.RunJob.GetRunId()] = cancel
		block, out, exit := f.block, f.output, f.exit
		f.mu.Unlock()
		f.started <- c.RunJob.GetRunId()
		if sub != nil && out != "" {
			sub <- &agentpb.LogChunk{StreamId: cmd.GetRequestId(), Kind: agentpb.LogKind_LOG_KIND_JOB, Data: []byte(out)}
		}
		res := &agentpb.RunJobResult{ExitCode: exit}
		if block {
			select {
			case <-cancel:
				res = &agentpb.RunJobResult{ExitCode: -1, Cancelled: true}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if sub != nil {
			sub <- &agentpb.LogChunk{StreamId: cmd.GetRequestId(), Eof: true}
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RunJob{RunJob: res}}, nil
	case *agentpb.PanelMessage_CancelJob:
		f.mu.Lock()
		f.cancelled = append(f.cancelled, c.CancelJob.GetRunId())
		if ch := f.cancels[c.CancelJob.GetRunId()]; ch != nil {
			close(ch)
			delete(f.cancels, c.CancelJob.GetRunId())
		}
		f.mu.Unlock()
		return &agentpb.CommandResult{Ok: true}, nil
	case *agentpb.PanelMessage_InvokeHttp:
		f.mu.Lock()
		f.invokes = append(f.invokes, c.InvokeHttp)
		st := f.status
		f.mu.Unlock()
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTPResult{Status: st, DurationMs: 3, BodySnippet: []byte("ok")}}}, nil
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

type fakeOrch struct {
	mu      sync.Mutex
	removed []string
	queued  []string
}

func (o *fakeOrch) JobContainer(_ context.Context, org, svc, env string, argv []string) (*deploy.JobTarget, error) {
	return &deploy.JobTarget{Node: core.Node{ID: "nod_1"}, Deployment: &core.Deployment{ID: "dep_1"},
		Container: &agentpb.RunContainer{Image: "app:1", Env: map[string]string{"API_TOKEN": "hunter22-secret"}, Command: argv,
			Labels: map[string]string{"berth.org": org, "berth.env": env, "berth.service": svc}},
		Redact: []string{"hunter22-secret"}}, nil
}

func (o *fakeOrch) RemoveJob(node, org, run string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.removed = append(o.removed, node+"/"+run)
	return nil
}

func (o *fakeOrch) QueueJobRemoval(node, org, run string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.queued = append(o.queued, node+"/"+run)
}

func (o *fakeOrch) PredeployActive(string) bool { return false }

type world struct {
	st      *memstore.Store
	m       *Manager
	agents  *fakeAgents
	orch    *fakeOrch
	clock   time.Time
	os      store.OrgStore
	org     string
	project string
	prod    string
	svc     *core.Service
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	w := &world{st: memstore.New(), agents: newAgents(), orch: &fakeOrch{}, org: "org_a", project: "prj_a",
		clock: time.Date(2026, 10, 26, 10, 0, 30, 0, time.UTC)}
	must(t, w.st.System().CreateOrg(ctx, &core.Org{ID: w.org, Name: "a"}, "usr_a", nil))
	w.os = w.st.Org(w.org)
	env, err := w.os.CreateProject(ctx, &core.Project{ID: w.project, Name: "p"})
	must(t, err)
	w.prod = env.ID
	w.svc = &core.Service{ID: "svc_a", ProjectID: w.project, Name: "web", Slug: "web", Port: 8080, Source: core.Source{Type: core.SourceImage, Image: "app:1"}}
	must(t, w.os.CreateService(ctx, w.svc))
	must(t, w.os.CreateDeployment(ctx, &core.Deployment{ID: "dep_1", ServiceID: w.svc.ID, EnvironmentID: w.prod, Status: core.DeployLive, Image: "app:1", CreatedAt: w.clock}))
	must(t, w.os.CreateInstance(ctx, &core.Instance{ID: "ins_1", DeploymentID: "dep_1", ServiceID: w.svc.ID, EnvironmentID: w.prod,
		NodeID: "nod_1", State: core.InstanceHealthy, BackendAddr: "127.0.0.1:30001", Weight: 100}))
	must(t, w.os.SetProjectCapability(ctx, w.project, core.CapabilityCron, true, "", time.Time{}))
	w.m = &Manager{Store: w.st, Agents: w.agents, Orch: w.orch, Box: fakeBox{}, Now: func() time.Time { return w.clock }}
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

//go:fix inline
func sp(s string) *string { return new(s) }

func (w *world) job(t *testing.T, name, schedule string, target Target) *Job {
	t.Helper()
	j, err := w.m.CreateJob(context.Background(), w.org, w.project, JobInput{ServiceID: w.svc.ID, Name: new(name), Schedule: new(schedule), Target: &target}, "usr_a")
	must(t, err)
	return j
}

func (w *world) runs(t *testing.T, jobID string) []store.CronRun {
	t.Helper()
	r, err := w.os.CronRuns(context.Background(), jobID, w.prod, 50)
	must(t, err)
	return r
}

func (w *world) wait(t *testing.T, jobID string, status string) store.CronRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rs := w.runs(t, jobID); len(rs) > 0 && rs[0].Status == status {
			return rs[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("run of %s never became %s: %+v", jobID, status, w.runs(t, jobID))
	return store.CronRun{}
}

var cmdTarget = Target{Kind: "command", Command: []string{"node", "cleanup.js"}}

func TestScheduleFiresThenSkipsWhileRunning(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.clock = time.Date(2026, 10, 26, 9, 59, 40, 0, time.UTC)
	j := w.job(t, "every-minute", "* * * * *", cmdTarget)
	w.clock = time.Date(2026, 10, 26, 10, 0, 1, 0, time.UTC)
	w.m.Evaluate(ctx, w.clock)
	rs := w.runs(t, j.ID)
	if len(rs) != 1 || rs[0].Status != store.RunQueued || rs[0].Trigger != store.TriggerSchedule || !rs[0].ScheduledAt.Equal(time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("first slot: %+v", rs)
	}
	// the same minute again: nothing new
	w.m.Evaluate(ctx, w.clock.Add(20*time.Second))
	if len(w.runs(t, j.ID)) != 1 {
		t.Fatal("a slot fired twice")
	}
	// next minute while the previous run is still queued: skipped
	w.clock = w.clock.Add(time.Minute)
	w.m.Evaluate(ctx, w.clock)
	rs = w.runs(t, j.ID)
	if len(rs) != 2 || rs[0].Status != store.RunSkipped || !strings.Contains(rs[0].Error, "still queued") {
		t.Fatalf("skip: %+v", rs)
	}
}

func TestMissedSlotsCatchUpOnce(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	j := w.job(t, "five", "*/5 * * * *", cmdTarget)
	must(t, w.os.SetCronCursor(ctx, j.ID, w.prod, time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)))
	// the panel was down from 09:00 to 10:02: twelve slots missed, one run
	w.clock = time.Date(2026, 10, 26, 10, 2, 10, 0, time.UTC)
	w.m.Evaluate(ctx, w.clock)
	w.m.Evaluate(ctx, w.clock.Add(time.Minute))
	rs := w.runs(t, j.ID)
	if len(rs) != 1 || rs[0].Trigger != store.TriggerCatchup || !rs[0].ScheduledAt.Equal(time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("catch-up: %+v", rs)
	}
}

func TestPausedJobsDoNotCatchUp(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.clock = time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)
	j := w.job(t, "hourly", "@hourly", cmdTarget)
	must(t, w.os.SetProjectCapability(ctx, w.project, core.CapabilityCron, false, "", time.Time{}))
	for _, h := range []int{10, 11, 12} {
		w.clock = time.Date(2026, 10, 26, h, 0, 5, 0, time.UTC)
		w.m.Evaluate(ctx, w.clock)
	}
	if rs := w.runs(t, j.ID); len(rs) != 0 {
		t.Fatalf("ran while cron was off: %+v", rs)
	}
	must(t, w.os.SetProjectCapability(ctx, w.project, core.CapabilityCron, true, "", time.Time{}))
	w.clock = time.Date(2026, 10, 26, 12, 30, 0, 0, time.UTC)
	w.m.Evaluate(ctx, w.clock)
	if rs := w.runs(t, j.ID); len(rs) != 0 {
		t.Fatalf("caught up a slot missed while off: %+v", rs)
	}
	views, err := w.m.Jobs(ctx, w.org, w.project, "")
	must(t, err)
	if len(views) != 1 || views[0].NextRunAt == nil || !views[0].NextRunAt.Equal(time.Date(2026, 10, 26, 13, 0, 0, 0, time.UTC)) || views[0].PausedReason != "" {
		t.Fatalf("view: %+v", views)
	}
}

func TestCommandRunLogIsRedacted(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.agents.output = "using token hunter22-secret now\n"
	j := w.job(t, "cleanup", "0 3 * * *", cmdTarget)
	run, err := w.m.RunNow(ctx, w.org, w.project, j.ID, "", "usr_a")
	must(t, err)
	if _, err := w.m.RunNow(ctx, w.org, w.project, j.ID, "", "usr_a"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("second run now: %v", err)
	}
	w.m.Dispatch(ctx)
	r := w.wait(t, j.ID, store.RunSucceeded)
	if r.ID != run.ID || r.ExitCode == nil || *r.ExitCode != 0 || r.NodeID != "nod_1" || r.TriggeredBy != "usr_a" {
		t.Fatalf("run: %+v", r)
	}
	log, err := w.m.RunLog(ctx, w.org, w.project, r.ID)
	must(t, err)
	if strings.Contains(string(log), "hunter22") || !strings.Contains(string(log), "using token *** now") {
		t.Fatalf("log not redacted: %q", log)
	}
	jr := w.agents.jobs[0]
	if jr.GetRunId() != r.ID || strings.Join(jr.GetContainer().GetCommand(), " ") != "node cleanup.js" || jr.GetTimeoutSeconds() != 3600 {
		t.Fatalf("RunJob: %+v", jr)
	}
}

func TestFailingCommand(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.agents.exit = 2
	j := w.job(t, "fail", "0 3 * * *", cmdTarget)
	_, err := w.m.RunNow(ctx, w.org, w.project, j.ID, "", "usr_a")
	must(t, err)
	w.m.Dispatch(ctx)
	r := w.wait(t, j.ID, store.RunFailed)
	if r.ExitCode == nil || *r.ExitCode != 2 || r.Error != "exited with code 2" {
		t.Fatalf("run: %+v", r)
	}
}

func TestCancelRunningJob(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.agents.block = true
	j := w.job(t, "long", "0 3 * * *", cmdTarget)
	run, err := w.m.RunNow(ctx, w.org, w.project, j.ID, "", "usr_a")
	must(t, err)
	w.m.Dispatch(ctx)
	<-w.agents.started
	w.wait(t, j.ID, store.RunRunning)
	if _, err := w.m.CancelRun(ctx, w.org, w.project, run.ID); err != nil {
		t.Fatal(err)
	}
	r := w.wait(t, j.ID, store.RunCancelled)
	if len(w.agents.cancelled) != 1 || w.agents.cancelled[0] != run.ID || r.FinishedAt.IsZero() {
		t.Fatalf("cancel: %+v %v", r, w.agents.cancelled)
	}
	if _, err := w.m.CancelRun(ctx, w.org, w.project, run.ID); err == nil {
		t.Fatal("cancelled a finished run")
	}
}

func TestConcurrencyPerProject(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.agents.block = true
	var ids []string
	for _, n := range []string{"a", "b", "c", "d"} {
		j := w.job(t, n, "0 3 * * *", cmdTarget)
		_, err := w.m.RunNow(ctx, w.org, w.project, j.ID, "", "usr_a")
		must(t, err)
		ids = append(ids, j.ID)
	}
	w.m.Dispatch(ctx)
	for range 3 {
		<-w.agents.started
	}
	time.Sleep(50 * time.Millisecond)
	queued := 0
	for _, id := range ids {
		if w.runs(t, id)[0].Status == store.RunQueued {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("queued = %d, want 1 (3 at once)", queued)
	}
	w.m.cancelWhere(func(*activeRun) bool { return true }, "test", 5*time.Second)
}

func TestHTTPJobIsSigned(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	j := w.job(t, "digest", "*/15 * * * *", Target{Kind: "http", Path: "/api/cron/digest"})
	_, err := w.m.RunNow(ctx, w.org, w.project, j.ID, "", "usr_a")
	must(t, err)
	w.m.Dispatch(ctx)
	r := w.wait(t, j.ID, store.RunSucceeded)
	if r.HTTPStatus == nil || *r.HTTPStatus != 200 {
		t.Fatalf("run: %+v", r)
	}
	inv := w.agents.invokes[0]
	if inv.GetBackendAddr() != "127.0.0.1:30001" || inv.GetMethod() != "POST" || inv.GetPath() != "/api/cron/digest" {
		t.Fatalf("invoke: %+v", inv)
	}
	h := inv.GetHeaders()
	if h["Berth-Source"] != "cron" || h["Berth-Cron"] != "digest" || h["Berth-Message-Id"] != r.ID || h["Content-Type"] != "application/json" {
		t.Fatalf("headers: %v", h)
	}
	var body struct {
		Cron          string `json:"cron"`
		ScheduledTime int64  `json:"scheduledTime"`
		Name          string `json:"name"`
	}
	must(t, json.Unmarshal(inv.GetBody(), &body))
	if body.Cron != "*/15 * * * *" || body.Name != "digest" || body.ScheduledTime == 0 {
		t.Fatalf("body: %s", inv.GetBody())
	}
	// verify the signature the way a receiver does, with the container's BERTH_SIGNING_SECRET
	secret, err := envsecrets.Get(ctx, w.m.Box, w.os, w.prod, store.SecretSigning)
	must(t, err)
	ts, v1, _ := strings.Cut(strings.TrimPrefix(h["Berth-Signature"], "t="), ",v1=")
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(ts + "."))
	mac.Write(inv.GetBody())
	if hex.EncodeToString(mac.Sum(nil)) != v1 {
		t.Fatalf("signature does not verify: %s", h["Berth-Signature"])
	}
	// a non-2xx answer is a failed run, not retried
	w.agents.status = 500
	_, err = w.m.RunNow(ctx, w.org, w.project, j.ID, "", "usr_a")
	must(t, err)
	w.m.Dispatch(ctx)
	r = w.wait(t, j.ID, store.RunFailed)
	if r.Error != "HTTP 500" || len(w.agents.invokes) != 2 {
		t.Fatalf("500: %+v", r)
	}
}

func TestVercelJobUsesCronSecret(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.m.Box = fakeBox{vars: map[string]string{"CRON_SECRET": "users-own-secret"}}
	cfg, err := berthjson.ParseVercel([]byte(`{"crons":[{"path":"/api/cron","schedule":"0 5 * * *"}]}`))
	must(t, err)
	jobs, err := w.os.SyncFileCronJobs(ctx, w.svc.ID, w.prod, cfg.Source, cfg.Crons, w.clock)
	must(t, err)
	_, err = w.m.RunNow(ctx, w.org, w.project, jobs[0].ID, "", "")
	must(t, err)
	w.m.Dispatch(ctx)
	w.wait(t, jobs[0].ID, store.RunSucceeded)
	inv := w.agents.invokes[0]
	if inv.GetMethod() != "GET" || len(inv.GetBody()) != 0 || inv.GetHeaders()["Authorization"] != "Bearer users-own-secret" {
		t.Fatalf("vercel invoke: %+v", inv)
	}
	if _, _, err := w.m.UpdateJob(ctx, w.org, w.project, jobs[0].ID, JobInput{Schedule: new("@daily")}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("file job edited: %v", err)
	}
}

func TestStatefulServiceWithVolumesRefusesCommandJobs(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	db := &core.Service{ID: "svc_db", ProjectID: w.project, Name: "db", Slug: "db", Port: 5432, Stateful: true,
		Volumes: []core.Volume{{Name: "data", MountPath: "/data"}}, Source: core.Source{Type: core.SourceImage, Image: "pg"}}
	must(t, w.os.CreateService(ctx, db))
	_, err := w.m.CreateJob(ctx, w.org, w.project, JobInput{ServiceID: db.ID, Name: new("x"), Schedule: new("@daily"), Target: &cmdTarget}, "")
	var e *Error
	if !errors.As(err, &e) || e.Status != 422 || e.Field != "target.kind" || !strings.Contains(e.Message, "HTTP job") {
		t.Fatalf("want 422 target.kind, got %v", err)
	}
	if _, err := w.m.CreateJob(ctx, w.org, w.project, JobInput{ServiceID: db.ID, Name: new("x"), Schedule: new("@daily"), Target: &Target{Kind: "http", Path: "/x"}}, ""); err != nil {
		t.Fatalf("HTTP job on a stateful service: %v", err)
	}
}

func TestValidationAndQuota(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	cases := []struct {
		in    JobInput
		field string
	}{
		{JobInput{ServiceID: w.svc.ID, Name: new("x"), Schedule: new("61 * * * *"), Target: &cmdTarget}, "schedule"},
		{JobInput{ServiceID: w.svc.ID, Name: new("bad name"), Schedule: new("@daily"), Target: &cmdTarget}, "name"},
		{JobInput{ServiceID: w.svc.ID, Name: new("x"), Schedule: new("@daily"), Target: &Target{Kind: "command"}}, "target.command"},
		{JobInput{ServiceID: w.svc.ID, Name: new("x"), Schedule: new("@daily"), Target: &Target{Kind: "http", Path: "nope"}}, "target.path"},
		{JobInput{ServiceID: "svc_other", Name: new("x"), Schedule: new("@daily"), Target: &cmdTarget}, "service_id"},
	}
	for _, c := range cases {
		_, err := w.m.CreateJob(ctx, w.org, w.project, c.in, "")
		var e *Error
		if !errors.As(err, &e) || e.Field != c.field {
			t.Fatalf("%+v: want field %s, got %v", c.in, c.field, err)
		}
	}
	for i := range MaxJobsPerProject {
		w.job(t, "j"+string(rune('a'+i)), "@daily", cmdTarget)
	}
	_, err := w.m.CreateJob(ctx, w.org, w.project, JobInput{ServiceID: w.svc.ID, Name: new("one-more"), Schedule: new("@daily"), Target: &cmdTarget}, "")
	if !errors.Is(err, errQuota) {
		t.Fatalf("quota: %v", err)
	}
	must(t, w.os.SetProjectCapability(ctx, w.project, core.CapabilityCron, false, "", time.Time{}))
	if _, err := w.m.CreateJob(ctx, w.org, w.project, JobInput{}, ""); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled: %v", err)
	}
	if l, err := w.m.Jobs(ctx, w.org, w.project, ""); err != nil || len(l) != MaxJobsPerProject || l[0].PausedReason != PausedCapability {
		t.Fatalf("list while off: %d %v", len(l), err)
	}
}

func TestDeploymentFinishedAppliesFileJobs(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	cfg, err := berthjson.ParseBerth([]byte(`{"crons":[{"name":"cleanup","schedule":"0 3 * * *","command":["node","c.js"]}]}`))
	must(t, err)
	b, _ := json.Marshal(cfg)
	must(t, w.os.SetDeploymentJobConfig(ctx, "dep_1", b))
	w.m.DeploymentFinished(w.org, core.Deployment{ID: "dep_1"}, *w.svc, core.Environment{ID: w.prod}, core.DeployLive, "")
	l, err := w.m.Jobs(ctx, w.org, w.project, "")
	must(t, err)
	if len(l) != 1 || l[0].Source != "berth.json" || l[0].EnvironmentID != w.prod || l[0].Target.Command[1] != "c.js" {
		t.Fatalf("file jobs: %+v", l)
	}
	// a later deployment without crons removes them; one that declared nothing leaves them
	must(t, w.os.CreateDeployment(ctx, &core.Deployment{ID: "dep_2", ServiceID: w.svc.ID, EnvironmentID: w.prod, Status: core.DeployLive}))
	w.m.DeploymentFinished(w.org, core.Deployment{ID: "dep_2"}, *w.svc, core.Environment{ID: w.prod}, core.DeployLive, "")
	if l, _ := w.m.Jobs(ctx, w.org, w.project, ""); len(l) != 1 {
		t.Fatal("a deployment that declared nothing changed the jobs")
	}
	must(t, w.os.SetDeploymentJobConfig(ctx, "dep_2", []byte(`{"source":"berth.json","crons":[]}`)))
	w.m.DeploymentFinished(w.org, core.Deployment{ID: "dep_2"}, *w.svc, core.Environment{ID: w.prod}, core.DeployLive, "")
	if l, _ := w.m.Jobs(ctx, w.org, w.project, ""); len(l) != 0 {
		t.Fatalf("jobs not removed: %+v", l)
	}
}

func TestOnHelloRemovesUnknownJobContainers(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.agents.block = true
	j := w.job(t, "long", "0 3 * * *", cmdTarget)
	run, err := w.m.RunNow(ctx, w.org, w.project, j.ID, "", "")
	must(t, err)
	w.m.Dispatch(ctx)
	<-w.agents.started
	w.m.OnHello(ctx, "nod_1", &agentpb.Hello{Jobs: []*agentpb.RunningJob{{RunId: run.ID}, {RunId: "run_stale", OrgId: w.org}}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		w.orch.mu.Lock()
		n := len(w.orch.removed)
		w.orch.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.orch.mu.Lock()
	removed := append([]string(nil), w.orch.removed...)
	w.orch.mu.Unlock()
	if len(removed) != 1 || removed[0] != "nod_1/run_stale" {
		t.Fatalf("removed: %v", removed)
	}
	// deleting the service cancels its runs
	_, _ = w.m.ServiceDeleting(ctx, w.os, w.svc)
	w.wait(t, j.ID, store.RunCancelled)
}

func TestPreviewFileJobsKeepExplicitOptIn(t *testing.T) {
	for _, tc := range []struct {
		name, source, body string
		want               int
	}{
		{"default", "berth.json", `{"crons":[{"name":"cleanup","schedule":"* * * * *","command":["node","c.js"]}]}`, 0},
		{"disabled", "berth.json", `{"crons":[{"name":"cleanup","schedule":"* * * * *","command":["node","c.js"],"previews":false}]}`, 0},
		{"enabled", "berth.json", `{"crons":[{"name":"cleanup","schedule":"* * * * *","command":["node","c.js"],"previews":true}]}`, 1},
		{"vercel", "vercel.json", `{"crons":[{"path":"/api/cron","schedule":"* * * * *"}]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			preview := &core.Environment{ID: "env_preview", ProjectID: w.project, Name: "pr-1", Kind: core.EnvPreview, Status: core.EnvActive}
			must(t, w.os.CreateEnvironment(ctx, preview))
			dep := &core.Deployment{ID: "dep_preview", ServiceID: w.svc.ID, EnvironmentID: preview.ID, Status: core.DeployLive, Image: "app:preview", CreatedAt: w.clock}
			must(t, w.os.CreateDeployment(ctx, dep))
			cfg, err := berthjson.ParseBerth([]byte(tc.body))
			if tc.source == "vercel.json" {
				cfg, err = berthjson.ParseVercel([]byte(tc.body))
			}
			must(t, err)
			body, err := json.Marshal(cfg)
			must(t, err)
			must(t, w.os.SetDeploymentJobConfig(ctx, dep.ID, body))
			w.m.DeploymentFinished(w.org, *dep, *w.svc, *preview, core.DeployLive, "")
			jobs, err := w.m.Jobs(ctx, w.org, w.project, "preview")
			must(t, err)
			if len(jobs) != tc.want {
				t.Fatalf("preview jobs: got %d want %d", len(jobs), tc.want)
			}
			w.clock = w.clock.Add(time.Minute)
			w.m.Evaluate(ctx, w.clock)
			stored, err := w.os.CronJobs(ctx, w.project)
			must(t, err)
			if len(stored) != 1 {
				t.Fatalf("missing stored declaration: %+v", stored)
			}
			runs, err := w.os.CronRuns(ctx, stored[0].ID, "", 10)
			must(t, err)
			if len(runs) != tc.want {
				t.Fatalf("preview scheduled runs: got %d want %d", len(runs), tc.want)
			}
		})
	}
}

func TestRecoverLegacyRunReportsUnknownWithoutReplaying(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	j := w.job(t, "x", "0 3 * * *", cmdTarget)
	r := &store.CronRun{JobID: j.ID, EnvironmentID: w.prod, Trigger: "schedule", Status: store.RunRunning, NodeID: "nod_1"}
	must(t, w.os.CreateCronRun(ctx, r, time.Time{}))
	w.m.Recover(ctx)
	got, err := w.os.CronRun(ctx, r.ID)
	must(t, err)
	if got.Status != store.RunResultUnknown || !strings.Contains(got.Error, "will not be sent again") || len(w.orch.queued) != 0 {
		t.Fatalf("recover: %+v %v", got, w.orch.queued)
	}
}

func TestWrapperInjectsPlatformSecrets(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	inner := newAgents()
	wr := AgentsWrapper{Inner: inner, Manager: w.m}
	var seen *agentpb.RunContainer
	rec := &recorder{fakeAgents: inner, onRun: func(c *agentpb.RunContainer) { seen = c }}
	wr.Inner = rec
	labels := map[string]string{"berth.org": w.org, "berth.env": w.prod, "berth.service": w.svc.ID}
	_, err := wr.Send(ctx, "nod_1", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{Labels: labels, Env: map[string]string{"CRON_SECRET": "mine"}}}})
	must(t, err)
	if seen.GetEnv()[store.SecretSigning] == "" || seen.GetEnv()["CRON_SECRET"] != "mine" || len(seen.GetRedact()) != 1 {
		t.Fatalf("injected: %v redact %d", seen.GetEnv(), len(seen.GetRedact()))
	}
	_, err = wr.Send(ctx, "nod_1", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{RunId: "x", Container: &agentpb.RunContainer{Labels: labels}}}})
	must(t, err)
	if seen.GetEnv()["CRON_SECRET"] == "" || len(seen.GetRedact()) != 2 {
		t.Fatalf("job injected: %v", seen.GetEnv())
	}
	// cron off: nothing
	must(t, w.os.SetProjectCapability(ctx, w.project, core.CapabilityCron, false, "", time.Time{}))
	_, err = wr.Send(ctx, "nod_1", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{Labels: labels}}})
	must(t, err)
	if len(seen.GetEnv()) != 0 {
		t.Fatalf("injected with cron off: %v", seen.GetEnv())
	}
}

type recorder struct {
	*fakeAgents
	onRun func(*agentpb.RunContainer)
}

func (r *recorder) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if c := cmd.GetRun(); c != nil {
		r.onRun(c)
	}
	if c := cmd.GetRunJob(); c != nil {
		r.onRun(c.GetContainer())
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

func TestSharedPreviewScheduleKeepsCursorAcrossTargetChanges(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	for _, id := range []string{"pr1", "pr2"} {
		must(t, w.os.CreateEnvironment(ctx, &core.Environment{ID: id, ProjectID: w.project, Kind: core.EnvPreview, Name: id, Status: core.EnvActive}))
		must(t, w.os.CreateDeployment(ctx, &core.Deployment{ID: "deploy-" + id, ServiceID: w.svc.ID, EnvironmentID: id, Status: core.DeployLive, Image: "app:1", CreatedAt: w.clock}))
	}
	j, err := w.m.CreateJob(ctx, w.org, w.project, JobInput{EnvironmentID: "preview", ServiceID: w.svc.ID, Name: new("shared"), Schedule: new("* * * * *"), Target: &cmdTarget}, "usr_a")
	must(t, err)
	w.clock = w.clock.Add(time.Minute)
	w.m.Evaluate(ctx, w.clock)
	runs, err := w.os.CronRuns(ctx, j.ID, "", 20)
	must(t, err)
	if len(runs) != 1 || runs[0].EnvironmentID != "pr1" {
		t.Fatalf("preview fanout: %+v", runs)
	}
	first := runs[0]
	first.Status = store.RunSucceeded
	first.FinishedAt = w.clock
	must(t, w.os.UpdateCronRun(ctx, &first, store.RunQueued))
	must(t, w.os.UpdateEnvironmentStatus(ctx, "pr1", core.EnvActive, core.EnvDeleted, "", w.clock))
	w.m.Evaluate(ctx, w.clock)
	runs, err = w.os.CronRuns(ctx, j.ID, "", 20)
	must(t, err)
	if len(runs) != 1 {
		t.Fatal("target switch replayed same minute")
	}
	w.clock = w.clock.Add(time.Minute)
	w.m.Evaluate(ctx, w.clock)
	runs, err = w.os.CronRuns(ctx, j.ID, "", 20)
	must(t, err)
	if len(runs) != 2 || runs[0].EnvironmentID != "pr2" {
		t.Fatalf("target did not switch: %+v", runs)
	}
	views, err := w.m.Runs(ctx, w.org, w.project, j.ID, "preview", 20)
	must(t, err)
	if len(views) != 2 {
		t.Fatal("shared history lost old preview")
	}
	// No live preview advances the same scope cursor without executing or catching up later.
	last := runs[0]
	last.Status = store.RunSucceeded
	last.FinishedAt = w.clock
	must(t, w.os.UpdateCronRun(ctx, &last, store.RunQueued))
	must(t, w.os.UpdateEnvironmentStatus(ctx, "pr2", core.EnvActive, core.EnvSleeping, "", w.clock))
	w.clock = w.clock.Add(time.Minute)
	w.m.Evaluate(ctx, w.clock)
	must(t, w.os.UpdateEnvironmentStatus(ctx, "pr2", core.EnvSleeping, core.EnvActive, "", w.clock))
	w.m.Evaluate(ctx, w.clock)
	runs, err = w.os.CronRuns(ctx, j.ID, "", 20)
	must(t, err)
	if len(runs) != 2 {
		t.Fatal("paused slot replayed")
	}
}

// Connected: every node of this fake is connected (what an Agents without the method meant before).
func (*fakeAgents) Connected(string) bool { return true }

// A paused service's jobs neither run on schedule nor by hand, say why, and do not catch up on
// the slots missed once it is resumed.
func TestPausedServiceJobsDoNotRun(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.clock = time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)
	j := w.job(t, "hourly", "@hourly", cmdTarget)
	must(t, w.os.SetServicePaused(ctx, w.svc.ID, w.clock))
	for _, h := range []int{10, 11} {
		w.clock = time.Date(2026, 10, 26, h, 0, 5, 0, time.UTC)
		w.m.Evaluate(ctx, w.clock)
	}
	if rs := w.runs(t, j.ID); len(rs) != 0 {
		t.Fatalf("ran while the service was paused: %+v", rs)
	}
	views, err := w.m.Jobs(ctx, w.org, w.project, "")
	must(t, err)
	if len(views) != 1 || views[0].PausedReason != PausedService {
		t.Fatalf("view: %+v", views)
	}
	if _, err := w.m.RunNow(ctx, w.org, w.project, j.ID, "", "usr_a"); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("run now: %v", err)
	}

	must(t, w.os.SetServicePaused(ctx, w.svc.ID, time.Time{}))
	w.clock = time.Date(2026, 10, 26, 11, 30, 0, 0, time.UTC)
	w.m.Evaluate(ctx, w.clock)
	if rs := w.runs(t, j.ID); len(rs) != 0 {
		t.Fatalf("caught up a slot missed while paused: %+v", rs)
	}
	if views, err = w.m.Jobs(ctx, w.org, w.project, ""); err != nil || len(views) != 1 || views[0].PausedReason != "" {
		t.Fatalf("view after the resume: %+v %v", views, err)
	}
}
