import { afterEach, expect, it, vi } from 'vitest'
import { ApiError, readCSRFCookie, request } from './api'

afterEach(() => vi.unstubAllGlobals())

it('sends raw upload bytes to the same-origin API with session cookies and CSRF', async () => {
  vi.stubGlobal('document', { cookie: 'berth_csrf=test-token' })
  const fetch = vi.fn(async () => new Response(null, { status: 204 }))
  vi.stubGlobal('fetch', fetch)
  const body = new Blob([new Uint8Array([0, 255, 123, 34])], { type: 'image/svg+xml' })
  await request('/storage/content', { method: 'PUT', rawBody: body, query: { key: '目录/a + #?.svg' } })
  expect(fetch).toHaveBeenCalledOnce()
  const [target, options] = fetch.mock.calls[0] as unknown as [string, RequestInit]
  expect(new URL(target, 'https://panel.test').origin).toBe('https://panel.test')
  expect(new URL(target, 'https://panel.test').searchParams.get('key')).toBe('目录/a + #?.svg')
  expect(options.credentials).toBe('same-origin')
  expect(options.headers).toMatchObject({ 'Content-Type': 'image/svg+xml', 'X-Berth-CSRF': 'test-token' })
  expect(options.body).toBe(body)
  expect(Array.from(new Uint8Array(await (options.body as Blob).arrayBuffer()))).toEqual([0, 255, 123, 34])
})

it('surfaces upload conflicts without automatically resending a write', async () => {
  const fetch = vi.fn(async () => new Response(JSON.stringify({ error: { code: 'conflict', message: 'Already exists' } }), { status: 409 }))
  vi.stubGlobal('fetch', fetch)
  await expect(request('/storage/content', { method: 'PUT', rawBody: new Blob([]) })).rejects.toMatchObject({ status: 409, code: 'conflict' } satisfies Partial<ApiError>)
  expect(fetch).toHaveBeenCalledOnce()
})

it('prefers __Host-berth_csrf over a sibling-tossed berth_csrf and rejects duplicate cookies', () => {
  vi.stubGlobal('document', { cookie: 'berth_csrf=tossed; __Host-berth_csrf=host-real' })
  expect(readCSRFCookie()).toBe('host-real')
  vi.stubGlobal('document', { cookie: 'berth_csrf=first; berth_csrf=second' })
  expect(readCSRFCookie()).toBeUndefined()
  vi.stubGlobal('document', { cookie: '__Host-berth_csrf=first; __Host-berth_csrf=second' })
  expect(readCSRFCookie()).toBeUndefined()
})
