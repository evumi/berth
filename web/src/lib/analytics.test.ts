import { describe, expect, it } from 'vitest'
import { connectOutcome, localReturnTo, withTimezone } from './analytics'
import {
  cleanTimeTicks,
  fillOverviewSeries,
  firstInstantOn,
  hourBuckets,
  parseSeriesTimestamp,
  resolveAnalyticsRange,
  resolveTimeXAxis,
  validTimezone,
} from './analytics-client'

describe('localReturnTo', () => {
  it('turns the SDK page URL into a panel path', () => {
    const page = `https://panel.test/o/acme/services/svc_1/analytics?tab=pages#top`
    expect(JSON.parse(localReturnTo(JSON.stringify({ providerId: 'p', returnTo: page }), 'https://panel.test'))).toEqual({ providerId: 'p', returnTo: '/o/acme/services/svc_1/analytics?tab=pages#top' })
  })
  it('leaves paths, other origins and other bodies alone', () => {
    for (const body of [JSON.stringify({ returnTo: '/o/acme' }), JSON.stringify({ returnTo: 'https://elsewhere.test/o/acme' }), 'not json', JSON.stringify({ url: 'x' })]) expect(localReturnTo(body, 'https://panel.test')).toBe(body)
  })
})

describe('withTimezone', () => {
  it('adds the zone to an object body only', () => {
    expect(JSON.parse(withTimezone(JSON.stringify({ providerId: 'p' }), 'Asia/Shanghai'))).toEqual({ providerId: 'p', timezone: 'Asia/Shanghai' })
    for (const body of ['not json', '[1]', 'null']) expect(withTimezone(body, 'Asia/Shanghai')).toBe(body)
    expect(withTimezone('{"a":1}', '')).toBe('{"a":1}')
  })
})

describe('connectOutcome', () => {
  it.each([
    ['https://panel.test/o/a/services/s/analytics', 'https://panel.test/o/a/services/s/analytics', null],
    ['https://panel.test/x?evumi_connect=failed&evumi_error=access_denied', 'https://panel.test/x', 'failed'],
    ['https://panel.test/x?env=env_1&evumi_connect=cancelled', 'https://panel.test/x?env=env_1', 'cancelled'],
    ['https://panel.test/x?evumi_connect=connected#top', 'https://panel.test/x#top', 'connected'],
  ])('%s', (href, clean, result) => {
    expect(connectOutcome(href)).toEqual({ href: clean, result })
  })
})

