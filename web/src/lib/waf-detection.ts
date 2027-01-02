// Attack detection (docs/WAF.md "Attack detection"): types as the API sends them and the pure
// helpers of the WAF page's Attack detection tab. Defaults and bounds mirror internal/core/waf_detection.go.

export type WAFDetectionMode = 'off' | 'observe' | 'enforce'
export type WAFBanScope = 'environment' | 'project' | 'organization'
export type WAFDetectionLevel = 'observe' | 'limit' | 'ban'
export const WAF_SIGNALS = ['crs', 'ssrf', 'probe', 'method', 'rate_limited', 'auth', 'notfound', 'app', 'routes', 'group'] as const
export type WAFSignalKind = (typeof WAF_SIGNALS)[number]
/** What an application can report about a client (core.WAFAppEventTypes). */
export const WAF_APP_EVENTS = ['captcha_abuse', 'login_failure', 'signup_abuse', 'invite_limit', 'account_anomaly', 'plan_violation'] as const

export type WAFDetectionPolicy = {
  mode: WAFDetectionMode
  ban_scope: WAFBanScope
  observe_score: number
  limit_score: number
  ban_score: number
  limit_rpm: number
  ban_minutes: number
  repeat_ban_minutes: number
  max_ban_minutes: number
  min_signals: number
  min_error_percent: number
  /** How many addresses must probe for the same thing within 24 hours for the `group` signal. */
  group_clients: number
  weights: Record<string, number>
  allow_ips: string[]
  exempt_paths: string[]
  app_events_off: string[]
}

/** A key an environment's application signs its events with. key is only in the answer that created it. */
export type WAFEventKey = { id: string; environment_id: string; created_by?: string; created_at: string; key?: string }
/** An environment holds two, for a rotation. */
export const WAF_MAX_EVENT_KEYS = 2

export type WAFDetection = {
  id: string
  environment_id: string
  service_id: string
  host: string
  nodes: string[]
  client: string
  level: WAFDetectionLevel
  shadow: boolean
  scope: WAFBanScope
  scope_id: string
  score: number
  window_minutes: number
  requests: number
  signals: { kind: string; count: number; points: number; types?: string[] }[]
  strike?: number
  blocked: number
  started_at: string
  updated_at: string
  expires_at?: string
  released_at?: string
  released_by?: string
  /** An organization- or project-wide ban that began in another project: where it began is not told. */
  foreign?: boolean
  /** Answer of a release only: ingress nodes that have not confirmed it. */
  pending_nodes?: string[]
}

export type WAFDetectionNode = {
  node: string
  /** partial: no room for all entries. unsaved: lost at a restart. unverified: an older agent that cannot say. routes: block list only, its routes are not confirmed. */
  state: 'ok' | 'syncing' | 'offline' | 'unsupported' | 'partial' | 'unsaved' | 'unverified' | 'routes'
  /** Entries the node does not hold (partial). */
  missing?: number
  list_version?: number
  route_version?: string
}
/** Several addresses that went for the same kind of thing within a day: numbers only, nobody is blocked for it. */
export type WAFScanGroup = { class: 'files' | 'panels' | 'injection' | 'ssrf'; clients: number; nodes: number; first_at: string; last_at: string }
/** The most clients the panel remembers of one group. */
export const WAF_MAX_GROUP_CLIENTS = 64
export type WAFDetectionPage = { items: WAFDetection[]; next_before?: string; nodes: WAFDetectionNode[]; groups?: WAFScanGroup[] }
export type WAFDetectionFilters = { env?: string; level?: WAFDetectionLevel | ''; active?: boolean }

export function detectionsQuery(f: WAFDetectionFilters, before = '', limit = 20): string {
  const q = new URLSearchParams()
  if (f.env) q.set('env', f.env)
  if (f.level) q.set('level', f.level)
  if (f.active) q.set('active', '1')
  if (before) q.set('before', before)
  q.set('limit', String(limit))
  return `?${q}`
}

/** A ban refuses requests now: the same rule as core.WAFDetection.BanActive. */
export function banActive(d: Pick<WAFDetection, 'level' | 'shadow' | 'released_at' | 'expires_at'>, now: number): boolean {
  return d.level === 'ban' && !d.shadow && !d.released_at && !!d.expires_at && Date.parse(d.expires_at) > now
}

/** Where a detection stands. Only a ban expires or is released; the rest has no state. */
export function banState(d: Pick<WAFDetection, 'level' | 'shadow' | 'released_at' | 'expires_at'>, now: number): 'active' | 'expired' | 'released' | null {
  if (d.released_at) return 'released'
  if (d.level !== 'ban' || d.shadow || !d.expires_at) return null
  return banActive(d, now) ? 'active' : 'expired'
}

