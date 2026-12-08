import { afterEach, describe, expect, it, vi } from 'vitest'
import { buildSmoothSparklinePaths, formatTrafficBytes, formatTrafficCount } from './edge-traffic-panel'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.resetModules()
})

describe('edge traffic helpers', () => {
  it('formats byte sizes cleanly', () => {
    expect(formatTrafficBytes(0)).toBe('0 B')
    expect(formatTrafficBytes(512)).toBe('512 B')
    expect(formatTrafficBytes(1536)).toBe('1.5 KiB')
    expect(formatTrafficBytes(186.4 * 1024 * 1024)).toBe('186 MiB')
  })

  it('formats counts with locale separators', () => {
    expect(formatTrafficCount(12480, 'en')).toBe('12,480')
    expect(formatTrafficCount(12480, 'zh')).toBe('12,480')
  })

  it('builds bounded smooth monotone spline paths', () => {
    const empty = buildSmoothSparklinePaths([])
    expect(empty.line).toBe('')
    expect(empty.max).toBe(0)

    const single = buildSmoothSparklinePaths([42])
    expect(single.line).toContain('M0,')
    expect(single.max).toBe(42)

    const multi = buildSmoothSparklinePaths([0, 10, 40, 5, 100, 30])
    expect(multi.line).toContain('C')
    expect(multi.area).toContain('Z')
    expect(multi.max).toBe(100)
  })
})

describe('edge traffic mock API', () => {
  it('returns report and reflects created and deleted redirects', async () => {
    vi.stubGlobal('window', {})
    vi.stubGlobal('document', { cookie: '' })
    vi.stubGlobal('location', { origin: 'https://panel.test', search: '' })
    const store = new Map<string, string>()
    vi.stubGlobal('sessionStorage', {
      getItem: (key: string) => store.get(key) ?? null,
      setItem: (key: string, value: string) => store.set(key, value),
    })
    const { mockFetch } = await import('../mock/server')
    const hdrs = new Headers({ 'X-Berth-CSRF': 'mock-csrf', 'Content-Type': 'application/json' })

    const res = await mockFetch('/api/v1/orgs/org_harbor/services/svc_web/edge-traffic?range=today', {})
    expect(res.status).toBe(200)
    const report = await res.json()
    expect(report.range).toBe('today')
    expect(report.summary.requests).toBeGreaterThan(0)
    expect(report.top_probes.length).toBeGreaterThan(0)

    const createdRes = await mockFetch('/api/v1/orgs/org_harbor/services/svc_web/redirects', {
      method: 'POST',
      headers: hdrs,
      body: JSON.stringify({ source_path: '/old-pricing', target_url: '/pricing', status_code: 301 }),
    })
    expect(createdRes.status).toBe(200)
    const created = await createdRes.json()
    expect(created.source_path).toBe('/old-pricing')
    expect(created.target_url).toBe('/pricing')

    const afterRes = await mockFetch('/api/v1/orgs/org_harbor/services/svc_web/edge-traffic?range=today', {})
    const after = await afterRes.json()
    const match = after.broken_links.find((b: { path: string }) => b.path === '/old-pricing')
    expect(match?.redirect?.target_url).toBe('/pricing')

    const delRes = await mockFetch(`/api/v1/orgs/org_harbor/services/svc_web/redirects/${created.id}`, {
      method: 'DELETE',
      headers: hdrs,
    })
    expect(delRes.status).toBe(204)
  })
})
