import { afterEach, expect, it, vi } from 'vitest'
import { createHostClient, resolveAnalyticsRange, type HostState } from '../lib/analytics-client'

afterEach(() => { vi.unstubAllGlobals(); vi.resetModules() })

it('serves the SDK host and report requests through the mock', async () => {
  vi.stubGlobal('window', {})
  vi.stubGlobal('document', { cookie: '' })
  vi.stubGlobal('location', { origin: 'https://panel.test', search: '' })
  const values = new Map<string, string>()
  vi.stubGlobal('sessionStorage', { getItem: (key: string) => values.get(key) ?? null, setItem: (key: string, value: string) => values.set(key, value) })
  const { mockFetch } = await import('./server')
  const client = createHostClient({ base: '/api/v1/orgs/org_harbor/services/svc_web/analytics', fetch: (input, init) => mockFetch(input, { ...init, headers: new Headers({ ...Object.fromEntries(new Headers(init?.headers)), 'X-Berth-CSRF': 'mock-csrf' }) }) })
  const ready = await client.state()
  expect(ready.status).toBe('ready')
  expect(ready.collection?.mode).toBe('off')
  expect((await client.site()).domain).toBe('shop.example.com')
  const scope = { start: Date.now() - 7 * 86400_000, end: Date.now(), interval: 'day' as const }
  const options = { signal: new AbortController().signal }
  const daily = await client.query('overview', scope, options)
  expect(daily.series.length).toBeGreaterThan(0)
  expect(daily.series[0]?.date).toMatch(/^\d{4}-\d{2}-\d{2}$/)
  const h24 = resolveAnalyticsRange('24h', Date.now(), 'UTC')
  const hourly = await client.query('overview', { start: h24.start, end: h24.end, interval: h24.interval }, options)
  expect(hourly.series.length).toBeGreaterThanOrEqual(24)
  expect(hourly.series[0]?.date).toMatch(/^\d+$/)
  // Without interval, Evumi defaults to daily buckets even for a 24h window.
  const withoutInterval = await client.query('overview', { start: Date.now() - 12 * 3600_000, end: Date.now() }, options)
  expect(withoutInterval.series[0]?.date).toMatch(/^\d{4}-\d{2}-\d{2}$/)
  for (const dimension of ['page', 'entry_page', 'exit_page', 'channel', 'source', 'country', 'browser'] as const) {
    const report = await client.query(`breakdown/${dimension}`, scope, options)
    expect(report.dimension).toBe(dimension)
    expect(report.rows.length).toBeGreaterThan(0)
  }
  const otherOrg = await mockFetch('/api/v1/orgs/org_other/services/svc_web/analytics', {})
  expect(otherOrg.status).toBe(404)
})

it('turns Edge injection on only when asked', async () => {
  vi.stubGlobal('window', {})
  vi.stubGlobal('document', { cookie: '' })
  vi.stubGlobal('location', { origin: 'https://panel.test', search: '' })
  const values = new Map<string, string>()
  vi.stubGlobal('sessionStorage', { getItem: (key: string) => values.get(key) ?? null, setItem: (key: string, value: string) => values.set(key, value) })
  const { mockFetch } = await import('./server')
  const post = (body: unknown) => mockFetch('/api/v1/orgs/org_harbor/services/svc_web/analytics/collection', { method: 'POST', body: JSON.stringify(body), headers: new Headers({ 'X-Berth-CSRF': 'mock-csrf', 'Content-Type': 'application/json' }) })
  expect((await (await post({ enabled: true })).json()).collection.mode).toBe('host')
  expect((await (await post({ enabled: false })).json()).collection.mode).toBe('off')
  expect((await post({})).status).toBe(400)
  const unbound = await (await mockFetch('/api/v1/orgs/org_harbor/services/svc_web/analytics', { method: 'DELETE', headers: new Headers({ 'X-Berth-CSRF': 'mock-csrf' }) })).json()
  expect(unbound.binding).toBeNull()
})

