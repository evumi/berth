package core

import "time"

// RunnerExecutionMode selects how a GitHub Actions job executes.
type RunnerExecutionMode string

const (
	// RunnerModeAuto picks the cheapest eligible tier: gVisor sandbox on free nodes, dedicated CI
	// host when full Docker is requested on free hardware, else an elastic standalone VM.
	RunnerModeAuto RunnerExecutionMode = "auto"
	// RunnerModeSandbox forces gVisor sandboxed container execution on static/cluster nodes (no Docker daemon).
	RunnerModeSandbox RunnerExecutionMode = "sandbox"
	// RunnerModeDedicatedCI requires a dedicated CI-only static host (worker=false, ingress=false).
	RunnerModeDedicatedCI RunnerExecutionMode = "dedicated_ci"
	// RunnerModeVM forces an isolated cloud VM (standalone_runner) with native Docker/Compose support.
	RunnerModeVM RunnerExecutionMode = "vm"
)

// RunnerJobStatus tracks the lifecycle of one GitHub Actions job handled by Berth.
type RunnerJobStatus string

const (
	RunnerJobQueued       RunnerJobStatus = "queued"
	RunnerJobProvisioning RunnerJobStatus = "provisioning"
	RunnerJobRunning      RunnerJobStatus = "running"
	RunnerJobCompleted    RunnerJobStatus = "completed"
	RunnerJobFailed       RunnerJobStatus = "failed"
	RunnerJobCancelled    RunnerJobStatus = "cancelled"
	RunnerJobRejected     RunnerJobStatus = "rejected"
)

// IsTerminal reports whether the runner job is finished.
func (s RunnerJobStatus) IsTerminal() bool {
	switch s {
	case RunnerJobCompleted, RunnerJobFailed, RunnerJobCancelled, RunnerJobRejected:
		return true
	}
	return false
}

// RunnerProfile maps GitHub workflow_job labels within an organization to Berth runner execution
// preferences and optional elastic fallback pools.
type RunnerProfile struct {
	ID               string              `json:"id"`
	OrgID            string              `json:"org_id"`
	Name             string              `json:"name"`
	MatchLabels      []string            `json:"match_labels"`
	PoolIDs          []string            `json:"pool_ids,omitempty"` // ordered fallback elastic machine pools
	ExecutionMode    RunnerExecutionMode `json:"execution_mode"`
	RequireDocker    bool                `json:"require_docker"`
	Image            string              `json:"image,omitempty"` // container runner image for sandbox/dedicated_ci
	Arch             string              `json:"arch,omitempty"`  // "amd64" | "arm64" | "" (any)
	CPUMilli         int                 `json:"cpu_milli"`
	MemoryMB         int                 `json:"memory_mb"`
	TimeoutMinutes   int                 `json:"timeout_minutes"`
	AllowPublicRepos bool                `json:"allow_public_repos"`
	AllowForkPRs     bool                `json:"allow_fork_prs"`
	CacheEnabled     bool                `json:"cache_enabled"`
	Enabled          bool                `json:"enabled"`
	CreatedAt        time.Time           `json:"created_at"`
	UpdatedAt        time.Time           `json:"updated_at"`
}

// RunnerJob records one GitHub Actions workflow_job scheduled onto Berth compute.
type RunnerJob struct {
	ID                   string              `json:"id"`
	OrgID                string              `json:"org_id"`
	ProfileID            string              `json:"profile_id"`
	GitHubInstallationID int64               `json:"github_installation_id"`
	GitHubRepoID         int64               `json:"github_repo_id"`
	GitHubRepoFullName   string              `json:"github_repo_full_name"`
	GitHubRunID          int64               `json:"github_run_id"`
	GitHubJobID          int64               `json:"github_job_id"`
	HeadSHA              string              `json:"head_sha,omitempty"`
	IsPrivate            bool                `json:"is_private"`
	IsForkPR             bool                `json:"is_fork_pr"`
	IsPR                 bool                `json:"is_pr"`
	Labels               []string            `json:"labels"`
	Status               RunnerJobStatus     `json:"status"`
	ExecutionMode        RunnerExecutionMode `json:"execution_mode"`
	TierUsed             string              `json:"tier_used,omitempty"` // "static_free" | "hourly_reuse" | "elastic_vm"
	NodeID               string              `json:"node_id,omitempty"`
	MachineID            string              `json:"machine_id,omitempty"`
	LeaseID              string              `json:"lease_id,omitempty"`
	ContainerID          string              `json:"container_id,omitempty"`
	Error                string              `json:"error,omitempty"`
	QueuedAt             time.Time           `json:"queued_at"`
	StartedAt            time.Time           `json:"started_at,omitzero"`
	FinishedAt           time.Time           `json:"finished_at,omitzero"`
	BillableSeconds      int                 `json:"billable_seconds"`
}
