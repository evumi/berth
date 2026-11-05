import { afterEach, expect, it, vi } from 'vitest'

afterEach(() => { vi.unstubAllGlobals(); vi.resetModules() })

async function setup() {
  vi.stubGlobal('window', {})
  vi.stubGlobal('document', { cookie: '' })
  vi.stubGlobal('location', { origin: 'https://panel.test', search: '?role=owner' })
  const values = new Map<string, string>()
  vi.stubGlobal('sessionStorage', { getItem: (key: string) => values.get(key) ?? null, setItem: (key: string, value: string) => values.set(key, value) })
  const { mockFetch } = await import('./server')
  return (method: string, suffix = '', body?: unknown) => mockFetch(`https://panel.test/api/v1/orgs/org_harbor/projects/prj_shop/worker${suffix}`, { method, headers: { 'X-Berth-CSRF': 'mock-csrf' }, body: body ? JSON.stringify(body) : undefined })
}

it('Git Workers retain their source, forbid editor writes, and promote the preview commit', async () => {
  const request = await setup()
  const source = { repo_url: 'https://github.com/acme/fullstack.git', branch: 'release', subdir: 'apps/web', github_repo_id: 123 }
  const created = await request('POST', '', { database: 'libsql', source })
  expect(created.status).toBe(201)
  const doc = await created.json()
  expect(doc).toMatchObject({ mode: 'git', database: 'libsql', files: [], service: { source } })
  expect((await request('PUT', '', { revision: doc.revision, files: [{ path: 'functions/index.ts', content: 'export {}' }] })).status).toBe(403)
  const preview = await request('POST', '/deploy', { environment_id: 'env_functions_prj_shop', ref: 'c'.repeat(40) })
  expect(preview.status).toBe(202)
  const deployment = await preview.json()
  expect(deployment.commit_sha).toBe('c'.repeat(40))
  const promoted = await request('POST', '/deploy', { environment_id: 'env_shop_prod', source_deployment_id: deployment.id })
  expect(promoted.status).toBe(202)
  expect(await promoted.json()).toMatchObject({ commit_sha: deployment.commit_sha, image: deployment.image })
  expect(await (await request('GET', '/versions')).json()).toEqual({ items: [] })
})

it('Workers deploy like services and never gain a volume', async () => {
  const request = await setup()
  const { mockFetch } = await import('./server')
  const patch = (id: string, body: unknown) => mockFetch(`https://panel.test/api/v1/orgs/org_harbor/services/${id}`, { method: 'PATCH', headers: { 'X-Berth-CSRF': 'mock-csrf' }, body: JSON.stringify(body) })
  const doc = await (await request('POST', '', {})).json()
  expect(doc).toMatchObject({ database: 'none', service: { stateful: false, volumes: [] } })
  expect((await patch(doc.service.id, { replicas: 2, strategy: 'rolling' })).status).toBe(200)
  expect((await patch(doc.service.id, { stateful: true, volumes: [{ name: 'data', mount_path: '/data' }] })).status).toBe(422)
})

it('a D2 database runs 1–5 instances and keeps its replicas', async () => {
  const request = await setup()
  const { mockFetch } = await import('./server')
  const call = (method: string, path: string, body?: unknown) => mockFetch(`https://panel.test/api/v1/orgs/org_harbor${path}`, { method, headers: { 'X-Berth-CSRF': 'mock-csrf' }, body: body ? JSON.stringify(body) : undefined })
  const doc = await (await request('POST', '', { database: 'libsql', d2: true })).json()
  expect(doc.service).toMatchObject({ stateful: false, volumes: [] })
  expect((await call('PATCH', `/services/${doc.service.id}`, { replicas: 3, strategy: 'rolling' })).status).toBe(200)
  const d2 = 'svc_d2_prj_shop'
  expect((await call('GET', `/services/${d2}/members`)).status).toBe(422)
  expect((await call('PATCH', `/services/${d2}`, { replicas: 9 })).status).toBe(422)
  const three = await call('PATCH', `/services/${d2}`, { replicas: 3 })
  expect(await three.json()).toMatchObject({ d2: true, replicas: 3, strategy: 'rolling' })
  expect((await call('GET', `/services/${d2}/members`)).status).toBe(200)
  expect((await call('PATCH', `/services/${d2}`, { replicas: 1 })).status).toBe(422)
})
