package core

import (
	"slices"
	"strings"
	"time"
)

// Role is an organization or project membership role.
// Standard org roles are owner, eng, qa and viewer. Project memberships use admin, eng, qa
// and viewer. Legacy "member" is normalized to eng for backward compatibility.
type Role string

const (
	RoleOwner        Role = "owner"
	RoleProjectAdmin Role = "admin"
	RoleEng          Role = "eng"
	// RoleMember is an alias for RoleEng kept for backward compatibility with older callers.
	RoleMember Role = RoleEng
	RoleQA     Role = "qa"
	RoleViewer Role = "viewer"
)

// AccessScope determines whether an organization member can see every project or only the
// projects explicitly granted in project_memberships.
type AccessScope string

const (
	ScopeAllProjects      AccessScope = "all_projects"
	ScopeSelectedProjects AccessScope = "selected_projects"
)

// NormalizeRole maps legacy role names ("member") to their canonical form ("eng").
func NormalizeRole(r Role) Role {
	switch strings.ToLower(strings.TrimSpace(string(r))) {
	case "owner":
		return RoleOwner
	case "admin":
		return RoleProjectAdmin
	case "eng", "member":
		return RoleEng
	case "qa":
		return RoleQA
	case "viewer":
		return RoleViewer
	default:
		return Role(strings.ToLower(strings.TrimSpace(string(r))))
	}
}

// ValidOrgRole reports whether r (after normalization) is a valid organization role.
func ValidOrgRole(r Role) bool {
	switch NormalizeRole(r) {
	case RoleOwner, RoleEng, RoleQA, RoleViewer:
		return true
	}
	return false
}

// ValidProjectRole reports whether r (after normalization) is a valid project membership role.
func ValidProjectRole(r Role) bool {
	switch NormalizeRole(r) {
	case RoleProjectAdmin, RoleEng, RoleQA, RoleViewer:
		return true
	}
	return false
}

// NormalizeAccessScope returns ScopeAllProjects when empty, otherwise the trimmed lowercase value.
func NormalizeAccessScope(s AccessScope) AccessScope {
	v := strings.ToLower(strings.TrimSpace(string(s)))
	if v == "" {
		return ScopeAllProjects
	}
	return AccessScope(v)
}

// ValidAccessScope reports whether s (after normalization) is a known membership access scope.
func ValidAccessScope(s AccessScope) bool {
	switch NormalizeAccessScope(s) {
	case ScopeAllProjects, ScopeSelectedProjects:
		return true
	}
	return false
}

// Can reports whether the role meets a coarse org-level role check. Prefer the explicit
// capability predicates below for project and environment actions.
func (r Role) Can(level Role) bool {
	nr := NormalizeRole(r)
	nl := NormalizeRole(level)
	rank := map[Role]int{
		RoleViewer:       1,
		RoleQA:           2,
		RoleEng:          3,
		RoleProjectAdmin: 4,
		RoleOwner:        5,
	}
	return rank[nr] >= rank[nl] && rank[nl] > 0
}

