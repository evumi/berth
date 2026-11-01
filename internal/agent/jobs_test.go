package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// fakeJobs is a fakeRuntime that also runs jobs: it prints lines, then exits with exit, or
// blocks until cancelled when block is set.
type fakeJobs struct {
	*fakeRuntime
	lines   []string
	exit    int32
	block   bool
	managed []*agentpb.RunningContainer

	mu      sync.Mutex
	got     []*agentpb.RunJob
	removed []string
}

func (f *fakeJobs) ListManaged(ctx context.Context) ([]*agentpb.RunningContainer, error) {
	if f.managed != nil {
		return f.managed, nil
	}
	return f.fakeRuntime.ListManaged(ctx)
}

func (f *fakeJobs) RunJob(ctx context.Context, req *agentpb.RunJob, cancel <-chan struct{}, emit func(docker.LogLine)) (*agentpb.RunJobResult, error) {
	f.mu.Lock()
	f.got = append(f.got, req)
	f.mu.Unlock()
	for _, l := range f.lines {
		emit(docker.LogLine{Data: []byte(l + "\n")})
	}
	if f.block {
		select {
		case <-cancel:
			return &agentpb.RunJobResult{ContainerId: "cj", ExitCode: -1, Cancelled: true}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, fmt.Errorf("never cancelled")
		}
	}
	return &agentpb.RunJobResult{ContainerId: "cj", ExitCode: f.exit}, nil
}

func (f *fakeJobs) RemoveJob(_ context.Context, runID string) error {
	f.mu.Lock()
	f.removed = append(f.removed, runID)
	f.mu.Unlock()
	return nil
}

func (f *fakeJobs) ListJobs(context.Context) ([]*agentpb.RunningJob, error) {
	return []*agentpb.RunningJob{{RunId: "run_a", ContainerId: "cj", State: "running"}}, nil
}

func jobDispatcher(t *testing.T, rt *fakeJobs, s *sink) *dispatcher {
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	d.rt = rt
	d.jobSem = make(chan struct{}, 4)
	d.httpSem = make(chan struct{}, 4)
	return d
}

func jobMsg(id, run string) *agentpb.PanelMessage {
	return &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{
		RunId: run, TimeoutSeconds: 60,
		Container: &agentpb.RunContainer{Image: "x", Command: []string{"sh"}, Env: map[string]string{"DB_PASSWORD": "correct-horse", "PORT": "8080"}, Redact: []string{"extra-secret-1"}},
	}}}
}

type fakeRecoverableJobs struct {
	*fakeJobs
	queries int
	org     string
}

func (f *fakeRecoverableJobs) InspectJob(_ context.Context, run, org string) (*agentpb.JobStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries++
	f.org = org
	if f.queries == 1 {
		return &agentpb.JobStatus{State: "running"}, nil
	}
	return &agentpb.JobStatus{State: "completed", Result: &agentpb.RunJobResult{ExitCode: 7}}, nil
}
func (f *fakeRecoverableJobs) CancelJob(_ context.Context, run, org string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.org = org
	return nil
}
func (f *fakeRecoverableJobs) RemoveJobScoped(_ context.Context, run, org string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.org = org
	f.removed = append(f.removed, run)
	return nil
}

