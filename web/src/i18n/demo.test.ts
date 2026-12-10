import { describe, expect, it } from 'vitest'
import { formatDemoHours, formatDemoRemaining } from './demo'

describe('demo i18n helpers', () => {
  it('formats demo TTL hours per language', () => {
    expect(formatDemoHours('zh', 14400)).toBe('4 小时')
    expect(formatDemoHours('en', 14400)).toBe('4 hours')
    expect(formatDemoHours('en', 3600)).toBe('1 hour')
    expect(formatDemoHours('ja', 10800)).toBe('3 時間')
    expect(formatDemoHours('es', 18000)).toBe('5 h')
  })

  it('formats remaining countdown and returns null within the final minute', () => {
    const base = Date.parse('2026-12-10T12:00:00Z')
    expect(formatDemoRemaining('zh', '2026-12-10T12:00:00Z', 14400, base + 90 * 60_000)).toBe('2小时30分')
    expect(formatDemoRemaining('en', '2026-12-10T12:00:00Z', 14400, base + 90 * 60_000)).toBe('2h 30m')
    expect(formatDemoRemaining('en', '2026-12-10T12:00:00Z', 14400, base + 200 * 60_000)).toBe('40m')
    expect(formatDemoRemaining('en', '2026-12-10T12:00:00Z', 14400, base + 239.5 * 60_000)).toBeNull()
    expect(formatDemoRemaining('en', '2026-12-10T12:00:00Z', 14400, base + 300 * 60_000)).toBeNull()
  })
})