describe('resolveTimeXAxis', () => {
  it('expands a single-point series to the requested scope so the axis never collapses', () => {
    const start = Date.UTC(2026, 11, 1, 0, 0, 0)
    const end = Date.UTC(2026, 11, 8, 0, 0, 0)
    const point = Date.UTC(2026, 11, 7, 0, 0, 0)
    const axis = resolveTimeXAxis([point], { start, end })
    expect(axis.domain).toEqual([start, end])
    expect(axis.span).toBe(end - start)
    expect(axis.ticks).toBeDefined()
    expect(axis.ticks!.length).toBeGreaterThanOrEqual(2)
    for (const tick of axis.ticks!) {
      expect(tick).toBeGreaterThanOrEqual(start)
      expect(tick).toBeLessThanOrEqual(end)
    }
  })

  it('pads a collapsed scope around the single point when start equals end', () => {
    const point = Date.UTC(2026, 11, 7, 0, 0, 0)
    const axis = resolveTimeXAxis([point], { start: point, end: point })
    expect(axis.domain).toBeDefined()
    expect(axis.domain![0]).toBeLessThan(point)
    expect(axis.domain![1]).toBeGreaterThan(point)
    expect(axis.ticks).toBeDefined()
    expect(axis.ticks!.length).toBeGreaterThanOrEqual(1)
  })

  it('uses the data extent for multi-point series', () => {
    const t0 = Date.UTC(2026, 11, 1, 0, 0, 0)
    const t1 = Date.UTC(2026, 11, 5, 0, 0, 0)
    const axis = resolveTimeXAxis([t0, t1], { start: t0 - 86400_000, end: t1 + 86400_000 })
    expect(axis.domain).toEqual([t0, t1])
    expect(axis.span).toBe(t1 - t0)
    expect(axis.ticks).toBeDefined()
  })

  it('handles empty, duplicate, sub-15m, and non-finite inputs safely', () => {
    const t = Date.UTC(2026, 11, 7, 10, 5, 0)
    expect(resolveTimeXAxis([], { start: t, end: t + 3600_000 })).toEqual({ span: 3600_000 })
    expect(resolveTimeXAxis([t, t], { start: t - 5 * 60_000, end: t + 5 * 60_000 })).toEqual({
      domain: [t - 5 * 60_000, t + 5 * 60_000],
      ticks: [t],
      span: 10 * 60_000,
    })
    expect(cleanTimeTicks(0, Number.POSITIVE_INFINITY)).toBeUndefined()
    expect(cleanTimeTicks(Number.NaN, t)).toBeUndefined()
    expect(resolveTimeXAxis([Number.NaN], { start: t, end: t + 1000 })).toEqual({ span: 1000 })
  })

  it('aligns hourly ticks to whole hours in the site timezone without sub-hour steps', () => {
    const start = firstInstantOn('2026-12-10', 'Asia/Shanghai')
    const end = start + 2 * 3_600_000
    const ticks = cleanTimeTicks(start, end, 6, 'Asia/Shanghai', 'hour')
    expect(ticks).toEqual([start, start + 3_600_000, end])
  })

  it('expands a single-bucket first-hour Today point to a full 1-hour axis with two ticks', () => {
    const start = firstInstantOn('2026-12-10', 'UTC')
    const end = start + 5 * 60_000 // 00:05 UTC
    const axis = resolveTimeXAxis([start], { start, end, interval: 'hour' }, 'UTC')
    expect(axis.domain).toEqual([start, start + 3_600_000])
    expect(axis.ticks).toEqual([start, start + 3_600_000])
  })

  it('bounds ticks safely on wide hourly spans and out-of-range timestamps', () => {
    const start = Date.UTC(2026, 0, 1, 0, 0, 0)
    const end = Date.UTC(2026, 2, 1, 0, 0, 0) // 59 days with interval='hour'
    const ticks = cleanTimeTicks(start, end, 6, 'UTC', 'hour')
    expect(ticks).toBeDefined()
    expect(ticks!.length).toBeGreaterThanOrEqual(2)
    expect(ticks!.length).toBeLessThanOrEqual(10)
    expect(cleanTimeTicks(0, 9_000_000_000_000_000, 6, 'UTC', 'hour')).toBeUndefined()
    expect(resolveTimeXAxis([9_000_000_000_000_000], { start, end, interval: 'hour' }, 'UTC')).toEqual({
      span: end - start,
    })
  })
})

