import { useSyncExternalStore } from 'react'
import type { Messages } from './zh'
import { ApiError } from '@/lib/http'
import { reloadAppOnce } from '@/lib/app-recovery'

export type Lang = 'zh' | 'en' | 'ja' | 'es'

export const SUPPORTED_LANGS: readonly Lang[] = ['zh', 'en', 'ja', 'es']

export const LANG_META: Record<Lang, { label: string; locale: string }> = {
  zh: { label: '中文', locale: 'zh-CN' },
  en: { label: 'English', locale: 'en' },
  ja: { label: '日本語', locale: 'ja-JP' },
  es: { label: 'Español', locale: 'es-ES' },
}

export function localeFor(l: Lang): string {
  return LANG_META[l].locale
}

export function pickLang<T>(l: Lang, map: Record<Lang, T>): T {
  return map[l]
}

export function pickLangWithFallback<T>(l: Lang, map: { zh: T; en: T; ja?: T; es?: T }): T {
  const v = map[l]
  return v !== undefined && v !== '' ? v : map.en
}

const KEY = 'berth_lang'
/** One chunk per catalog: only the language in use is downloaded. */
const loaders: Record<Lang, () => Promise<Messages>> = {
  zh: () => import('./zh').then((m) => m.zh),
  en: () => import('./en').then((m) => m.en),
  ja: () => import('./ja').then((m) => m.ja),
  es: () => import('./es').then((m) => m.es),
}
const dicts: Partial<Record<Lang, Messages>> = {}

// Minimal built-in English copy for the root shell and error recovery when every catalog chunk
// fails to download. Keeps the app out of a white screen without statically bundling en.ts.
const FALLBACK_EN = {
  common: {
    loading: 'Loading…',
    retry: 'Try again',
    assetLoadFailed: 'Page resources could not be loaded. Reload the page to try again.',
    languageLabel: 'Switch language',
    theme: 'Theme',
    themeLight: 'Light',
    themeDark: 'Dark',
    themeSystem: 'System',
    seconds: (n: number) => `${n} s`,
    minutes: (n: number) => `${n} min`,
  },
  errors: {
    generic: 'Something went wrong',
    detail: (msg: string) => `Details: ${msg}`,
  },
  quota: {
    errors: {
      services: (limit: number, has: number, add: number) => `Over quota: ${has}/${limit} (+${add}).`,
      memory: (use: number, limit: number) => `Over quota: ${use} MB / ${limit} MB.`,
      cpu: (use: number, limit: number) => `Over quota: ${use} / ${limit} millicores.`,
      deployMemory: (svc: string, use: number, limit: number) => `Cannot deploy ${svc}: ${use} MB / ${limit} MB.`,
      noCapacity: 'No worker with a known capacity is registered.',
      deployCpu: (svc: string, use: number, limit: number) => `Cannot deploy ${svc}: ${use} / ${limit} millicores.`,
      staticSites: (limit: number, has: number, add: number) => `Static sites: ${has}/${limit} (+${add}).`,
      deployStaticSites: (svc: string, has: number, limit: number) => `Cannot deploy ${svc}: ${has}/${limit} static sites.`,
      deployServices: (svc: string, has: number, limit: number) => `Cannot deploy ${svc}: ${has}/${limit} services.`,
      previews: (limit: number) => `Preview environment limit (${limit}) reached.`,
      fix: 'Lower resource limits or raise the quota in Settings.',
    },
    warnings: {
      memory: (use: number, limit: number) => `Memory reservations total ${use} MB (budget ${limit} MB).`,
      deployMemory: (svc: string, use: number, limit: number) => `Deploying ${svc}: memory reservations total ${use} MB (budget ${limit} MB).`,
      free: (free: number) => `${free} MB free.`,
      short: (adds: number) => `Needs ${adds} MB.`,
    },
  },
  notFound: {
    title: 'Page not found',
    body: 'The link may be wrong, or the item was deleted.',
    home: 'Go home',
    errorTitle: 'Something went wrong',
    errorBody: 'This page failed to load. Try reloading; if it keeps happening, check the panel logs.',
    reload: 'Reload',
  },
} as unknown as Messages

/**
 * zh.common.loading, the only translated text in the prerendered shell. Hydration has to
 * repeat it whatever the language is, without downloading the Chinese catalog.
 */
export const SHELL_LOADING = '正在加载…'

export async function loadLang(l: Lang): Promise<Messages> {
  return (dicts[l] ??= await loaders[l]())
}

function isLang(v: string | null): v is Lang {
  return v !== null && (SUPPORTED_LANGS as readonly string[]).includes(v)
}

function initial(): Lang {
  try {
    const v = localStorage.getItem(KEY)
    if (isLang(v)) return v
  } catch {
    // storage blocked
  }
  return 'zh'
}

let lang: Lang = typeof window === 'undefined' ? 'zh' : initial()
let langBootError: unknown = null
const subs = new Set<() => void>()
const featureLoaders = new Set<(l: Lang) => Promise<unknown>>()

