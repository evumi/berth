import { afterEach, expect, it, vi } from 'vitest'
import { api } from '@/lib/api'

afterEach(() => vi.unstubAllGlobals())

it('executes SQL through the scoped POST with CSRF, cancellation and nullable results', async () => {
  vi.stubGlobal('document', { cookie: 'berth_csrf=test-token' })
  const response = { columns: ['value'], rows: [[null]], affected_rows: 0, duration_ms: 4, truncated: false, mode: 'read' }
  const fetch = vi.fn(async () => new Response(JSON.stringify(response)))
  vi.stubGlobal('fetch', fetch)
  const controller = new AbortController()
  expect(await api.queryDatabase('org/a', 'service/b', 'env/c', { sql: 'SELECT NULL', mode: 'read' }, controller.signal)).toEqual(response)
  const [path, init] = fetch.mock.calls[0] as unknown as [string, RequestInit]
  expect(path).toContain('/orgs/org%2Fa/services/service%2Fb/query?environment=env%2Fc')
  expect(init.method).toBe('POST')
  expect(init.credentials).toBe('same-origin')
  expect(init.headers).toMatchObject({ 'X-Berth-CSRF': 'test-token' })
  expect(init.signal).toBe(controller.signal)
  expect(JSON.parse(init.body as string)).toEqual({ sql: 'SELECT NULL', mode: 'read' })
})

it('does not retry an interrupted write', async () => {
  const fetch = vi.fn(async () => { throw new TypeError('Connection interrupted') })
  vi.stubGlobal('fetch', fetch)
  await expect(api.queryDatabase('org', 'service', 'env', { sql: 'DELETE FROM posts WHERE id = 1', mode: 'write', confirm_write: true })).rejects.toMatchObject({ code: 'network' })
  expect(fetch).toHaveBeenCalledOnce()
})

it('preserves the backend rejection for writes without confirmation', async () => {
  const fetch = vi.fn(async () => new Response(JSON.stringify({ error: { code: 'confirm_required', message: 'Write confirmation required', field: 'confirm_write' } }), { status: 422 }))
  vi.stubGlobal('fetch', fetch)
  await expect(api.queryDatabase('org', 'service', 'env', { sql: 'DELETE FROM posts', mode: 'write' })).rejects.toMatchObject({ status: 422, code: 'confirm_required', field: 'confirm_write' })
  expect(fetch).toHaveBeenCalledOnce()
})
