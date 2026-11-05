package cron

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// reconcileCommand only observes the original execution. Even an unknown run must never be
// started again: the first command may already have produced an external side effect.
func (m *Manager) reconcileCommand(ctx context.Context, a *activeRun, r *store.CronRun) result {
	os := m.Store.Org(r.OrgID)
	r.Status, r.Error = store.RunRecovering, "waiting for the original node to report the execution result"
	if err := os.UpdateCronRun(ctx, r, store.RunRunning, store.RunRecovering); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			m.removeDeletedExecution(r)
		}
		return result{}
	}
	for {
		if ctx.Err() != nil {
			return result{}
		}
		current, err := os.CronRun(ctx, r.ID)
		if err != nil || current.Finished() {
			if errors.Is(err, core.ErrNotFound) {
				m.removeDeletedExecution(r)
			}
			return result{}
		}
		if current.CancelRequested {
			m.sendCancel(ctx, a)
		}
		qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		res, err := m.Agents.Send(qctx, r.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_InspectJob{
			InspectJob: &agentpb.InspectJob{RunId: r.ID, OrgId: r.OrgID},
		}})
		cancel()
		if err != nil {
			if why := m.nodeGone(ctx, r); why != "" {
				return result{status: store.RunResultUnknown, err: why + "; the run will not be sent again", final: true}
			}
		}
		if err == nil && !res.GetOk() {
			// An unsupported protocol is conclusive; a Docker/journal read failure is
			// not. Keep observing through transient failures without discarding evidence.
			message := res.GetError()
			if strings.Contains(message, "unknown command") || strings.Contains(message, "unsupported command") || strings.Contains(message, "recoverable jobs are not available") {
				return result{status: store.RunResultUnknown, err: "the original node could not confirm this execution; it will not be sent again", final: true}
			}
		}
		if err == nil && res.GetOk() {
			switch res.GetJobStatus().GetState() {
			case "completed":
				return m.commandResult(ctx, os, r, res.GetJobStatus().GetResult())
			case "running":
				// The node remains responsible for the original timeout, including while
				// the panel is disconnected. Do not give it a new deadline here.
			case "unknown", "":
				return result{status: store.RunResultUnknown, err: "the original node has no result for this execution; it will not be sent again", final: true}
			default:
				return result{status: store.RunResultUnknown, err: "the original node returned an unrecognized execution state", final: true}
			}
		}
		interval := m.recoveryInterval
		if interval <= 0 {
			interval = dispatchEvery
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result{}
		case <-timer.C:
		}
	}
}

// recoverGiveUp is how long past its own timeout a run waits for a node that stays away. The
// run's result is lost then, but the job runs again at its next slot instead of never.
const recoverGiveUp = time.Hour

// nodeGone says why the run's node will not report back, or "" while it still may.
func (m *Manager) nodeGone(ctx context.Context, r *store.CronRun) string {
	n, err := m.Store.System().Node(ctx, r.NodeID)
	if errors.Is(err, core.ErrNotFound) {
		return "the original node was removed"
	}
	if err != nil || n.Status == core.NodeOnline || r.StartedAt.IsZero() {
		return ""
	}
	if m.now().Sub(r.StartedAt) > time.Duration(r.TimeoutSeconds)*time.Second+recoverGiveUp {
		return "the original node has been away for over an hour past the run's timeout"
	}
	return ""
}

func (m *Manager) removeDeletedExecution(r *store.CronRun) {
	if r.ExecutionKind == "command" && r.NodeID != "" && m.Orch != nil {
		m.Orch.QueueJobRemoval(r.NodeID, r.OrgID, r.ID)
	}
}

func (m *Manager) sendCancel(ctx context.Context, a *activeRun) {
	m.mu.Lock()
	node := a.node
	m.mu.Unlock()
	if node == "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := m.Agents.Send(cctx, node, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_CancelJob{
		CancelJob: &agentpb.CancelJob{RunId: a.id, OrgId: a.org},
	}}); err != nil && ctx.Err() == nil {
		m.log().Warn("cancel a cron run", "run", a.id, "node", node, "err", err)
	}
}
