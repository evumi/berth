import { describe, expect, it } from 'vitest'
import {
  can,
  canAccessSandboxes,
  canAdminProject,
  canCancelDeployment,
  canDeployEnv,
  canDeployProduction,
  canEditArchitecture,
  canManageAnyMonitorsOrSilences,
  canManageMonitorsOrSilences,
  canOperateSandboxes,
  canQueryDatabase,
  canTriageErrors,
  canWriteEnv,
  effectiveProjectRoleFor,
  shouldQueryReleasePolicy,
} from './rbac'
import type { OrgMembership, ReleasePolicy } from './types'

const makeMem = (overrides: Partial<OrgMembership> = {}): OrgMembership => ({
  org: {
    id: 'org_1',
    name: 'Acme',
    slug: 'acme',
    created_at: '2026-01-01T00:00:00Z',
    max_services: 10,
    max_memory_mb: 4096,
    max_cpu_milli: 4000,
    max_previews: 5,
    max_public_ports: 5,
    max_sandboxes: 10,
    max_sandbox_cpu_milli: 8000,
    max_sandbox_memory_mb: 8192,
    terminal_for_members: true,
  },
  role: 'viewer',
  access_scope: 'all_projects',
  ...overrides,
})

describe('frontend RBAC helpers', () => {
  it('enforces QA preview-only env writes and prod read-only DB queries', () => {
    expect(canEditArchitecture('owner')).toBe(true)
    expect(canEditArchitecture('admin')).toBe(true)
    expect(canEditArchitecture('eng')).toBe(true)
    expect(canEditArchitecture('member')).toBe(true)
    expect(canEditArchitecture('qa')).toBe(false)
    expect(canEditArchitecture('viewer')).toBe(false)

    expect(canWriteEnv('qa', 'production')).toBe(false)
    expect(canWriteEnv('qa', 'preview')).toBe(true)
    expect(canWriteEnv('eng', 'production')).toBe(true)
    expect(canWriteEnv('viewer', 'preview')).toBe(false)

    expect(canQueryDatabase('qa', 'production', false)).toBe(true)
    expect(canQueryDatabase('qa', 'production', true)).toBe(false)
    expect(canQueryDatabase('qa', 'preview', true)).toBe(true)
    expect(canQueryDatabase('eng', 'production', true)).toBe(true)
    expect(canQueryDatabase('viewer', 'preview', false)).toBe(false)
  })

  it('allows project admins to manage project release controls and monitors/silences', () => {
    expect(canAdminProject('owner', 'viewer')).toBe(true)
    expect(canAdminProject('viewer', 'admin')).toBe(true)
    expect(canAdminProject('eng', 'eng')).toBe(false)

    expect(canManageMonitorsOrSilences('qa')).toBe(true)
    expect(canManageMonitorsOrSilences('admin')).toBe(true)
    expect(canManageMonitorsOrSilences('viewer')).toBe(false)

    expect(canTriageErrors('owner')).toBe(true)
    expect(canTriageErrors('admin')).toBe(true)
    expect(canTriageErrors('eng')).toBe(true)
    expect(canTriageErrors('qa')).toBe(true)
    expect(canTriageErrors('viewer')).toBe(false)

    // Org viewer with a project QA/admin grant can manage silences on granted projects.
    const elevated = makeMem({ role: 'viewer', project_roles: { prj_a: 'qa' } })
    expect(effectiveProjectRoleFor(elevated, 'prj_a')).toBe('qa')
    expect(effectiveProjectRoleFor(elevated, 'prj_b')).toBe('viewer')
    expect(canManageAnyMonitorsOrSilences(elevated)).toBe(true)

    // Selected-projects eng only has effective eng on granted project, viewer elsewhere.
    const scoped = makeMem({ role: 'eng', access_scope: 'selected_projects', project_roles: { prj_a: 'eng' } })
    expect(effectiveProjectRoleFor(scoped, 'prj_a')).toBe('eng')
    expect(effectiveProjectRoleFor(scoped, 'prj_b')).toBe('viewer')
    expect(canManageAnyMonitorsOrSilences(scoped)).toBe(true)

    // Selected-projects viewer with only viewer grant cannot manage silences.
    const scopedViewer = makeMem({ role: 'viewer', access_scope: 'selected_projects', project_roles: { prj_a: 'viewer' } })
    expect(canManageAnyMonitorsOrSilences(scopedViewer)).toBe(false)
  })

  it('gates production release actions by deployer_roles without raising QA global rank', () => {
    const qaAllowedPolicy: Pick<ReleasePolicy, 'deployers' | 'deployer_roles'> = {
      deployers: 'eng',
      deployer_roles: ['qa', 'eng', 'owner'],
    }
    const engOnlyPolicy: Pick<ReleasePolicy, 'deployers' | 'deployer_roles'> = {
      deployers: 'eng',
      deployer_roles: ['owner', 'eng'],
    }
    const ownerOnlyPolicy: Pick<ReleasePolicy, 'deployers' | 'deployer_roles'> = {
      deployers: 'owner',
      deployer_roles: ['owner'],
    }
    const legacyQaPolicy: Pick<ReleasePolicy, 'deployers' | 'deployer_roles'> = {
      deployers: 'qa',
    }

    // Release-policy query is enabled for QA in production (non-worker), never for viewers or previews/workers.
    expect(shouldQueryReleasePolicy('qa', 'production', false)).toBe(true)
    expect(shouldQueryReleasePolicy('eng', 'production', false)).toBe(true)
    expect(shouldQueryReleasePolicy('admin', 'production', false)).toBe(true)
    expect(shouldQueryReleasePolicy('owner', 'production', false)).toBe(true)
    expect(shouldQueryReleasePolicy('viewer', 'production', false)).toBe(false)
    expect(shouldQueryReleasePolicy('qa', 'preview', false)).toBe(false)
    expect(shouldQueryReleasePolicy('qa', 'production', true)).toBe(false)

    // QA explicitly included in deployer_roles can deploy & cancel production releases.
    expect(canDeployProduction('qa', qaAllowedPolicy)).toBe(true)
    expect(canDeployEnv('qa', 'production', qaAllowedPolicy)).toBe(true)
    expect(canCancelDeployment('qa', 'production', qaAllowedPolicy)).toBe(true)
    expect(canDeployProduction('qa', legacyQaPolicy)).toBe(true)

    // QA still NEVER gains member/architecture or production variable/settings write permissions!
    expect(can('qa', 'member')).toBe(false)
    expect(can('eng', 'member')).toBe(true)
    expect(canEditArchitecture('qa')).toBe(false)
    expect(canWriteEnv('qa', 'production')).toBe(false)

    // QA NOT in deployer_roles (or without custom policy) cannot deploy or cancel in production,
    // but can still deploy/cancel preview environments.
    expect(canDeployProduction('qa', engOnlyPolicy)).toBe(false)
    expect(canDeployProduction('qa', null)).toBe(false)
    expect(canDeployEnv('qa', 'production', engOnlyPolicy)).toBe(false)
    expect(canCancelDeployment('qa', 'production', engOnlyPolicy)).toBe(false)
    expect(canDeployEnv('qa', 'preview', engOnlyPolicy)).toBe(true)
    expect(canCancelDeployment('qa', 'preview', engOnlyPolicy)).toBe(true)

    // Project-elevated QA (org viewer + project qa) inherits deploy capability only on that project.
    const projQA = makeMem({ role: 'viewer', project_roles: { prj_a: 'qa' } })
    expect(canDeployEnv(effectiveProjectRoleFor(projQA, 'prj_a'), 'production', qaAllowedPolicy)).toBe(true)
    expect(canDeployEnv(effectiveProjectRoleFor(projQA, 'prj_b'), 'production', qaAllowedPolicy)).toBe(false)
    expect(canEditArchitecture(effectiveProjectRoleFor(projQA, 'prj_a'))).toBe(false)

    // Owner-only release policy restricts eng/admin production deploys, while owner is always allowed.
    expect(canDeployProduction('eng', ownerOnlyPolicy)).toBe(false)
    expect(canDeployProduction('admin', ownerOnlyPolicy)).toBe(false)
    expect(canDeployProduction('owner', ownerOnlyPolicy)).toBe(true)
    // Eng can still cancel an in-flight production deployment (matches API cancelDeployment).
    expect(canCancelDeployment('eng', 'production', ownerOnlyPolicy)).toBe(true)
    // Default (no policy): owner/admin/eng can deploy; qa/viewer cannot.
    expect(canDeployProduction('eng', null)).toBe(true)
    expect(canDeployProduction('admin', null)).toBe(true)
    expect(canDeployProduction('owner', null)).toBe(true)
    expect(canDeployProduction('viewer', qaAllowedPolicy)).toBe(false)
  })

  it('scopes org-level sandbox access and operations to all_projects members and owners', () => {
    expect(canAccessSandboxes(makeMem({ role: 'owner' }))).toBe(true)
    expect(canOperateSandboxes(makeMem({ role: 'owner' }))).toBe(true)

    expect(canAccessSandboxes(makeMem({ role: 'eng', access_scope: 'all_projects' }))).toBe(true)
    expect(canOperateSandboxes(makeMem({ role: 'eng', access_scope: 'all_projects' }))).toBe(true)
    expect(canOperateSandboxes(makeMem({ role: 'member', access_scope: 'all_projects' }))).toBe(true)

    expect(canAccessSandboxes(makeMem({ role: 'viewer', access_scope: 'all_projects' }))).toBe(true)
    expect(canOperateSandboxes(makeMem({ role: 'viewer', access_scope: 'all_projects' }))).toBe(false)
    expect(canOperateSandboxes(makeMem({ role: 'qa', access_scope: 'all_projects' }))).toBe(false)

    // selected_projects members cannot access unbound org-level sandboxes.
    const scopedEng = makeMem({ role: 'eng', access_scope: 'selected_projects', project_roles: { prj_a: 'eng' } })
    expect(canAccessSandboxes(scopedEng)).toBe(false)
    expect(canOperateSandboxes(scopedEng)).toBe(false)
  })
})