describe('Evumi Report API range, parsing, and zero-filling', () => {
  it('validates IANA timezones safely', () => {
    expect(validTimezone('Asia/Shanghai')).toBe('Asia/Shanghai')
    expect(validTimezone('  UTC  ')).toBe('UTC')
    expect(validTimezone('')).toBeUndefined()
    expect(validTimezone('Mars/Olympus_Mons')).toBeUndefined()
  })

  it('requests hourly interval for today and 24h and daily interval for multi-day presets', () => {
    const now = Date.UTC(2026, 11, 10, 14, 1, 13) // 2026-12-10 22:01:13 Asia/Shanghai
    const today = resolveAnalyticsRange('today', now, 'Asia/Shanghai')
    expect(today).toEqual({
      preset: 'today',
      start: firstInstantOn('2026-12-10', 'Asia/Shanghai'),
      end: now,
      interval: 'hour',
    })
    const h24 = resolveAnalyticsRange('24h', now, 'Asia/Shanghai')
    expect(h24).toEqual({
      preset: '24h',
      start: now - 24 * 3_600_000,
      end: now,
      interval: 'hour',
    })
    expect(resolveAnalyticsRange('7d', now, 'Asia/Shanghai').interval).toBe('day')
    expect(resolveAnalyticsRange('30d', now, 'Asia/Shanghai').interval).toBe('day')
    expect(resolveAnalyticsRange('90d', now, 'Asia/Shanghai').interval).toBe('day')
  })

  it('parses Evumi epoch-ms hourly keys, site-local calendar dates, and ISO strings while rejecting out-of-range ms', () => {
    const hourMs = Date.UTC(2026, 11, 10, 6, 0, 0)
    expect(parseSeriesTimestamp(String(hourMs), 'Asia/Shanghai')).toBe(hourMs)
    // Calendar date resolves to midnight in the site timezone, not UTC midnight (08:00 CST).
    expect(parseSeriesTimestamp('2026-12-10', 'Asia/Shanghai')).toBe(Date.UTC(2026, 11, 9, 16, 0, 0))
    expect(parseSeriesTimestamp('2026-12-10', 'America/New_York')).toBe(Date.UTC(2026, 11, 10, 5, 0, 0))
    expect(parseSeriesTimestamp('2026-12-10T06:00:00.000Z', 'Asia/Shanghai')).toBe(hourMs)
    expect(Number.isNaN(parseSeriesTimestamp('not-a-date', 'UTC'))).toBe(true)
    expect(Number.isNaN(parseSeriesTimestamp('9999999999999999', 'UTC'))).toBe(true)
  })

  it('zero-fills sparse Evumi hourly series for today and 24h in site timezone', () => {
    const now = Date.UTC(2026, 11, 10, 14, 1, 13) // 2026-12-10 22:01:13 Asia/Shanghai
    const today = resolveAnalyticsRange('today', now, 'Asia/Shanghai')
    const expectedHours = hourBuckets(today.start, today.end, 'Asia/Shanghai')
    expect(expectedHours).toHaveLength(23) // 00:00 .. 22:00 inclusive

    const activeHour = String(expectedHours[9]!) // 09:00 CST
    const filledToday = fillOverviewSeries(
      [{ date: activeHour, visitors: 305, visits: 309, pageviews: 320 }],
      today,
      'Asia/Shanghai',
    )
    expect(filledToday).toHaveLength(23)
    expect(filledToday[9]).toEqual({ date: activeHour, visitors: 305, visits: 309, pageviews: 320 })
    expect(filledToday[0]).toEqual({ date: String(expectedHours[0]), visitors: 0, visits: 0, pageviews: 0 })
    expect(filledToday[22]).toEqual({ date: String(expectedHours[22]), visitors: 0, visits: 0, pageviews: 0 })

    const h24 = resolveAnalyticsRange('24h', now, 'Asia/Shanghai')
    const filled24h = fillOverviewSeries(
      [{ date: activeHour, visitors: 42, visits: 50, pageviews: 90 }],
      h24,
      'Asia/Shanghai',
    )
    expect(filled24h).toHaveLength(25) // Dec 9 22:00 .. Dec 10 22:00
    expect(filled24h.find((p) => p.date === activeHour)?.visitors).toBe(42)
  })

  it('zero-fills sparse daily series, handles seriesInterval day downgrade, month/minute intervals, extra points, and null metrics', () => {
    const start = Date.UTC(2026, 11, 3, 14, 0, 0) // Dec 3 22:00 CST
    const end = Date.UTC(2026, 11, 10, 14, 0, 0) // Dec 10 22:00 CST
    const scope = { start, end, interval: 'day' as const }
    const filled = fillOverviewSeries(
      [
        { date: '2026-12-04T00:00:00.000Z', visitors: 120, visits: 130, pageviews: 200 },
        { date: '2026-12-10', visitors: 305, visits: 309, pageviews: 320 },
      ],
      scope,
      'Asia/Shanghai',
    )
    expect(filled.map((p) => p.date)).toEqual([
      '2026-12-03',
      '2026-12-04',
      '2026-12-05',
      '2026-12-06',
      '2026-12-07',
      '2026-12-08',
      '2026-12-09',
      '2026-12-10',
    ])
    expect(filled[0]?.visitors).toBe(0)
    expect(filled[1]?.visitors).toBe(120)
    expect(filled[7]?.visitors).toBe(305)
    expect(fillOverviewSeries([], scope, 'Asia/Shanghai')).toEqual([])

    // Downgraded Today scope (seriesInterval: 'day') stays on the single local day.
    const now = Date.UTC(2026, 11, 10, 14, 1, 13)
    const today = resolveAnalyticsRange('today', now, 'Asia/Shanghai')
    const downgraded = fillOverviewSeries(
      [{ date: '2026-12-10', visitors: 305 }],
      { ...today, interval: 'day' },
      'Asia/Shanghai',
    )
    expect(downgraded).toEqual([{ date: '2026-12-10', visitors: 305 }])

    // Out-of-grid numeric bucket is preserved in ascending numeric order, and YYYY-MM-DD under hour avoids UTC drift.
    const extraBefore = String(today.start - 3_600_000)
    const withExtra = fillOverviewSeries(
      [
        { date: extraBefore, visitors: 7 },
        { date: '2026-12-10', visitors: 11 },
      ],
      today,
      'Asia/Shanghai',
    )
    expect(withExtra[0]).toEqual({ date: extraBefore, visitors: 7 })
    expect(withExtra[1]).toEqual({ date: String(today.start), visitors: 11 })

    // All-null visitors preserves null in zero-filled buckets while filling present metrics.
    const nullVisitors = fillOverviewSeries(
      [{ date: '2026-12-04', visitors: null, pageviews: 50 }],
      scope,
      'Asia/Shanghai',
    )
    expect(nullVisitors[0]).toEqual({ date: '2026-12-03', visitors: null, pageviews: 0 })
    expect(nullVisitors[1]).toEqual({ date: '2026-12-04', visitors: null, pageviews: 50 })

    // Month and minute intervals.
    const months = fillOverviewSeries(
      [{ date: '2026-02-01', visitors: 10 }],
      { start: Date.UTC(2026, 0, 15), end: Date.UTC(2026, 2, 15), interval: 'month' },
      'UTC',
    )
    expect(months.map((p) => p.date)).toEqual(['2026-01-01', '2026-02-01', '2026-03-01'])

    const mStart = Date.UTC(2026, 11, 10, 10, 0, 0)
    const minutes = fillOverviewSeries(
      [{ date: String(mStart + 60_000), visitors: 3 }],
      { start: mStart, end: mStart + 3 * 60_000, interval: 'minute' },
      'UTC',
    )
    expect(minutes.map((p) => p.visitors)).toEqual([0, 3, 0])

    // Malformed out-of-range dates alone yield empty output instead of throwing.
    expect(fillOverviewSeries([{ date: '9999999999999999', visitors: 1 }], today, 'UTC')).toEqual([])
  })

  it('handles half-hour offsets and spring-forward / fall-back / half-hour DST transitions in hourBuckets', () => {
    // Asia/Kolkata (UTC+5:30): 00:15 UTC is 05:45 IST -> bucket starts at 05:00 IST (23:30 UTC prev day)
    const startIST = Date.UTC(2026, 11, 10, 0, 15, 0)
    const bucketsIST = hourBuckets(startIST, startIST + 3 * 3_600_000, 'Asia/Kolkata')
    expect(bucketsIST[0]).toBe(Date.UTC(2026, 11, 9, 23, 30, 0))
    expect(bucketsIST).toHaveLength(4)

    // America/New_York spring-forward (23h) and fall-back (25h)
    expect(
      hourBuckets(firstInstantOn('2026-03-08', 'America/New_York'), firstInstantOn('2026-03-09', 'America/New_York'), 'America/New_York'),
    ).toHaveLength(23)
    expect(
      hourBuckets(firstInstantOn('2026-11-01', 'America/New_York'), firstInstantOn('2026-11-02', 'America/New_York'), 'America/New_York'),
    ).toHaveLength(25)

    // Midnight spring-forward (America/Havana 2026-03-08)
    expect(
      hourBuckets(firstInstantOn('2026-03-08', 'America/Havana'), firstInstantOn('2026-03-09', 'America/Havana'), 'America/Havana'),
    ).toHaveLength(23)

    // Half-hour DST (Australia/Lord_Howe: 24.5h fall-back produces 25 buckets; 23.5h spring-forward produces 24 buckets)
    expect(
      hourBuckets(firstInstantOn('2026-04-05', 'Australia/Lord_Howe'), firstInstantOn('2026-04-06', 'Australia/Lord_Howe'), 'Australia/Lord_Howe'),
    ).toHaveLength(25)
    expect(
      hourBuckets(firstInstantOn('2026-10-04', 'Australia/Lord_Howe'), firstInstantOn('2026-10-05', 'Australia/Lord_Howe'), 'Australia/Lord_Howe'),
    ).toHaveLength(24)
  })

  it('resolves 180d, 1y, and 3y presets with appropriate intervals', () => {
    const now = Date.UTC(2026, 11, 10, 12, 0, 0)
    const r180 = resolveAnalyticsRange('180d', now, 'UTC')
    expect(r180.interval).toBe('day')
    expect(r180.end - r180.start).toBe(180 * 86_400_000)

    const r1y = resolveAnalyticsRange('1y', now, 'UTC')
    expect(r1y.interval).toBe('day')
    expect(r1y.end - r1y.start).toBe(365 * 86_400_000)

    const r3y = resolveAnalyticsRange('3y', now, 'UTC')
    expect(r3y.interval).toBe('month')
    expect(r3y.end - r3y.start).toBe(1095 * 86_400_000)
  })
})
