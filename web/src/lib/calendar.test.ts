import { describe, expect, it } from 'vitest'
import { addDays, addMonths, monthGrid, parseYMD, timeOptions, today, ymd } from './calendar'

describe('calendar', () => {
  it('formats and rolls over', () => {
    expect(ymd(2026, 0, 5)).toBe('2026-01-05')
    expect(ymd(2026, 11, 32)).toBe('2027-01-01')
    expect(ymd(2026, 2, 0)).toBe('2026-02-28')
  })

  it('parses only real dates', () => {
    expect(parseYMD('2026-11-18')).toEqual({ year: 2026, month: 10, day: 18 })
    for (const bad of ['', undefined, '2026-13-01', '2026-02-30', '26-1-1', '2026-11-18T10:00']) expect(parseYMD(bad)).toBeUndefined()
  })

  it('moves by days and months', () => {
    expect(addDays('2026-12-31', 1)).toBe('2027-01-01')
    expect(addDays('2026-03-01', -1)).toBe('2026-02-28')
    expect(addMonths('2026-01-31', 1)).toBe('2026-02-28')
    expect(addMonths('2024-01-31', 1)).toBe('2024-02-29')
    expect(addMonths('2026-03-15', -3)).toBe('2025-12-15')
    expect(addDays('nope', 1)).toBe('nope')
  })

  it('builds six weeks starting on the given weekday', () => {
    // November 2026 starts on a Sunday.
    const monday = monthGrid(2026, 10, 1)
    expect(monday).toHaveLength(6)
    expect(monday.every((w) => w.length === 7)).toBe(true)
    expect(monday[0]).toEqual(['2026-10-26', '2026-10-27', '2026-10-28', '2026-10-29', '2026-10-30', '2026-10-31', '2026-11-01'])
    expect(monday[5]?.[6]).toBe('2026-12-06')
    const sunday = monthGrid(2026, 10, 0)
    expect(sunday[0]?.[0]).toBe('2026-11-01')
    expect(sunday.flat()).toContain('2026-11-30')
  })

  it('today uses the local date of the clock it is given', () => {
    expect(today(new Date(2026, 10, 18, 23, 59))).toBe('2026-11-18')
  })

  it('lists times on a grid and keeps an off-grid value', () => {
    const quarter = timeOptions(15)
    expect(quarter).toHaveLength(96)
    expect(quarter[0]).toBe('00:00')
    expect(quarter[95]).toBe('23:45')
    const kept = timeOptions(15, '19:19')
    expect(kept).toHaveLength(97)
    expect(kept[kept.indexOf('19:19') - 1]).toBe('19:15')
    expect(timeOptions(15, '18:00')).toHaveLength(96)
    expect(timeOptions(15, 'junk')).toHaveLength(96)
    expect(timeOptions(30)).toHaveLength(48)
  })
})