func TestInspectJobBypassesResultCache(t *testing.T) {
	f := &fakeRecoverableJobs{fakeJobs: &fakeJobs{fakeRuntime: &fakeRuntime{}}}
	s := newSink()
	d := jobDispatcher(t, f.fakeJobs, s)
	d.rt = f
	msg := &agentpb.PanelMessage{RequestId: "same-inspect", Cmd: &agentpb.PanelMessage_InspectJob{InspectJob: &agentpb.InspectJob{RunId: "run_a", OrgId: "org_a"}}}
	d.handle(t.Context(), t.Context(), msg)
	if first := s.nextResult(t, "same-inspect"); first.GetJobStatus().GetState() != "running" {
		t.Fatalf("first=%v", first)
	}
	d.handle(t.Context(), t.Context(), msg)
	if second := s.nextResult(t, "same-inspect"); second.GetJobStatus().GetState() != "completed" || second.GetJobStatus().GetResult().GetExitCode() != 7 {
		t.Fatalf("stale status=%v", second)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queries != 2 || f.org != "org_a" {
		t.Fatalf("queries=%d org=%q", f.queries, f.org)
	}
}

func TestJobMutationsCarryOrg(t *testing.T) {
	f := &fakeRecoverableJobs{fakeJobs: &fakeJobs{fakeRuntime: &fakeRuntime{}}}
	s := newSink()
	d := jobDispatcher(t, f.fakeJobs, s)
	d.rt = f
	d.handle(t.Context(), t.Context(), &agentpb.PanelMessage{RequestId: "cancel-scoped", Cmd: &agentpb.PanelMessage_CancelJob{CancelJob: &agentpb.CancelJob{RunId: "run_a", OrgId: "org_a"}}})
	if res := s.nextResult(t, "cancel-scoped"); !res.GetOk() {
		t.Fatal(res)
	}
	f.mu.Lock()
	got := f.org
	f.mu.Unlock()
	if got != "org_a" {
		t.Fatalf("cancel org=%q", got)
	}
	d.handle(t.Context(), t.Context(), &agentpb.PanelMessage{RequestId: "remove-scoped", Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{JobRunId: "run_a", OrgId: "org_b"}}})
	if res := s.nextResult(t, "remove-scoped"); !res.GetOk() {
		t.Fatal(res)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.org != "org_b" || len(f.removed) != 1 {
		t.Fatalf("remove org=%q removed=%v", f.org, f.removed)
	}
}

func TestRunJobStreamsRedactedOutput(t *testing.T) {
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, lines: []string{"pw=correct-horse", "x=extra-secret-1 port 8080 redis 6379 production info"}, exit: 3}
	s := newSink()
	d := jobDispatcher(t, rt, s)
	msg := jobMsg("r1", "run_a")
	msg.GetRunJob().Container.Env["REDIS_PORT"] = "6379"
	msg.GetRunJob().Container.Env["NODE_ENV"] = "production"
	msg.GetRunJob().Container.Env["LOG_LEVEL"] = "info"
	d.handle(context.Background(), context.Background(), msg)
	res := s.nextResult(t, "r1")
	if !res.GetOk() || res.GetRunJob().GetExitCode() != 3 {
		t.Fatalf("result %+v", res)
	}
	logs, eof := s.logs("r1")
	if !eof || strings.Contains(logs, "correct-horse") || strings.Contains(logs, "extra-secret-1") {
		t.Fatalf("logs %q eof %v", logs, eof)
	}
	if !strings.Contains(logs, "pw=***") || !strings.Contains(logs, "port 8080 redis 6379 production info") {
		t.Fatalf("logs %q", logs)
	}
	for _, m := range s.msgs {
		if l := m.GetLog(); l != nil && l.GetKind() != agentpb.LogKind_LOG_KIND_JOB {
			t.Fatalf("kind %v", l.GetKind())
		}
	}
}

func TestRunJobCancel(t *testing.T) {
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, block: true}
	s := newSink()
	d := jobDispatcher(t, rt, s)
	d.handle(context.Background(), context.Background(), jobMsg("r1", "run_b"))
	time.Sleep(50 * time.Millisecond)
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "c1", Cmd: &agentpb.PanelMessage_CancelJob{CancelJob: &agentpb.CancelJob{RunId: "run_b"}}})
	if r := s.nextResult(t, "c1"); !r.GetOk() {
		t.Fatalf("cancel %+v", r)
	}
	res := s.nextResult(t, "r1")
	if !res.GetOk() || !res.GetRunJob().GetCancelled() {
		t.Fatalf("result %+v", res)
	}
}

func TestCancelBeforeRunJob(t *testing.T) {
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, block: true}
	s := newSink()
	d := jobDispatcher(t, rt, s)
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "c1", Cmd: &agentpb.PanelMessage_CancelJob{CancelJob: &agentpb.CancelJob{RunId: "run_c"}}})
	s.nextResult(t, "c1")
	d.handle(context.Background(), context.Background(), jobMsg("r1", "run_c"))
	res := s.nextResult(t, "r1")
	if !res.GetRunJob().GetCancelled() || len(rt.got) != 0 {
		t.Fatalf("result %+v, runs %d", res, len(rt.got))
	}
}

func TestRunJobOutputCapped(t *testing.T) {
	lines := make([]string, jobMaxLines+500)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i)
	}
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, lines: lines}
	s := newSink()
	d := jobDispatcher(t, rt, s)
	d.handle(context.Background(), context.Background(), jobMsg("r1", "run_d"))
	res := s.nextResult(t, "r1")
	if got := res.GetRunJob().GetLinesOmitted(); got != 300 {
		t.Fatalf("omitted %d", got)
	}
	logs, _ := s.logs("r1")
	if !strings.Contains(logs, "… 300 lines omitted; the last 200 lines:") || !strings.Contains(logs, fmt.Sprintf("line %d\n", len(lines)-1)) || strings.Contains(logs, fmt.Sprintf("line %d\n", jobMaxLines+10)) {
		t.Fatalf("capping wrong (%d bytes)", len(logs))
	}
}

func TestRunJobUnsupported(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	d.handle(context.Background(), context.Background(), jobMsg("r1", "run_e"))
	if r := s.nextResult(t, "r1"); r.GetOk() || !strings.Contains(r.GetError(), "not available") {
		t.Fatalf("%+v", r)
	}
}

