package cron

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/store"
)

// execute runs one queued run to its end. rctx ends on a cancel (the API, a deleted service or
// environment) or at shutdown (panelCtx done): then the run is left as it is for Recover.
func (m *Manager) execute(rctx, panelCtx context.Context, a *activeRun, r store.CronRun) {
	os := m.Store.Org(r.OrgID)
	j, err := os.CronJob(rctx, r.JobID)
	if err != nil {
		return // deleted with its runs
	}
	m.mu.Lock()
	a.kind = j.Kind
	m.mu.Unlock()
	r.Status, r.StartedAt = store.RunRunning, m.now()
	if err := os.UpdateCronRun(rctx, &r, store.RunQueued); err != nil {
		return // cancelled while queued, or gone
	}
	go m.watch(rctx, a, os)

	var res result
	switch j.Kind {
	case "command":
		res = m.runCommand(rctx, os, a, j, &r)
	case "http":
		res = m.runHTTP(rctx, os, a, j, &r)
	default:
		res = result{status: store.RunFailed, err: "unknown job kind " + j.Kind}
	}
	if panelCtx.Err() != nil && !res.final {
		return // shutdown: Recover fails it and removes its container at the next start
	}
	select {
	case <-a.cancelReq:
		if res.status != store.RunSucceeded {
			res.status, res.err = store.RunCancelled, "cancelled"
			if a.why != "" {
				res.err = "cancelled: " + a.why
			}
		}
	default:
	}
	r.Status, r.FinishedAt, r.Error = res.status, m.now(), res.err
	r.ExitCode, r.HTTPStatus = res.exit, res.http
	if err := os.UpdateCronRun(context.WithoutCancel(rctx), &r, store.RunRunning); err != nil && !errors.Is(err, core.ErrNotFound) {
		m.log().Warn("cron run result", "run", r.ID, "err", err)
	}
}

type result struct {
	status string
	err    string
	exit   *int
	http   *int
	final  bool // the agent answered: the outcome is known even if the panel is stopping
}

// watch cancels the run when its service or environment goes away (delete, preview closed or
// put to sleep).
func (m *Manager) watch(ctx context.Context, a *activeRun, os store.OrgStore) {
	t := time.NewTicker(recheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.done:
			return
		case <-t.C:
		}
		why := ""
		if svc, err := os.Service(ctx, a.service); errors.Is(err, core.ErrNotFound) || err == nil && svc.Deleting {
			why = "the service was deleted"
		} else if env, err := os.Environment(ctx, a.env); errors.Is(err, core.ErrNotFound) || err == nil && env.Status != core.EnvActive {
			why = "the environment was closed or put to sleep"
		}
		if why != "" {
			m.requestCancel(a, why)
			return
		}
	}
}

func (m *Manager) logLine(ctx context.Context, os store.OrgStore, runID, line string) {
	_ = os.AppendCronRunLog(context.WithoutCancel(ctx), runID, []byte(line+"\n"))
}

func intp(v int) *int { return &v }

