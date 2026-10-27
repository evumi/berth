package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/berthjson"
)

// Cron (ARCHITECTURE "Cron"). Panel-only types, like capabilities.go's.

// Run statuses and triggers.
const (
	RunQueued        = "queued"
	RunRunning       = "running"
	RunRecovering    = "recovering"
	RunResultUnknown = "result_unknown"
	RunSucceeded     = "succeeded"
	RunFailed        = "failed"
	RunTimedOut      = "timed_out"
	RunCancelled     = "cancelled"
	RunSkipped       = "skipped"

	TriggerSchedule = "schedule"
	TriggerCatchup  = "catchup"
	TriggerManual   = "manual"
)

// Retention of runs, per (job, environment).
const (
	CronRunsKept     = 50
	CronRunLogsKept  = 20
	CronRunLogMaxAge = 7 * 24 * time.Hour
	CronRunLogMax    = 256 << 10 // the last bytes of a run's output are kept
)

// Platform secret names (env_platform_secrets).
const (
	SecretSigning = "BERTH_SIGNING_SECRET"
	SecretCron    = "CRON_SECRET"
)

// CronJob is one job definition. EnvironmentID is "" for jobs defined in the UI/API and the
// declaring environment for file jobs (Source berth.json or vercel.json).
type CronJob struct {
	ID            string
	OrgID         string
	ProjectID     string
	ServiceID     string
	EnvironmentID string
	Source        string
	berthjson.Cron
	Enabled   bool
	CreatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// CronRun is one run of a job in an environment. ExitCode and HTTPStatus are nil until known.
type CronRun struct {
	ID              string
	OrgID           string
	ProjectID       string
	JobID           string
	ServiceID       string
	EnvironmentID   string
	JobName         string
	Trigger         string
	Status          string
	ScheduledAt     time.Time
	StartedAt       time.Time
	FinishedAt      time.Time
	ExitCode        *int
	HTTPStatus      *int
	Error           string
	NodeID          string
	ExecutionKind   string // fixed before dispatch; recovery never consults a changed job definition
	DeploymentID    string
	TimeoutSeconds  int
	CancelRequested bool
	TriggeredBy     string
	LogsPruned      bool
	CreatedAt       time.Time
}

// Finished reports whether the run reached a final status.
func (r *CronRun) Finished() bool {
	return r.Status != RunQueued && r.Status != RunRunning && r.Status != RunRecovering
}

// SameExecution permits filling an unset identity, but never moving an existing run to a
// different node, deployment or target after a command may have reached an agent.
func (r *CronRun) SameExecution(next *CronRun) bool {
	return (r.NodeID == "" || r.NodeID == next.NodeID) &&
		(r.ExecutionKind == "" || r.ExecutionKind == next.ExecutionKind) &&
		(r.DeploymentID == "" || r.DeploymentID == next.DeploymentID) &&
		(r.TimeoutSeconds == 0 || r.TimeoutSeconds == next.TimeoutSeconds)
}

// PlatformSecret is a sealed platform secret of an environment (secrets.Box.SealOrgSecret,
// purpose platform-secret, id <environment>/<name>).
type PlatformSecret struct {
	OrgID         string
	ProjectID     string
	EnvironmentID string
	Name          string
	Cipher        []byte
	Nonce         []byte
	CreatedAt     time.Time
}

// CronStore is the org-scoped part (embedded in OrgStore).
type CronStore interface {
	// CronJobs lists every job of the project (UI jobs and the file jobs of every environment).
	CronJobs(ctx context.Context, projectID string) ([]CronJob, error)
	CronJob(ctx context.Context, id string) (*CronJob, error)
	// CreateCronJob inserts j (ID, timestamps set when empty). The service must be this org's,
	// in j.ProjectID and not being deleted (core.ErrNotFound); a name taken in the same scope
	// (service, environment) is core.ErrConflict.
	CreateCronJob(ctx context.Context, j *CronJob) error
	// UpdateCronJob writes the definition fields (name, schedule, target, timeout, previews,
	// enabled) of j.ID and its updated_at.
	UpdateCronJob(ctx context.Context, j *CronJob) error
	// DeleteCronJob removes the job with its runs, logs and cursors.
	DeleteCronJob(ctx context.Context, id string) error
	// SyncFileCronJobs makes the file jobs of (service, environment) equal to crons: jobs with a
	// name in crons are updated in place (keeping their id, runs and cursors), new ones are
	// added, the others deleted. It returns the jobs now there.
	SyncFileCronJobs(ctx context.Context, serviceID, environmentID, source string, crons []berthjson.Cron, at time.Time) ([]CronJob, error)

	// SetDeploymentJobConfig stores what a deployment declared (berthjson.Config as JSON);
	// DeploymentJobConfig returns it, core.ErrNotFound when it declared nothing.
	SetDeploymentJobConfig(ctx context.Context, deploymentID string, config []byte) error
	DeploymentJobConfig(ctx context.Context, deploymentID string) ([]byte, error)

	// CreateCronRun inserts r and prunes the job's older runs in that environment (rows past
	// CronRunsKept; logs past CronRunLogsKept or CronRunLogMaxAge). With cursor set, the job's
	// cursor in that environment moves to cursor in the same transaction.
	CreateCronRun(ctx context.Context, r *CronRun, cursor time.Time) error
	CronRun(ctx context.Context, id string) (*CronRun, error)
	// CronRuns lists the job's runs in the environment, newest first.
	CronRuns(ctx context.Context, jobID, environmentID string, limit int) ([]CronRun, error)
	// CronRunsForCleanup lists every retained run in an environment, including unfinished
	// and result_unknown records older than the history page. The environment is org-scoped.
	CronRunsForCleanup(ctx context.Context, environmentID string) ([]CronRun, error)
	// UnfinishedCronRun is the job's queued, running or recovering run in the environment
	// (core.ErrNotFound when there is none).
	UnfinishedCronRun(ctx context.Context, jobID, environmentID string) (*CronRun, error)
	// UpdateCronRun writes the run's status and result fields while its stored status is one of
	// from (CAS; core.ErrConflict otherwise; no from: any).
	UpdateCronRun(ctx context.Context, r *CronRun, from ...string) error
	// AppendCronRunLog appends to the run's log, keeping its last CronRunLogMax bytes. Nothing
	// is written once the logs were pruned.
	AppendCronRunLog(ctx context.Context, runID string, chunk []byte) error
	CronRunLog(ctx context.Context, runID string) ([]byte, error)
	// PruneCronRunLogs applies the log retention to every run of the project (the hourly
	// sweep; CreateCronRun prunes as it goes). It returns how many logs it deleted.
	PruneCronRunLogs(ctx context.Context, projectID string, now time.Time) (int, error)

	// CronCursor is the last slot handled for the job in the environment (zero: none).
	CronCursor(ctx context.Context, jobID, environmentID string) (time.Time, error)
	SetCronCursor(ctx context.Context, jobID, environmentID string, slot time.Time) error
	// DeleteCronCursors forgets the job's cursors (its schedule changed or it was turned on).
	DeleteCronCursors(ctx context.Context, jobID string) error

	// PlatformSecret is the environment's sealed secret (core.ErrNotFound when it has none).
	PlatformSecret(ctx context.Context, environmentID, name string) (*PlatformSecret, error)
	// CreatePlatformSecret stores s unless the environment has one by that name already; either
	// way it returns the stored one (concurrent first uses agree on one value).
	CreatePlatformSecret(ctx context.Context, s *PlatformSecret) (*PlatformSecret, error)
}

// CronSystemStore is the platform-wide part (embedded in SystemStore).
type CronSystemStore interface {
	// CronProjects are the (org, project) pairs that have at least one job (the scheduler);
	// callers reload everything through Org(org).
	CronProjects(ctx context.Context) ([][2]string, error)
	// UnfinishedCronRuns are the queued, running and recovering runs of every org, oldest first
	// (dispatch and restart recovery).
	UnfinishedCronRuns(ctx context.Context) ([]CronRun, error)
}
