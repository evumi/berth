import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from './api'
import { installSystemStorageMock } from '@/mock/system-storage'
import type { StorageCleanupView, SystemStorage } from './types'
import { systemStorageEn, systemStorageEs, systemStorageJa, systemStorageText, systemStorageZh } from '@/i18n/system-storage'

afterEach(() => vi.unstubAllGlobals())

function calls() {
  vi.stubGlobal('document', { cookie: 'berth_csrf=test-token' })
  const fetch = vi.fn(async () => new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } }))
  vi.stubGlobal('fetch', fetch)
  return () => fetch.mock.calls.map((c) => c as unknown as [string, RequestInit])
}

describe('storage api', () => {
  it('previews and cleans up on separate paths', async () => {
    const seen = calls()
    await api.previewStorageCleanup({ images: true })
    await api.storageCleanup({ images: true })
    expect(seen().map(([p, o]) => [p, JSON.parse(o.body as string)])).toEqual([
      ['/api/v1/platform/storage/cleanup/preview', { images: true }],
      ['/api/v1/platform/storage/cleanup', { images: true }],
    ])
  })
  it('asks for a fresh measurement only when told to', async () => {
    const seen = calls()
    await api.systemStorage()
    await api.systemStorage(true)
    expect(seen().map(([p]) => p)).toEqual(['/api/v1/platform/storage', '/api/v1/platform/storage?fresh=1'])
  })
  it('escapes volume paths and sends the exact confirmation with CSRF', async () => {
    const seen = calls()
    await api.previewStorageVolume('node/a', 'volume + #?')
    await api.deleteStorageVolume('node/a', 'volume + #?', 'volume + #?')
    const [[preview, p], [path, options]] = seen() as [[string, RequestInit], [string, RequestInit]]
    expect(preview).toBe('/api/v1/platform/storage/nodes/node%2Fa/volumes/volume%20%2B%20%23%3F/preview')
    expect(p.method).toBe('POST')
    expect(path).toBe('/api/v1/platform/storage/nodes/node%2Fa/volumes/volume%20%2B%20%23%3F')
    expect(options.method).toBe('DELETE')
    expect(options.headers).toMatchObject({ 'X-Berth-CSRF': 'test-token' })
    expect(JSON.parse(options.body as string)).toEqual({ confirm: 'volume + #?' })
  })
})

function mock(admin = true) {
  type Handler = (match: RegExpMatchArray, body: any, url: URL) => Response
  const routes: { method: string; re: RegExp; handler: Handler }[] = []
  const json = (status: number, body: unknown) => new Response(body === undefined ? null : JSON.stringify(body), { status })
  installSystemStorageMock({
    on: (method, path, handler) => routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), handler }),
    json, err: (status, code, message, field) => json(status, { error: { code, message, field } }), admin: () => admin,
  })
  return (method: string, path: string, body?: unknown) => {
    const route = routes.find((r) => r.method === method && r.re.test(path))!
    return route.handler(path.match(route.re)!, body, new URL(path, 'https://panel.test'))
  }
}

describe('storage mock contract', () => {
  it('previews without changing anything and refuses per-service build cache', async () => {
    const request = mock()
    const before = await request('GET', '/platform/storage').json() as SystemStorage
    const preview = await request('POST', '/platform/storage/cleanup/preview', { images: true, build_cache: true }).json() as StorageCleanupView
    expect(preview.dry_run).toBe(true)
    expect(preview.total_bytes).toBeGreaterThan(0)
    expect(await request('GET', '/platform/storage').json()).toEqual(before)
    expect(request('POST', '/platform/storage/cleanup/preview', { build_cache: true, org_id: 'org_harbor', service_id: 'svc_web' }).status).toBe(422)
    expect(request('POST', '/platform/storage/cleanup/preview', {}).status).toBe(422)
    // A dry-run flag in the body, right or misspelled, is refused rather than run.
    for (const body of [{ dry_run: true, images: true }, { dryRun: true, images: true }]) {
      expect(request('POST', '/platform/storage/cleanup', body).status).toBe(422)
    }
    expect(await request('GET', '/platform/storage').json()).toEqual(before)
  })
  it('deletes an orphan only with its exact name, and only once', () => {
    const request = mock()
    const path = '/platform/storage/nodes/node_tokyo1/volumes/berth-org_retired-svc_postgres-env_old-data'
    expect(request('DELETE', path, { confirm: 'wrong' }).status).toBe(422)
    expect(request('DELETE', path, { confirm: 'berth-org_retired-svc_postgres-env_old-data' }).status).toBe(200)
    expect(request('POST', path + '/preview', {}).status).toBe(409)
  })
  it('is admin only', () => {
    expect(mock(false)('GET', '/platform/storage').status).toBe(403)
  })
})

it('storage text has the same keys across all 4 languages', () => {
  const baseKeys = Object.keys(systemStorageZh).sort()
  const baseKinds = Object.keys(systemStorageZh.kinds).sort()
  for (const [lang, dict] of [['en', systemStorageEn], ['ja', systemStorageJa], ['es', systemStorageEs]] as const) {
    expect(Object.keys(dict).sort(), lang).toEqual(baseKeys)
    expect(Object.keys(dict.kinds).sort(), `${lang}.kinds`).toEqual(baseKinds)
    expect(systemStorageText(lang)).toBe(dict)
  }
  expect(systemStorageText('zh')).toBe(systemStorageZh)
})
