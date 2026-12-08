import { describe, expect, it } from 'vitest'
import { landingEn, landingEs, landingJa, landingZh } from './landing'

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

const ALL = [
  ['zh', landingZh],
  ['en', landingEn],
  ['ja', landingJa],
  ['es', landingEs],
] as const

describe('landing i18n', () => {
  it('zh, en, ja, and es have the same deep key set', () => {
    const base = new Set(keys(landingZh))
    for (const [lang, dict] of ALL.slice(1)) {
      const cur = new Set(keys(dict))
      expect([...base].filter((k) => !cur.has(k)), `missing in ${lang}`).toEqual([])
      expect([...cur].filter((k) => !base.has(k)), `extra in ${lang}`).toEqual([])
    }
  })
  it('has no empty strings', () => {
    // The Markdown excerpts hold blank lines on purpose.
    const empty = (o: unknown) => strings(o).filter(([k, s]) => !s.trim() && !/^\.(mdFallback|indexFallback)\./.test(k))
    for (const [lang, dict] of ALL) expect(empty(dict), lang).toEqual([])
  })
  it('never frames llms.txt as being for AI, and has no hype or exclamation marks', () => {
    for (const [lang, dict] of ALL) {
      for (const [k, s] of strings(dict)) {
        expect(s, `${lang}${k}`).not.toMatch(/for AI|AI-friendly|AI friendly|给 ?AI|给 agent 的 llms/i)
      }
    }
    for (const [k, s] of strings(landingEn)) expect(s, k).not.toMatch(/!|seamless|effortless|powerful/i)
    for (const [k, s] of strings(landingJa)) expect(s, k).not.toMatch(/[!！]/)
    for (const [k, s] of strings(landingEs)) expect(s, k).not.toMatch(/[!¡]/)
  })
  it('the literal llms.txt label is the same in all languages', () => {
    for (const [, dict] of ALL) expect(dict.tileLlms).toBe('llms.txt')
  })
})
