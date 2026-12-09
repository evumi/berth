package core

import (
	"slices"
	"time"
)

// IsRelease reports whether the deployment publishes a version someone chose (a manual
// deploy, a push, a promotion, an inbound webhook, a rollback), as opposed to the platform
// re-running what is already live (failover, node drain, a setting that restarts, a scale).
// Release policies only ever hold or refuse releases, so a freeze never stops a failover.
// A trigger this does not know is a release: a new way to ship code must be listed here on
// purpose before it escapes the policy.
func (d *Deployment) IsRelease() bool {
	switch d.Trigger {
	case "config", "pr", "wake", TriggerMigrate, TriggerScale, TriggerResume, TriggerRestartRetry:
		return false
	}
	return true
}

// TriggerResume is the Deployment.Trigger of resuming a paused service: the image of its last
// live deployment starts again, with nothing rebuilt.
const TriggerResume = "resume"

// TriggerRestartRetry is the Deployment.Trigger of the one retry the panel queues for a
// deployment a panel restart interrupted. It re-runs the same artifact (RollbackOf names the
// interrupted deployment), so it is not a new release.
const TriggerRestartRetry = "restart-retry"

// InProgress reports whether the deployment is on its way to an outcome: queued or running,
// and not held for approval. A held release may wait for hours, so nothing that waits for
// deployments to finish (recovery, failover, scaling) may wait for it. Ask this instead of
// !Status.Terminal() wherever "a deployment is under way" decides something.
func (d *Deployment) InProgress() bool { return !d.Status.Terminal() && !d.AwaitingApproval }

// IsRollback reports whether the release re-runs an earlier deployment's image.
func (d *Deployment) IsRollback() bool { return d.Trigger == "rollback" }

// ReleasePolicy is what a project (ProjectID) or an org's default (ProjectID "") requires of
// production releases. A project's policy replaces the org's whole policy.
type ReleasePolicy struct {
	OrgID     string `json:"org_id"`
	ProjectID string `json:"project_id,omitempty"`
	// DeployerRoles lists the roles that may release to production: any subset of {owner, eng, qa},
	// always including owner, never viewer. Default: ["owner", "eng"].
	DeployerRoles []Role `json:"deployer_roles"`
	// Deployers is retained for backward compatibility with older clients; derived from DeployerRoles.
	Deployers Role `json:"deployers"`
	// RequiredApprovals (0-3) holds a release until that many approvers accepted it.
	RequiredApprovals int `json:"required_approvals"`
	// ApproverRoles lists the roles that may approve production releases: any subset of
	// {owner, eng, qa}, always including owner, never viewer. Default: ["owner"].
	ApproverRoles []Role `json:"approver_roles"`
	// Approvers is retained for backward compatibility with older clients; derived from ApproverRoles.
	Approvers Role `json:"approvers"`
	// ForbidSelfApproval makes the user who created a release leave its approval to others.
	// By default whoever may approve may approve their own release too: the policy is about
	// who is trusted to let a release through, and they stay free to ask someone else.
	ForbidSelfApproval bool `json:"forbid_self_approval"`
	// RollbackNeedsApproval puts rollbacks under RequiredApprovals too. Freezes never stop one.
	RollbackNeedsApproval bool `json:"rollback_needs_approval"`
	// ApprovalTimeoutHours cancels a release nobody decided on (1-168, default 24).
	ApprovalTimeoutHours int            `json:"approval_timeout_hours"`
	Freezes              []FreezeWindow `json:"freezes"`
	UpdatedBy            string         `json:"updated_by,omitempty"`
	UpdatedAt            time.Time      `json:"updated_at"`
}

// EffectiveDeployerRoles returns the normalized canonical deployer role set for p.
func (p *ReleasePolicy) EffectiveDeployerRoles() []Role {
	if p == nil {
		return []Role{RoleOwner, RoleEng}
	}
	if len(p.DeployerRoles) > 0 {
		return CanonicalReleaseRoles(p.DeployerRoles)
	}
	if p.Deployers != "" {
		switch NormalizeRole(p.Deployers) {
		case RoleOwner:
			return []Role{RoleOwner}
		case RoleEng:
			return []Role{RoleOwner, RoleEng}
		case RoleQA:
			return []Role{RoleOwner, RoleQA}
		}
	}
	return []Role{RoleOwner, RoleEng}
}

// EffectiveApproverRoles returns the normalized canonical approver role set for p.
func (p *ReleasePolicy) EffectiveApproverRoles() []Role {
	if p == nil {
		return []Role{RoleOwner}
	}
	if len(p.ApproverRoles) > 0 {
		return CanonicalReleaseRoles(p.ApproverRoles)
	}
	if p.Approvers != "" {
		switch NormalizeRole(p.Approvers) {
		case RoleOwner:
			return []Role{RoleOwner}
		case RoleEng:
			return []Role{RoleOwner, RoleEng}
		case RoleQA:
			return []Role{RoleOwner, RoleQA}
		}
	}
	return []Role{RoleOwner}
}

func legacyRoleFromSet(roles []Role) Role {
	if slices.Contains(roles, RoleEng) {
		return RoleEng
	}
	if slices.Contains(roles, RoleQA) {
		return RoleQA
	}
	return RoleOwner
}

// Defaults fills zero fields and synchronizes legacy single-role fields with the role sets.
func (p *ReleasePolicy) Defaults() {
	p.DeployerRoles = p.EffectiveDeployerRoles()
	p.Deployers = legacyRoleFromSet(p.DeployerRoles)
	p.ApproverRoles = p.EffectiveApproverRoles()
	p.Approvers = legacyRoleFromSet(p.ApproverRoles)
	if p.ApprovalTimeoutHours == 0 {
		p.ApprovalTimeoutHours = 24
	}
	if p.Freezes == nil {
		p.Freezes = []FreezeWindow{}
	}
}

// Freeze window kinds.
const (
	FreezeOnce   = "once"
	FreezeWeekly = "weekly"
)

// FreezeWindow is a time range in which production releases are refused. Once: from Start
// until End. Weekly: every week from StartDay at StartTime until EndDay at EndTime (it may
// wrap over the end of the week), on the wall clock of Timezone.
type FreezeWindow struct {
	Name  string    `json:"name"`
	Kind  string    `json:"kind"`
	Start time.Time `json:"start,omitzero"`
	End   time.Time `json:"end,omitzero"`
	// Days are 0 (Sunday) to 6; times are "HH:MM".
	StartDay  int    `json:"start_day,omitempty"`
	StartTime string `json:"start_time,omitempty"`
	EndDay    int    `json:"end_day,omitempty"`
	EndTime   string `json:"end_time,omitempty"`
	Timezone  string `json:"timezone,omitempty"` // IANA name; "" is UTC
}

// Approval decisions.
const (
	ApprovalApproved = "approved"
	ApprovalRejected = "rejected"
)

// DeploymentApproval is one user's decision on a release that awaits approval.
type DeploymentApproval struct {
	DeploymentID string    `json:"deployment_id"`
	UserID       string    `json:"user_id"`
	Decision     string    `json:"decision"`
	Comment      string    `json:"comment,omitempty"`
	At           time.Time `json:"at"`
}