export function getActiveLang(): Lang {
  return lang
}

/** Registers a feature i18n loader so language switches preload active feature chunks before swapping. */
export function registerFeatureCatalog(loader: (l: Lang) => Promise<unknown>): () => void {
  featureLoaders.add(loader)
  return () => featureLoaders.delete(loader)
}

function applyHtmlLang() {
  if (typeof document !== 'undefined' && document.documentElement) {
    document.documentElement.lang = localeFor(lang)
  }
}
applyHtmlLang()

export function getLangBootError(): unknown {
  return langBootError
}

export function useLangBootError(): unknown {
  return useSyncExternalStore(subscribe, () => langBootError, () => langBootError)
}

/**
 * Must finish before the first render or hydration. If the active catalog cannot be fetched,
 * fall back to English (or another available catalog) and finally to minimal built-in English
 * copy so root hydration never rejects into a blank screen; the stored choice is kept.
 */
export async function loadActiveLang(): Promise<void> {
  let failure: unknown
  const candidates = [...new Set<Lang>([lang, 'en', ...SUPPORTED_LANGS])]
  for (const l of candidates) {
    try {
      await loadLang(l)
      lang = l
      wanted = l
      langBootError = null
      applyHtmlLang()
      subs.forEach((f) => f())
      return
    } catch (err) {
      failure = err
      console.warn(`[i18n] Failed to load "${l}" language catalog`, err)
      // A new deployment replaced the chunks: reload once, and do not render meanwhile.
      if (reloadAppOnce()) return new Promise<void>(() => {})
    }
  }
  console.warn('[i18n] All language catalogs failed to load; using built-in English fallback', failure)
  lang = 'en'
  wanted = 'en'
  langBootError = failure
  applyHtmlLang()
  subs.forEach((f) => f())
}

const failSubs = new Set<() => void>()
/** Called when a language switch could not download its catalog. */
export function onLangLoadError(f: () => void) {
  failSubs.add(f)
  return () => failSubs.delete(f)
}

/** The last language asked for: a slow download must not override a later choice. */
let wanted: Lang = lang

function switchTo(l: Lang) {
  lang = l
  langBootError = null
  try {
    localStorage.setItem(KEY, l)
  } catch {
    // ignore
  }
  applyHtmlLang()
  subs.forEach((f) => f())
}

/** Switches at once if the catalog is here, otherwise when it has arrived. */
export function setLang(l: Lang) {
  if (!isLang(l)) return
  wanted = l
  const loadFeatures = () => Promise.all([...featureLoaders].map((fn) => fn(l)))
  if (dicts[l] && featureLoaders.size === 0) return switchTo(l)
  Promise.all([dicts[l] ? Promise.resolve(dicts[l]) : loadLang(l), loadFeatures()]).then(
    () => {
      if (wanted === l) switchTo(l)
    },
    () => {
      if (wanted !== l) return
      wanted = lang
      failSubs.forEach((f) => f())
    },
  )
}

function subscribe(f: () => void) {
  subs.add(f)
  return () => subs.delete(f)
}

export function useLang(): Lang {
  // Hydration uses the loaded language too: the shell's one translated label is handled where
  // it is drawn (components/loading.tsx), and the other catalogs are not there to render.
  return useSyncExternalStore(subscribe, () => lang, () => lang)
}

export function useT(): Messages {
  return dicts[useLang()] ?? dicts.en ?? FALLBACK_EN
}

/** A catalog that has not been loaded reads as the active one, or built-in English fallback. */
export function getT(locale: Lang = lang): Messages {
  return dicts[locale] ?? dicts[lang] ?? dicts.en ?? FALLBACK_EN
}

/** Turns any thrown value into a sentence that says what to do next. */
/**
 * 429 quota_exceeded messages carry the numbers (internal/panel/quota); say them in the UI
 * language. Unknown shapes fall back to the generic sentence plus the server's text.
 */
