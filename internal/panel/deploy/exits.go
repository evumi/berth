package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// cleanExitDelay is the wait before a service container that exited with code 0 is started
// again. The engine's on-failure policy ignores such an exit, so nothing else will; the short
// wait lets the stop event of `docker stop` (which often ends in code 0 too) arrive first and
// cancel the attempt (stoppedOutside).
const cleanExitDelay = 3 * time.Second

// Exit events of one instance are recorded at most exitEventBurst times per exitEventWindow,
// so a crash loop (the engine restarts it up to five times, then Berth up to its budget)
// cannot flood the timeline or the log store. The first suppressed exit says so once.
const (
	exitEventBurst  = 5
	exitEventWindow = 10 * time.Minute
	// An oom event is followed by the die event (exit 137) of the same kill.
	oomDedup = 10 * time.Second
)

type exitLog struct {
	at         []time.Time
	suppressed bool
	lastOOM    time.Time
	lastDie137 time.Time
	started    time.Time // the container's last start event; zero until one is seen
}

// cleanExitMinRun: a service container that exits with code 0 after running at least this long
// asked to be restarted (Hoppscotch exits after its settings change and expects a supervisor to
// start it again, as Compose's restart: unless-stopped would). Such a restart is not a crash:
// it does not count against the recovery budget. A clean exit sooner than this is a start-up
// loop and counts like a crash.
const cleanExitMinRun = time.Minute

// noteStart records a container start of the instance for cleanRestart.
func (o *Orchestrator) noteStart(instID string) {
	now := o.cfg.Now()
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	if o.exitLogs == nil {
		o.exitLogs = map[string]*exitLog{}
	}
	l := o.exitLogs[instID]
	if l == nil {
		l = &exitLog{}
		o.exitLogs[instID] = l
	}
	l.started = now
}

// cleanRestart reports whether an exit is a running service asking to be restarted: a die
// with code 0 after the container ran for cleanExitMinRun. Without a recorded start (a panel
// restart since), the instance's creation time stands in for it.
func (o *Orchestrator) cleanRestart(i core.Instance, action string, code int32) bool {
	if action != "die" || code != 0 {
		return false
	}
	o.recoverMu.Lock()
	started := i.CreatedAt
	if l := o.exitLogs[i.ID]; l != nil && !l.started.IsZero() {
		started = l.started
	}
	o.recoverMu.Unlock()
	return !started.IsZero() && o.cfg.Now().Sub(started) >= cleanExitMinRun
}

// exitDecision is what recordExit may do with one exit event.
type exitDecision int

const (
	exitRecord exitDecision = iota
	exitSkip
	exitAnnounceSuppressed
)

func (o *Orchestrator) decideExit(instID, action string, code int32) exitDecision {
	now := o.cfg.Now()
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	if o.exitLogs == nil {
		o.exitLogs = map[string]*exitLog{}
	}
	l := o.exitLogs[instID]
	if l == nil {
		l = &exitLog{}
		o.exitLogs[instID] = l
	}
	if action == "oom" {
		if !l.lastDie137.IsZero() && now.Sub(l.lastDie137) < oomDedup {
			l.lastDie137 = time.Time{}
			return exitSkip // the die(137) event of the same kill already told it
		}
		l.lastOOM = now
	} else if code == 137 {
		if !l.lastOOM.IsZero() && now.Sub(l.lastOOM) < oomDedup {
			l.lastOOM = time.Time{}
			return exitSkip // the oom event already told it
		}
		l.lastDie137 = now
	}
	kept := l.at[:0]
	for _, at := range l.at {
		if now.Sub(at) < exitEventWindow {
			kept = append(kept, at)
		}
	}
	l.at = kept
	if len(l.at) >= exitEventBurst {
		if l.suppressed {
			return exitSkip
		}
		l.suppressed = true
		return exitAnnounceSuppressed
	}
	l.suppressed = false
	l.at = append(l.at, now)
	return exitRecord
}

// recordExit writes an instance's exit to the deployment timeline and, as a platform line, to
// the service's runtime log history (where its own output is searched), with the exit code and
// the memory limit when that is the likely cause. It reports whether it recorded a full line.
func (o *Orchestrator) recordExit(ctx context.Context, i core.Instance, ev *agentpb.ContainerEvent) {
	var msg string
	switch o.decideExit(i.ID, ev.GetAction(), ev.GetExitCode()) {
	case exitSkip:
		return
	case exitAnnounceSuppressed:
		msg = fmt.Sprintf("Instance %s keeps exiting: further exits are not recorded here for %s. Its restart state is shown on the instance.", i.ID, exitEventWindow)
	default:
		msg = exitMessage(ev, i.Resources, i.State)
	}
	os := o.store.Org(i.OrgID)
	o.event(ctx, os, i.DeploymentID, "", msg)
	o.platformLogLine(ctx, os, i, msg)
}

// platformLogLine adds msg to the runtime log history as a line the platform wrote (never
// container output); clients style such lines by the system flag. Best effort.
func (o *Orchestrator) platformLogLine(ctx context.Context, os store.OrgStore, i core.Instance, msg string) {
	now := o.cfg.Now()
	err := os.AppendRuntimeLogs(ctx, []core.RuntimeLogLine{{
		ServiceID: i.ServiceID, EnvironmentID: i.EnvironmentID, DeploymentID: i.DeploymentID,
		InstanceID: i.ID, NodeID: i.NodeID, At: now, Stderr: true, System: true, Line: "[berth] " + msg,
	}}, now)
	if err != nil {
		o.log.Debug("platform log line", "instance", i.ID, "err", err)
	}
}

// setHealthReason records why a serving instance is not healthy ("" clears it). The lifecycle
// state is not touched: recovery, routing and the deployment flow all read it. It writes only
// on a change, so a steady failure does not touch the store every few seconds.
func (o *Orchestrator) setHealthReason(ctx context.Context, os store.OrgStore, i *core.Instance, reason string) {
	if i.HealthReason == reason {
		return
	}
	if err := os.SetInstanceHealthReason(ctx, i.ID, reason); err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			o.log.Warn("record instance health reason", "instance", i.ID, "err", err)
		}
		return
	}
	i.HealthReason = reason
}

// hasAttemptInWindow reports whether the instance already used a recovery attempt in the window.
func (o *Orchestrator) hasAttemptInWindow(instID string) bool {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.recoveries[instID]
	if r == nil {
		return false
	}
	now := o.cfg.Now()
	for _, at := range r.attempts {
		if now.Sub(at) < o.cfg.RecoverWindow {
			return true
		}
	}
	return false
}

// exitRecoveryDelay is the wait before the first recovery attempt of an instance that exited:
// the grace the engine's own restarts get, except for exit code 0 (the engine does not
// restart it, so only a short wait). An oom event carries no exit code (it reads as 0) and the
// kill is not a clean exit, so only a die event qualifies.
func (o *Orchestrator) exitRecoveryDelay(instID, action string, code int32) time.Duration {
	d := o.recoveryDelay(instID)
	if code == 0 && action == "die" && !o.hasAttemptInWindow(instID) {
		return min(d, cleanExitDelay)
	}
	return d
}

func (o *Orchestrator) forgetExits(live map[string]bool) {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	for id := range o.exitLogs {
		if !live[id] {
			delete(o.exitLogs, id)
		}
	}
}
