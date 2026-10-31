import { afterEach, expect, it, vi } from 'vitest'
import { api } from './api'
import { canBringOnline, canTakeOffline, confirmMatches, nodesPollInterval } from './node-ops'
import { isValidPanelBackend } from './panel-backends'

afterEach(() => vi.unstubAllGlobals())

function stubFetch(body: unknown = {}) {
  vi.stubGlobal('document', { cookie: 'berth_csrf=test-token' })
  const fetch = vi.fn(async () => new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } }))
  vi.stubGlobal('fetch', fetch)
  return fetch
}

it('requires an exact nonempty node name and polls moving nodes quickly', () => {
  expect(confirmMatches('tokyo-1', 'tokyo-1')).toBe(true)
  expect(confirmMatches('tokyo-1 ', 'tokyo-1')).toBe(false)
  expect(confirmMatches('TOKYO-1', 'tokyo-1')).toBe(false)
  expect(confirmMatches('', '')).toBe(false)
  expect(nodesPollInterval([{ offline_state: 'moving' }])).toBe(3000)
  expect(nodesPollInterval([{ offline_state: 'failed' }])).toBe(15000)
  expect(canTakeOffline('moving')).toBe(false)
  expect(canTakeOffline('offline')).toBe(false)
  expect(canBringOnline('failed')).toBe(true)
  expect(canBringOnline('moving')).toBe(false)
})

it.each(['https://panel.example.com', 'http://100.64.0.2:7000', 'https://[2001:db8::1]:7000', 'https://panel.example.com/'])('accepts a backend origin %s', (value) => expect(isValidPanelBackend(value)).toBe(true))
it.each(['https://panel.example.com/path', 'http://user:pass@panel:7000', 'http://panel:0', 'http://panel:65536', 'https://panel?key=foo', 'https://panel#', 'panel:7000'])('rejects a backend origin %s', (value) => expect(isValidPanelBackend(value)).toBe(false))

it('posts exact offline confirmation and restores online without a body', async () => {
  const fetch = stubFetch({ id: 'node_a' })
  await api.offlineNode('node/a', 'tokyo-1')
  const [path, options] = fetch.mock.calls[0] as unknown as [string, RequestInit]
  expect(path).toBe('/api/v1/nodes/node%2Fa/offline')
  expect(options.method).toBe('POST')
  expect(JSON.parse(options.body as string)).toEqual({ confirm: 'tokyo-1' })
  expect(options.headers).toMatchObject({ 'X-Berth-CSRF': 'test-token' })
  await api.onlineNode('node/a')
  expect((fetch.mock.calls[1] as unknown as [string, RequestInit])[1].body).toBeUndefined()
})

it('replaces standby backends using the backends field', async () => {
  const fetch = stubFetch({ backends: [] })
  await api.putPanelBackends(['http://panel:7000'])
  const [path, options] = fetch.mock.calls[0] as unknown as [string, RequestInit]
  expect(path).toBe('/api/v1/nodes/panel-backends')
  expect(options.method).toBe('PUT')
  expect(JSON.parse(options.body as string)).toEqual({ backends: ['http://panel:7000'] })
})

it('downloads a public CA with authenticated same-origin transport', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response('-----BEGIN CERTIFICATE-----\nfixture\n-----END CERTIFICATE-----')))
  const pem = await api.externalCaCertificate('org/a', 'svc/a')
  expect(pem).toContain('BEGIN CERTIFICATE')
  expect(fetch).toHaveBeenCalledWith('/api/v1/orgs/org%2Fa/services/svc%2Fa/external-access/ca.pem', expect.objectContaining({ credentials: 'same-origin', method: 'GET' }))
})

it('sends only the given fields when patching a node', async () => {
  const fetch = stubFetch({ id: 'node_a' })
  await api.patchNode('node/a', { builder: true })
  const [path, options] = fetch.mock.calls[0] as unknown as [string, RequestInit]
  expect(path).toBe('/api/v1/nodes/node%2Fa')
  expect(options.method).toBe('PATCH')
  expect(options.headers).toMatchObject({ 'X-Berth-CSRF': 'test-token' })
  expect(JSON.parse(options.body as string)).toEqual({ builder: true })
})

it('drains a node with a POST and no body', async () => {
  const fetch = stubFetch({ moved: [], blocked: [] })
  const result = await api.drainNode('node_a')
  const [path, options] = fetch.mock.calls[0] as unknown as [string, RequestInit]
  expect(path).toBe('/api/v1/nodes/node_a/drain')
  expect(options.method).toBe('POST')
  expect(options.body).toBeUndefined()
  expect(result).toEqual({ moved: [], blocked: [] })
})

it('reads and replaces the panel endpoint list', async () => {
  const fetch = stubFetch({ endpoints: ['panel.new:7001'], nodes: [] })
  await api.panelEndpoints()
  expect((fetch.mock.calls[0] as unknown as [string])[0]).toBe('/api/v1/nodes/panel-endpoints')
  await api.putPanelEndpoints(['panel.new:7001'])
  const [path, options] = fetch.mock.calls[1] as unknown as [string, RequestInit]
  expect(path).toBe('/api/v1/nodes/panel-endpoints')
  expect(options.method).toBe('PUT')
  expect(JSON.parse(options.body as string)).toEqual({ endpoints: ['panel.new:7001'] })
})
