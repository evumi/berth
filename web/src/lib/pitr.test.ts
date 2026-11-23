import { describe, expect, it } from 'vitest'
import { dayBounds, inRanges, latestTarget, localMs, parseRanges, rangeDays, restoreStep, splitMs } from './pitr'

const ranges = [
  { from: '2026-11-20T01:00:00Z', to: '2026-11-21T02:30:30Z' },
  { from: '2026-11-22T00:00:00Z', to: '2026-11-23T10:15:45Z' },
]

describe('pitr ranges', () => {
  it('sorts and drops broken ranges', () => {
    const r = parseRanges([{ from: ranges[1]!.from, to: ranges[1]!.to }, { from: 'x', to: 'y' }, { from: ranges[0]!.to, to: ranges[0]!.from }, ranges[0]!])
    expect(r).toHaveLength(2)
    expect(r[0]!.from).toBeLessThan(r[1]!.from)
  })

  it('tests instants against every range, inclusive', () => {
    expect(inRanges(Date.parse('2026-11-20T01:00:00Z'), ranges)).toBe(true)
    expect(inRanges(Date.parse('2026-11-21T12:00:00Z'), ranges)).toBe(false)
    expect(inRanges(Date.parse('2026-11-23T10:15:45Z'), ranges)).toBe(true)
    expect(inRanges(Date.parse('2026-11-23T10:15:46Z'), ranges)).toBe(false)
  })

  it('floors the latest target to a minute inside the last range', () => {
    const ms = latestTarget(ranges)!
    expect(new Date(ms).toISOString()).toBe('2026-11-23T10:15:00.000Z')
    expect(inRanges(ms, ranges)).toBe(true)
    // a range shorter than the minute keeps its own end
    expect(new Date(latestTarget([{ from: '2026-11-23T10:15:10Z', to: '2026-11-23T10:15:40Z' }])!).toISOString()).toBe('2026-11-23T10:15:40.000Z')
    expect(latestTarget([])).toBeUndefined()
  })

  it('reports the first and last local day', () => {
    const d = rangeDays(ranges)!
    expect(d.min <= d.max).toBe(true)
    expect(rangeDays([])).toBeUndefined()
  })

  it('round-trips local date and time through epoch ms', () => {
    const ms = localMs('2026-11-21', '09:05')
    expect(splitMs(ms)).toEqual(['2026-11-21', '09:05'])
    expect(localMs('', '09:05')).toBeNaN()
    expect(localMs('2026-11-21', '')).toBeNaN()
  })

  it('bounds one day to the minutes that are recoverable', () => {
    const [day] = splitMs(Date.parse('2026-11-23T05:00:00Z'))
    const b = dayBounds(ranges, day)!
    expect(b.min <= b.max).toBe(true)
    expect(dayBounds(ranges, '2030-01-01')).toBeUndefined()
  })
})

describe('restoreStep', () => {
  it('orders the progress line and leaves failed outside it', () => {
    expect(['preparing', 'deploying', 'replaying', 'finalizing', 'succeeded'].map((s) => restoreStep(s as never))).toEqual([0, 1, 2, 3, 4])
    expect(restoreStep('failed')).toBe(-1)
  })
})
