// Pure helpers for the service log search: URL state, time ranges and match highlighting.
import type { LogMatch, LogStream } from './types'

export const RANGE_PRESETS = ['15m', '1h', '6h', '24h', '7d'] as const
export type RangePreset = (typeof RANGE_PRESETS)[number]
export type LogSource = 'runtime' | 'build'

const PRESET_MS: Record<RangePreset, number> = {
  '15m': 15 * 60_000,
  '1h': 60 * 60_000,
  '6h': 6 * 60 * 60_000,
  '24h': 24 * 60 * 60_000,
  '7d': 7 * 24 * 60 * 60_000,
}
export const DEFAULT_RANGE: RangePreset = '1h'
/** The server refuses longer queries (docs: `q` max 256 bytes). */
export const MAX_QUERY_BYTES = 256

/**
 * The logs tab's own search params (the service layout adds `env`). Absent `view` is the live
 * tail, so existing links keep opening it. A preset range stays relative, so a shared link
 * means "the last hour" when opened; `from`+`to` pin an absolute window.
 */
export interface LogsSearch {
  view?: 'search'
  range?: RangePreset
  from?: string
  to?: string
  q?: string
  regex?: true
  stream?: LogStream
  instance?: string
  node?: string
  source?: 'build'
}

const isIso = (v: unknown): v is string => typeof v === 'string' && v !== '' && !Number.isNaN(Date.parse(v))
const str = (v: unknown) => (typeof v === 'string' ? v : typeof v === 'number' ? String(v) : '')

export function parseLogsSearch(s: Record<string, unknown>): LogsSearch {
  if (s.view !== 'search') return {}
  const out: LogsSearch = { view: 'search' }
  const from = s.from, to = s.to
  // A custom window needs both ends in order; anything else falls back to a preset.
  if (isIso(from) && isIso(to) && Date.parse(from) < Date.parse(to)) {
    out.from = new Date(from).toISOString()
    out.to = new Date(to).toISOString()
  } else if (RANGE_PRESETS.includes(s.range as RangePreset) && s.range !== DEFAULT_RANGE) {
    out.range = s.range as RangePreset
  }
  const q = str(s.q)
  if (q) out.q = clampQuery(q)
  if (s.regex === true || s.regex === 'true' || s.regex === '1' || s.regex === 1) out.regex = true
  if (s.source === 'build') out.source = 'build'
  // Stream, instance and node filter runtime lines only (the server refuses them for builds).
  if (out.source !== 'build') {
    if (s.stream === 'stdout' || s.stream === 'stderr') out.stream = s.stream
    const instance = str(s.instance), node = str(s.node)
    if (instance) out.instance = instance
    if (node) out.node = node
  }
  return out
}

/** Cuts a query to the server's byte limit without splitting a character. */
export function clampQuery(q: string): string {
  const enc = new TextEncoder()
  if (enc.encode(q).length <= MAX_QUERY_BYTES) return q
  let out = ''
  for (const ch of q) {
    if (enc.encode(out + ch).length > MAX_QUERY_BYTES) break
    out += ch
  }
  return out
}

export function rangeKind(s: LogsSearch): RangePreset | 'custom' {
  return s.from && s.to ? 'custom' : (s.range ?? DEFAULT_RANGE)
}

export interface ResolvedRange {
  from: string
  to: string
}

/** Turns the URL's range into absolute times, once per search, so paging keeps the same window. */
export function resolveRange(s: LogsSearch, now: number): ResolvedRange {
  if (s.from && s.to) return { from: s.from, to: s.to }
  const ms = PRESET_MS[s.range ?? DEFAULT_RANGE]
  return { from: new Date(now - ms).toISOString(), to: new Date(now).toISOString() }
}

export function presetMs(p: RangePreset) {
  return PRESET_MS[p]
}

/** The oldest time the panel still keeps, or undefined when unknown. */
export function retentionStart(days: number | undefined, now: number): number | undefined {
  return days && days > 0 ? now - days * 86_400_000 : undefined
}

