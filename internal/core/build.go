package core

import "time"

// Build executors (Service.Build.Executor). The empty value is BuildExecutorBerth, so services
// created before the setting existed keep building on a node.
const (
	BuildExecutorBerth   = "berth"
	BuildExecutorActions = "github_actions"
)

// Actions build triggers. With dispatch Berth starts the trusted workflow for every deployment;
// with external the repository's own workflow builds on push and reports the image, and Berth
// only waits for it. Never both, so one commit is never built twice.
const (
	ActionsTriggerDispatch = "dispatch"
	ActionsTriggerExternal = "external"
)

// Service.ProductionDeploy values ("" reads as auto).
const (
	ProductionDeployAuto   = "auto"
	ProductionDeployManual = "manual"
)

// Build is where a Git service's image is built.
type Build struct {
	Executor string        `json:"executor"`
	Actions  *ActionsBuild `json:"actions,omitempty"`
}

// Remote reports whether images are built by GitHub Actions instead of a Berth node.
func (b Build) Remote() bool { return b.Executor == BuildExecutorActions && b.Actions != nil }

// ActionsBuild configures builds on GitHub Actions runners (GitHub-hosted or self-hosted).
type ActionsBuild struct {
	Trigger string `json:"trigger"`
	// Workflow is the caller workflow's path on the default branch.
	Workflow string `json:"workflow"`
	RunsOn   RunsOn `json:"runs_on"`
	// ImageRepository is where the runner pushes (no tag, no digest). Deployments pin
	// ImageRepository@sha256:<digest>.
	ImageRepository string `json:"image_repository"`
	// RegistryCredentialID names the org registry credential used to pull a private image.
	RegistryCredentialID string `json:"registry_credential_id,omitempty"`
	TimeoutMinutes       int    `json:"timeout_minutes"`
	// AllowForkOnSelfHosted lets approved fork pull requests build on self-hosted runners,
	// which then run code from outside the repository.
	AllowForkOnSelfHosted bool `json:"allow_fork_on_self_hosted,omitempty"`
}

// RunsOn selects runners: labels, a runner group, or both.
type RunsOn struct {
	Labels []string `json:"labels,omitempty"`
	Group  string   `json:"group,omitempty"`
}

// KnownHosted identifies built-in hosted runner selections; custom labels require fork opt-in.
func (r RunsOn) KnownHosted() bool {
	if r.Group != "" || len(r.Labels) > 1 {
		return false
	}
	if len(r.Labels) == 0 {
		return true
	}
	switch r.Labels[0] {
	case "ubuntu-latest", "ubuntu-24.04", "ubuntu-22.04", "windows-latest", "windows-2022", "windows-2025", "macos-latest", "macos-14", "macos-15":
		return true
	}
	return false
}

// RemoteBuild states.
type RemoteBuildStatus string

const (
	RemoteDispatching RemoteBuildStatus = "dispatching"
	RemoteQueued      RemoteBuildStatus = "queued"
	RemoteInProgress  RemoteBuildStatus = "in_progress"
	RemoteReady       RemoteBuildStatus = "artifact_ready"
	RemoteConsumed    RemoteBuildStatus = "consumed"
	RemoteFailed      RemoteBuildStatus = "failed"
	RemoteCancelled   RemoteBuildStatus = "cancelled"
	RemoteTimedOut    RemoteBuildStatus = "timed_out"
	RemoteSuperseded  RemoteBuildStatus = "superseded"
)

// Terminal reports whether the build accepts no more results.
func (s RemoteBuildStatus) Terminal() bool {
	switch s {
	case RemoteConsumed, RemoteFailed, RemoteCancelled, RemoteTimedOut, RemoteSuperseded:
		return true
	}
	return false
}

// Waiting reports whether a result may still arrive.
func (s RemoteBuildStatus) Waiting() bool {
	return s == RemoteDispatching || s == RemoteQueued || s == RemoteInProgress
}

// RemoteBuild is one image build of a deployment on GitHub Actions. Everything a callback is
// checked against is recorded here when Berth asks for the build; nothing comes from the
// callback's body except the result.
type RemoteBuild struct {
	ID             string            `json:"id"`
	OrgID          string            `json:"org_id"`
	DeploymentID   string            `json:"deployment_id"`
	ServiceID      string            `json:"service_id"`
	EnvironmentID  string            `json:"environment_id"`
	Trigger        string            `json:"trigger"`
	RepoID         int64             `json:"repo_id"`
	OwnerID        int64             `json:"owner_id"`
	InstallationID int64             `json:"installation_id"`
	Repo           string            `json:"repo"` // owner/name when dispatched (display)
	WorkflowPath   string            `json:"workflow"`
	DispatchRef    string            `json:"dispatch_ref"` // branch the workflow file is read from
	SourceSHA      string            `json:"source_sha"`   // the commit Berth asked for
	PRNumber       int               `json:"pr_number,omitempty"`
	HeadSHA        string            `json:"head_sha,omitempty"`
	MergeSHA       string            `json:"merge_sha,omitempty"` // shown, never built
	BuiltSHA       string            `json:"built_sha,omitempty"`
	Fork           bool              `json:"fork,omitempty"`
	RunID          int64             `json:"run_id,omitempty"`
	RunAttempt     int               `json:"run_attempt,omitempty"`
	RunURL         string            `json:"run_url,omitempty"`
	RunnerEnv      string            `json:"runner_environment,omitempty"` // github-hosted | self-hosted
	ImageRepo      string            `json:"image_repository"`
	ImageDigest    string            `json:"image_digest,omitempty"`
	Status         RemoteBuildStatus `json:"status"`
	Error          string            `json:"error,omitempty"`
	DeadlineAt     time.Time         `json:"deadline_at"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// Image is the pinned reference deployments use.
func (b *RemoteBuild) Image() string {
	if b.ImageDigest == "" {
		return ""
	}
	return b.ImageRepo + "@" + b.ImageDigest
}

// RegistryCredential pulls private images. The password is sealed and never returned.
type RegistryCredential struct {
	ID        string    `json:"id"`
	OrgID     string    `json:"org_id"`
	Name      string    `json:"name"`
	Server    string    `json:"server"`
	Username  string    `json:"username"`
	Last4     string    `json:"password_last4"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ExecutorFor is the executor a new deployment of s is queued with: GitHub Actions only for a
// Git deployment that builds (rollbacks and redeploys reuse an image).
func (s *Service) ExecutorFor(d *Deployment) string {
	if s.Source.Type == SourceGit && s.Build.Remote() && d.RollbackOf == "" && d.Image == "" {
		return BuildExecutorActions
	}
	return ""
}

// ManualProductionDeploy reports whether pushes wait for a member before production deploys.
func (s *Service) ManualProductionDeploy() bool { return s.ProductionDeploy == ProductionDeployManual }

// IsCommitSHA accepts only full lowercase SHA-1 object IDs, not refs or abbreviated IDs.
func IsCommitSHA(ref string) bool {
	if len(ref) != 40 {
		return false
	}
	for i := range len(ref) {
		c := ref[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