func (m *Manager) runCommand(ctx context.Context, os store.OrgStore, a *activeRun, j *store.CronJob, r *store.CronRun) result {
	if m.Orch == nil {
		return result{status: store.RunFailed, err: "command jobs are not available on this panel"}
	}
	tgt, err := m.Orch.JobContainer(ctx, r.OrgID, j.ServiceID, r.EnvironmentID, j.Command)
	switch {
	case errors.Is(err, deploy.ErrStatefulVolumes):
		return result{status: store.RunFailed, err: errStateful.Message}
	case errors.Is(err, deploy.ErrNoLiveDeployment):
		return result{status: store.RunFailed, err: "the service has no running instance in this environment"}
	case err != nil:
		return result{status: store.RunFailed, err: "could not prepare the job: " + safeErr(err)}
	}
	red := deploy.NewRedactor(tgt.Redact)
	r.NodeID = tgt.Node.ID
	m.mu.Lock()
	a.node = tgt.Node.ID
	m.mu.Unlock()
	if err := os.UpdateCronRun(ctx, r, store.RunRunning); err != nil {
		return result{status: store.RunFailed, err: "could not record the run"}
	}
	argv, _ := json.Marshal(j.Command)
	m.logLine(ctx, os, r.ID, fmt.Sprintf("==> Running %s with the image of deployment %s on node %s", argv, tgt.Deployment.ID, tgt.Node.ID))

	reqID := "req_" + strings.TrimPrefix(r.ID, "run_")
	logs, unsub := m.Agents.Subscribe(reqID)
	defer unsub()
	stop, fwd := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(fwd)
		write := func(c *agentpb.LogChunk) bool {
			if len(c.GetData()) > 0 {
				_ = os.AppendCronRunLog(context.WithoutCancel(ctx), r.ID, red.Bytes(c.GetData()))
			}
			return !c.GetEof()
		}
		for {
			select {
			case c, ok := <-logs:
				if !ok || !write(c) {
					return
				}
			case <-stop:
				for {
					select {
					case c, ok := <-logs:
						if !ok || !write(c) {
							return
						}
					default:
						return
					}
				}
			}
		}
	}()
	timeout := time.Duration(j.TimeoutSeconds) * time.Second
	sctx, scancel := context.WithTimeout(ctx, timeout+sendMargin)
	defer scancel()
	start := time.Now()
	res, err := m.Agents.Send(sctx, tgt.Node.ID, &agentpb.PanelMessage{RequestId: reqID, Cmd: &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{
		JobId: j.ID, RunId: r.ID, Container: tgt.Container, TimeoutSeconds: int32(j.TimeoutSeconds),
	}}})
	close(stop)
	<-fwd
	if err != nil {
		// The agent may still run it (the panel stopped waiting): make sure it goes.
		node, org, run := tgt.Node.ID, r.OrgID, r.ID
		go func() { _ = m.Orch.RemoveJob(node, org, run) }()
		if sctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return result{status: store.RunTimedOut, err: fmt.Sprintf("no answer from node %s within the timeout", tgt.Node.ID)}
		}
		return result{status: store.RunFailed, err: "could not run the job on node " + tgt.Node.ID + ": " + red.String(safeErr(err))}
	}
	if !res.GetOk() {
		msg := red.String(res.GetError())
		if strings.Contains(msg, "unsupported command") || strings.Contains(msg, "unknown command") {
			msg = "node " + tgt.Node.ID + " runs an agent too old for cron jobs; update it"
		}
		m.logLine(ctx, os, r.ID, "==> Failed: "+msg)
		return result{status: store.RunFailed, err: msg, final: true}
	}
	jr := res.GetRunJob()
	took := time.Since(start).Round(100 * time.Millisecond)
	if n := jr.GetLinesOmitted(); n > 0 {
		m.logLine(ctx, os, r.ID, fmt.Sprintf("==> %d output lines were over the limit and not kept", n))
	}
	out := result{final: true}
	switch {
	case jr.GetCancelled():
		out.status, out.err = store.RunCancelled, "cancelled"
		m.logLine(ctx, os, r.ID, fmt.Sprintf("==> Cancelled after %s", took))
	case jr.GetTimedOut():
		out.status, out.err = store.RunTimedOut, fmt.Sprintf("did not finish within %s and was stopped", timeout)
		m.logLine(ctx, os, r.ID, "==> Timed out: "+out.err)
	case jr.GetExitCode() == 0:
		out.status, out.exit = store.RunSucceeded, intp(0)
		m.logLine(ctx, os, r.ID, fmt.Sprintf("==> Exited with code 0 after %s", took))
	default:
		out.status, out.exit = store.RunFailed, intp(int(jr.GetExitCode()))
		out.err = fmt.Sprintf("exited with code %d", jr.GetExitCode())
		if jr.GetOomKilled() {
			out.err += " (out of memory)"
		}
		m.logLine(ctx, os, r.ID, fmt.Sprintf("==> Exited with code %d after %s", jr.GetExitCode(), took))
	}
	return out
}

