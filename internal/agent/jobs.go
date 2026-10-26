package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"google.golang.org/protobuf/proto"
)

// JobRunner runs one-off job containers (RunJob: Cron commands, pre-deploy commands);
// *docker.Runtime implements it. Optional: without it RunJob and RemoveContainer{job_run_id}
// are refused and Hello lists no jobs.
type JobRunner interface {
	RunJob(ctx context.Context, req *agentpb.RunJob, cancel <-chan struct{}, emit func(docker.LogLine)) (*agentpb.RunJobResult, error)
	RemoveJob(ctx context.Context, runID string) error
	ListJobs(ctx context.Context) ([]*agentpb.RunningJob, error)
}

// Job output limits: like the deployment log's start-up output, the first lines go out live and
// a chatty job cannot flood the panel; the last lines are always sent at the end, since they
// usually say how it ended.
const (
	jobMaxLines = 5000
	jobMaxBytes = 1 << 20
	jobTail     = 200
	// A CancelJob that arrives before its RunJob (a race on the stream) still cancels it.
	earlyCancelTTL = 10 * time.Minute
)

// jobTable tracks RunJobs in progress for CancelJob.
type jobTable struct {
	mu      sync.Mutex
	running map[string]chan struct{} // run id -> closed by CancelJob
	early   map[string]time.Time     // run ids cancelled before their RunJob arrived
}

// start registers a run; the returned channel is closed by cancel. ok=false: the run was
// cancelled before it started.
func (t *jobTable) start(runID string) (ch chan struct{}, ok bool, done func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running == nil {
		t.running, t.early = map[string]chan struct{}{}, map[string]time.Time{}
	}
	if at, hit := t.early[runID]; hit && time.Since(at) < earlyCancelTTL {
		delete(t.early, runID)
		return nil, false, func() {}
	}
	ch = make(chan struct{})
	t.running[runID] = ch
	return ch, true, func() {
		t.mu.Lock()
		if t.running[runID] == ch {
			delete(t.running, runID)
		}
		t.mu.Unlock()
	}
}

func (t *jobTable) cancel(runID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running == nil {
		t.running, t.early = map[string]chan struct{}{}, map[string]time.Time{}
	}
	if ch, ok := t.running[runID]; ok {
		select {
		case <-ch:
		default:
			close(ch)
		}
		return
	}
	for id, at := range t.early {
		if time.Since(at) > earlyCancelTTL {
			delete(t.early, id)
		}
	}
	t.early[runID] = time.Now()
}

func (d *dispatcher) jobLine(ctx context.Context, id string, stderr bool, line []byte) {
	d.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
		StreamId: id, Kind: agentpb.LogKind_LOG_KIND_JOB, AtUnixNano: time.Now().UnixNano(),
		Stderr: stderr, Data: line,
	}}})
}

// runJob runs a RunJob: its output goes out as LOG_KIND_JOB chunks of the request id (capped,
// redacted), then eof, then the result.
func (d *dispatcher) runJob(ctx context.Context, id string, req *agentpb.RunJob) *agentpb.CommandResult {
	c := req.GetContainer()
	vals := append([]string(nil), c.GetRedact()...)
	vals = append(vals, authSecrets(c.GetRegistryAuth())...)
	for k, v := range c.GetEnv() {
		if !systemEnvKey(k) {
			vals = append(vals, v)
		}
	}
	red := redact.New(vals)
	jr, okJR := d.rt.(JobRunner)
	if !okJR {
		return &agentpb.CommandResult{Error: "one-off jobs are not available on this node"}
	}
	if c != nil {
		req = proto.Clone(req).(*agentpb.RunJob)
		req.Container = d.withKVURL(d.withConfigURL(ctx, c))
		if err := d.trustRegistry(c.GetRegistryAuth()); err != nil {
			return fail(fmt.Errorf("trust registry: %w", err), red)
		}
	}
	cancel, okStart, done := d.jobs.start(req.GetRunId())
	defer done()
	if !okStart {
		d.jobEOF(ctx, id)
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RunJob{RunJob: &agentpb.RunJobResult{ExitCode: -1, Cancelled: true}}}
	}
	out := newStartupOutput(jobMaxLines, jobMaxBytes, jobTail, func(stderr bool, line []byte) {
		d.jobLine(ctx, id, stderr, line)
	})
	res, err := jr.RunJob(ctx, req, cancel, func(l docker.LogLine) {
		out.line(l.Stderr, red.Redact(l.Data))
	})
	omitted := out.finishJob()
	d.jobEOF(ctx, id)
	if err != nil {
		return fail(err, red)
	}
	res.LinesOmitted = int64(omitted)
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RunJob{RunJob: res}}
}

func (d *dispatcher) jobEOF(ctx context.Context, id string) {
	d.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{
		StreamId: id, Kind: agentpb.LogKind_LOG_KIND_JOB, AtUnixNano: time.Now().UnixNano(), Eof: true,
	}}})
}

// removeJob is RemoveContainer{job_run_id}: the RunJob in progress (if any) is cancelled first,
// so it reports cancelled, then its container goes and later RunJobs of it are refused.
func (d *dispatcher) removeJob(ctx context.Context, runID string) *agentpb.CommandResult {
	jr, okJR := d.rt.(JobRunner)
	if !okJR {
		return &agentpb.CommandResult{Error: "removing job containers is not available on this node"}
	}
	d.jobs.cancel(runID)
	if err := jr.RemoveJob(ctx, runID); err != nil {
		return fail(err, nil)
	}
	return ok()
}

// systemEnvKey mirrors the runtime's system variables (not secrets, never redacted).
func systemEnvKey(k string) bool {
	switch k {
	case "BERTH_SERVICE", "BERTH_ENVIRONMENT", "PORT", "PREVIEW_URL", "PR_NUMBER", "BERTH_CONFIG_URL", "BERTH_KV_PREFIX":
		return true
	}
	return false
}

// finishJob sends the ring of the last lines after an omission note and returns how many lines
// were never sent.
func (s *startupOutput) finishJob() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.omitted == 0 {
		return 0
	}
	skipped := s.omitted - len(s.ring)
	if skipped > 0 {
		s.emit(false, fmt.Appendf(nil, "… %d lines omitted; the last %d lines:\n", skipped, len(s.ring)))
	}
	for i := range s.ring {
		l := s.ring[(s.ringNext+i)%len(s.ring)]
		s.emit(l.stderr, l.data)
	}
	if skipped < 0 {
		skipped = 0
	}
	return skipped
}
