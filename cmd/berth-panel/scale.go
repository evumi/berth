package main

// ---- autoscaling and release controls (internal/panel/autoscale, internal/panel/releasepolicy) ----

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/autoscale"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/releasepolicy"
	"github.com/evumi/berth/internal/panel/store"
)

// scaleSignals adapts the agent registry's seconds-old measurements to the autoscaler.
type scaleSignals struct{ reg *agentsrv.Registry }

func (s scaleSignals) RecentUsage(want map[string]string, window time.Duration) map[string]autoscale.Usage {
	in := s.reg.RecentUsage(want, window)
	out := make(map[string]autoscale.Usage, len(in))
	for id, u := range in {
		out[id] = autoscale.Usage{CPUMilli: u.CPUMilli, MemoryMB: u.MemoryMB}
	}
	return out
}

func (s scaleSignals) DomainRates(maxAge time.Duration) (map[string]float64, bool) {
	return s.reg.DomainRates(maxAge)
}

func (s scaleSignals) EdgeLoad(maxAge time.Duration) (map[[2]string]autoscale.EdgeLoad, bool) {
	in, ok := s.reg.EdgeLoad(maxAge)
	if !ok {
		return nil, false
	}
	out := make(map[[2]string]autoscale.EdgeLoad, len(in))
	for k, v := range in {
		out[k] = autoscale.EdgeLoad{
			P95LatencyMS: v.P95LatencyMS,
			HaveP95:      v.HaveP95,
			Requests:     v.SampleCount,
			AvgInFlight:  v.AvgInFlight,
			HaveInFlight: v.HaveInFlight,
		}
	}
	return out, true
}

func newAutoscaler(db store.Store, reg *agentsrv.Registry, orch *deploy.Orchestrator, log *slog.Logger) *autoscale.Controller {
	return autoscale.New(autoscale.Config{Store: db, Signals: scaleSignals{reg}, Scaler: orch,
		// Neither is worth an event: the autoscaler simply asks again on a later look.
		Busy: func(err error) bool {
			return errors.Is(err, deploy.ErrScaleBusy) || errors.Is(err, deploy.ErrScaleCanary)
		},
		Log: log.With("component", "autoscale")})
}

// releaseHooks installs the release policy gate and the "waiting for approval" notice.
func releaseHooks(h *deploy.Hooks, n *notify.Notifier) {
	h.Release = releasepolicy.Gate(time.Now)
	h.Held = func(orgID string, d core.Deployment, svc core.Service, env core.Environment, _ string) {
		n.ReleaseEvent(orgID, d, svc, env, notify.ReleaseAwaiting, "")
	}
}

// releaseFrozen is previews.Deps.ReleaseFrozen: a push during a freeze is not queued (the
// branch head is still recorded), and the org hears about it.
func releaseFrozen(n *notify.Notifier, log *slog.Logger) func(context.Context, store.OrgStore, *core.Service, *core.Environment, string) bool {
	return func(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, sha string) bool {
		if !releasepolicy.Applies(svc) || env.Kind != core.EnvProduction {
			return false
		}
		p, err := releasepolicy.Effective(ctx, os, svc.ProjectID)
		if err != nil || p == nil {
			return false // unreadable: the orchestrator's gate decides, and fails closed
		}
		if _, _, ok := releasepolicy.ActiveFreeze(p, time.Now()); !ok {
			return false
		}
		if err := audit.Record(ctx, os, "github", "deployment.held", "service:"+svc.ID, map[string]any{"commit": sha, "why": "release freeze"}); err != nil {
			log.Warn("audit", "action", "deployment.held", "err", err)
		}
		n.ReleaseEvent(os.OrgID(), core.Deployment{CommitSHA: sha}, *svc, *env, notify.ReleaseFrozen, "")
		return true
	}
}

// approvalSweeper cancels releases nobody decided on in time.
func approvalSweeper(db store.Store, orch *deploy.Orchestrator, n *notify.Notifier, log *slog.Logger) *releasepolicy.Sweeper {
	return &releasepolicy.Sweeper{Store: db, Now: time.Now, Log: log.With("component", "release"),
		Released: func(d core.Deployment, msg string) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := db.Org(d.OrgID).AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: time.Now(), Status: core.DeployQueued, Message: msg}); err != nil {
				log.Warn("deploy event", "err", err)
			}
			orch.Kick()
		},
		Cancelled: func(d core.Deployment, msg string) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			os := db.Org(d.OrgID)
			if err := os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: time.Now(), Status: core.DeployCancelled, Message: msg}); err != nil {
				log.Warn("deploy event", "err", err)
			}
			orch.Kick()
			svc, err := os.Service(ctx, d.ServiceID)
			if err != nil {
				return
			}
			env, err := os.Environment(ctx, d.EnvironmentID)
			if err != nil {
				return
			}
			n.ReleaseEvent(d.OrgID, d, *svc, *env, notify.ReleaseExpired, "")
		}}
}

// ---- end autoscaling and release controls ----
