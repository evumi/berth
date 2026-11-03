import { describe, expect, it } from 'vitest'
import { IDLE_PPS, MAX_PPS, MIN_PPS, cacheHitShare, counterRate, easeRate, edgeLaneRate, flowState, particlesPerSecond, pickNext, pushSample, share, wafDropShare } from './flow'

describe('particlesPerSecond', () => {
  it('is off for null and idle for zero', () => {
    expect(particlesPerSecond(null)).toBe(0)
    expect(particlesPerSecond(0)).toBe(IDLE_PPS)
    expect(particlesPerSecond(-3)).toBe(0)
    expect(particlesPerSecond(Number.NaN)).toBe(0)
  })
  it('grows with the rate within the clamp', () => {
    const a = particlesPerSecond(0.1), b = particlesPerSecond(1), c = particlesPerSecond(12), d = particlesPerSecond(1000)
    expect(a).toBeGreaterThanOrEqual(MIN_PPS)
    expect(b).toBeGreaterThan(a)
    expect(c).toBeGreaterThan(b)
    expect(d).toBeGreaterThan(c)
    expect(d).toBeLessThanOrEqual(MAX_PPS)
    expect(particlesPerSecond(1e9)).toBe(MAX_PPS)
  })
})

describe('easeRate', () => {
  it('moves linearly from the old rate to the new one over the duration', () => {
    expect(easeRate(2, 6, 0, 1000)).toBe(2)
    expect(easeRate(2, 6, 500, 1000)).toBe(4)
    expect(easeRate(2, 6, 1000, 1000)).toBe(6)
    expect(easeRate(2, 6, 5000, 1000)).toBe(6)
    expect(easeRate(6, 2, 250, 1000)).toBe(5)
  })
})

describe('pickNext', () => {
  const next = [{ lane: 'a', p: 0.25 }, { lane: 'b', p: 0.5 }]
  it('takes branches by cumulative probability and ends on the remainder', () => {
    expect(pickNext(next, 0)).toBe('a')
    expect(pickNext(next, 0.249)).toBe('a')
    expect(pickNext(next, 0.25)).toBe('b')
    expect(pickNext(next, 0.749)).toBe('b')
    expect(pickNext(next, 0.75)).toBeNull()
    expect(pickNext(next, 0.999)).toBeNull()
  })
  it('ends without branches', () => {
    expect(pickNext(undefined, 0.1)).toBeNull()
    expect(pickNext([], 0.1)).toBeNull()
  })
  it('always continues when the branches sum to one', () => {
    const all = [{ lane: 'pass', p: 0.9 }, { lane: 'drop', p: 0.1 }]
    expect(pickNext(all, 0.999999)).toBe('drop')
    expect(pickNext(all, 0.5)).toBe('pass')
  })
})

describe('share', () => {
  it('clamps to [0, 1] and treats bad input as nothing', () => {
    expect(share(1, 4)).toBe(0.25)
    expect(share(5, 4)).toBe(1)
    expect(share(0, 4)).toBe(0)
    expect(share(3, 0)).toBe(0)
    expect(share(-1, 4)).toBe(0)
    expect(share(Number.NaN, 4)).toBe(0)
  })
})

describe('counterRate', () => {
  it('needs two samples', () => {
    expect(counterRate([])).toEqual({ rate: null, blockedShare: 0 })
    expect(counterRate([{ at: 0, inspections: 10, blocked: 1 }])).toEqual({ rate: null, blockedShare: 0 })
  })
  it('divides the growth by the interval and gives the blocked share of it', () => {
    const r = counterRate([{ at: 0, inspections: 100, blocked: 5 }, { at: 10_000, inspections: 220, blocked: 11 }])
    expect(r.rate).toBe(12)
    expect(r.blockedShare).toBeCloseTo(0.05)
  })
  it('is idle (not negative) after an agent restart resets the counters', () => {
    expect(counterRate([{ at: 0, inspections: 100, blocked: 5 }, { at: 10_000, inspections: 3, blocked: 0 }])).toEqual({ rate: null, blockedShare: 0 })
  })
  it('uses the two latest samples only', () => {
    const r = counterRate([{ at: 0, inspections: 0, blocked: 0 }, { at: 10_000, inspections: 1000, blocked: 0 }, { at: 20_000, inspections: 1000, blocked: 0 }])
    expect(r.rate).toBe(0)
  })
})

describe('pushSample', () => {
  it('keeps the latest samples and replaces one taken at the same time', () => {
    let s = pushSample([], { at: 1, inspections: 1, blocked: 0 }, 2)
    s = pushSample(s, { at: 2, inspections: 2, blocked: 0 }, 2)
    s = pushSample(s, { at: 3, inspections: 3, blocked: 0 }, 2)
    expect(s.map((x) => x.at)).toEqual([2, 3])
    s = pushSample(s, { at: 3, inspections: 4, blocked: 1 }, 2)
    expect(s.map((x) => x.inspections)).toEqual([2, 4])
  })
})

describe('edge helpers', () => {
  it('cacheHitShare counts stale and revalidated as hits', () => {
    expect(cacheHitShare({ hits: 80, misses: 20 })).toBe(0.8)
    expect(cacheHitShare({ hits: 70, misses: 20, stale: 5, revalidated: 5 })).toBe(0.8)
    expect(cacheHitShare({ hits: 0, misses: 0 })).toBe(0)
    expect(cacheHitShare(null)).toBe(0)
  })
  it('wafDropShare spreads the 24 h blocks over the day at the current rate, capped', () => {
    expect(wafDropShare(37, 12.4)).toBeCloseTo(37 / (86400 * 12.4))
    expect(wafDropShare(1_000_000, 0.5)).toBe(0.2)
    expect(wafDropShare(null, 12)).toBe(0)
    expect(wafDropShare(37, 0)).toBe(0)
    expect(wafDropShare(37, null)).toBe(0)
  })
  it('edgeLaneRate is off unless the edge serves, idle without a rate', () => {
    expect(edgeLaneRate({ connected: false, edge: { running: true }, http: { requests_per_second: 3 } })).toBeNull()
    expect(edgeLaneRate({ connected: true, edge: { running: false }, http: { requests_per_second: 3 } })).toBeNull()
    expect(edgeLaneRate({ connected: true, edge: null, http: null })).toBeNull()
    expect(edgeLaneRate({ connected: true, edge: { running: true }, http: null })).toBe(0)
    expect(edgeLaneRate({ connected: true, edge: { running: true }, http: { requests_per_second: 12.4 } })).toBe(12.4)
  })
})

describe('flowState', () => {
  it('is off without any lane on, whatever else holds', () => {
    expect(flowState([], { reduced: true, paused: true })).toBe('off')
    expect(flowState([null, null], { reduced: false, paused: false })).toBe('off')
  })
  it('prefers reduced over paused over live and idle', () => {
    expect(flowState([3], { reduced: true, paused: true })).toBe('reduced')
    expect(flowState([3], { reduced: false, paused: true })).toBe('paused')
    expect(flowState([3, null], { reduced: false, paused: false })).toBe('live')
    expect(flowState([0, null], { reduced: false, paused: false })).toBe('idle')
  })
})
