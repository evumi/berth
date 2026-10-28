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
