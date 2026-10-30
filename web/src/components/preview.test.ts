import { describe, expect, it } from 'vitest'
import { zh } from '@/i18n/zh'
import type { Environment } from '@/lib/types'
import { envLabel } from './preview'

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
