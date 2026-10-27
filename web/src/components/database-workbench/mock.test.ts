import { afterEach, expect, it, vi } from 'vitest'

afterEach(() => { vi.unstubAllGlobals(); vi.resetModules() })

async function setup(role: string) {
  vi.stubGlobal('window', {})
  vi.stubGlobal('document', { cookie: '' })
  vi.stubGlobal('location', { origin: 'https://panel.test', search: `?role=${role}` })
  const values = new Map<string, string>()
  vi.stubGlobal('sessionStorage', { getItem: (key: string) => values.get(key) ?? null, setItem: (key: string, value: string) => values.set(key, value) })
  const { mockFetch, counters } = await import('@/mock/server')
  return {
    counters,
    query: (body: unknown, org = 'org_harbor') => mockFetch(`https://panel.test/api/v1/orgs/${org}/services/svc_pg/query?environment=env_shop_prod`, { method: 'POST', headers: { 'X-Berth-CSRF': 'mock-csrf' }, body: JSON.stringify(body) }),
  }
}

it('mock enforces write confirmation and never records SQL bodies', async () => {
  const { query, counters } = await setup('owner')
  expect((await query({ sql: 'UPDATE posts SET title = 1', mode: 'write' })).status).toBe(422)
  const response = await query({ sql: 'UPDATE posts SET title = 1', mode: 'write', confirm_write: true })
  expect(response.status).toBe(200)
  expect(response.headers.get('Cache-Control')).toBe('no-store')
  expect(await response.json()).toMatchObject({ affected_rows: 1, mode: 'write' })
  expect(counters.requests.at(-1)?.body).toBeUndefined()
  expect((await query({ sql: 'SELECT 1' }, 'other-org')).status).toBe(404)
})

it('mock permits member reads while refusing writes and unsupported SQL', async () => {
  const { query } = await setup('member')
  expect((await query({ sql: 'SELECT * FROM posts' })).status).toBe(200)
  expect((await query({ sql: 'DELETE FROM posts', mode: 'write', confirm_write: true })).status).toBe(403)
  expect((await query({ sql: 'DROP TABLE posts' })).status).toBe(422)
})

it('mock refuses all viewer SQL access', async () => {
  const { query } = await setup('viewer')
  expect((await query({ sql: 'SELECT 1' })).status).toBe(403)
})
