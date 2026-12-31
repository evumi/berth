import { describe, expect, it } from 'vitest'
import { zh } from '@/i18n/zh'
import type { Environment, ServiceEnvStatus, ServiceWithStatus } from '@/lib/types'
import { envLabel, previewReadiness, servicePhase, visibleEnvs } from './preview'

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

const st = (e: Partial<ServiceEnvStatus>): ServiceEnvStatus => ({ environment_id: 'e', name: 'pr-7', kind: 'preview', instances: 0, ...e })
const svc = (id: string, ...envs: Partial<ServiceEnvStatus>[]) => ({ id, name: id, environments: envs.map(st) }) as unknown as ServiceWithStatus

describe('servicePhase', () => {
  it.each<[string, Partial<ServiceEnvStatus> | undefined, string]>([
    ['never deployed', undefined, 'pending'],
    ['queued for a build slot', { status: 'queued' }, 'queued'],
    ['waiting for a runner', { status: 'waiting_runner' }, 'queued'],
    ['first build', { status: 'building' }, 'building'],
    ['health check of the first deploy', { status: 'healthy' }, 'starting'],
    ['switching without an old version', { status: 'switching' }, 'starting'],
    ['live with healthy instances', { status: 'live', live_deployment_id: 'd1', deployment_id: 'd1', instances: 2 }, 'live'],
    ['live without healthy instances', { status: 'live', live_deployment_id: 'd1', deployment_id: 'd1', instances: 0 }, 'unavailable'],
    ['first deploy failed', { status: 'failed' }, 'failed'],
    ['new version builds, old one serves', { status: 'building', live_deployment_id: 'd1', deployment_id: 'd2', instances: 2 }, 'updating'],
    ['new version failed, old one serves', { status: 'failed', live_deployment_id: 'd1', deployment_id: 'd2', instances: 2 }, 'update_failed'],
    ['update cancelled, old one serves', { status: 'cancelled', live_deployment_id: 'd1', deployment_id: 'd2', instances: 1 }, 'live'],
    ['first deploy cancelled', { status: 'cancelled' }, 'pending'],
  ])('%s', (_, e, want) => {
    expect(servicePhase(e && st(e))).toBe(want)
  })

  it('does not call an unhealthy service serving, though instances are counted', () => {
    expect(servicePhase(st({ status: 'failed', live_deployment_id: 'dep', instances: 1, runtime_status: 'unhealthy' }))).toBe('failed')
    expect(servicePhase(st({ status: 'live', live_deployment_id: 'dep', instances: 1, runtime_status: 'unhealthy' }))).toBe('unavailable')
  })
})

describe('previewReadiness', () => {
  const env = { id: 'e' }
  it('is not live while the first deployment builds (environment status is only lifecycle)', () => {
    expect(previewReadiness(env, [svc('web', { status: 'building' })]).phase).toBe('building')
    expect(previewReadiness(env, [svc('web', { status: 'queued' })]).phase).toBe('queued')
  })
  it('waits for a deployment', () => {
    expect(previewReadiness(env, [svc('web')]).phase).toBe('pending')
    expect(previewReadiness(env, []).phase).toBe('pending')
  })
  it('reports partial readiness of a multi-service preview', () => {
    const r = previewReadiness(env, [svc('web', { status: 'live', live_deployment_id: 'd1', instances: 1 }), svc('api', { status: 'building' })])
    expect(r).toMatchObject({ phase: 'partial', ready: 1, total: 2 })
  })
  it('leaves out services never deployed to the preview', () => {
    const r = previewReadiness(env, [svc('web', { status: 'live', live_deployment_id: 'd1', instances: 1 }), svc('cron')])
    expect(r).toMatchObject({ phase: 'live', ready: 1, total: 1 })
  })
  it('keeps the serving version visible during and after a failed update', () => {
    const live = { status: 'live' as const, live_deployment_id: 'd1', instances: 1 }
    expect(previewReadiness(env, [svc('web', live), svc('api', { ...live, status: 'building' })]).phase).toBe('updating')
    expect(previewReadiness(env, [svc('web', live), svc('api', { ...live, status: 'failed' })]).phase).toBe('update_failed')
  })
  it('prefers a failure over a slower service when nothing serves', () => {
    expect(previewReadiness(env, [svc('web', { status: 'failed' }), svc('api', { status: 'building' })]).phase).toBe('failed')
    expect(previewReadiness(env, [svc('web', { status: 'starting' }), svc('api', { status: 'queued' })]).phase).toBe('queued')
  })
  it('reads only the requested environment', () => {
    const other = svc('web', { environment_id: 'other', status: 'live', live_deployment_id: 'd1', instances: 1 })
    expect(previewReadiness(env, [other]).phase).toBe('pending')
  })
})
