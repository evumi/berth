package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
)

type sink struct {
	mu    sync.Mutex
	msgs  []*agentpb.AgentMessage
	taken map[*agentpb.AgentMessage]bool
}

func newSink() *sink { return &sink{} }

func (s *sink) send(_ context.Context, m *agentpb.AgentMessage) bool {
	s.mu.Lock()
	s.msgs = append(s.msgs, m)
	s.mu.Unlock()
	return true
}

// nextResult returns the next not yet returned result for id.
func (s *sink) nextResult(t *testing.T, id string) *agentpb.CommandResult {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		if s.taken == nil {
			s.taken = map[*agentpb.AgentMessage]bool{}
		}
		for _, m := range s.msgs {
			if r := m.GetResult(); r != nil && r.GetRequestId() == id && !s.taken[m] {
				s.taken[m] = true
				s.mu.Unlock()
				return r
			}
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no result for %s", id)
	return nil
}

func (s *sink) logs(id string) (data string, eof bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, m := range s.msgs {
		if l := m.GetLog(); l != nil && l.GetStreamId() == id {
			b.Write(l.GetData())
			eof = eof || l.GetEof()
		}
	}
	return b.String(), eof
}

func newTestDispatcher(t *testing.T, rt *fakeRuntime, s *sink) *dispatcher {
	return &dispatcher{
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		rt:      rt,
		builder: fakeBuilder{},
		health:  &health.Checker{State: rt},
		routes:  &traefik.Writer{Dir: t.TempDir(), APIURL: "http://127.0.0.1:1"},
		mesh:    &mesh.Joiner{Exec: refuseExec{t}, TempDir: t.TempDir()},
		cache:   newResultCache(time.Minute),
		cmdSem:  make(chan struct{}, 2),
		logSem:  make(chan struct{}, 2),
		send:    s.send,
		streams: map[string]context.CancelFunc{},
	}
}

type refuseExec struct{ t *testing.T }

func (r refuseExec) Run(context.Context, string, []string, []string) ([]byte, error) {
	r.t.Error("tailscale must not run in this test")
	return nil, nil
}

func runMsg(id, inst string) *agentpb.PanelMessage {
	return &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{
		InstanceId: inst, Image: "x", Name: "berth-x-" + inst, Env: map[string]string{"DB_PASSWORD": "correct-horse"},
	}}}
}

