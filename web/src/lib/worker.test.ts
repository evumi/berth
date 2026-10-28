import { afterEach, describe, expect, it, vi } from 'vitest'
import { workerApi, functionMethods, functionPath, invocationHeaders, invocationPath, previousWorkerDeployment, sourceFingerprint, sourceOf, validDependency, validWorkerPath, workerPublishedDeployments, workerSourceChanges, type WorkerSource } from './worker'
import type { Deployment } from './types'

describe('Worker source contracts', () => {
  it('selects the actual preceding successful deployment in the same environment without sorting API ties or skipping repeated revisions', () => {
    const row = (id: string, status: Deployment['status'], environment_id = 'preview', service_id = 'worker', commit_sha = 'a'.repeat(64)): Deployment => ({ id, status, environment_id, service_id, commit_sha, org_id: 'org', project_id: 'project', trigger: 'manual', created_at: '2026-10-27T10:00:00Z' })
    const all = [row('new-production', 'live', 'production'), row('target', 'live'), row('failed', 'failed'), row('cancelled', 'cancelled'), row('z-previous', 'superseded'), row('a-older', 'superseded', 'preview', 'worker', 'b'.repeat(64)), row('other-worker', 'live', 'preview', 'another'), row('not-live', 'healthy'), row('rolled-back', 'rolled_back'), row('z-previous', 'superseded')]
    const published = workerPublishedDeployments(all, 'worker', 'preview')
    expect(published.map((deployment) => deployment.id)).toEqual(['target', 'z-previous', 'a-older'])
    expect(previousWorkerDeployment(published, 'target')?.id).toBe('z-previous')
    expect(previousWorkerDeployment(published, 'target')?.commit_sha).toBe(published[0]!.commit_sha)
    expect(previousWorkerDeployment(published, 'a-older')).toBeUndefined()
    expect(previousWorkerDeployment(published, 'missing')).toBeUndefined()
  })
  it('compares modified, added and deleted TS/JS/JSON files plus dependency declarations', () => {
    const before: WorkerSource = { database: 'sqlite', dependencies: {}, files: [{ path: 'functions/main.ts', content: 'export const n = 1' }, { path: 'lib/old.js', content: 'export const old = true' }, { path: 'lib/data.json', content: '{"enabled":false}' }] }
    const after: WorkerSource = { database: 'sqlite', dependencies: { zod: '^4' }, files: [{ path: 'functions/main.ts', content: 'export const n = 2' }, { path: 'lib/new.js', content: 'export const added = true' }, { path: 'lib/data.json', content: '{"enabled":true}' }, { path: 'lib/empty.ts', content: '' }] }
    const changes = workerSourceChanges(before, after)
    expect(changes.map(({ path, kind, language }) => ({ path, kind, language }))).toEqual([
      { path: 'functions/main.ts', kind: 'modified', language: 'typescript' }, { path: 'lib/data.json', kind: 'modified', language: 'json' }, { path: 'lib/empty.ts', kind: 'added', language: 'typescript' }, { path: 'lib/new.js', kind: 'added', language: 'javascript' }, { path: 'lib/old.js', kind: 'deleted', language: 'javascript' }, { path: 'worker.config.json', kind: 'modified', language: 'json' },
    ])
    expect(changes.find((change) => change.path === 'lib/old.js')).toMatchObject({ before: 'export const old = true', after: '' })
    expect(changes.find((change) => change.category === 'configuration')?.after).toContain('"zod": "^4"')
    const reordered = { ...after, files: [...after.files].reverse(), dependencies: { zod: '^4' } }
    expect(workerSourceChanges(after, reordered)).toEqual([])
    expect(workerSourceChanges(null, after).every((change) => change.kind === 'added')).toBe(true)
    expect(workerSourceChanges(null, after)).toHaveLength(after.files.length + 1)
  })
  it('accepts routed, shared, and lifecycle modules without opening arbitrary root files', () => {
    for (const path of ['functions/index.ts', 'functions/users/[id].ts', 'lib/utils.js', 'lib/data.json', '__interceptor__.ts', 'events.ts', 'functions/api/auth/[...path].ts', 'functions/[...all].ts', 'functions/t/[id]/[...rest].ts']) expect(validWorkerPath(path), path).toBe(true)
    for (const path of ['../functions/index.ts', '/functions/index.ts', 'functions//index.ts', 'functions/.env.ts', 'functions/a.json', 'package.json', 'lib/[id].ts', 'functions/[id]/[id].ts', 'functions/__berth/events.ts', 'functions/[...all]/index.ts', 'functions/a/[...].ts', 'functions/[id]/[...id].ts', 'lib/[...x].ts', 'functions/__berth/[...x].ts']) expect(validWorkerPath(path), path).toBe(false)
  })
  it('maps index and dynamic paths exactly to runtime routes', () => {
    expect(functionPath('functions/index.ts')).toBe('/')
    expect(functionPath('functions/users/index.ts')).toBe('/users')
    expect(functionPath('functions/users/[id].ts')).toBe('/users/:id')
    expect(functionPath('functions/api/auth/[...path].ts')).toBe('/api/auth/*')
    expect(functionPath('functions/t/[id]/[...rest].ts')).toBe('/t/:id/*')
    expect(functionMethods('export async function POST(ctx) {}\nexport const GET = () => {}')).toEqual(['POST', 'GET'])
  })
  it('keeps changes isolated and ignores order when checking for unsaved edits', () => {
    const source: WorkerSource = { files: [{ path: 'lib/a.ts', content: 'A' }, { path: 'functions/index.ts', content: 'B' }], dependencies: { zod: '^4', nanoid: '^5' }, database: 'sqlite' }
    const copy = sourceOf(source)
    copy.files.reverse()
    copy.dependencies = { nanoid: '^5', zod: '^4' }
    expect(sourceFingerprint(copy)).toBe(sourceFingerprint(source))
    copy.files[0]!.content = 'edited'
    expect(sourceFingerprint(copy)).not.toBe(sourceFingerprint(source))
    expect(source.files[1]!.content).toBe('B')
  })
  it('allows registry versions but rejects platform SDK overrides and remote installers', () => {
    expect(validDependency('@scope/name', '^1.2.3')).toBe(true)
    for (const [name, version] of [['@evumi/berth', '^1'], ['zod', 'https://example.org/pkg.tgz'], ['../local', '^1'], ['zod', 'file:../pkg'], ['zod', 'latest\n']]) expect(validDependency(name!, version!)).toBe(false)
  })
})

