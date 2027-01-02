import { afterEach, describe, expect, it, vi } from 'vitest'
import { zh } from './zh'
import { en } from './en'
import { ja } from './ja'
import { es } from './es'
import { LANG_META, SUPPORTED_LANGS, fmtDate, fmtDateTime, localeFor, pickLang, pickLangWithFallback, relTime, type Lang } from './index'
import { accountText } from './accounts'
import { browserCheckText } from './browser-check'
import { ciText } from './ci'
import { cloudComputeText } from './cloud-compute'
import { dbImportEn, dbImportEs, dbImportJa, dbImportZh } from './db-import'
import { edgeCacheText } from './edge-cache'
import { edgeLogText } from './edge-logs'
import { edgeOverviewText } from './edge-overview'
import { featureFlagsText } from './feature-flags'
import { geoText } from './geo'
import { ingressText } from './ingress'
import { nodeChartText } from './node-charts-text'
import { orgVariablesEn, orgVariablesEs, orgVariablesJa, orgVariablesZh } from './org-variables-text'
import { otelSentryText } from './otel-sentry'
import { scaleToZeroText } from './scale-to-zero'
import { statusPageText } from './status-pages'
import { telemetryText } from './telemetry'
import { transferText } from './transfer'
import { workerText } from '@/components/worker/text'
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

const DOMAIN_MODULES: readonly { name: string; map: Record<Lang, unknown>; allowedEmpty?: readonly string[] }[] = [
  { name: 'accounts', map: accountText },
  { name: 'browser-check', map: browserCheckText },
  { name: 'ci', map: ciText },
  { name: 'cloud-compute', map: cloudComputeText },
  { name: 'db-import', map: { zh: dbImportZh, en: dbImportEn, ja: dbImportJa, es: dbImportEs }, allowedEmpty: ['.notes.mariadb_dump'] },
  { name: 'edge-cache', map: edgeCacheText },
  { name: 'edge-logs', map: edgeLogText },
  { name: 'edge-overview', map: edgeOverviewText },
  { name: 'feature-flags', map: featureFlagsText },
  { name: 'geo', map: geoText },
  { name: 'ingress', map: ingressText },
  { name: 'node-charts-text', map: { zh: nodeChartText('zh'), en: nodeChartText('en'), ja: nodeChartText('ja'), es: nodeChartText('es') } },
  { name: 'org-variables-text', map: { zh: orgVariablesZh, en: orgVariablesEn, ja: orgVariablesJa, es: orgVariablesEs } },
  { name: 'otel-sentry', map: otelSentryText },
  { name: 'scale-to-zero', map: scaleToZeroText },
  { name: 'status-pages', map: statusPageText },
  { name: 'telemetry', map: telemetryText },
  { name: 'transfer', map: transferText },
  { name: 'worker/text', map: workerText },
]

describe('i18n key parity', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.resetModules()
  })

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

  it('all standalone domain modules have 4-language parity and non-empty strings', () => {
    for (const mod of DOMAIN_MODULES) {
      const base = new Set(keys(mod.map.zh))
      const allowed = mod.allowedEmpty ?? []
      for (const lang of ['en', 'ja', 'es'] as const) {
        const cur = new Set(keys(mod.map[lang]))
        expect([...base].filter((k) => !cur.has(k)), `${mod.name} missing in ${lang}`).toEqual([])
        expect([...cur].filter((k) => !base.has(k)), `${mod.name} extra in ${lang}`).toEqual([])
      }
      for (const lang of SUPPORTED_LANGS) {
        expect(empties(mod.map[lang]).filter((k) => !allowed.includes(k)), `${mod.name} empty in ${lang}`).toEqual([])
      }
    }
  })

  it('toolbar zh/en/ja/es parity, non-empty strings, and primary subtag matching', () => {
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

    expect(strings('es-419')).toBe(strings('es-ES'))
    expect(strings('es-MX')).toBe(strings('es-ES'))
    expect(strings('zh-TW')).toBe(strings('zh-CN'))
    expect(strings('ja')).toBe(strings('ja-JP'))
    expect(strings(undefined)).toBe(strings('en-US'))
    expect(strings('fr-FR')).toBe(strings('en-US'))
    expect(strings('jam')).toBe(strings('en-US'))
    expect(strings('esu')).toBe(strings('en-US'))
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
    expect(pickLangWithFallback('ja', { zh: '中文', en: 'English', ja: '' })).toBe('English')
    expect(pickLangWithFallback('es', { zh: '中文', en: 'English', es: '' })).toBe('English')
  })

  it('guards setLang, syncs document.documentElement.lang, and falls back to zh on corrupted localStorage', async () => {
    const store = new Map<string, string>([['berth_lang', 'corrupted']])
    const doc = { documentElement: { lang: '' } }
    vi.stubGlobal('window', {})
    vi.stubGlobal('document', doc)
    vi.stubGlobal('localStorage', {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => { store.set(k, v) },
    })

    vi.resetModules()
    const mod = await import('./index')
    for (const l of mod.SUPPORTED_LANGS) await mod.loadLang(l)
    expect(mod.getT().common.save).toBe(zh.common.save)
    expect(doc.documentElement.lang).toBe('zh-CN')

    mod.setLang('ja')
    expect(store.get('berth_lang')).toBe('ja')
    expect(doc.documentElement.lang).toBe('ja-JP')
    expect(mod.getT().common.save).toBe(ja.common.save)

    mod.setLang('es')
    expect(store.get('berth_lang')).toBe('es')
    expect(doc.documentElement.lang).toBe('es-ES')
    expect(mod.getT().common.save).toBe(es.common.save)

    // Invalid runtime values are ignored without corrupting state or storage.
    mod.setLang('fr' as Lang)
    expect(store.get('berth_lang')).toBe('es')
    expect(doc.documentElement.lang).toBe('es-ES')
    expect(mod.getT().common.save).toBe(es.common.save)
  })

  async function freshI18n(stored: string) {
    const store = new Map<string, string>([['berth_lang', stored]])
    vi.stubGlobal('window', {})
    vi.stubGlobal('document', { documentElement: { lang: '' }, querySelector: () => null })
    vi.stubGlobal('localStorage', {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => { store.set(k, v) },
    })
    vi.resetModules()
    return { store, mod: await import('./index') }
  }

  it('loads only the active catalog and switches once the next one has arrived', async () => {
    const { store, mod } = await freshI18n('ja')
    await mod.loadActiveLang()
    expect(mod.getT().common.save).toBe(ja.common.save)
    expect(mod.getT('en').common.save).toBe(ja.common.save)

    mod.setLang('en')
    expect(mod.getT().common.save).toBe(ja.common.save)
    await vi.waitFor(() => expect(mod.getT().common.save).toBe(en.common.save))
    expect(store.get('berth_lang')).toBe('en')
    expect(mod.SHELL_LOADING).toBe(zh.common.loading)
  })

  it('keeps the current language when a catalog cannot be downloaded', async () => {
    vi.doMock('./es', () => { throw new Error('Failed to fetch dynamically imported module') })
    const { store, mod } = await freshI18n('en')
    await mod.loadActiveLang()
    const failed = vi.fn()
    mod.onLangLoadError(failed)
    mod.setLang('es')
    await vi.waitFor(() => expect(failed).toHaveBeenCalledOnce())
    expect(mod.getT().common.save).toBe(en.common.save)
    expect(store.get('berth_lang')).toBe('en')
    vi.doUnmock('./es')
  })
})
