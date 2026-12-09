import { describe, expect, it } from 'vitest'
import { formError, formOf, inputOf, redeployTargets } from './org-variables'
import type { OrgVariable, OrgVariableTarget } from './types'

const saved: OrgVariable = {
  id: 'ovr_1', key: 'API_KEY', last4: 'abcd', build_time: false, production: true, previews: false,
  project_ids: ['prj_1'], service_ids: [], updated_at: '2026-11-01T00:00:00Z',
}

const target = (o: Partial<OrgVariableTarget>): OrgVariableTarget => ({
  service_id: 'svc_1', service_name: 'web', project_id: 'prj_1', project_name: 'Shop', environment_id: 'env_1',
  environment_name: 'production', environment_kind: 'production', live: true, ...o,
})

describe('org variable form', () => {
  it('defaults to production only, every project', () => {
    const f = formOf()
    expect(f.production && !f.previews && f.allProjects).toBe(true)
  })
  it('sends key and value on create, value only when retyped on edit', () => {
    const f = { ...formOf(), key: 'TOKEN', value: 's3cret' }
    expect(inputOf(f)).toMatchObject({ key: 'TOKEN', value: 's3cret', project_ids: [], service_ids: [] })
    const e = formOf(saved)
    expect(e.allProjects).toBe(false)
    const body = inputOf(e, saved)
    expect(body).not.toHaveProperty('value')
    expect(body).not.toHaveProperty('key')
    expect(body.project_ids).toEqual(['prj_1'])
    expect(inputOf({ ...e, value: 'rotated' }, saved).value).toBe('rotated')
  })
  it('validates key, value, environment class and scope', () => {
    expect(formError({ ...formOf(), key: 'BERTH_X', value: 'v' })).toBe('key')
    expect(formError({ ...formOf(), key: 'berth_x', value: 'v' })).toBe('key')
    expect(formError({ ...formOf(), key: '1X', value: 'v' })).toBe('key')
    expect(formError({ ...formOf(), key: 'bad key', value: 'v' })).toBe('key')
    expect(formError({ ...formOf(), key: 'discovery.type', value: 'v' })).toBeNull()
    expect(formError({ ...formOf(), key: 'my-var', value: 'v' })).toBeNull()
    expect(formError({ ...formOf(), key: 'X' })).toBe('value')
    expect(formError({ ...formOf(), key: 'X', value: 'v', production: false })).toBe('class')
    expect(formError({ ...formOf(), key: 'X', value: 'v', allProjects: false })).toBe('scope')
    expect(formError(formOf(saved), saved)).toBeNull()
  })
})

describe('redeployTargets', () => {
  it('keeps every live target, overridden ones too (they may reference the key)', () => {
    const got = redeployTargets([
      target({}),
      target({ service_id: 'svc_2', live: false }),
      target({ service_id: 'svc_3', overridden_by: 'service' }),
      target({ environment_id: 'env_2', environment_kind: 'preview' }),
      target({}),
    ])
    expect(got.map((t) => `${t.service_id}/${t.environment_id}`)).toEqual(['svc_1/env_1', 'svc_3/env_1', 'svc_1/env_2'])
  })
})