func TestRunErrorPreservesPublicLogSettings(t *testing.T) {
	s := newSink()
	rt := &fakeRuntime{runErr: errors.New("listen :8080 production info credential=637912 encoded=" + base64.StdEncoding.EncodeToString([]byte("637912")))}
	d := newTestDispatcher(t, rt, s)
	msg := runMsg("public-settings", "i1")
	msg.GetRun().Env = map[string]string{
		"PORT": "8080", "NODE_ENV": "production", "LOG_LEVEL": "info", "PASSWORD": "637912",
	}
	ctx := context.Background()
	d.handle(ctx, ctx, msg)
	got := s.nextResult(t, "public-settings").GetError()
	if want := "listen :8080 production info credential=*** encoded=***"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestIdempotentByRequestID(t *testing.T) {
	rt := &fakeRuntime{runDelay: 100 * time.Millisecond}
	s := newSink()
	d := newTestDispatcher(t, rt, s)
	ctx := context.Background()
	// duplicate while running, then after finishing
	d.handle(ctx, ctx, runMsg("r1", "i1"))
	d.handle(ctx, ctx, runMsg("r1", "i1"))
	r1 := s.nextResult(t, "r1")
	r2 := s.nextResult(t, "r1")
	d.handle(ctx, ctx, runMsg("r1", "i1"))
	r3 := s.nextResult(t, "r1")
	if rt.runs.Load() != 1 {
		t.Fatalf("ran %d times", rt.runs.Load())
	}
	for _, r := range []*agentpb.CommandResult{r1, r2, r3} {
		if !r.GetOk() || r.GetRun().GetContainerId() != "c-i1" {
			t.Fatalf("result %+v", r)
		}
	}
	d.handle(ctx, ctx, runMsg("r2", "i1"))
	s.nextResult(t, "r2")
	if rt.runs.Load() != 2 {
		t.Fatal("new request id did not execute")
	}
}

func TestCacheExpiry(t *testing.T) {
	c := newResultCache(time.Minute)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	e, owner := c.begin("a")
	if !owner {
		t.Fatal("expected owner")
	}
	c.finish("a", e, &agentpb.CommandResult{Ok: true}, true)
	if _, owner := c.begin("a"); owner {
		t.Fatal("cached result not reused")
	}
	now = now.Add(2 * time.Minute)
	c.sweep()
	if c.len() != 0 {
		t.Fatal("not swept")
	}
	if _, owner := c.begin("a"); !owner {
		t.Fatal("expired entry reused")
	}
	// not kept: retried
	e, _ = c.begin("b")
	c.finish("b", e, &agentpb.CommandResult{}, false)
	if _, owner := c.begin("b"); !owner {
		t.Fatal("aborted entry reused")
	}
}

func TestBoundedConcurrency(t *testing.T) {
	rt := &fakeRuntime{runDelay: 150 * time.Millisecond}
	s := newSink()
	d := newTestDispatcher(t, rt, s) // cmdSem = 2
	ctx := context.Background()
	start := time.Now()
	for _, id := range []string{"a", "b", "c", "d"} {
		d.handle(ctx, ctx, runMsg(id, id))
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		s.nextResult(t, id)
	}
	if el := time.Since(start); el < 280*time.Millisecond {
		t.Fatalf("4 commands with 2 workers took %s", el)
	}
}

func TestErrorsAreRedacted(t *testing.T) {
	rt := &fakeRuntime{}
	s := newSink()
	d := newTestDispatcher(t, rt, s)
	ctx := context.Background()
	rt.runErr = errorString("create failed: env DB_PASSWORD=correct-horse invalid")
	d.handle(ctx, ctx, runMsg("e1", "i1"))
	r := s.nextResult(t, "e1")
	if r.GetOk() || strings.Contains(r.GetError(), "correct-horse") || !strings.Contains(r.GetError(), "***") {
		t.Fatalf("result %+v", r)
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "p1", Cmd: &agentpb.PanelMessage_Pull{Pull: &agentpb.PullImage{
		Image: "x", Auth: &agentpb.RegistryAuth{Username: "u", Password: "hunter2pass"},
	}}})
	r = s.nextResult(t, "p1")
	if strings.Contains(r.GetError(), "hunter2pass") {
		t.Fatalf("password leaked: %q", r.GetError())
	}
}

type revisionRuntime struct {
	*fakeRuntime
	verified bool
	image    string
	expected string
	err      error
}

func (r *revisionRuntime) VerifyImageRevision(_ context.Context, image, expected string) error {
	r.verified, r.image, r.expected = true, image, expected
	return r.err
}

func TestPullRevisionProof(t *testing.T) {
	const revision = "0123456789012345678901234567890123456789"
	image := "ghcr.io/example/app@sha256:" + strings.Repeat("a", 64)
	for _, tt := range []struct {
		name        string
		expected    string
		unsupported bool
		pullFailure bool
		verifyError error
		progress    bool
		wantOK      bool
		wantVerify  bool
	}{
		{name: "legacy runtime without expectation", unsupported: true, wantOK: true},
		{name: "unsupported verification", expected: revision, unsupported: true},
		{name: "verified", expected: revision, wantOK: true, wantVerify: true},
		{name: "verified with progress", expected: revision, progress: true, wantOK: true, wantVerify: true},
		{name: "verification failure redacted", expected: revision, verifyError: errorString("inspect failed hunter2pass"), wantVerify: true},
		{name: "pull failure skips verification", expected: revision, pullFailure: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := &fakeRuntime{pullEvents: []docker.PullEvent{}}
			if tt.pullFailure {
				base.pullEvents = nil
			}
			s := newSink()
			d := newTestDispatcher(t, base, s)
			rt := &revisionRuntime{fakeRuntime: base, err: tt.verifyError}
			if !tt.unsupported {
				d.rt = rt
			}
			msg := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Pull{Pull: &agentpb.PullImage{
				Image: image, ExpectedRevision: tt.expected, Progress: tt.progress,
				Auth: &agentpb.RegistryAuth{Password: "hunter2pass"},
			}}}
			result := d.run(t.Context(), "pull", msg)
			if result.GetOk() != tt.wantOK || rt.verified != tt.wantVerify {
				t.Fatalf("result=%v verified=%v", result, rt.verified)
			}
			if tt.wantVerify && (rt.image != image || rt.expected != revision) {
				t.Fatalf("verified wrong input: %q %q", rt.image, rt.expected)
			}
			if tt.wantOK && tt.expected != "" {
				if result.GetPull().GetVerifiedRevision() != revision {
					t.Fatalf("missing revision proof: %v", result)
				}
			} else if result.GetPull() != nil {
				t.Fatalf("unexpected proof: %v", result)
			}
			logs, eof := s.logs("pull")
			if strings.Contains(result.GetError()+logs, "hunter2pass") {
				t.Fatal("registry credential leaked")
			}
			if tt.progress && !eof {
				t.Fatal("missing progress EOF")
			}
		})
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

