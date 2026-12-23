package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// RunnerOrgStore is the org-scoped persistence for GitHub Actions runner profiles and jobs.
type RunnerOrgStore interface {
	CreateRunnerProfile(ctx context.Context, p *core.RunnerProfile) error
	UpdateRunnerProfile(ctx context.Context, p *core.RunnerProfile) error
	RunnerProfile(ctx context.Context, id string) (*core.RunnerProfile, error)
	ListRunnerProfiles(ctx context.Context) ([]core.RunnerProfile, error)
	DeleteRunnerProfile(ctx context.Context, id string) error

	CreateRunnerJob(ctx context.Context, j *core.RunnerJob) error
	RunnerJob(ctx context.Context, id string) (*core.RunnerJob, error)
	RunnerJobByGitHubID(ctx context.Context, githubJobID int64) (*core.RunnerJob, error)
	// RunnerJobByLease finds the non-terminal job placed on a runner lease.
	RunnerJobByLease(ctx context.Context, leaseID string) (*core.RunnerJob, error)
	ListRunnerJobs(ctx context.Context, status core.RunnerJobStatus, limit int) ([]core.RunnerJob, error)
	UpdateRunnerJobState(ctx context.Context, id string, upd RunnerJobUpdate) error
}

// RunnerJobUpdate applies selective field updates to a RunnerJob.
type RunnerJobUpdate struct {
	Status          core.RunnerJobStatus
	ExecutionMode   *core.RunnerExecutionMode
	TierUsed        *string
	NodeID          *string
	MachineID       *string
	LeaseID         *string
	ContainerID     *string
	IsForkPR        *bool
	IsPR            *bool
	Error           *string
	StartedAt       *time.Time
	FinishedAt      *time.Time
	BillableSeconds *int
}

// RunnerSystemStore provides cross-org lookups needed by GitHub webhooks, standalone VM callbacks,
// and the background reconciler. Callers must reload/mutate tenant state through Org(orgID).
type RunnerSystemStore interface {
	// RunnerJobOrg resolves the owning orgID for a GitHub workflow_job ID or Berth runner job ID.
	RunnerJobOrgByGitHubID(ctx context.Context, githubJobID int64) (orgID, jobID string, err error)
	RunnerJobOrgByID(ctx context.Context, jobID string) (orgID string, err error)
	// ActiveRunnerJobs lists non-terminal runner jobs across orgs for the periodic reconciler.
	ActiveRunnerJobs(ctx context.Context, limit int) ([]core.RunnerJob, error)
	// NextClaimableRunnerJob finds the oldest queued/provisioning job for a same_org_hourly VM
	// bound to orgID and matching one of the VM's pool IDs.
	NextClaimableRunnerJob(ctx context.Context, orgID, machineID string) (*core.RunnerJob, error)
	// RunnerJobByMachineID finds the oldest non-terminal job assigned to a standalone runner VM.
	RunnerJobByMachineID(ctx context.Context, machineID string) (*core.RunnerJob, error)
}