func TestRemoveJobByRunID(t *testing.T) {
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{}}
	s := newSink()
	d := jobDispatcher(t, rt, s)
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "x1", Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{JobRunId: "run_f"}}})
	if r := s.nextResult(t, "x1"); !r.GetOk() {
		t.Fatalf("%+v", r)
	}
	if len(rt.removed) != 1 || rt.removed[0] != "run_f" {
		t.Fatalf("removed %v", rt.removed)
	}
	// a RunJob of the removed run that arrives later is cancelled before it starts (and the
	// runtime refuses it too)
	d.handle(context.Background(), context.Background(), jobMsg("r2", "run_f"))
	if r := s.nextResult(t, "r2"); !r.GetRunJob().GetCancelled() {
		t.Fatalf("%+v", r)
	}
}

func TestInvokeHTTPGuardAndRedaction(t *testing.T) {
	var gotHeader, gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader, gotMethod, gotPath = r.Header.Get("Berth-Signature"), r.Method, r.URL.RequestURI()
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		w.WriteHeader(418)
		fmt.Fprintf(w, "echo %s and %s %s", r.Header.Get("Authorization"), "container-secret-xyz", strings.Repeat("a", 5000))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{secrets: []string{"container-secret-xyz"}}, managed: []*agentpb.RunningContainer{
		{InstanceId: "ins_a", ContainerId: "c1", State: "running", BackendAddr: addr},
		{InstanceId: "ins_b", ContainerId: "c2", State: "exited", BackendAddr: "127.0.0.1:1"},
	}}
	s := newSink()
	d := jobDispatcher(t, rt, s)
	call := func(id string, req *agentpb.InvokeHTTP) *agentpb.CommandResult {
		d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: req}})
		return s.nextResult(t, id)
	}
	res := call("i1", &agentpb.InvokeHTTP{BackendAddr: addr, Method: "POST", Path: "/api/cron?x=1",
		Headers: map[string]string{"Berth-Signature": "t=1,v1=ab", "Authorization": "Bearer cron-secret-123"}, Body: []byte("{}")})
	ir := res.GetInvokeHttp()
	if !res.GetOk() || ir.GetStatus() != 418 || gotHeader != "t=1,v1=ab" || gotMethod != "POST" || gotPath != "/api/cron?x=1" {
		t.Fatalf("%+v %q %q %q", res, gotHeader, gotMethod, gotPath)
	}
	snip := string(ir.GetBodySnippet())
	if len(snip) > 4096 || strings.Contains(snip, "cron-secret-123") || strings.Contains(snip, "container-secret-xyz") || !strings.HasPrefix(snip, "echo *** and ***") {
		t.Fatalf("snippet %q", snip[:60])
	}
	// redirects are not followed
	if r := call("i2", &agentpb.InvokeHTTP{BackendAddr: addr, Method: "GET", Path: "/redirect"}); r.GetInvokeHttp().GetStatus() != http.StatusFound {
		t.Fatalf("%+v", r)
	}
	for i, bad := range []*agentpb.InvokeHTTP{
		{BackendAddr: "169.254.169.254:80", Method: "GET", Path: "/"}, // not an instance
		{BackendAddr: "127.0.0.1:1", Method: "GET", Path: "/"},        // an exited instance
		{BackendAddr: addr, Method: "CONNECT", Path: "/"},
		{BackendAddr: addr, Method: "GET", Path: "//evil.example/"},
		{BackendAddr: addr, Method: "GET", Path: "/a b"},
		{BackendAddr: addr, Method: "GET", Path: "http://x/"},
		{BackendAddr: addr, Method: "GET", Path: "/", Headers: map[string]string{"Host": "evil"}},
		{BackendAddr: addr, Method: "POST", Path: "/", Body: make([]byte, 2<<20)},
	} {
		if r := call(fmt.Sprintf("b%d", i), bad); r.GetOk() {
			t.Fatalf("case %d accepted: %+v", i, r)
		}
	}
}

func TestInvokeHTTPTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	addr := strings.TrimPrefix(srv.URL, "http://")
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, managed: []*agentpb.RunningContainer{{InstanceId: "i", ContainerId: "c", State: "running", BackendAddr: addr}}}
	s := newSink()
	d := jobDispatcher(t, rt, s)
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "t1", Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTP{BackendAddr: addr, Method: "GET", Path: "/", TimeoutMs: 100}}})
	r := s.nextResult(t, "t1")
	if !r.GetOk() || r.GetInvokeHttp().GetStatus() != 0 || !strings.Contains(r.GetInvokeHttp().GetError(), "no response within") {
		t.Fatalf("%+v", r)
	}
}
