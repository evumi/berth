import { describe, expect, it } from 'vitest'
import { zh } from '@/i18n/zh'
import type { Environment } from '@/lib/types'
import { envLabel, visibleEnvs } from './preview'

const env = (e: Partial<Environment>) => ({ id: 'e', org_id: 'o', project_id: 'p', kind: 'preview', name: 'pr-7', status: 'active', created_at: '', ...e }) as Environment

describe('envLabel', () => {
  it('uses the environment short code instead of internal resource names', () => {
    expect(envLabel(zh, env({ name: 'env_resources_prj_example', dns_code: 'a1b2c3', capability_scope: true }))).toBe('a1b2c3')
    expect(envLabel(zh, env({ name: 'env_resources_prj_example' }))).toBe(zh.project.previews)
    expect(envLabel(zh, env({ pr_number: 7, dns_code: 'a1b2c3' }))).toBe('PR #7')
  })
  it('names production, a pull request, and a preview without a number by its name', () => {
    expect(envLabel(zh, env({ kind: 'production', name: 'production' }))).toBe(zh.project.production)
    expect(envLabel(zh, env({ pr_number: 7 }))).toBe('PR #7')
    expect(envLabel(zh, env({ name: 'feature-x' }))).toBe('feature-x')
    expect(envLabel(zh, env({ name: 'feature-x', pr_number: 0 }))).toBe('feature-x')
  })
})

describe('visibleEnvs', () => {
  it('hides resource scopes, including legacy responses without the flag', () => {
    const production = env({ id: 'prod', kind: 'production', name: 'production' })
    const resources = [
      env({ id: 'scope', capability_scope: true }),
      env({ id: 'env_resources_prj_example', name: 'preview' }),
      env({ id: 'legacy', name: 'env_resources_prj_example', capability_scope: false }),
    ]
    expect(visibleEnvs([...resources, production])).toEqual([production])
  })

  it('preserves ordinary previews and production-first PR ordering', () => {
    const production = env({ id: 'prod', kind: 'production' })
    const manual = env({ id: 'manual', name: 'preview', dns_code: 'abcdef' })
    const pr = env({ id: 'pr', pr_number: 42 })
    expect(visibleEnvs([manual, env({ status: 'deleted' }), pr, production])).toEqual([production, pr, manual])
  })
})
