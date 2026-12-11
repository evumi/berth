import { afterEach, describe, expect, it, vi } from 'vitest'
import { formatEdgeDomainScope } from '@/lib/edge-traffic'
import {
  buildSmoothSparklinePaths,
  formatRangeSpan,
  formatShare,
  formatTickLabel,
  formatTrafficBytes,
  formatTrafficCount,
  isSingleUTCDay,
  selectAxisTickIndices,
} from './edge-traffic-panel'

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

    const pair = buildSmoothSparklinePaths([10, 20])
    expect(pair.line).toContain('L')
    expect(pair.max).toBe(20)

    const zeros = buildSmoothSparklinePaths([0, 0, 0])
    expect(zeros.line).toContain('M0.00,')
    expect(zeros.max).toBe(0)
  })

  it('formats shares, half-open 30d spans, fractional-minute ticks, and UTC day spans cleanly', () => {
    expect(formatShare(0, 100)).toBe('0%')
    expect(formatShare(1, 5000)).toBe('<0.1%')
    expect(formatShare(5, 100)).toBe('5%')
    expect(formatShare(55, 100)).toBe('55%')

    // 30d half-open [local Nov 9 00:00, local Dec 9 00:00) formats inclusive end as Dec 8, not Dec 9.
    const localFrom = new Date(2026, 10, 9, 0, 0, 0).toISOString()
    const localTo = new Date(2026, 11, 9, 0, 0, 0).toISOString()
    const span = formatRangeSpan(localFrom, localTo, '30d', 'en')
    expect(span).not.toContain('12/9')
    expect(span).toContain('12/8')

    // Hourly ticks preserve non-zero minutes (e.g. :30 / :45 timezones).
    const tick = formatTickLabel('2026-12-08T10:30:00', 'today')
    expect(tick).toBe('10:30')

    // Multi-year ranges align to UTC days and include year in tick labels and spans.
    expect(formatTickLabel('2024-05-15T00:00:00Z', '3y')).toBe('24/05')
    const span3y = formatRangeSpan('2024-01-01T00:00:00Z', '2027-01-01T00:00:00Z', '3y', 'en')
    expect(span3y).toContain('2024')
    expect(span3y).toContain('2026')

    expect(isSingleUTCDay('2026-12-08T00:00:00Z', '2026-12-09T00:00:00Z')).toBe(true)
    expect(isSingleUTCDay('2026-12-07T16:00:00Z', '2026-12-08T10:00:00Z')).toBe(false)

    expect(selectAxisTickIndices(0)).toEqual([])
    expect(selectAxisTickIndices(1)).toEqual([0])
    expect(selectAxisTickIndices(24, 8)[0]).toBe(0)
    expect(selectAxisTickIndices(24, 8).at(-1)).toBe(23)
  })

  it('formats single and multi-domain Edge scope preferring custom apex domains', () => {
    expect(formatEdgeDomainScope([])).toBeNull()
    expect(formatEdgeDomainScope(['fluxaipro.art'])).toEqual({
      primary: 'fluxaipro.art',
      extraCount: 0,
      label: 'fluxaipro.art',
      title: 'fluxaipro.art',
    })
    expect(
      formatEdgeDomainScope([
        'flux.1.2.3.4.sslip.io',
        'preview.fluxaipro.art',
        'www.fluxaipro.art',
        'FluxAIPro.art.',
        'www.fluxaipro.art',
      ]),
    ).toEqual({
      primary: 'fluxaipro.art',
      extraCount: 3,
      label: 'fluxaipro.art +3',
      title: 'fluxaipro.art, www.fluxaipro.art, preview.fluxaipro.art, flux.1.2.3.4.sslip.io',
    })
    expect(
      formatEdgeDomainScope(['preview.fluxaipro.art', 'www.fluxaipro.art', 'fluxaipro.art']),
    ).toEqual({
      primary: 'fluxaipro.art',
      extraCount: 2,
      label: 'fluxaipro.art +2',
      title: 'fluxaipro.art, www.fluxaipro.art, preview.fluxaipro.art',
    })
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

    // Invalid tz_offset and unsafe/looping redirects return 422.
    const badTz = await mockFetch('/api/v1/orgs/org_harbor/services/svc_web/edge-traffic?range=today&tz_offset=9999', {})
    expect(badTz.status).toBe(422)

    const badBerth = await mockFetch('/api/v1/orgs/org_harbor/services/svc_web/redirects', {
      method: 'POST',
      headers: hdrs,
      body: JSON.stringify({ source_path: '/_berth', target_url: '/home', status_code: 301 }),
    })
    expect(badBerth.status).toBe(422)

    const badBackslash = await mockFetch('/api/v1/orgs/org_harbor/services/svc_web/redirects', {
      method: 'POST',
      headers: hdrs,
      body: JSON.stringify({ source_path: '/x', target_url: '/\\evil.com', status_code: 301 }),
    })
    expect(badBackslash.status).toBe(422)

    const selfLoop = await mockFetch('/api/v1/orgs/org_harbor/services/svc_web/redirects', {
      method: 'POST',
      headers: hdrs,
      body: JSON.stringify({ source_path: '/loop', target_url: '/loop?x=1', status_code: 301 }),
    })
    expect(selfLoop.status).toBe(422)
  })
})
