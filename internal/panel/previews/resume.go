package previews

import (
	"context"
	"errors"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store"
)

// Resuming a paused service restarts the image it ran (deploy.ResumeService). Two things
// happened around it while it was paused that the restart alone does not make up for:
// previews were opened without it (deployPreview skips a paused service), and pushes to its
// branch were not deployed (Push skips it too). ServiceResumed makes up for both.

// ServiceResumed is called right after a service was resumed; pausedAt is when it had been
// paused. It starts the service in the active previews where it has never been deployed (the
// ones opened during the pause; where it ran before, the orchestrator has queued the restart
// of its image), and deploys to production the push made during the pause, if any. It returns
// the number of deployments queued. An environment that cannot take one is logged and does
// not stop the others.
func (m *Manager) ServiceResumed(ctx context.Context, orgID, serviceID string, pausedAt time.Time, createdBy string) (int, error) {
	os := m.d.Store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return 0, err
	}
	if svc.Paused || svc.Deleting {
		return 0, nil
	}
	org, err := os.Get(ctx)
	if err != nil {
		return 0, err
	}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return 0, err
	}
	n, domains := 0, false
	for i := range envs {
		env := &envs[i]
		if env.Status != core.EnvActive {
			continue
		}
		if env.Kind == core.EnvProduction {
			queued, err := m.deployMissedPush(ctx, os, svc, env, pausedAt)
			if err != nil {
				m.log.Warn("push made during a pause not deployed", "org", orgID, "service", svc.ID, "err", err)
			} else if queued {
				n++
			}
			continue
		}
		if env.Kind != core.EnvPreview {
			continue
		}
		ds, err := os.Deployments(ctx, svc.ID, env.ID, 1)
		if err != nil {
			return n, err
		}
		if len(ds) > 0 {
			continue
		}
		queued, created, err := m.deployPreviewService(ctx, os, org, env, svc, PRRepo(ctx, os, env), false, createdBy)
		domains = domains || created
		if err != nil {
			m.log.Warn("resumed service not started in a preview", "org", orgID, "service", svc.ID, "environment", env.ID, "err", err)
			continue
		}
		if queued {
			n++
		}
	}
	if domains {
		m.routesChanged(ctx)
	}
	if n > 0 {
		m.kick()
	}
	return n, nil
}

// deployMissedPush queues the newest push to the service's branch when it was made after
// pausedAt and production has no deployment of that commit: Push did not deploy it because
// the service was paused. The deployment supersedes the restart the resume queued, unless
// that one already runs; then it rolls out over the restarted instances.
//
// A service without a saved branch follows the repository's default branch, whose name only
// a push event carries: it is picked up by the next push.
func (m *Manager) deployMissedPush(ctx context.Context, os store.OrgStore, svc *core.Service, prod *core.Environment, pausedAt time.Time) (bool, error) {
	src := svc.Source
	if src.Type != core.SourceGit || src.Repo().IsZero() || src.Branch == "" || svc.ManualProductionDeploy() {
		return false, nil
	}
	head, err := os.PushHead(ctx, src.Repo(), src.Branch)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !head.PushedAt.After(pausedAt) {
		return false, nil
	}
	if done, err := alreadyDeployed(ctx, os, svc.ID, prod.ID, head.SHA); err != nil || done {
		return false, err
	}
	if m.d.ReleaseFrozen != nil && m.d.ReleaseFrozen(ctx, os, svc, prod, head.SHA) {
		m.log.Info("push made during a pause not deployed: release freeze", "org", os.OrgID(), "service", svc.ID, "sha", head.SHA)
		return false, nil
	}
	d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: prod.ID, Trigger: "push", CommitSHA: head.SHA, CreatedBy: pushActor(src.GitConnectionID)}
	msg := "Deployment queued for a push to " + src.Branch + " made while the service was paused (commit " + shortSHA(head.SHA) + ")."
	if err := m.enqueue(ctx, os, d, msg); err != nil {
		return false, err
	}
	// As in Push: a release to production with no member behind it is in the audit log.
	if err := audit.Record(ctx, os, pushActor(src.GitConnectionID), "deployment.create", "deployment:"+d.ID,
		map[string]any{"service_id": svc.ID, "environment_id": prod.ID, "trigger": "push", "commit": head.SHA}); err != nil {
		m.log.Warn("audit", "action", "deployment.create", "err", err)
	}
	return true, nil
}