// HTTP deliveries (docs/API.md "Cron"): the agent of the instance's node sends the request to
// its backend address. Signed with the environment's BERTH_SIGNING_SECRET.
func (m *Manager) runHTTP(ctx context.Context, os store.OrgStore, a *activeRun, j *store.CronJob, r *store.CronRun) result {
	svc, err := os.Service(ctx, j.ServiceID)
	if err != nil {
		return result{status: store.RunFailed, err: "the service no longer exists"}
	}
	if svc.Port <= 0 {
		return result{status: store.RunFailed, err: "the service has no port, so it cannot receive HTTP jobs"}
	}
	inst, err := m.target(ctx, os, svc.ID, r.EnvironmentID)
	if err != nil {
		return result{status: store.RunFailed, err: err.Error()}
	}
	r.NodeID = inst.NodeID
	m.mu.Lock()
	a.node = inst.NodeID
	m.mu.Unlock()
	if err := os.UpdateCronRun(ctx, r, store.RunRunning); err != nil {
		return result{status: store.RunFailed, err: "could not record the run"}
	}
	secret, err := m.secret(ctx, os, r.EnvironmentID, store.SecretSigning)
	if err != nil {
		return result{status: store.RunFailed, err: "could not load the signing secret"}
	}
	var body []byte
	headers := map[string]string{
		"Berth-Source": "cron", "Berth-Cron": j.Name, "Berth-Message-Id": r.ID, "Berth-Attempt": "1",
		"Berth-Scheduled-Time": strconv.FormatInt(scheduled(r).UnixMilli(), 10),
		"User-Agent":           "berth-cron/1",
	}
	if j.Method == "POST" && !j.VercelAuth {
		// Cloudflare Cron Trigger shape: the SDK's scheduled(controller) handler reads it.
		body, _ = json.Marshal(map[string]any{"cron": j.Schedule, "scheduledTime": scheduled(r).UnixMilli(), "name": j.Name})
		headers["Content-Type"] = "application/json"
	}
	t := m.now().Unix()
	headers["Berth-Signature"] = Sign(secret, t, body)
	redact := []string{string(secret)}
	if j.VercelAuth {
		cs, err := m.cronSecret(ctx, os, r.EnvironmentID, j.ServiceID)
		if err != nil {
			return result{status: store.RunFailed, err: "could not load CRON_SECRET"}
		}
		headers["Authorization"] = "Bearer " + cs
		redact = append(redact, cs)
	}
	red := deploy.NewRedactor(redact)
	m.logLine(ctx, os, r.ID, fmt.Sprintf("==> %s %s on instance %s (node %s)", j.Method, j.Path, inst.ID, inst.NodeID))
	timeout := time.Duration(j.TimeoutSeconds) * time.Second
	hctx, hcancel := context.WithTimeout(ctx, timeout+time.Minute)
	defer hcancel()
	res, err := m.Agents.Send(hctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTP{
		BackendAddr: inst.BackendAddr, Method: j.Method, Path: j.Path, Headers: headers, Body: body,
		TimeoutMs: int32(timeout / time.Millisecond),
	}}})
	if err != nil {
		if ctx.Err() != nil {
			return result{status: store.RunCancelled, err: "cancelled"}
		}
		return result{status: store.RunFailed, err: "could not reach node " + inst.NodeID + ": " + red.String(safeErr(err))}
	}
	if !res.GetOk() {
		msg := red.String(res.GetError())
		if strings.Contains(msg, "unsupported command") || strings.Contains(msg, "unknown command") {
			msg = "node " + inst.NodeID + " runs an agent too old for HTTP cron jobs; update it"
		}
		m.logLine(ctx, os, r.ID, "==> Failed: "+msg)
		return result{status: store.RunFailed, err: msg, final: true}
	}
	hr := res.GetInvokeHttp()
	out := result{final: true}
	if hr.GetStatus() == 0 {
		msg := red.String(hr.GetError())
		if msg == "" {
			msg = "no response"
		}
		status := store.RunFailed
		if strings.Contains(strings.ToLower(msg), "timeout") || strings.Contains(msg, "deadline") {
			status = store.RunTimedOut
		}
		m.logLine(ctx, os, r.ID, fmt.Sprintf("<== %s after %d ms", msg, hr.GetDurationMs()))
		return result{status: status, err: msg, final: true}
	}
	out.http = intp(int(hr.GetStatus()))
	m.logLine(ctx, os, r.ID, fmt.Sprintf("<== HTTP %d in %d ms", hr.GetStatus(), hr.GetDurationMs()))
	if b := hr.GetBodySnippet(); len(b) > 0 {
		_ = os.AppendCronRunLog(context.WithoutCancel(ctx), r.ID, append(red.Bytes(b), '\n'))
	}
	if hr.GetStatus() >= 200 && hr.GetStatus() < 300 {
		out.status = store.RunSucceeded
	} else {
		out.status, out.err = store.RunFailed, fmt.Sprintf("HTTP %d", hr.GetStatus())
	}
	return out
}

