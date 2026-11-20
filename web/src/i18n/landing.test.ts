import { describe, expect, it } from 'vitest'
import { landingEn, landingZh } from './landing'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`)))
}
function strings(o: unknown, p = ''): [string, string][] {
  if (typeof o === 'string') return [[p, o]]
  if (typeof o === 'function') return strings((o as (...a: never[]) => unknown)(...([3, 'dep_8f4'] as never[])), p)
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => strings(v, `${p}.${k}`))
}

describe('landing i18n', () => {
  it('zh and en have the same deep key set', () => {
    const a = new Set(keys(landingZh))
    const b = new Set(keys(landingEn))
    expect([...a].filter((k) => !b.has(k)), 'missing in en').toEqual([])
    expect([...b].filter((k) => !a.has(k)), 'missing in zh').toEqual([])
  })
  it('has no empty strings', () => {
    // The Markdown excerpts hold blank lines on purpose.
    const empty = (o: unknown) => strings(o).filter(([k, s]) => !s.trim() && !/^\.(mdFallback|indexFallback)\./.test(k))
    expect(empty(landingZh)).toEqual([])
    expect(empty(landingEn)).toEqual([])
  })
  it('never frames llms.txt as being for AI, and the English has no hype or exclamation marks', () => {
    for (const [k, s] of [...strings(landingZh), ...strings(landingEn)]) {
      expect(s, k).not.toMatch(/for AI|AI-friendly|AI friendly|给 ?AI|给 agent 的 llms/i)
    }
    for (const [k, s] of strings(landingEn)) expect(s, k).not.toMatch(/!|seamless|effortless|powerful/i)
  })
  it('the literal llms.txt label is the same in both languages', () => {
    expect(landingZh.tileLlms).toBe('llms.txt')
    expect(landingEn.tileLlms).toBe('llms.txt')
  })
})