// ProjectMembership is one user's explicit project-level role inside an organization.
type ProjectMembership struct {
	OrgID     string    `json:"org_id"`
	ProjectID string    `json:"project_id"`
	UserID    string    `json:"user_id"`
	Role      Role      `json:"role"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ProjectGrant is a project membership attached to an invitation or member-add request.
type ProjectGrant struct {
	ProjectID string `json:"project_id"`
	Role      Role   `json:"role"`
}

// EffectiveProjectRole resolves a user's effective role in a single project.
// Owners always have RoleOwner across all projects. An explicit project membership overrides
// the org role for non-owners. A selected_projects member without a project membership has no
// access (returns "", false -> 404 invisibility).
func EffectiveProjectRole(orgRole Role, scope AccessScope, projectRole Role, hasProjectMembership bool) (Role, bool) {
	nr := NormalizeRole(orgRole)
	if nr == RoleOwner {
		return RoleOwner, true
	}
	if hasProjectMembership {
		pr := NormalizeRole(projectRole)
		if ValidProjectRole(pr) {
			return pr, true
		}
		return "", false
	}
	if NormalizeAccessScope(scope) == ScopeSelectedProjects {
		return "", false
	}
	if ValidOrgRole(nr) {
		return nr, true
	}
	return "", false
}

// CanManageOrg reports whether orgRole may administer organization-wide settings and members.
func CanManageOrg(orgRole Role) bool {
	return NormalizeRole(orgRole) == RoleOwner
}

// CanAdminProject reports whether the caller may administer a project's members and release policy.
func CanAdminProject(projectRole, orgRole Role) bool {
	return NormalizeRole(orgRole) == RoleOwner || NormalizeRole(projectRole) == RoleProjectAdmin
}

// CanEditArchitecture reports whether role may create/edit/delete services, domains, capabilities,
// build config, cron/queue definitions, and similar architectural resources.
func CanEditArchitecture(role Role) bool {
	switch NormalizeRole(role) {
	case RoleOwner, RoleProjectAdmin, RoleEng:
		return true
	}
	return false
}

// CanWriteEnv reports whether role may write environment variables or config in envKind.
// QA may write ONLY preview (non-production) environments.
func CanWriteEnv(role Role, envKind EnvKind) bool {
	switch NormalizeRole(role) {
	case RoleOwner, RoleProjectAdmin, RoleEng:
		return true
	case RoleQA:
		return envKind == EnvPreview
	}
	return false
}

// CanRevealSecrets reports whether role may reveal saved variables or database credentials
// in envKind. QA may reveal ONLY preview secrets, never production.
func CanRevealSecrets(role Role, envKind EnvKind) bool {
	switch NormalizeRole(role) {
	case RoleOwner, RoleProjectAdmin, RoleEng:
		return true
	case RoleQA:
		return envKind == EnvPreview
	}
	return false
}

// CanOperateTerminal reports whether role may open an interactive container terminal in envKind.
// Owners always may; admin/eng may when orgTerminalForMembers is enabled; QA may ONLY in preview
// when orgTerminalForMembers is enabled, never production.
func CanOperateTerminal(role Role, envKind EnvKind, orgTerminalForMembers bool) bool {
	switch NormalizeRole(role) {
	case RoleOwner:
		return true
	case RoleProjectAdmin, RoleEng:
		return orgTerminalForMembers
	case RoleQA:
		return orgTerminalForMembers && envKind == EnvPreview
	}
	return false
}

// CanQueryDatabase reports whether role may execute a database query in envKind.
// Owner/admin/eng may read and write; QA may read and write in preview, and read-only in
// production; viewers cannot query databases.
func CanQueryDatabase(role Role, envKind EnvKind, writeOp bool) bool {
	switch NormalizeRole(role) {
	case RoleOwner, RoleProjectAdmin, RoleEng:
		return true
	case RoleQA:
		if !writeOp {
			return true
		}
		return envKind == EnvPreview
	}
	return false
}

// CanManageMonitorsAndSilences reports whether role may create/edit/delete uptime monitors and
// alert silences.
func CanManageMonitorsAndSilences(role Role) bool {
	switch NormalizeRole(role) {
	case RoleOwner, RoleProjectAdmin, RoleEng, RoleQA:
		return true
	}
	return false
}

// CanTriageErrors reports whether role may triage error tracking issues (resolve, ignore, reopen, assign).
func CanTriageErrors(role Role) bool {
	switch NormalizeRole(role) {
	case RoleOwner, RoleProjectAdmin, RoleEng, RoleQA:
		return true
	}
	return false
}

// CanReadProject reports whether role grants read access to a project.
func CanReadProject(role Role) bool {
	switch NormalizeRole(role) {
	case RoleOwner, RoleProjectAdmin, RoleEng, RoleQA, RoleViewer:
		return true
	}
	return false
}

// ReleaseRoleOrder is the canonical display and serialization order of release policy roles.
var ReleaseRoleOrder = []Role{RoleOwner, RoleEng, RoleQA}

// CanonicalReleaseRoles normalizes, guarantees RoleOwner, and deduplicates roles in stable order.
func CanonicalReleaseRoles(roles []Role) []Role {
	seen := map[Role]bool{RoleOwner: true}
	for _, r := range roles {
		nr := NormalizeRole(r)
		if nr == RoleProjectAdmin {
			nr = RoleEng
		}
		if slices.Contains(ReleaseRoleOrder, nr) {
			seen[nr] = true
		}
	}
	out := make([]Role, 0, len(seen))
	for _, r := range ReleaseRoleOrder {
		if seen[r] {
			out = append(out, r)
		}
	}
	return out
}
