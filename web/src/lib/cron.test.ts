import { describe, expect, it } from 'vitest'
import { describeSchedule, fmtTimeout, nextRuns, parseSchedule, parseTimeout, runDuration, runTone, validSchedule } from './cron'
import type { CronRun } from './types'

const at = (s: string) => new Date(s)
const iso = (ds: Date[]) => ds.map((d) => d.toISOString().slice(0, 16))

describe('parseSchedule / nextRuns (mirrors internal/cronexpr)', () => {
  it.each([
    ['*/15 * * * *', '2026-10-26T10:07:00Z', ['2026-10-26T10:15', '2026-10-26T10:30', '2026-10-26T10:45']],
    ['0 3 * * *', '2026-10-26T03:00:00Z', ['2026-10-27T03:00', '2026-10-28T03:00', '2026-10-29T03:00']],
    ['@hourly', '2026-10-26T10:59:30Z', ['2026-10-26T11:00', '2026-10-26T12:00', '2026-10-26T13:00']],
    ['0 9 * * MON-FRI', '2026-10-30T10:00:00Z', ['2026-11-02T09:00', '2026-11-03T09:00', '2026-11-04T09:00']],
    ['0 0 29 2 *', '2026-01-01T00:00:00Z', ['2028-02-29T00:00', '2032-02-29T00:00', '2036-02-29T00:00']],
    // Day of month OR day of week when both are restricted (Vixie cron).
    ['0 0 1 * 0', '2026-10-30T00:00:00Z', ['2026-11-01T00:00', '2026-11-08T00:00', '2026-11-15T00:00']],
    ['0 0 * * 7', '2026-10-26T00:00:00Z', ['2026-11-01T00:00', '2026-11-08T00:00', '2026-11-15T00:00']],
    ['5-10/5 1 * jan *', '2026-12-31T00:00:00Z', ['2027-01-01T01:05', '2027-01-01T01:10', '2027-01-02T01:05']],
  ])('%s after %s', (expr, after, want) => {
    expect(iso(nextRuns(parseSchedule(expr), at(after), 3))).toEqual(want)
  })

  it.each([
    ['', 'empty'],
    ['* * * *', '5 fields'],
    ['60 * * * *', 'outside'],
    ['*/0 * * * *', 'invalid step'],
    ['0 0 31 2 *', 'never runs'],
    ['5-1 * * * *', 'backwards'],
    ['@often', 'unknown'],
    ['0 0 * * FOO', 'not a number'],
  ])('rejects %j', (expr, msg) => {
    expect(validSchedule(expr)).toContain(msg)
  })
})

describe('describeSchedule', () => {
  it.each([
    ['* * * * *', { k: 'everyMinute' }],
    ['*/15 * * * *', { k: 'everyNMinutes', n: 15 }],
    ['7 * * * *', { k: 'hourly', minute: 7 }],
    ['0 */6 * * *', { k: 'everyNHours', n: 6, minute: 0 }],
    ['0 3 * * *', { k: 'daily', time: '03:00' }],
    ['@daily', { k: 'daily', time: '00:00' }],
    ['30 9 * * 1-5', { k: 'weekdays', time: '09:30' }],
    ['0 8 * * 1,3', { k: 'weekly', days: [1, 3], time: '08:00' }],
    ['0 3 1 * *', { k: 'monthly', day: 1, time: '03:00' }],
    ['0 0 25 12 *', { k: 'yearly', month: 12, day: 25, time: '00:00' }],
    ['0 3 1-7 * 1', { k: 'custom' }],
    ['nonsense', { k: 'custom' }],
  ])('%s', (expr, want) => {
    expect(describeSchedule(expr)).toEqual(want)
  })
})

describe('timeouts and runs', () => {
  it('parses and formats durations', () => {
    expect(parseTimeout('1h')).toBe(3600)
    expect(parseTimeout('1h30m')).toBe(5400)
    expect(parseTimeout('90')).toBe(90)
    expect(parseTimeout('90s')).toBe(90)
    expect(parseTimeout('soon')).toBeUndefined()
    expect(fmtTimeout(3600)).toBe('1h')
    expect(fmtTimeout(5430)).toBe('1h30m30s')
    expect(fmtTimeout(30)).toBe('30s')
  })
  it('measures runs', () => {
    const base = { id: 'r', job_id: 'j', job_name: 'j', service_id: 's', environment_id: 'e', trigger: 'schedule' } as const
    const done: CronRun = { ...base, status: 'succeeded', duration_ms: 1234, started_at: '2026-10-26T10:00:00Z' }
    expect(runDuration(done)).toBe(1234)
    const running: CronRun = { ...base, status: 'running', started_at: '2026-10-26T10:00:00Z' }
    expect(runDuration(running, Date.parse('2026-10-26T10:00:05Z'))).toBe(5000)
    expect(runDuration({ ...base, status: 'skipped' })).toBeUndefined()
    expect(runTone('timed_out')).toBe('danger')
    expect(runTone('skipped')).toBe('outline')
  })
})