/** True when the window starts before what the panel keeps (the server clamps `from`). */
export function startsBeforeRetention(r: ResolvedRange, days: number | undefined, now: number): boolean {
  const start = retentionStart(days, now)
  return start !== undefined && Date.parse(r.from) < start
}

/** Query parameters for GET logs/search. */
export function searchQuery(
  s: LogsSearch,
  r: ResolvedRange,
  environment: string,
  limit: number,
  cursor?: string,
): Record<string, string | number | undefined> {
  const build = s.source === 'build'
  return {
    environment,
    source: build ? 'build' : undefined,
    from: r.from,
    to: r.to,
    q: s.q || undefined,
    regex: s.q && s.regex ? '1' : undefined,
    stream: build ? undefined : s.stream,
    instance: build ? undefined : s.instance,
    node: build ? undefined : s.node,
    limit,
    cursor: cursor || undefined,
  }
}

/** A stable key for everything that changes the result set (not the cursor). */
export function searchKey(s: LogsSearch, r: ResolvedRange, environment: string): string {
  return JSON.stringify(searchQuery(s, r, environment, 0))
}

export interface Segment {
  text: string
  hit: boolean
}

/**
 * Splits a line into plain and highlighted runs from the server's `[start, end)` UTF-16
 * offsets. Ranges are sorted, clamped to the line and merged when they overlap or touch, so a
 * bad or duplicated range can never repeat or drop text.
 */
export function splitMatches(text: string, matches: readonly LogMatch[] | undefined): Segment[] {
  if (!text) return []
  const ranges = (matches ?? [])
    .filter((m) => Array.isArray(m) && Number.isFinite(m[0]) && Number.isFinite(m[1]))
    .map(([a, b]) => [Math.max(0, Math.min(a, text.length)), Math.max(0, Math.min(b, text.length))] as const)
    .filter(([a, b]) => b > a)
    .sort((x, y) => x[0] - y[0] || x[1] - y[1])
  const merged: [number, number][] = []
  for (const [a, b] of ranges) {
    const last = merged[merged.length - 1]
    if (last && a <= last[1]) last[1] = Math.max(last[1], b)
    else merged.push([a, b])
  }
  const out: Segment[] = []
  let i = 0
  for (const [a, b] of merged) {
    if (a > i) out.push({ text: text.slice(i, a), hit: false })
    out.push({ text: text.slice(a, b), hit: true })
    i = b
  }
  if (i < text.length) out.push({ text: text.slice(i), hit: false })
  return out
}

const STORED_LINE_MAX = 16 * 1024
/** The server stores at most 16 KiB of a line; a line that long was probably cut. */
export function maybeCut(line: string): boolean {
  // Every UTF-16 unit is at most 3 UTF-8 bytes; skip encoding the common short line.
  if (line.length * 3 < STORED_LINE_MAX) return false
  return new TextEncoder().encode(line).length >= STORED_LINE_MAX
}

// ---------- local time inputs ----------

const pad = (n: number, w = 2) => String(n).padStart(w, '0')

/** An ISO time as a `<input type="datetime-local">` value in the browser's timezone. */
export function toLocalInput(iso: string | number): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

/** A `datetime-local` value (browser timezone) as RFC 3339 UTC, or undefined when empty/invalid. */
export function fromLocalInput(v: string): string | undefined {
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2})?$/.test(v)) return undefined
  const d = new Date(v)
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString()
}

/** `+09:00` style offset for minutes east of UTC. */
export function formatOffset(minutesEast: number): string {
  const sign = minutesEast < 0 ? '-' : '+'
  const m = Math.abs(minutesEast)
  return `UTC${sign}${pad(Math.floor(m / 60))}:${pad(m % 60)}`
}

/** "Asia/Tokyo (UTC+09:00)" for the browser's zone at the given time. */
export function timezoneLabel(at = new Date()): string {
  let zone = ''
  try {
    zone = Intl.DateTimeFormat().resolvedOptions().timeZone ?? ''
  } catch {
    zone = ''
  }
  const off = formatOffset(-at.getTimezoneOffset())
  return zone ? `${zone} (${off})` : off
}
