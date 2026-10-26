import { describe, expect, it } from 'vitest'
import { commandKeyHint, isApple, isCommandShortcut } from './keys'

describe('commandKeyHint', () => {
  it.each([
    ['MacIntel', '⌘K'],
    ['macOS', '⌘K'],
    ['iPhone', '⌘K'],
    ['Linux x86_64', 'Ctrl K'],
    ['Win32', 'Ctrl K'],
    ['Windows', 'Ctrl K'],
    ['', 'Ctrl K'],
  ])('%s → %s', (p, want) => {
    expect(commandKeyHint(p)).toBe(want)
    expect(isApple(p)).toBe(want === '⌘K')
  })
})

describe('isCommandShortcut', () => {
  const k = (over: Partial<KeyboardEvent> = {}) =>
    ({ key: 'k', metaKey: false, ctrlKey: true, altKey: false, shiftKey: false, defaultPrevented: false, ...over }) as KeyboardEvent
  it('Ctrl+K and ⌘K open the menu', () => {
    expect(isCommandShortcut(k(), false)).toBe(true)
    expect(isCommandShortcut(k({ ctrlKey: false, metaKey: true, key: 'K' }), false)).toBe(true)
  })
  it('a plain K, Ctrl+Shift+K or another key does nothing', () => {
    expect(isCommandShortcut(k({ ctrlKey: false }), false)).toBe(false)
    expect(isCommandShortcut(k({ shiftKey: true }), false)).toBe(false)
    expect(isCommandShortcut(k({ key: 'j' }), false)).toBe(false)
  })
  it('an event another handler already took is left alone', () => {
    expect(isCommandShortcut(k({ defaultPrevented: true }), false)).toBe(false)
  })
  it('does nothing while another dialog or menu is open', () => {
    expect(isCommandShortcut(k(), true)).toBe(false)
  })
})