/** Whole seconds split for display; never negative. */
export function timeLeft(expiresAt: string | undefined, now: number): { h: number; m: number; s: number } {
  const total = Math.max(0, Math.ceil((Date.parse(expiresAt ?? '') - now) / 1000) || 0)
  return { h: Math.floor(total / 3600), m: Math.floor((total % 3600) / 60), s: total % 60 }
}

/** The heaviest signals for a table cell, and how many more there are. */
export function topSignals(signals: WAFDetection['signals'], n = 2): { top: WAFDetection['signals']; rest: number } {
  const sorted = [...signals].sort((a, b) => b.points - a.points)
  return { top: sorted.slice(0, n), rest: Math.max(0, sorted.length - n) }
}

/** "Scanner paths ×12, 401/403 ×9", the heaviest signal first. */
export function signalSummary(signals: WAFDetection['signals'], names: Record<string, string>, join = ', '): string {
  return [...signals]
    .sort((a, b) => b.points - a.points)
    .map((s) => `${names[s.kind] ?? s.kind} ×${s.count}`)
    .join(join)
}

// ---------- the Advanced form ----------

export const DETECTION_NUMBERS = {
  observe_score: [1, 1000],
  limit_score: [1, 1000],
  ban_score: [1, 1000],
  limit_rpm: [1, 10000],
  min_signals: [1, WAF_SIGNALS.length],
  min_error_percent: [1, 100],
  group_clients: [2, 64],
  ban_minutes: [1, 1440],
  repeat_ban_minutes: [1, 1440],
  max_ban_minutes: [1, 1440],
} as const
export type DetectionNumber = keyof typeof DETECTION_NUMBERS
export const WAF_MAX_WEIGHT = 50

export type DetectionForm = {
  ban_scope: WAFBanScope
  numbers: Record<DetectionNumber, string>
  weights: Record<WAFSignalKind, string>
  allow_ips: string
  exempt_paths: string
  app_events_off: string[]
}

const lines = (s: string) => s.split(/[\n,]/).map((v) => v.trim()).filter(Boolean)
const intIn = (s: string, min: number, max: number) => /^\d+$/.test(s.trim()) && Number(s) >= min && Number(s) <= max

export function detectionForm(p: WAFDetectionPolicy): DetectionForm {
  return {
    ban_scope: p.ban_scope,
    numbers: Object.fromEntries(Object.keys(DETECTION_NUMBERS).map((k) => [k, String(p[k as DetectionNumber])])) as DetectionForm['numbers'],
    weights: Object.fromEntries(WAF_SIGNALS.map((k) => [k, String(p.weights[k] ?? 0)])) as DetectionForm['weights'],
    allow_ips: p.allow_ips.join('\n'),
    exempt_paths: p.exempt_paths.join('\n'),
    app_events_off: [...p.app_events_off],
  }
}

/** Fields that are not a whole number within their bounds, with those bounds. */
export function detectionFormErrors(f: DetectionForm): Record<string, [number, number]> {
  const out: Record<string, [number, number]> = {}
  for (const [key, [min, max]] of Object.entries(DETECTION_NUMBERS)) if (!intIn(f.numbers[key as DetectionNumber], min, max)) out[key] = [min, max]
  for (const kind of WAF_SIGNALS) if (!intIn(f.weights[kind], 0, WAF_MAX_WEIGHT)) out[`weights.${kind}`] = [0, WAF_MAX_WEIGHT]
  return out
}

/** Only what differs from the stored policy: absent fields keep their value on the server. */
export function detectionPatch(p: WAFDetectionPolicy, f: DetectionForm): Partial<WAFDetectionPolicy> {
  const out: Partial<WAFDetectionPolicy> = {}
  if (f.ban_scope !== p.ban_scope) out.ban_scope = f.ban_scope
  for (const key of Object.keys(DETECTION_NUMBERS) as DetectionNumber[]) if (Number(f.numbers[key]) !== p[key]) out[key] = Number(f.numbers[key])
  const weights = Object.fromEntries(WAF_SIGNALS.filter((k) => Number(f.weights[k]) !== (p.weights[k] ?? 0)).map((k) => [k, Number(f.weights[k])]))
  if (Object.keys(weights).length) out.weights = weights
  for (const key of ['allow_ips', 'exempt_paths'] as const) {
    const next = lines(f[key])
    if (next.join('\n') !== p[key].join('\n')) out[key] = next
  }
  if ([...f.app_events_off].sort().join() !== [...p.app_events_off].sort().join()) out.app_events_off = f.app_events_off
  return out
}

/** The form field an API message such as "detection.ban_score the scores …: invalid argument" is about. */
export function detectionError(message: string, field = ''): { field: string; message: string } {
  const named = /detection\.([a-z_]+)/.exec(`${field} ${message}`)?.[1] ?? ''
  return { field: named, message: message.replace(/^.*?detection\.[a-z_]+\s*/, '').replace(/:\s*invalid( argument)?$/, '') }
}