describe('Worker request builder', () => {
  it('preserves query values and appends repeated keys safely', () => {
    expect(invocationPath('/hello?first=1', [{ id: 1, key: 'q', value: 'a & b' }, { id: 2, key: 'q', value: '你好' }])).toBe('/hello?first=1&q=a+%26+b&q=%E4%BD%A0%E5%A5%BD')
    for (const path of ['https://other/hello', '//other/hello', '/hello#fragment', '/hello\r\nHost: other']) expect(() => invocationPath(path, [])).toThrow()
  })
  it('rejects header injection and uses a safe record for arbitrary valid names', () => {
    expect(() => invocationHeaders([{ id: 1, key: 'X-Name', value: 'x\r\nHost: other' }])).toThrow()
    expect(() => invocationHeaders([{ id: 1, key: 'bad header', value: 'x' }])).toThrow()
    const headers = invocationHeaders([{ id: 1, key: '__proto__', value: 'safe' }, { id: 2, key: 'content-type', value: 'application/json' }])
    expect(Object.getPrototypeOf(headers)).toBeNull()
    expect(headers.__proto__).toBe('safe')
  })
})


afterEach(() => vi.unstubAllGlobals())

it('sends Git source creation and deployment refs without editor revisions', async () => {
  vi.stubGlobal('document', { cookie: 'berth_csrf=test-token' })
  const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
  vi.stubGlobal('fetch', fetch)
  const source = { repo_url: 'https://github.com/acme/fullstack.git', branch: 'release', subdir: 'app', github_repo_id: 123 }
  await workerApi.create('org', 'project', 'libsql', source)
  await workerApi.deploy('org', 'project', { environment_id: 'preview', ref: 'a'.repeat(40) })
  await workerApi.deploy('org', 'project', { environment_id: 'production', source_deployment_id: 'preview-deployment' })
  const bodies = fetch.mock.calls.map((call) => JSON.parse((call as unknown as [string, RequestInit])[1].body as string))
  expect(bodies).toEqual([
    { database: 'libsql', source },
    { environment_id: 'preview', ref: 'a'.repeat(40) },
    { environment_id: 'production', source_deployment_id: 'preview-deployment' },
  ])
})

it('creates a blank Worker without an implicit database', async () => {
  vi.stubGlobal('document', { cookie: 'berth_csrf=test-token' })
  const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
  vi.stubGlobal('fetch', fetch)
  await workerApi.create('org', 'project')
  const init = (fetch.mock.calls[0] as unknown as [string, RequestInit])[1]
  expect(JSON.parse(init.body as string)).toEqual({ database: 'none' })
})
