import { describe, expect, it } from 'vitest'
import type { NotificationSettings } from './types'
import { sameNotifySettings } from './notify'

const base: NotificationSettings = {
  language: 'zh',
  items: [
    { id: 'nch_1', kind: 'webhook', secret_last4: 'abcd', events: ['deployment.failed', 'node.offline'], created_at: 't0', updated_at: 't1' },
    { id: 'nch_2', kind: 'email', target: 'ops@example.com', events: [], created_at: 't0', updated_at: 't1' },
  ],
}
const clone = (): NotificationSettings => JSON.parse(JSON.stringify(base))

describe('sameNotifySettings', () => {
  it('equal copies are the same, event order does not matter', () => {
    const b = clone()
    b.items[0]!.events.reverse()
    expect(sameNotifySettings(base, b)).toBe(true)
  })
  it.each([
    ['language', (s: NotificationSettings) => void (s.language = 'en')],
    ['a channel added', (s: NotificationSettings) => void s.items.push({ ...s.items[1]!, id: 'nch_3' })],
    ['a channel removed', (s: NotificationSettings) => void s.items.pop()],
    ['events', (s: NotificationSettings) => void s.items[1]!.events.push('backup.failed')],
    ['a rotated secret', (s: NotificationSettings) => void (s.items[0]!.secret_last4 = 'wxyz')],
    ['an edit that changed nothing visible', (s: NotificationSettings) => void (s.items[0]!.updated_at = 't2')],
  ])('%s is a change', (_name, mutate) => {
    const b = clone()
    mutate(b)
    expect(sameNotifySettings(base, b)).toBe(false)
  })
})
