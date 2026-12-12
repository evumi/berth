import { describe, expect, it } from 'vitest'
import type { Deployment, Service } from '@/lib/types'
import { kindFields, kindPatch } from './service-kind'
import { DEFAULT_STATIC_BUCKET, defaultStaticForm, toStaticConfigInput } from './static-site-fields'
import { branchFor, rollbackable } from './deployment'
import { previewReadiness, servicePhase } from './preview'

const baseService = (p: Partial<Service>): Service =>
  ({
    id: 'svc_1',
    source: { type: 'git', repo_url: 'https://github.com/acme/web' },
    port: 3000,
    public: true,
    health: { path: '/healthz', interval_seconds: 2, timeout_seconds: 2, healthy_threshold: 2, start_timeout_seconds: 120 },
    ...p,
  }) as Service

describe('static site UI helpers', () => {
  it('kindPatch zeros port, keeps public, and clears container health for static sites', () => {
    const s = baseService({ instance_addressing: true })
    expect(kindPatch(s, { ...kindFields(s), kind: 'static' }, { port: 3000, public: true, healthPath: '/healthz' })).toEqual({
      kind: 'static',
      port: 0,
      public: true,
      instance_addressing: false,
      health: { path: '', grpc_service: '', command: [] },
    })
  })

  it('toStaticConfigInput defaults internal_s3 bucket and preserves auto_enable_storage', () => {
    const form = defaultStaticForm(null)
    expect(form.outputDir).toBe('')
    expect(form.spaFallback).toBe(true)
    expect(form.cleanUrls).toBe(true)
    expect(form.storageBucket).toBe(DEFAULT_STATIC_BUCKET)

    const inheritCfg = toStaticConfigInput(form)
    expect(inheritCfg.output_dir).toBe('')
    expect(inheritCfg.storage_backend).toBeUndefined()
    expect(inheritCfg.storage_bucket).toBeUndefined()
    expect(inheritCfg.auto_enable_storage).toBeUndefined()

    const internalCfg = toStaticConfigInput({
      ...form,
      outputDir: 'build',
      buildCommand: ['npm', '', 'run', 'build'],
      storageBackend: 'internal_s3',
      storageBucket: '',
      autoEnableStorage: true,
    })
    expect(internalCfg).toEqual({
      output_dir: 'build',
      build_command: ['npm', 'run', 'build'],
      spa_fallback: true,
      clean_urls: true,
      not_found_page: '/404.html',
      storage_backend: 'internal_s3',
      storage_bucket: 'static-sites',
      auto_enable_storage: true,
    })
  })

  it('only attributes Git builds to the configured branch of a static site', () => {
    const svc = baseService({ kind: 'static', source: { type: 'git', repo_url: 'https://example.org/site', branch: 'main' } })
    for (const trigger of ['upload', 'cli', 'mcp', 'static_upload', 'fork', 'sandbox', 'rollback']) {
      expect(branchFor(svc, undefined, { trigger } as Deployment), trigger).toBeUndefined()
    }
    expect(branchFor(svc, undefined, { trigger: 'push' } as Deployment)).toBe('main')
  })

  it('rollbackable accepts superseded static deployments without a container image', () => {
    const dep = {
      id: 'dep_old',
      status: 'superseded',
      trigger: 'static_upload',
      static_bundle_id: 'dep_old',
    } as Deployment
    expect(rollbackable(dep, 'dep_live')).toBe(true)
    expect(rollbackable(dep, 'dep_old')).toBe(false)
    expect(rollbackable({ ...dep, status: 'failed' }, 'dep_live')).toBe(false)
  })

  it('servicePhase and previewReadiness treat live static sites with 0 containers as live', () => {
    expect(
      servicePhase(
        { environment_id: 'env_1', name: 'pr-1', kind: 'preview', status: 'live', live_deployment_id: 'dep_1', instances: 0 },
        true,
      ),
    ).toBe('live')
    expect(
      servicePhase(
        { environment_id: 'env_1', name: 'pr-1', kind: 'preview', status: 'staging', live_deployment_id: 'dep_1', instances: 0 },
        true,
      ),
    ).toBe('updating')
    expect(servicePhase({ environment_id: 'env_1', name: 'pr-1', kind: 'preview', status: 'staging', instances: 0 }, true)).toBe(
      'starting',
    )

    const readiness = previewReadiness({ id: 'env_1' }, [
      {
        ...baseService({ kind: 'static', port: 0 }),
        name: 'docs',
        environments: [
          { environment_id: 'env_1', name: 'pr-1', kind: 'preview', status: 'live', live_deployment_id: 'dep_1', instances: 0 },
        ],
      } as never,
    ])
    expect(readiness.phase).toBe('live')
    expect(readiness.ready).toBe(1)
  })
})

describe('static settings and workflow', () => {
  it('round trips and can explicitly clear rules, viewer, listing, expiry and argv on PATCH', () => {
    const cfg = {
      spa_fallback: true,
      clean_urls: true,
      not_found_page: '/404.html',
      build_command: ['npm', 'run', 'build'],
      auto_viewer: true,
      directory_listing: true,
      expires_at: '2030-01-01T00:00:00Z',
      redirects: [{ from: '/old', to: '/new', status: 308, force: true }],
      headers: [{ path: '/assets/*', headers: { 'Cache-Control': 'immutable', 'X-Test': 'ok' } }],
    }
    const form = defaultStaticForm(cfg)
    expect(toStaticConfigInput(form, cfg)).toMatchObject(cfg)
    expect(toStaticConfigInput(defaultStaticForm(), cfg)).toMatchObject({
      build_command: [],
      auto_viewer: false,
      directory_listing: false,
      expires_at: null,
      redirects: [],
      headers: [],
    })
  })
})
