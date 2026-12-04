import { normalizeReleaseRoles } from './release'
import { normalizeRole, type EnvKind, type OrgMembership, type ProjectRole, type ReleasePolicy, type ReleaseRole, type Role } from './types'

export function can(role: Role | ProjectRole, level: Role): boolean {
  const rank: Record<string, number> = { viewer: 1, qa: 2, eng: 3, member: 3, admin: 3, owner: 4 }
  const target = level === 'member' ? 'eng' : level
  return (rank[role] ?? 1) >= (rank[target] ?? 4)
}

export function canAdminProject(orgRole: Role, projectRole?: Role | ProjectRole): boolean {
  return normalizeRole(orgRole) === 'owner' || projectRole === 'admin'
}

export function canEditArchitecture(role: Role | ProjectRole): boolean {
  if (role === 'admin') return true
  const norm = normalizeRole(role)
  return norm === 'owner' || norm === 'eng'
}

export function canWriteEnv(role: Role | ProjectRole, envKind: EnvKind = 'production'): boolean {
  if (canEditArchitecture(role)) return true
  return normalizeRole(role) === 'qa' && envKind === 'preview'
}

function releaseMatchRole(role: Role | ProjectRole): ReleaseRole | 'viewer' {
  if (role === 'admin') return 'eng'
  return normalizeRole(role)
}

/** Whether a caller with effective project role may release to production under the effective policy. */
export function canDeployProduction(
  role: Role | ProjectRole,
  policy?: Pick<ReleasePolicy, 'deployers' | 'deployer_roles'> | null,
): boolean {
  const nr = releaseMatchRole(role)
  if (nr === 'owner') return true
  if (nr === 'viewer') return false
  if (!policy) return nr === 'eng'
  return normalizeReleaseRoles(policy.deployer_roles, policy.deployers, ['owner', 'eng']).includes(nr)
}

/** Whether a caller may trigger deploy/rollback/redeploy in the given environment. */
export function canDeployEnv(
  role: Role | ProjectRole,
  envKind: EnvKind = 'production',
  policy?: Pick<ReleasePolicy, 'deployers' | 'deployer_roles'> | null,
): boolean {
  if (envKind === 'preview') return canWriteEnv(role, 'preview')
  return canDeployProduction(role, policy)
}

/** Whether a caller may cancel an in-flight deployment in the given environment. */
export function canCancelDeployment(
  role: Role | ProjectRole,
  envKind: EnvKind = 'production',
  policy?: Pick<ReleasePolicy, 'deployers' | 'deployer_roles'> | null,
): boolean {
  if (envKind === 'preview') return canWriteEnv(role, 'preview')
  return canDeployProduction(role, policy) || canWriteEnv(role, 'production')
}

/** Whether the UI should load the project's release policy to evaluate production release controls. */
export function shouldQueryReleasePolicy(
  role: Role | ProjectRole,
  envKind: EnvKind = 'production',
  isWorker = false,
): boolean {
  if (envKind !== 'production' || isWorker) return false
  return canEditArchitecture(role) || normalizeRole(role) === 'qa'
}

export function canQueryDatabase(role: Role | ProjectRole, envKind: EnvKind = 'production', write = false): boolean {
  if (canEditArchitecture(role)) return true
  if (normalizeRole(role) === 'qa') return !write || envKind === 'preview'
  return false
}

export function canManageMonitorsOrSilences(role: Role | ProjectRole): boolean {
  if (role === 'admin') return true
  const norm = normalizeRole(role)
  return norm === 'owner' || norm === 'eng' || norm === 'qa'
}

export function canTriageErrors(role: Role | ProjectRole): boolean {
  if (role === 'admin') return true
  const norm = normalizeRole(role)
  return norm === 'owner' || norm === 'eng' || norm === 'qa'
}

export function effectiveProjectRoleFor(m: OrgMembership | undefined, project: string): Role | ProjectRole {
  if (!m) return 'viewer'
  const orgRole = normalizeRole(m.role)
  if (orgRole === 'owner') return 'owner'
  const pr = m.project_roles?.[project]
  if (pr) return pr
  if (m.access_scope === 'selected_projects') return 'viewer'
  return orgRole
}

export function canManageAnyMonitorsOrSilences(m: OrgMembership | undefined): boolean {
  if (!m) return false
  const orgRole = normalizeRole(m.role)
  if (orgRole === 'owner') return true
  if (m.access_scope !== 'selected_projects' && canManageMonitorsOrSilences(orgRole)) return true
  return Object.values(m.project_roles ?? {}).some((r) => canManageMonitorsOrSilences(r))
}

/** Whether the caller can view org-level isolated sandboxes (owners or org-wide members). */
export function canAccessSandboxes(m: OrgMembership | undefined): boolean {
  if (!m) return false
  if (normalizeRole(m.role) === 'owner') return true
  return m.access_scope !== 'selected_projects'
}

/** Whether the caller can create, exec, edit files, expose ports, snapshot, or destroy org-level sandboxes. */
export function canOperateSandboxes(m: OrgMembership | undefined): boolean {
  if (!m) return false
  const orgRole = normalizeRole(m.role)
  if (orgRole === 'owner') return true
  return m.access_scope !== 'selected_projects' && orgRole === 'eng'
}
