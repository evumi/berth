import { afterEach, expect, it, vi } from 'vitest'
import { api, ApiError, readCSRFCookie, request } from './api'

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

it('posts archives with progress, CSRF and an explicit empty base on first publish', async () => {
  vi.stubGlobal('document', { cookie: 'berth_csrf=token' })
  const body = new File(['bytes'], 'dist.zip', { type: 'application/zip' })
  const progress = vi.fn()
  const open = vi.fn()
  const header = vi.fn()
  vi.stubGlobal('XMLHttpRequest', class {
    upload = { onprogress: (_: object) => {} }
    open = open
    setRequestHeader = header
    getResponseHeader = () => null
    status = 201
    responseText = JSON.stringify({ id: 'dep_new' })
    onload = () => {}
    send(file: File) {
      expect(file).toBe(body)
      this.upload.onprogress({ loaded: 3, lengthComputable: false })
      this.onload()
    }
  })
  const result = await api.uploadStatic('org_1', 'svc_1', body, { environment_id: 'env_1', base_deployment_id: '', strip_root: 'auto' }, progress)
  expect(result.id).toBe('dep_new')
  expect(open).toHaveBeenCalledWith('POST', expect.stringContaining('/orgs/org_1/services/svc_1/static-upload?'))
  const query = new URL(open.mock.calls[0]![1], 'https://panel.test').searchParams
  expect(Object.fromEntries(query)).toMatchObject({
    base_deployment_id: '', promote_single_html: 'true', source: 'web', filename: 'dist.zip', strip_root: 'auto',
  })
  expect(progress).toHaveBeenCalledWith(3, 5)
  expect(header).toHaveBeenCalledWith('X-Berth-CSRF', 'token')
})

it('requests 7-day artifact summaries at organization or project scope', async () => {
  const fetch = vi.fn(async (_url: string) => Response.json({ items: [], evumi_available: false }))
  vi.stubGlobal('fetch', fetch)
  expect(await api.artifacts('team')).toEqual({ items: [], evumi_available: false })
  await api.artifacts('team', 'prj+1')
  const urls = fetch.mock.calls.map(([u]) => new URL(u, 'https://panel.test'))
  expect(urls.map(u => u.pathname)).toEqual(['/api/v1/orgs/team/artifacts', '/api/v1/orgs/team/artifacts'])
  expect(urls.map(u => Object.fromEntries(u.searchParams))).toEqual([{ range: '7d' }, { range: '7d', project_id: 'prj+1' }])
})
