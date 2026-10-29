import { afterEach, expect, it, vi } from 'vitest'
import { QueryClient, QueryObserver } from '@tanstack/react-query'
import { api } from './api'
import { q } from './queries'
import type { NodeCleanupState } from './types'

afterEach(() => vi.unstubAllGlobals())

it('escapes volume paths and sends the exact confirmation with CSRF', async () => {
  vi.stubGlobal('document', { cookie: 'berth_csrf=test-token' })
  const fetch = vi.fn(async () => new Response(null, { status: 204 }))
  vi.stubGlobal('fetch', fetch)
  await api.deleteNodeVolume('node/a', 'volume + #?', 'volume + #?')
  const [path, options] = fetch.mock.calls[0] as unknown as [string, RequestInit]
  expect(path).toBe('/api/v1/platform/node-cleanup/nodes/node%2Fa/volumes/volume%20%2B%20%23%3F')
  expect(options.method).toBe('DELETE')
  expect(options.headers).toMatchObject({ 'X-Berth-CSRF': 'test-token', 'Content-Type': 'application/json' })
  expect(JSON.parse(options.body as string)).toEqual({ confirm: 'volume + #?' })
})

it('polls only while cleanup is running and stops on errors', () => {
  const client = new QueryClient()
  const options = q.nodeCleanup()
  const observer = new QueryObserver(client, { ...options, enabled: false })
  const query = observer.getCurrentQuery()
  const interval = options.refetchInterval
  if (typeof interval !== 'function') throw new Error('Expected conditional polling')
  expect(interval(query)).toBe(false)
  client.setQueryData<NodeCleanupState>(options.queryKey, { settings: {} as NodeCleanupState['settings'], running: true, timezone: 'UTC', results: [] })
  expect(interval(query)).toBe(2_000)
  client.setQueryData(options.queryKey, (old) => old && ({ ...old, running: false }))
  expect(interval(query)).toBe(false)
  query.setState({ error: new Error('offline') })
  client.setQueryData(options.queryKey, (old) => old && ({ ...old, running: true }))
  query.setState({ error: new Error('offline') })
  expect(interval(query)).toBe(false)
  observer.destroy()
  client.clear()
})
