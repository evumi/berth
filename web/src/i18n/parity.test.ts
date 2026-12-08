import { describe, expect, it } from 'vitest'
import { zh } from './zh'
import { en } from './en'
import { ja } from './ja'
import { es } from './es'
import { LANG_META, SUPPORTED_LANGS, fmtDate, fmtDateTime, localeFor, pickLang, pickLangWithFallback, relTime } from './index'
import { strings } from '../../toolbar/src/i18n'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`)))
}
function empties(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.trim() ? [] : [p]
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => empties(v, `${p}.${k}`))
}

// Intentionally empty: icon-only column headers and the "no source" host label.
const ALLOWED_EMPTY = ['.deployments.columns.actions', '.members.columns.actions', '.dbConn.hostSource.']

const DICTS = { zh, en, ja, es } as const

describe('i18n key parity', () => {
  it('zh, en, ja, and es have the same deep key set', () => {
    const base = new Set(keys(zh))
    for (const lang of ['en', 'ja', 'es'] as const) {
      const cur = new Set(keys(DICTS[lang]))
      expect([...base].filter((k) => !cur.has(k)), `missing in ${lang}`).toEqual([])
      expect([...cur].filter((k) => !base.has(k)), `extra in ${lang}`).toEqual([])
    }
  })

  it('no empty strings in any language', () => {
    for (const lang of SUPPORTED_LANGS) {
      expect(empties(DICTS[lang]).filter((k) => !ALLOWED_EMPTY.includes(k)), `empty in ${lang}`).toEqual([])
    }
  })

  it('toolbar zh/en/ja/es parity and non-empty strings', () => {
    const locales = ['zh-CN', 'en-US', 'ja-JP', 'es-ES'] as const
    const base = new Set(keys(strings('zh-CN')))
    for (const loc of locales) {
      const dict = strings(loc)
      const cur = new Set(keys(dict))
      expect([...base].filter((k) => !cur.has(k)), `missing in toolbar ${loc}`).toEqual([])
      expect([...cur].filter((k) => !base.has(k)), `extra in toolbar ${loc}`).toEqual([])
      expect(empties(dict), `empty in toolbar ${loc}`).toEqual([])
    }
    expect(strings('ja-JP').toolbar).not.toBe(strings('en-US').toolbar)
    expect(strings('es-ES').toolbar).not.toBe(strings('en-US').toolbar)
  })

  it('supports metadata and helpers for all 4 locales', () => {
    expect(SUPPORTED_LANGS).toEqual(['zh', 'en', 'ja', 'es'])
    expect(localeFor('zh')).toBe('zh-CN')
    expect(localeFor('en')).toBe('en')
    expect(localeFor('ja')).toBe('ja-JP')
    expect(localeFor('es')).toBe('es-ES')
    expect(LANG_META.ja.label).toBe('日本語')
    expect(LANG_META.es.label).toBe('Español')
    for (const l of SUPPORTED_LANGS) {
      expect(pickLang(l, { zh: 'zh', en: 'en', ja: 'ja', es: 'es' })).toBe(l)
      expect(pickLangWithFallback(l, { zh: 'zh', en: 'en' })).toBe(l === 'zh' ? 'zh' : 'en')
      expect(pickLangWithFallback(l, { zh: 'zh', en: 'en', ja: 'ja', es: 'es' })).toBe(l)
      expect(relTime(l, '2026-01-15T11:55:00Z', Date.parse('2026-01-15T12:00:00Z'))).toBeTruthy()
      expect(fmtDate(l, '2026-01-15T12:00:00Z')).not.toBe('—')
      expect(fmtDateTime(l, '2026-01-15T12:00:00Z')).not.toBe('—')
    }
  })
})