func scheduled(r *store.CronRun) time.Time {
	if !r.ScheduledAt.IsZero() {
		return r.ScheduledAt
	}
	return r.CreatedAt
}

// Sign is the Berth-Signature header value: t=<unix>,v1=<hex HMAC-SHA256(secret, "<t>.<body>")>.
func Sign(secret []byte, t int64, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	ts := strconv.FormatInt(t, 10)
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// target is a healthy instance of the service's live deployment in the environment with a
// backend address.
func (m *Manager) target(ctx context.Context, os store.OrgStore, svcID, envID string) (*core.Instance, error) {
	live, err := os.LiveDeployment(ctx, svcID, envID)
	if err != nil {
		return nil, errors.New("the service has no running deployment in this environment")
	}
	insts, err := os.ServiceInstances(ctx, svcID, envID)
	if err != nil {
		return nil, err
	}
	var any *core.Instance
	for i := range insts {
		in := &insts[i]
		if in.State != core.InstanceHealthy || in.BackendAddr == "" || in.NodeID == "" {
			continue
		}
		if in.DeploymentID == live.ID && in.Weight > 0 {
			return in, nil
		}
		if any == nil {
			any = in
		}
	}
	if any != nil {
		return any, nil
	}
	return nil, errors.New("the service has no healthy instance in this environment")
}

// safeErr keeps only the first line of an error (lower layers may add details).
func safeErr(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// requestCancel asks a running run to stop: a command job through CancelJob on its node (the
// RunJob then answers cancelled), an HTTP job by ending its wait.
func (m *Manager) requestCancel(a *activeRun, why string) {
	a.cancelOnce.Do(func() {
		a.why = why
		close(a.cancelReq)
		m.mu.Lock()
		node, kind := a.node, a.kind
		m.mu.Unlock()
		if kind != "command" || node == "" {
			a.cancel()
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var runID string
			m.mu.Lock()
			for id, x := range m.active {
				if x == a {
					runID = id
				}
			}
			m.mu.Unlock()
			if _, err := m.Agents.Send(ctx, node, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_CancelJob{CancelJob: &agentpb.CancelJob{RunId: runID}}}); err != nil {
				m.log().Warn("cancel a cron run", "run", runID, "node", node, "err", err)
			}
			// The agent stops it within its grace; past that the panel stops waiting.
			select {
			case <-a.done:
			case <-time.After(cancelGrace + 30*time.Second):
				a.cancel()
			}
		}()
	})
}
