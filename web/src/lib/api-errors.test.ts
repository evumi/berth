import { afterEach, expect, it, vi } from 'vitest'
import { request } from './api'

afterEach(() => vi.unstubAllGlobals())

it.each([
  [503, 'write_outcome_unknown'],
  [409, 'database_busy'],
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
