import { afterEach, expect, it, vi } from 'vitest'
import { api, placementConflicts, request } from './api'

afterEach(() => vi.unstubAllGlobals())

it.each([
  [503, 'write_outcome_unknown'],
  [409, 'database_busy'],
  [403, 'database_permission'],
  [504, 'query_timeout'],
] as const)('preserves database error %s %s without retrying', async (status, code) => {
  const fetch = vi.fn(async () => new Response(JSON.stringify({ error: { code, message: 'Database request failed' } }), { status }))
  vi.stubGlobal('fetch', fetch)
  await expect(request('/database/query', { method: 'POST', body: { sql: 'SELECT 1' } })).rejects.toMatchObject({ status, code })
  expect(fetch).toHaveBeenCalledOnce()
})

it.each([
  ['45', 45],
  ['not a date', undefined],
  [null, undefined],
] as const)('preserves bounded retry timing from %s', async (header, retryAfter) => {
  vi.stubGlobal('fetch', async () => new Response(JSON.stringify({ error: { code: 'rate_limited', message: 'Wait' } }), {
    status: 429, headers: header === null ? {} : { 'Retry-After': header },
  }))
  await expect(request('/database/data')).rejects.toMatchObject({ code: 'rate_limited', retryAfter })
})

it('marks proxy error pages without a JSON envelope', async () => {
  vi.stubGlobal('fetch', async () => new Response('<html>Bad Gateway</html>', { status: 502, statusText: 'Bad Gateway' }))
  await expect(request('/database/query', { method: 'POST', body: { sql: 'UPDATE t SET a = 1' } })).rejects.toMatchObject({ status: 502, envelope: false })
  vi.stubGlobal('fetch', async () => new Response(JSON.stringify({ error: { code: 'unavailable', message: 'No instance' } }), { status: 503 }))
  await expect(request('/database/query', { method: 'POST', body: { sql: 'UPDATE t SET a = 1' } })).rejects.toMatchObject({ code: 'unavailable', envelope: true })
})

it('keeps the conflicts of a 409 data_migration_required', async () => {
  const conflicts = [{ environment_id: 'env_p', environment_name: 'production', kind: 'volume', node_name: 'hk-1', region: 'hk', message: 'volumes are on node hk-1 (region hk)' }]
  vi.stubGlobal('fetch', async () => new Response(JSON.stringify({ error: { code: 'data_migration_required', field: 'deployment_regions', message: "the service's data is on a node outside the selected regions", conflicts } }), { status: 409 }))
  const e = await request('/orgs/o/services/s', { method: 'PATCH', body: { deployment_regions: ['us-west'] } }).catch((x) => x)
  expect(e).toMatchObject({ status: 409, code: 'data_migration_required', field: 'deployment_regions' })
  expect(placementConflicts(e)).toEqual(conflicts)
  vi.stubGlobal('fetch', async () => new Response(JSON.stringify({ error: { code: 'conflict', message: 'busy' } }), { status: 409 }))
  expect(placementConflicts(await request('/x').catch((x) => x))).toBeUndefined()
})

it('distinguishes a missing backup target from a proxy 404 or denied request', async () => {
  const fetch = vi.fn()
    .mockResolvedValueOnce(Response.json({ error: { code: 'not_found', message: 'backup target not found' } }, { status: 404 }))
    .mockResolvedValueOnce(new Response('Not found', { status: 404 }))
    .mockResolvedValueOnce(Response.json({ error: { code: 'not_found', message: 'organization not found' } }, { status: 404 }))
    .mockResolvedValueOnce(Response.json({ error: { code: 'forbidden' } }, { status: 403 }))
  vi.stubGlobal('fetch', fetch)
  await expect(api.backupTarget('org_test')).resolves.toBeNull()
  await expect(api.backupTarget('org_test')).rejects.toMatchObject({ status: 404, envelope: false })
  await expect(api.backupTarget('org_test')).rejects.toMatchObject({ status: 404, envelope: true })
  await expect(api.backupTarget('org_test')).rejects.toMatchObject({ status: 403 })
})
