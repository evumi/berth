import { describe, expect, it } from 'vitest'
import { en } from '@/i18n/en'
import { zh } from '@/i18n/zh'
import { clean, defaultSchedule, describeSchedule, parseTime, sameSchedule, tzOffsetLabel, tzWithOffset, withFrequency } from './backup-schedule'
import type { BackupSchedule } from './types'

const base: BackupSchedule = { ...defaultSchedule(true), timezone: 'UTC' }
const jan = new Date('2026-01-15T12:00:00Z')
const jul = new Date('2026-07-15T12:00:00Z')

it('keeps new schedules disabled unless explicitly enabled', () => {
  expect(clean(defaultSchedule()).enabled).toBe(false)
  expect(clean(defaultSchedule(true)).enabled).toBe(true)
})

describe('describeSchedule', () => {
  const cases: [string, BackupSchedule, string, string][] = [
    ['hourly', { ...base, frequency: 'hourly', every_hours: 1, minute: 5 }, 'Every hour at :05 (UTC)', '每小时第 05 分（UTC）'],
    ['every 6 hours', { ...base, frequency: 'hourly', every_hours: 6, minute: 30 }, 'Every 6 hours at :30 (UTC)', '每 6 小时，在第 30 分（UTC）'],
    ['daily', { ...base, hour: 3 }, 'Every day at 03:00 (UTC)', '每天 03:00（UTC）'],
    ['weekly Monday', { ...base, frequency: 'weekly', weekdays: [1], timezone: 'Asia/Shanghai' }, 'Every Monday at 03:00 (UTC+8)', '每周一 03:00（UTC+8）'],
    ['weekly Sunday listed last', { ...base, frequency: 'weekly', weekdays: [0, 3] }, 'Every Wednesday, Sunday at 03:00 (UTC)', '每周三、周日 03:00（UTC）'],
    ['every weekday is daily', { ...base, frequency: 'weekly', weekdays: [0, 1, 2, 3, 4, 5, 6] }, 'Every day at 03:00 (UTC)', '每天 03:00（UTC）'],
    ['monthly', { ...base, frequency: 'monthly', month_day: 22, hour: 23, minute: 15 }, 'Monthly on the 22nd at 23:15 (UTC)', '每月 22 号 23:15（UTC）'],
    ['last day', { ...base, frequency: 'monthly', month_day: -1 }, 'Monthly on the last day at 03:00 (UTC)', '每月最后一天 03:00（UTC）'],
    ['cron', { ...base, frequency: 'cron', cron: ' 0 3 * * 1-5 ' }, 'On cron "0 3 * * 1-5" (UTC)', '按 cron「0 3 * * 1-5」（UTC）'],
  ]
  for (const [name, s, wantEn, wantZh] of cases) {
    it(name, () => {
      expect(describeSchedule(en, 'en', s, s.timezone, jan)).toBe(wantEn)
      expect(describeSchedule(zh, 'zh', s, s.timezone, jan)).toBe(wantZh)
    })
  }
})

describe('tzOffsetLabel', () => {
  it.each([
    ['UTC', jan, 'UTC'],
    ['', jan, 'UTC'],
    ['Asia/Shanghai', jan, 'UTC+8'],
    ['Asia/Kolkata', jan, 'UTC+5:30'],
    ['America/New_York', jan, 'UTC-5'],
    ['America/New_York', jul, 'UTC-4'],
  ])('%s', (tz, at, want) => expect(tzOffsetLabel(tz, at)).toBe(want))
})

describe('tzWithOffset', () => {
  it('drops a redundant offset', () => {
    expect(tzWithOffset('UTC', jan)).toBe('UTC')
    expect(tzWithOffset('Asia/Shanghai', jan)).toBe('Asia/Shanghai (UTC+8)')
  })
})

describe('editing', () => {
  it('switching frequency fills the new fields and keeps the time', () => {
    const s = { ...base, hour: 5, minute: 10 }
    expect(withFrequency(s, 'weekly')).toMatchObject({ frequency: 'weekly', weekdays: [1], hour: 5, minute: 10 })
    expect(withFrequency(s, 'monthly')).toMatchObject({ month_day: 1 })
    expect(withFrequency(s, 'hourly')).toMatchObject({ every_hours: 1 })
    expect(withFrequency(s, 'cron').cron).toBe('10 5 * * *')
  })
  it('clean keeps only the frequency fields', () => {
    const s: BackupSchedule = { ...base, frequency: 'hourly', every_hours: 2, hour: 9, weekdays: [1], month_day: 4, cron: 'x', retention: { keep_last: 3, unit: 'days' } }
    expect(clean(s)).toEqual({ enabled: true, frequency: 'hourly', every_hours: 2, hour: 0, minute: 0, timezone: 'UTC', retention: { keep_last: 3 } })
  })
  it('sameSchedule ignores unused fields and weekday order', () => {
    expect(sameSchedule({ ...base, frequency: 'weekly', weekdays: [3, 1] }, { ...base, frequency: 'weekly', weekdays: [1, 3], month_day: 9 })).toBe(true)
    expect(sameSchedule(base, { ...base, enabled: false })).toBe(false)
  })
  it('parseTime', () => {
    expect(parseTime('07:45')).toEqual({ hour: 7, minute: 45 })
    expect(parseTime('24:00')).toBeNull()
    expect(parseTime('')).toBeNull()
  })
})
