import { describe, expect, it } from 'vitest'
import { zh } from '@/i18n/zh'
import { returnText } from './github'

const t = zh as unknown as Parameters<typeof returnText>[0]
const reasons = zh.github.errorReasons as Record<string, string>

describe('returnText', () => {
  it('maps a known reason', () => {
    expect(returnText(t, 'invalid')).toBe(reasons.invalid)
  })
  // ?reason= comes straight from the URL; inherited Object members must not be rendered.
  it.each(['__proto__', 'constructor', 'toString', 'hasOwnProperty', 'nope', '', undefined])('falls back for %s', (r) => {
    const out = returnText(t, r)
    expect(typeof out).toBe('string')
    expect(out).toBe(reasons.default)
  })
})
