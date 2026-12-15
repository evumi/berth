package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// ScaleStore is the org-scoped part of in-place scaling and autoscaling.
type ScaleStore interface {
	// SetServiceReplicas writes only the replica count, so a scale never overwrites a setting
	// someone saved at the same time.
	SetServiceReplicas(ctx context.Context, serviceID string, replicas int) error
	// ReassignInstances moves instances to another deployment of the same service and
	// environment, all or none. A finished scale hands the instances it started to the live
	// deployment, which therefore keeps holding every serving instance of its version.
	// core.ErrNotFound when the deployment or an instance is not the org's; core.ErrConflict
	// when an instance belongs to another service or environment.
	ReassignInstances(ctx context.Context, instanceIDs []string, deploymentID string) error
	AddScaleEvent(ctx context.Context, e *core.ScaleEvent) error
	// ScaleEvents lists a service's events, newest first. limit <= 0 means 50.
	ScaleEvents(ctx context.Context, serviceID string, limit int) ([]core.ScaleEvent, error)
}

// ScaleSystemStore is what the autoscaler reads across orgs.
type ScaleSystemStore interface {
	// AutoscaledServices lists every service with autoscale set that is neither being deleted
	// nor paused.
	AutoscaledServices(ctx context.Context) ([]core.Service, error)
	// ScaleToZeroServices lists every service with scale_to_zero configured that is neither
	// being deleted nor paused.
	ScaleToZeroServices(ctx context.Context) ([]core.Service, error)
	PruneScaleEvents(ctx context.Context, before time.Time) error
}

// ReleaseStore is the org-scoped part of production release controls.
type ReleaseStore interface {
	// ReleasePolicy is the policy stored for projectID ("" is the org default), or
	// core.ErrNotFound. It does not fall back: the caller decides which one applies.
	ReleasePolicy(ctx context.Context, projectID string) (*core.ReleasePolicy, error)
	PutReleasePolicy(ctx context.Context, p *core.ReleasePolicy) error
	DeleteReleasePolicy(ctx context.Context, projectID string) error
	// SetDeploymentAwaiting holds a queued deployment for approval since the given time, or
	// releases a held deployment back to the queue (zero time). core.ErrConflict when the
	// deployment is not queued (or, when releasing, is not currently held).
	SetDeploymentAwaiting(ctx context.Context, id string, since time.Time) error
	// RejectAwaitingDeployment atomically cancels a queued deployment that is currently held
	// for approval, clearing awaiting_since. core.ErrConflict when it is no longer awaiting.
	RejectAwaitingDeployment(ctx context.Context, id, errMsg string, at time.Time) error
	// AwaitingDeployments are the org's queued deployments held for approval, oldest first.
	AwaitingDeployments(ctx context.Context) ([]core.Deployment, error)
	// AddDeploymentApproval records one user's decision; core.ErrConflict when that user
	// already decided on the deployment.
	AddDeploymentApproval(ctx context.Context, a *core.DeploymentApproval) error
	DeploymentApprovals(ctx context.Context, deploymentID string) ([]core.DeploymentApproval, error)
}

// ReleaseSystemStore lets the approval timeout find held deployments of every org.
type ReleaseSystemStore interface {
	// AwaitingDeployments returns (org id, deployment id) of every deployment held for approval.
	AwaitingDeployments(ctx context.Context) ([][2]string, error)
}
