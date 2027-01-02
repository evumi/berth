import type { WAFAttackMode, WAFSettings } from './waf'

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

/** The form's state for one environment. Numbers stay text so a half-typed value is kept. */
export type BrowserCheckDraft = {
  always: boolean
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
    always: am?.enabled ?? false,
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
  if (rps === null && draft.always) rps = saved?.auto_trigger_rps ?? 0
  if (rps === null) errors.rps = true
  const difficulty = integerIn(draft.difficulty, BROWSER_CHECK.difficulty)
  if (difficulty === null) errors.difficulty = true
  const ttl = integerIn(draft.ttl, BROWSER_CHECK.ttl)
  if (ttl === null) errors.ttl = true
  const added = addPath(draft.paths, draft.pending ?? '')
  if (added.error) errors.path = added.error
  if (rps === null || difficulty === null || ttl === null || added.error) return { errors }
  // Every field is sent, empty ones too: the server keeps the stored value of an absent one.
  return { value: { enabled: draft.always, difficulty, ttl_minutes: ttl, auto_trigger_rps: rps, bypass_paths: added.paths }, errors }
}

export function isDirty(draft: BrowserCheckDraft, saved?: WAFAttackMode | null): boolean {
  const base = draftFrom(saved)
  const shown = (d: BrowserCheckDraft) => JSON.stringify([d.always, d.burst, d.burst ? d.rps : '', d.paths, d.pending?.trim() ?? '', d.difficulty, d.ttl])
  return shown(draft) !== shown(base)
}

/**
 * Only this environment's attack_mode: the API merges absent fields, so the rest of the WAF
 * settings (edited on the firewall page) is never overwritten from here.
 */
export function browserCheckPatch(env: BrowserCheckEnv, value: WAFAttackMode): Partial<WAFSettings> {
  return { [env]: { attack_mode: value } } as unknown as Partial<WAFSettings>
}