func TestBuildLogsRedacted(t *testing.T) {
	rt := &fakeRuntime{}
	s := newSink()
	d := newTestDispatcher(t, rt, s)
	ctx := context.Background()
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "b1", Cmd: &agentpb.PanelMessage_Build{Build: &agentpb.Build{
		Image: "berth/s:d", GitToken: "ghs_tokenvalue123", BuildSecrets: map[string]string{"NPM_TOKEN": "npm_abcdef"},
	}}})
	r := s.nextResult(t, "b1")
	if !r.GetOk() || r.GetBuild().GetImage() != "berth/s:d" {
		t.Fatalf("result %+v", r)
	}
	logs, eof := s.logs("b1")
	if !eof || strings.Contains(logs, "ghs_") || strings.Contains(logs, "tokenvalue") || strings.Contains(logs, "npm_abcdef") {
		t.Fatalf("logs %q eof=%v", logs, eof)
	}
	if logs != "cloning with token ***\nsecret is ***\ndone" {
		t.Fatalf("logs %q", logs)
	}
}

func TestStreamLogsAndStop(t *testing.T) {
	rt := &fakeRuntime{logLines: []string{"one\n", "two\n"}, follow: true}
	s := newSink()
	d := newTestDispatcher(t, rt, s)
	ctx := context.Background()
	sess, cancelSess := context.WithCancel(ctx)
	defer cancelSess()
	d.handle(ctx, sess, &agentpb.PanelMessage{RequestId: "l1", Cmd: &agentpb.PanelMessage_Logs{Logs: &agentpb.StreamLogs{ContainerId: "c", InstanceId: "i", Follow: true}}})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got, _ := s.logs("l1"); got == "one\ntwo\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no log lines")
		}
		time.Sleep(10 * time.Millisecond)
	}
	d.handle(ctx, sess, &agentpb.PanelMessage{RequestId: "s1", Cmd: &agentpb.PanelMessage_StopStream{StopStream: &agentpb.StopStream{StreamId: "l1"}}})
	if r := s.nextResult(t, "l1"); !r.GetOk() {
		t.Fatalf("result %+v", r)
	}
	if _, eof := s.logs("l1"); !eof {
		t.Fatal("no eof chunk")
	}
	// a stopped stream is a finished command: the same id is not re-streamed
	if _, owner := d.cache.begin("l1"); owner {
		t.Fatal("stopped stream not cached")
	}

	// a stream cut by a disconnect is not cached, so the panel can ask again
	d.handle(ctx, sess, &agentpb.PanelMessage{RequestId: "l2", Cmd: &agentpb.PanelMessage_Logs{Logs: &agentpb.StreamLogs{ContainerId: "c", Follow: true}}})
	time.Sleep(50 * time.Millisecond)
	cancelSess()
	s.nextResult(t, "l2")
	if _, owner := d.cache.begin("l2"); !owner {
		t.Fatal("disconnected stream was cached")
	}
}

func TestPingAndUnknown(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	ctx := context.Background()
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "p", Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}})
	if !s.nextResult(t, "p").GetOk() {
		t.Fatal("ping failed")
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "u"})
	if s.nextResult(t, "u").GetOk() {
		t.Fatal("unknown command ok")
	}
	// invalid mesh request never reaches the executor
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "m", Cmd: &agentpb.PanelMessage_Mesh{Mesh: &agentpb.JoinMesh{LoginServer: "nope", AuthKey: "k"}}})
	if s.nextResult(t, "m").GetOk() {
		t.Fatal("bad mesh ok")
	}
}

