import type { WAFAdaptive, WAFAttackMode, WAFSettings } from './waf'

/** Mirrors internal/core/waf_attack_mode.go, so a bad value is flagged before the round trip. */
export const BROWSER_CHECK = {
  difficulty: { min: 14, max: 22, fallback: 18 },
  ttl: { min: 5, max: 1440, fallback: 30 },
  rps: { min: 10, max: 100000, suggested: 500 },
  maxPaths: 32,
  maxPathBytes: 256,
} as const

export type BrowserCheckEnv = 'production' | 'previews'
export type PathError = 'slash' | 'root' | 'long' | 'chars' | 'dots' | 'many'

/** "Who to check": what `enabled` and `adaptive` mean together. */
export type BrowserCheckWho = 'off' | 'observe' | 'auto' | 'always'
export const BROWSER_CHECK_WHO: readonly BrowserCheckWho[] = ['off', 'observe', 'auto', 'always']
const ADAPTIVE: Record<Exclude<BrowserCheckWho, 'always'>, WAFAdaptive> = { off: 'off', observe: 'observe', auto: 'on' }

export function whoFrom(am?: WAFAttackMode | null): BrowserCheckWho {
  if (am?.enabled) return 'always'
  return am?.adaptive === 'on' ? 'auto' : am?.adaptive === 'observe' ? 'observe' : 'off'
}

/** These two act on what attack detection makes of a visitor. */
export const needsDetection = (who: BrowserCheckWho) => who === 'observe' || who === 'auto'

/** The form's state for one environment. Numbers stay text so a half-typed value is kept. */
export type BrowserCheckDraft = {
  who: BrowserCheckWho
  burst: boolean
  rps: string
  paths: string[]
  /** The open "add a path" input, or null when it is closed. */
  pending: string | null
  difficulty: string
  ttl: string
}

export function draftFrom(am?: WAFAttackMode | null): BrowserCheckDraft {
  const rps = am?.auto_trigger_rps ?? 0
  return {
    who: whoFrom(am),
    burst: rps > 0,
    rps: String(rps > 0 ? rps : BROWSER_CHECK.rps.suggested),
    paths: am?.bypass_paths ?? [],
    pending: null,
    difficulty: String(am?.difficulty || BROWSER_CHECK.difficulty.fallback),
    ttl: String(am?.ttl_minutes || BROWSER_CHECK.ttl.fallback),
  }
}

export function pathError(path: string): Exclude<PathError, 'many'> | null {
  if (!path.startsWith('/')) return 'slash'
  if (path === '/') return 'root'
  if (new TextEncoder().encode(path).length > BROWSER_CHECK.maxPathBytes) return 'long'
  if (/[\r\n\0\\*?]/.test(path)) return 'chars'
  if (path.includes('..')) return 'dots'
  return null
}

/** Adds one typed path. A blank or repeated entry changes nothing; a bad one reports why. */
export function addPath(paths: string[], input: string): { paths: string[]; error: PathError | null } {
  const path = input.trim()
  if (!path || paths.includes(path)) return { paths, error: null }
  const error = pathError(path) ?? (paths.length >= BROWSER_CHECK.maxPaths ? 'many' : null)
  return error ? { paths, error } : { paths: [...paths, path], error: null }
}

const integerIn = (raw: string, { min, max }: { min: number; max: number }) => {
  const n = Number(raw)
  return raw.trim() !== '' && Number.isInteger(n) && n >= min && n <= max ? n : null
}

export type BrowserCheckErrors = { rps?: true; difficulty?: true; ttl?: true; path?: PathError }

/**
 * The value to save, or the fields that stop it. `saved` supplies the burst threshold when the
 * field has no effect ("always" is on) and holds something unusable, so it is never lost.
 */
export function toAttackMode(draft: BrowserCheckDraft, saved?: WAFAttackMode | null): { value?: Required<WAFAttackMode>; errors: BrowserCheckErrors } {
  const errors: BrowserCheckErrors = {}
  let rps = draft.burst ? integerIn(draft.rps, BROWSER_CHECK.rps) : 0
  if (rps === null && draft.who === 'always') rps = saved?.auto_trigger_rps ?? 0
  if (rps === null) errors.rps = true
  const difficulty = integerIn(draft.difficulty, BROWSER_CHECK.difficulty)
  if (difficulty === null) errors.difficulty = true
  const ttl = integerIn(draft.ttl, BROWSER_CHECK.ttl)
  if (ttl === null) errors.ttl = true
  const added = addPath(draft.paths, draft.pending ?? '')
  if (added.error) errors.path = added.error
  if (rps === null || difficulty === null || ttl === null || added.error) return { errors }
  // Every field is sent, empty ones too: the server keeps the stored value of an absent one.
  // "Always" overrides the check by visitor and leaves it as saved, for when it is switched back.
  const adaptive = draft.who === 'always' ? saved?.adaptive || 'off' : ADAPTIVE[draft.who]
  return { value: { enabled: draft.who === 'always', adaptive, difficulty, ttl_minutes: ttl, auto_trigger_rps: rps, bypass_paths: added.paths }, errors }
}

