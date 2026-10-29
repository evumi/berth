import { afterEach, expect, it, vi } from 'vitest'
import { api } from './api'

afterEach(() => vi.unstubAllGlobals())

function stubFetch(body: unknown = {}) {
  vi.stubGlobal('document', { cookie: 'berth_csrf=test-token' })
  const fetch = vi.fn(async () => new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } }))
  vi.stubGlobal('fetch', fetch)
  return fetch
}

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