export function quotaText(t: Messages, msg: string): string | undefined {
  const q = t.quota.errors
  let m = /limit of (\d+) services \(it has (\d+); this would add (\d+)\)/.exec(msg)
  if (m) return q.services(+m[1]!, +m[2]!, +m[3]!)
  m = /limit of (\d+) static sites \(it has (\d+); this would add (\d+)\)/.exec(msg)
  if (m) return q.staticSites(+m[1]!, +m[2]!, +m[3]!)
  m = /cannot deploy (.+?): the org has (\d+) static sites; the limit is (\d+)/.exec(msg)
  if (m) return q.deployStaticSites(m[1]!, +m[2]!, +m[3]!)
  // No known worker capacity is not a team using up its quota (current panels).
  if (/no worker with a known capacity is registered/.test(msg)) return q.noCapacity
  // Current panels say "configured ... total"; older ones "services would use" / "services use".
  m = /cannot deploy (.+?): the org's (?:configured memory (?:limits|reservations) total|services use) (\d+) MB.*(?:team limit|the limit) is (\d+) MB/.exec(msg)
  if (m) return q.deployMemory(m[1]!, +m[2]!, +m[3]!)
  m = /cannot deploy (.+?): the org's (?:configured CPU totals|services use) (\d+) millicores.*(?:team limit|the limit) is (\d+)/.exec(msg)
  if (m) return q.deployCpu(m[1]!, +m[2]!, +m[3]!)
  m = /(?:configured memory (?:limits|reservations) would total|services would use) (\d+) MB.*(?:team limit|the limit) is (\d+) MB/.exec(msg)
  if (m) return q.memory(+m[1]!, +m[2]!)
  m = /(?:configured CPU would total|services would use) (\d+) millicores.*(?:team limit|the limit) is (\d+)/.exec(msg)
  if (m) return q.cpu(+m[1]!, +m[2]!)
  m = /cannot deploy (.+?): the org has (\d+) services; the limit is (\d+)/.exec(msg)
  if (m) return q.deployServices(m[1]!, +m[2]!, +m[3]!)
  m = /limit of (\d+) preview environments/.exec(msg)
  if (m) return q.previews(+m[1]!)
  return undefined
}

/** Quota advisories (Berth-Warnings header) in the UI language; undefined for unknown shapes. */
export function quotaWarningText(t: Messages, msg: string): string | undefined {
  const w = t.quota.warnings
  const m =
    /^(?:deploying (.+?): )?the org's configured memory (?:limits|reservations) (?:would )?total (\d+) MB.*?team memory budget of (\d+) MB derived from worker hardware(?:; workers have (\d+) MB of memory free right now)?(?:, less than the (\d+) MB this change adds)?/.exec(
      msg,
    )
  if (!m) return undefined
  const parts = [m[1] ? w.deployMemory(m[1], +m[2]!, +m[3]!) : w.memory(+m[2]!, +m[3]!)]
  if (m[4]) parts.push(w.free(+m[4]))
  if (m[5]) parts.push(w.short(+m[5]))
  return parts.join(' ')
}

export function errorText(t: Messages, err: unknown): string {
  if (err instanceof ApiError) {
    if (err.code === 'quota_exceeded') {
      const q = quotaText(t, err.message)
      // "Lower your limits" is no advice when there is simply no known worker capacity.
      if (q) return q === t.quota.errors.noCapacity ? q : `${q} ${t.quota.errors.fix}`
    }
    // PITR messages are written for people (they list the recoverable ranges); show them as sent.
    if (err.code.startsWith('pitr_') && err.message) return err.message
    const base = (t.errors as Record<string, unknown>)[err.code]
    const msg = typeof base === 'string' ? base : t.errors.generic
    // Server messages are human readable and secret-free; show them for validation-type errors.
    if (
      (err.code === 'invalid' || err.code === 'conflict' || err.code === 'quota_exceeded' || err.code === 'demo_limit' || err.code === 'release_frozen' || err.code === 'no_provider_for_zone' || err.code === 'shared_name_not_owned') &&
      err.message
    ) {
      return `${msg} ${t.errors.detail(err.message)}`
    }
    return msg
  }
  if (err instanceof Error) return err.message
  return t.errors.generic
}

const rtf: Record<Lang, Intl.RelativeTimeFormat> = {
  zh: new Intl.RelativeTimeFormat(localeFor('zh'), { numeric: 'auto' }),
  en: new Intl.RelativeTimeFormat(localeFor('en'), { numeric: 'auto' }),
  ja: new Intl.RelativeTimeFormat(localeFor('ja'), { numeric: 'auto' }),
  es: new Intl.RelativeTimeFormat(localeFor('es'), { numeric: 'auto' }),
}

export function relTime(l: Lang, iso: string | undefined, now = Date.now()): string {
  if (!iso) return '—'
  const t = Date.parse(iso)
  if (Number.isNaN(t) || t <= 0) return '—'
  const s = Math.round((t - now) / 1000)
  const abs = Math.abs(s)
  const f = rtf[l]
  if (abs < 45) return f.format(0, 'second')
  if (abs < 3600) return f.format(Math.round(s / 60), 'minute')
  if (abs < 86400) return f.format(Math.round(s / 3600), 'hour')
  if (abs < 86400 * 30) return f.format(Math.round(s / 86400), 'day')
  return fmtDate(l, iso)
}

export function fmtDate(l: Lang, iso: string | undefined): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '—'
  return d.toLocaleDateString(localeFor(l), { year: 'numeric', month: 'short', day: 'numeric' })
}

export function fmtDateTime(l: Lang, iso: string | undefined): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime()) || d.getTime() <= 0) return '—'
  return d.toLocaleString(localeFor(l), {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  })
}

export function fmtDuration(t: Messages, ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000))
  if (s < 60) return t.common.seconds(s)
  const m = Math.floor(s / 60)
  const r = s % 60
  return r ? `${t.common.minutes(m)} ${t.common.seconds(r)}` : t.common.minutes(m)
}
