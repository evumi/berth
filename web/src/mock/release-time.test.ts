import { expect, it } from 'vitest'
import { isFrozenNow } from './release-time'

const weekend = { name: 'Weekend', kind: 'weekly' as const, start_day: 5, start_time: '18:00', end_day: 1, end_time: '09:00', timezone: 'UTC' }

it('is frozen inside a weekly window that wraps the week end', () => {
  // 2026-11-21 is a Saturday.
  const f = isFrozenNow([weekend], Date.parse('2026-11-21T12:00:00Z'))
  expect(f?.name).toBe('Weekend')
  expect(f?.until).toBe('2026-11-23T09:00:00.000Z')
  expect(isFrozenNow([weekend], Date.parse('2026-11-18T12:00:00Z'))).toBeNull()
})

it('handles one-off windows', () => {
  const once = { name: 'Year end', kind: 'once' as const, start: '2026-12-24T00:00:00Z', end: '2026-12-26T00:00:00Z' }
  expect(isFrozenNow([once], Date.parse('2026-12-25T00:00:00Z'))?.until).toBe('2026-12-26T00:00:00.000Z')
  expect(isFrozenNow([once], Date.parse('2026-12-26T00:00:00Z'))).toBeNull()
})