it('offers the domain site until it is picked, then reports its data', async () => {
  vi.stubGlobal('window', {})
  vi.stubGlobal('document', { cookie: '' })
  vi.stubGlobal('location', { origin: 'https://panel.test', search: '' })
  const values = new Map<string, string>()
  vi.stubGlobal('sessionStorage', { getItem: (key: string) => values.get(key) ?? null, setItem: (key: string, value: string) => values.set(key, value) })
  const { mockFetch } = await import('./server')
  const base = '/api/v1/orgs/org_harbor/services/svc_web/analytics'
  const csrf = { 'X-Berth-CSRF': 'mock-csrf' }
  const json = { ...csrf, 'Content-Type': 'application/json' }
  await mockFetch(base, { method: 'DELETE', headers: new Headers(csrf) })
  const unbound = await (await mockFetch(base, {})).json()
  expect(unbound.status).toBe('needs_site')
  expect(unbound.sites.map((s: { id: string }) => s.id)).toEqual(['site_mock'])
  const wrong = await mockFetch(`${base}/bind`, { method: 'POST', body: JSON.stringify({ siteId: 'site_other' }), headers: new Headers(json) })
  expect(wrong.status).toBe(404)
  const bound = await (await mockFetch(`${base}/bind`, { method: 'POST', body: JSON.stringify({ siteId: 'site_mock' }), headers: new Headers(json) })).json()
  expect(bound.status).toBe('ready')
  expect(bound.sites[0].dataStatus).toBe('empty')
  const collecting = await (await mockFetch(`${base}/collection`, { method: 'POST', body: JSON.stringify({ enabled: true }), headers: new Headers(json) })).json()
  expect(collecting.sites[0].dataStatus).toBe('receiving')
})

it('onboards only before collection is set up', async () => {
  vi.stubGlobal('localStorage', { getItem: () => null })
  const { needsOnboarding } = await import('../components/analytics-collection')
  const site = { id: 's', domain: 'shop.example.com', timezone: 'UTC' }
  const base = {
    status: 'ready', binding: { site }, connection: { providerId: 'p' }, providers: [{ id: 'p', url: 'https://e.test' }],
    sites: [{ ...site, match: 'exact', dataStatus: 'empty' }], capabilities: { enableCollection: true },
  } as never as HostState
  const at = (patch: object) => needsOnboarding({ ...base, ...patch } as typeof base, 'o', 's')
  expect(at({ collection: { mode: 'off', state: 'idle', problem: null } })).toBe(true)
  expect(at({ collection: { mode: 'host', state: 'failed', problem: null } })).toBe(true)
  expect(at({ collection: { mode: 'host', state: 'active', problem: null } })).toBe(false)
  expect(at({ collection: { mode: 'self', state: 'idle', problem: null } })).toBe(false)
  expect(at({ collection: null, sites: [{ ...site, match: 'exact', dataStatus: 'receiving' }] })).toBe(false)
  expect(at({ status: 'needs_connection', binding: null })).toBe(false)
})

it('builds the same tracker markup Edge injects', async () => {
  const { trackerSnippet } = await import('../components/analytics-collection')
  expect(trackerSnippet('https://evumi.example.com/', 'shop.example.com')).toBe(
    '<script defer src="https://evumi.example.com/js/script.js" data-domain="shop.example.com" data-api="https://evumi.example.com/api/event"></script>',
  )
  expect(trackerSnippet('https://e.test', 'a"<b')).toContain('data-domain="a&quot;&lt;b"')
})

it('computes analytics time range presets cleanly', () => {
  const now = Date.UTC(2026, 11, 8, 12, 0, 0)
  expect(resolveAnalyticsRange('24h', now)).toEqual({ preset: '24h', start: now - 24 * 3600_000, end: now, interval: 'hour' })
  expect(resolveAnalyticsRange('7d', now)).toEqual({ preset: '7d', start: now - 7 * 86400_000, end: now, interval: 'day' })
  const today = resolveAnalyticsRange('today', now, 'UTC')
  expect(today.preset).toBe('today')
  expect(today.interval).toBe('hour')
  expect(today.start).toBe(Date.UTC(2026, 11, 8, 0, 0, 0))
  expect(today.end).toBe(now)
})