export function isDirty(draft: BrowserCheckDraft, saved?: WAFAttackMode | null): boolean {
  const base = draftFrom(saved)
  const shown = (d: BrowserCheckDraft) => JSON.stringify([d.who, d.burst, d.burst ? d.rps : '', d.paths, d.pending?.trim() ?? '', d.difficulty, d.ttl])
  return shown(draft) !== shown(base)
}

/**
 * Only this environment's attack_mode: the API merges absent fields, so the rest of the WAF
 * settings (edited on the firewall page) is never overwritten from here.
 */
export function browserCheckPatch(env: BrowserCheckEnv, value: WAFAttackMode): Partial<WAFSettings> {
  return { [env]: { attack_mode: value } } as unknown as Partial<WAFSettings>
}

export type BrowserCheckRange = '24h' | '7d' | '30d'
export const BROWSER_CHECK_RANGES: readonly BrowserCheckRange[] = ['24h', '7d', '30d']
export type CheckKind = 'pages' | 'light' | 'full' | 'refused' | 'would_light' | 'would_full' | 'would_refuse' | 'passed_light' | 'passed_full' | 'failed' | 'observed'
export type CheckCounts = Partial<Record<CheckKind, number>>
/** GET .../waf/browser-check (docs/API.md "Browser check"). Counts only, of page views and requests. */
export type BrowserCheckRecords = {
  range: BrowserCheckRange
  env: BrowserCheckEnv
  mode: 'off' | 'observe' | 'on' | 'always'
  since: string | null
  items: { at: string; counts: CheckCounts }[]
  total: CheckCounts
  last7d: { total: CheckCounts; observed_days: number }
}

/** "Would" numbers are what observing counted; the others are what visitors were really asked. */
export function showsWould(mode: BrowserCheckRecords['mode'], total: CheckCounts): boolean {
  if (mode !== 'off') return mode === 'observe'
  // Off: whichever the older records hold.
  const real = (total.light ?? 0) + (total.full ?? 0) + (total.refused ?? 0)
  return real === 0 && (total.would_light ?? 0) + (total.would_full ?? 0) + (total.would_refuse ?? 0) > 0
}

export function checkSummary(counts: CheckCounts, would: boolean) {
  // Observing has its own page count: the others were not looked at for it.
  const pages = (would ? counts.observed : counts.pages) ?? 0
  const light = (would ? counts.would_light : counts.light) ?? 0
  const full = (would ? counts.would_full : counts.full) ?? 0
  const refused = (would ? counts.would_refuse : counts.refused) ?? 0
  const share = (n: number) => (pages > 0 ? n / pages : null)
  const passed = (counts.passed_light ?? 0) + (counts.passed_full ?? 0)
  // An answer can arrive in the hour after its page, so a short range may hold more passes than asks.
  const passRate = !would && light + full > 0 ? Math.min(1, passed / (light + full)) : null
  return { pages, light, full, refused, lightShare: share(light), fullShare: share(full), passRate }
}

/** Below this share of page views, and with a week of records, observing can become "auto". */
export const OBSERVE_DAYS = 7
export const OBSERVE_SHARE = 0.01

export type Conclusion =
  | { kind: 'wait'; days: number }
  | { kind: 'quiet' }
  | { kind: 'ready' | 'high'; share: number }

export function conclude(last7d: BrowserCheckRecords['last7d']): Conclusion {
  if (last7d.observed_days < OBSERVE_DAYS) return { kind: 'wait', days: OBSERVE_DAYS - last7d.observed_days }
  const { pages, light, full } = checkSummary(last7d.total, true)
  if (pages === 0) return { kind: 'quiet' }
  const share = (light + full) / pages
  return { kind: share < OBSERVE_SHARE ? 'ready' : 'high', share }
}

export const percent = (share: number) => `${(share * 100).toFixed(2)}%`