func TestBackoff(t *testing.T) {
	for attempt := range 20 {
		d := backoff(attempt, time.Second, time.Minute)
		if d < 500*time.Millisecond || d > time.Minute {
			t.Fatalf("attempt %d: %s", attempt, d)
		}
	}
}

func TestNodeMetrics(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) {
		if err := writeFile(dir+"/"+name, s); err != nil {
			t.Fatal(err)
		}
	}
	write("meminfo", "MemTotal:       2048000 kB\nMemFree: 1 kB\nMemAvailable:   1024000 kB\n")
	write("stat", "cpu  100 0 100 800 0 0 0 0 0 0\ncpu0 1 2 3\n")
	m := &nodeMetrics{procRoot: dir, diskPath: dir}
	s := m.sample()
	if s.memTotalMB != 2000 || s.memUsedMB != 1000 || s.cpuUsedMilli != 0 || s.diskFreeMB <= 0 {
		t.Fatalf("%+v", s)
	}
	write("stat", "cpu  200 0 200 1400 0 0 0 0 0 0\n")
	s = m.sample()
	// 200 busy of 800 total jiffies = 25% of all CPUs
	want := int32(0.25 * float64(numCPU()) * 1000)
	if s.cpuUsedMilli != want {
		t.Fatalf("cpu %d want %d", s.cpuUsedMilli, want)
	}
}

type writerRuntime struct {
	*fakeRuntime
	image, writer string
	err           error
}

func (r *writerRuntime) VerifyImageWriter(_ context.Context, image, writer string) error {
	r.image, r.writer = image, writer
	return r.err
}

func TestRunRequiredWriter(t *testing.T) {
	for _, tt := range []struct {
		name        string
		writer      string
		unsupported bool
		verifyError error
		wantOK      bool
		wantRun     bool
	}{
		{name: "no writer on a legacy runtime", unsupported: true, wantOK: true, wantRun: true},
		{name: "unsupported verification", writer: "lease-v1", unsupported: true},
		{name: "verified", writer: "lease-v1", wantOK: true, wantRun: true},
		{name: "refused", writer: "handoff-v1", verifyError: errorString("no label")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := &fakeRuntime{}
			d := newTestDispatcher(t, base, newSink())
			rt := &writerRuntime{fakeRuntime: base, err: tt.verifyError}
			if !tt.unsupported {
				d.rt = rt
			}
			msg := runMsg("w", "i1")
			msg.GetRun().RequiredWriter = tt.writer
			result := d.run(t.Context(), "w", msg)
			if result.GetOk() != tt.wantOK || (base.runs.Load() > 0) != tt.wantRun {
				t.Fatalf("result=%v runs=%d", result, base.runs.Load())
			}
			if tt.wantOK && result.GetRun().GetVerifiedWriter() != tt.writer {
				t.Fatalf("verified writer %q", result.GetRun().GetVerifiedWriter())
			}
			if !tt.unsupported && tt.writer != "" && (rt.image != "x" || rt.writer != tt.writer) {
				t.Fatalf("verified %q %q", rt.image, rt.writer)
			}
			if strings.Contains(result.GetError(), "correct-horse") {
				t.Fatal("env leaked")
			}
		})
	}
}

type captureRunner struct {
	mu       sync.Mutex
	ctxs     []context.Context
	started  int
	delay    time.Duration
}

