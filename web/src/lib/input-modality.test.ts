import { describe, expect, it } from 'vitest'
import { modalityOfKey } from './input-modality'

const key = (key: string, mods: Partial<Record<'metaKey' | 'ctrlKey' | 'altKey', boolean>> = {}) => ({ key, metaKey: false, ctrlKey: false, altKey: false, ...mods })

describe('modalityOfKey', () => {
  it.each(['Tab', 'ArrowRight', 'Enter', ' ', 'a', 'Escape'])('%s switches to the keyboard', (k) => {
    expect(modalityOfKey(key(k))).toBe('keyboard')
  })

  it.each(['Shift', 'Meta', 'Control', 'Alt', 'CapsLock'])('a bare %s changes nothing', (k) => {
    expect(modalityOfKey(key(k))).toBeNull()
  })

  it('shortcuts change nothing (a screenshot or copy does not mean keyboard navigation)', () => {
    expect(modalityOfKey(key('4', { metaKey: true }))).toBeNull()
    expect(modalityOfKey(key('c', { ctrlKey: true }))).toBeNull()
  })

  it('Option+Tab moves focus in Safari, so Alt still counts as the keyboard', () => {
    expect(modalityOfKey(key('Tab', { altKey: true }))).toBe('keyboard')
  })
})
