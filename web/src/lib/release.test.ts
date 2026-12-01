import { describe, expect, it } from 'vitest'
import { emptyPolicy, envStatusKey, normalizeReleaseRoles, policyBody, samePolicy } from './release'
import type { ReleasePolicy } from './types'

describe('policyBody', () => {
  it('sends only the settable fields, never stamps or scope ids', () => {
    const p = { ...emptyPolicy(), org_id: 'org_1', project_id: 'prj_1', updated_by: 'usr_1', updated_at: '2026-01-01T00:00:00Z' } as ReleasePolicy
    const body = policyBody(p)
    expect(Object.keys(body).sort()).toEqual(
      ['approval_timeout_hours', 'approver_roles', 'approvers', 'deployer_roles', 'deployers', 'forbid_self_approval', 'freezes', 'required_approvals', 'rollback_needs_approval'],
    )
    expect(JSON.stringify(body)).not.toMatch(/updated_at|updated_by|org_id|project_id/)
  })

  it('a new policy serializes without updated_at', () => {
    expect(JSON.parse(JSON.stringify(policyBody(emptyPolicy())))).toEqual({
      deployers: 'eng',
      deployer_roles: ['owner', 'eng'],
      required_approvals: 0,
      approvers: 'owner',
      approver_roles: ['owner'],
      forbid_self_approval: false,
      rollback_needs_approval: false,
      approval_timeout_hours: 24,
      freezes: [],
    })
  })

  it('normalizes release role sets and keeps owner always included', () => {
    expect(normalizeReleaseRoles(['qa'], undefined, ['owner'])).toEqual(['owner', 'qa'])
    expect(normalizeReleaseRoles(['member', 'qa', 'viewer'], undefined, ['owner'])).toEqual(['owner', 'eng', 'qa'])
    expect(normalizeReleaseRoles(undefined, 'member', ['owner'])).toEqual(['owner', 'eng'])
  })

  it('clamps the whole-number settings', () => {
    const body = policyBody({ ...emptyPolicy(), required_approvals: 9, approval_timeout_hours: 0 })
    expect(body.required_approvals).toBe(3)
    expect(body.approval_timeout_hours).toBe(1)
  })
})

describe('self approval', () => {
  it('is allowed by default', () => {
    expect(emptyPolicy().forbid_self_approval).toBe(false)
  })

  it('counts as a change for the dirty check', () => {
    const a = emptyPolicy()
    expect(samePolicy(a, { ...a, forbid_self_approval: true })).toBe(false)
    expect(samePolicy(a, { ...a, updated_at: 'x' })).toBe(true)
  })
})

describe('envStatusKey', () => {
  it.each([
    [undefined, 'none'],
    [{}, 'none'],
    [{ status: 'queued' }, 'queued'],
    [{ status: 'queued', awaiting_approval: true }, 'awaiting_approval'],
    [{ status: 'live', awaiting_approval: true }, 'live'],
    [{ status: 'failed' }, 'failed'],
  ] as const)('%j -> %s', (st, want) => {
    expect(envStatusKey(st as never)).toBe(want)
  })
})