func (r *captureRunner) RunEphemeralRunner(ctx context.Context, _ *agentpb.RunEphemeralRunner, _ docker.RunnerRuntimeOpts) (*agentpb.EphemeralRunnerResult, error) {
	r.mu.Lock()
	r.started++
	r.ctxs = append(r.ctxs, ctx)
	r.mu.Unlock()
	if r.delay > 0 {
		select {
		case <-time.After(r.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return &agentpb.EphemeralRunnerResult{ExitCode: 0}, nil
}

func (r *captureRunner) StopEphemeralRunner(context.Context, string, string) error { return nil }

func TestRunnerCancelCtxCleanedUpOnNormalExit(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	rt := &captureRunner{}
	d.runnerRt = rt
	d.runnerSem = make(chan struct{}, 1)

	agentCtx, cancelAgent := context.WithCancel(context.Background())
	defer cancelAgent()
	d.handle(agentCtx, agentCtx, &agentpb.PanelMessage{
		RequestId: "run_clean",
		Cmd: &agentpb.PanelMessage_RunEphemeralRunner{
			RunEphemeralRunner: &agentpb.RunEphemeralRunner{OrgId: "org_a", JobId: "mls_clean"},
		},
	})
	res := s.nextResult(t, "run_clean")
	if !res.GetOk() {
		t.Fatalf("unexpected runner failure: %+v", res)
	}

	// Wait for deferred cleanup (runnerCancel + removeStream) after sending result.
	deadline := time.Now().Add(2 * time.Second)
	for {
		rt.mu.Lock()
		var captured context.Context
		if len(rt.ctxs) == 1 {
			captured = rt.ctxs[0]
		}
		rt.mu.Unlock()
		d.streamsMu.Lock()
		streamCount := len(d.streams)
		d.streamsMu.Unlock()
		if captured != nil && captured.Err() != nil && streamCount == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runner cancelCtx leaked or stream remained registered: ctxErr=%v streams=%d", captured.Err(), streamCount)
		}
		time.Sleep(time.Millisecond)
	}
	if agentCtx.Err() != nil {
		t.Fatalf("agentCtx must stay alive, got %v", agentCtx.Err())
	}
}

func TestRunnerStopSelectRaceNeverDropsResultOrClearsKeep(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	rt := &captureRunner{delay: 5 * time.Millisecond}
	d.runnerRt = rt
	d.runnerSem = make(chan struct{}, 1)
	ctx := t.Context()

	for i := range 50 {
		reqID := "race_" + string(rune('a'+i%26)) + "_" + time.Duration(i).String()
		jobID := "mls_" + reqID
		// Hold the sole runner slot so RunEphemeralRunner enters the semaphore select.
		d.runnerSem <- struct{}{}
		d.handle(ctx, ctx, &agentpb.PanelMessage{
			RequestId: reqID,
			Cmd: &agentpb.PanelMessage_RunEphemeralRunner{
				RunEphemeralRunner: &agentpb.RunEphemeralRunner{OrgId: "org_a", JobId: jobID},
			},
		})
		// Simultaneously stop the runner and free the semaphore so both select cases are ready.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			d.stopStream(runnerStream("org_a", jobID))
		}()
		go func() {
			defer wg.Done()
			<-d.runnerSem
		}()
		wg.Wait()

		res := s.nextResult(t, reqID)
		if res.GetOk() {
			t.Fatalf("iter %d: stopped runner unexpectedly succeeded: %+v", i, res)
		}

		// Retrying the exact same request_id must hit the result cache (keep=true) and never start the runner again.
		rt.mu.Lock()
		beforeRetry := rt.started
		rt.mu.Unlock()
		d.handle(ctx, ctx, &agentpb.PanelMessage{
			RequestId: reqID,
			Cmd: &agentpb.PanelMessage_RunEphemeralRunner{
				RunEphemeralRunner: &agentpb.RunEphemeralRunner{OrgId: "org_a", JobId: jobID},
			},
		})
		retryRes := s.nextResult(t, reqID)
		if retryRes.GetOk() {
			t.Fatalf("iter %d: retried stopped runner unexpectedly succeeded: %+v", i, retryRes)
		}
		rt.mu.Lock()
		afterRetry := rt.started
		rt.mu.Unlock()
		if afterRetry != beforeRetry {
			t.Fatalf("iter %d: retried stopped runner was not cached (keep=false): started %d -> %d", i, beforeRetry, afterRetry)
		}
	}
}

// A start waiting for a slot behind deploys would run after the destroy sent to undo it.
func TestSandboxLifecycleDoesNotWaitForCommandSlots(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	for range cap(d.cmdSem) {
		d.cmdSem <- struct{}{}
	}
	ctx := context.Background()
	for id, msg := range map[string]*agentpb.PanelMessage{
		"start":   {Cmd: &agentpb.PanelMessage_StartSandbox{StartSandbox: &agentpb.StartSandbox{}}},
		"stop":    {Cmd: &agentpb.PanelMessage_StopSandbox{StopSandbox: &agentpb.StopSandbox{}}},
		"destroy": {Cmd: &agentpb.PanelMessage_DestroySandbox{DestroySandbox: &agentpb.DestroySandbox{}}},
	} {
		msg.RequestId = id
		d.handle(ctx, ctx, msg)
		s.nextResult(t, id)
	}
}
