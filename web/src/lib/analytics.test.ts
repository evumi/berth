import { describe, expect, it } from 'vitest'
import { connectOutcome, localReturnTo, withTimezone } from './analytics'
import { cleanTimeTicks, resolveTimeXAxis } from './analytics-client'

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
})
