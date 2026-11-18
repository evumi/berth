package releasepolicy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Applies reports whether release policies govern deployments of svc at all: they are about
// application releases, so platform services and databases (whose deployments are
// provisioning, failover and member changes) are left alone.
func Applies(svc *core.Service) bool {
	return svc.Platform == "" && svc.Source.Type != core.SourceDatabase
}

// Gate is the orchestrator's release check (deploy.Hooks.Release): every deployment passes
// it, whatever queued it. A freeze fails the deployment with the reason; missing approvals
// return the hold message. A policy that cannot be read fails closed.
func Gate(now func() time.Time) func(context.Context, store.OrgStore, *core.Deployment, *core.Service, *core.Environment) (string, error) {
	return func(ctx context.Context, os store.OrgStore, d *core.Deployment, svc *core.Service, env *core.Environment) (string, error) {
		if !Applies(svc) || env.Kind != core.EnvProduction || !d.IsRelease() {
			return "", nil
		}
		dec, err := Check(ctx, os, d, svc, now())
		if err != nil {
			return "", errors.New("the release policy could not be read; nothing was deployed")
		}
		switch dec.Outcome {
		case Refuse:
			return "", errors.New(dec.Reason)
		case Hold:
			return dec.Reason, nil
		}
		return "", nil
	}
}

// Check evaluates the policy that applies to svc's project for production deployment d.
func Check(ctx context.Context, os store.OrgStore, d *core.Deployment, svc *core.Service, now time.Time) (Decision, error) {
	p, err := Effective(ctx, os, svc.ProjectID)
	if err != nil {
		return Decision{}, err
	}
	var approvals []core.DeploymentApproval
	if p != nil && d.ID != "" {
		if approvals, err = os.DeploymentApprovals(ctx, d.ID); err != nil {
			return Decision{}, err
		}
	}
	return Evaluate(p, d, true, approvals, now), nil
}

// Sweeper looks at every release held for approval once a minute. It cancels the ones that
// waited longer than their policy allows, and returns to the queue the ones their policy now
// lets through: a release approved during a freeze stays held (the gate would only fail it)
// until the freeze is over.
type Sweeper struct {
	Store store.Store
	Now   func() time.Time
	Log   *slog.Logger
	// Cancelled is told about each release the sweep cancelled (timeline event, notification).
	Cancelled func(d core.Deployment, msg string)
	// Released is told about each release the sweep returned to the queue (timeline event,
	// and the orchestrator must be kicked).
	Released func(d core.Deployment, msg string)
}

// Run sweeps every minute until ctx ends.
func (s *Sweeper) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep(ctx)
		}
	}
}

// Sweep is one pass.
func (s *Sweeper) Sweep(ctx context.Context) {
	pairs, err := s.Store.System().AwaitingDeployments(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("release approvals: list", "err", err)
		}
		return
	}
	now := s.Now()
	for _, p := range pairs {
		os := s.Store.Org(p[0])
		d, err := os.Deployment(ctx, p[1])
		if err != nil || !d.AwaitingApproval {
			continue
		}
		hours := 24
		if pol, err := Effective(ctx, os, d.ProjectID); err != nil {
			continue
		} else if pol != nil && pol.ApprovalTimeoutHours > 0 {
			hours = pol.ApprovalTimeoutHours
		}
		if now.Sub(d.AwaitingSince) < time.Duration(hours)*time.Hour {
			s.releaseIfAllowed(ctx, os, d, now)
			continue
		}
		msg := fmt.Sprintf("Cancelled: nobody approved this release within %d hour(s).", hours)
		if err := os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, msg, now); err != nil {
			continue // decided, cancelled or dispatched meanwhile
		}
		d.Status = core.DeployCancelled
		if s.Cancelled != nil {
			s.Cancelled(*d, msg)
		}
	}
}

func (s *Sweeper) releaseIfAllowed(ctx context.Context, os store.OrgStore, d *core.Deployment, now time.Time) {
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return
	}
	dec, err := Check(ctx, os, d, svc, now)
	if err != nil || dec.Outcome != Allow {
		return
	}
	if err := os.SetDeploymentAwaiting(ctx, d.ID, time.Time{}); err != nil {
		return // decided, cancelled or released meanwhile
	}
	if s.Released != nil {
		s.Released(*d, "Released to the queue: approved, and no freeze is active any more.")
	}
}
