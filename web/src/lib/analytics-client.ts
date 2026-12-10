/**
 * Pure-source Berth client and TypeScript types for the service analytics Host Contract v1
 * and Report API v1 proxy (`/api/v1/orgs/{org}/services/{service}/analytics`).
 */

export type HostStatus =
  | 'needs_connection'
  | 'needs_site'
  | 'ready'
  | 'reauth_required'
  | 'provider_unavailable'

export interface HostProblem {
  code: string
  message: string
}

export interface HostProvider {
  id: string
  name: string
  url: string
  kind: 'managed' | 'external' | (string & {})
  trusted: boolean
  recommended: boolean
  reason?: string
}

export interface HostTeam {
  id: string
  name: string
}

export interface HostConnection {
  id: string
  providerId: string
  team: HostTeam
  scopes: string[]
  status: string
}

export interface HostSiteRef {
  id: string
  domain: string
  timezone: string
}

export interface HostBinding {
  site: HostSiteRef
}

export interface HostSite {
  id: string
  domain: string
  timezone: string
  match: string | null
  dataStatus: 'receiving' | 'stale' | 'empty' | 'unknown' | (string & {})
}

export interface HostCapabilities {
  customProvider: boolean
  manage: boolean
  enableCollection: boolean
}

export interface HostCollection {
  mode: 'off' | 'host' | 'self' | (string & {})
  state: 'idle' | 'pending' | 'active' | 'failed' | (string & {})
  problem: HostProblem | null
}

export interface HostState {
  contract: number
  status: HostStatus | (string & {})
  dataDomain: string | null
  availableDomains?: string[]
  providers: HostProvider[]
  connection: HostConnection | null
  binding: HostBinding | null
  sites: HostSite[]
  capabilities: HostCapabilities
  collection: HostCollection | null
  problem: HostProblem | null
}

export interface AnalyticsSiteInfo {
  id: string
  domain: string
  timezone: string
  goals?: unknown[]
  features?: Record<string, unknown>
}

export type ReportInterval = 'minute' | 'hour' | 'day' | 'month'

export interface ReportScope {
  start: number
  end: number
  interval?: ReportInterval
}

export interface OverviewSeriesPoint {
  date: string
  visitors: number | null
  visits?: number | null
  pageviews?: number | null
  viewsPerVisit?: number | null
  bounceRate?: number | null
  visitDuration?: number | null
}

export interface OverviewReport {
  visitors: number
  visits: number
  pageviews: number
  events?: number
  viewsPerVisit?: number
  bounceRate?: number
  visitDuration?: number
  rawOnly?: boolean
  seriesInterval?: ReportInterval
  series: OverviewSeriesPoint[]
  firstEvent?: number
  watermark?: number
}

export type BreakdownDimension =
  | 'page'
  | 'entry_page'
  | 'exit_page'
  | 'channel'
  | 'source'
  | 'country'
  | 'browser'

export interface BreakdownRow {
  name: string
  visitors: number
  pageviews?: number
  events?: number
  bounceRate?: number
  visitDuration?: number
}

export interface BreakdownReport {
  dimension: BreakdownDimension | (string & {})
  rows: BreakdownRow[]
  totalVisitors: number
  hasMore?: boolean
}

export interface ConnectRequest {
  providerId?: string
  url?: string
  scopes?: string[]
  returnTo: string
  dataDomain?: string
}

export interface ConnectResponse {
  authorizeUrl: string
}

export type AnalyticsRangePreset = 'today' | '24h' | '7d' | '30d' | '90d'

export interface AnalyticsRange {
  preset: AnalyticsRangePreset
  start: number
  end: number
  interval: ReportInterval
}

const HOUR_MS = 3_600_000
const DAY_MS = 86_400_000

const calendarFormatters = new Map<string, Intl.DateTimeFormat>()
const offsetFormatters = new Map<string, Intl.DateTimeFormat>()

/** Returns a trimmed IANA timezone if Intl accepts it, otherwise undefined. */
export function validTimezone(tz?: string | null): string | undefined {
  const trimmed = tz?.trim()
  if (!trimmed) return undefined
  try {
    new Intl.DateTimeFormat('en-US', { timeZone: trimmed }).format(0)
    return trimmed
  } catch {
    return undefined
  }
}

/** Formats an instant as YYYY-MM-DD in the given IANA timezone (or local time if omitted). */
export function calendarDate(at: number, timezone?: string): string {
  const key = timezone ?? ''
  let fmt = calendarFormatters.get(key)
  if (!fmt) {
    fmt = new Intl.DateTimeFormat('en-US', {
      ...(timezone ? { timeZone: timezone } : {}),
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
    })
    calendarFormatters.set(key, fmt)
  }
  let year = ''
  let month = ''
  let day = ''
  for (const part of fmt.formatToParts(at)) {
    if (part.type === 'year') year = part.value
    else if (part.type === 'month') month = part.value
    else if (part.type === 'day') day = part.value
  }
  return `${year}-${month}-${day}`
}

/** Shifts a YYYY-MM-DD calendar date by a whole number of days. */
export function shiftDate(date: string, days: number): string {
  return new Date(Date.parse(`${date}T12:00:00Z`) + days * DAY_MS).toISOString().slice(0, 10)
}

/** First UTC millisecond of a YYYY-MM-DD calendar date in the given timezone (DST-safe). */
export function firstInstantOn(date: string, timezone?: string): number {
  if (!timezone) {
    const [y, m, d] = date.split('-').map(Number)
    return new Date(y!, m! - 1, d!).getTime()
  }
  const utc = Date.parse(`${date}T00:00:00Z`)
  let low = utc - 2 * DAY_MS
  let high = utc + 2 * DAY_MS
  while (low < high) {
    const mid = Math.floor((low + high) / 2)
    if (calendarDate(mid, timezone) < date) low = mid + 1
    else high = mid
  }
  return low
}

/** Local wall-clock time minus UTC at `at`, in milliseconds (matches Evumi's hours.ts). */
function zoneOffset(at: number, timezone?: string): number {
  if (!timezone) {
    return -new Date(at).getTimezoneOffset() * 60_000
  }
  let fmt = offsetFormatters.get(timezone)
  if (!fmt) {
    fmt = new Intl.DateTimeFormat('en-US', {
      timeZone: timezone,
      hourCycle: 'h23',
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
    })
    offsetFormatters.set(timezone, fmt)
  }
  const parts: Record<string, number> = {}
  for (const part of fmt.formatToParts(at)) parts[part.type] = Number(part.value)
  const hour = parts.hour === 24 ? 0 : parts.hour!
  const local = Date.UTC(parts.year!, parts.month! - 1, parts.day!, hour, parts.minute!, parts.second!)
  return local - Math.floor(at / 1000) * 1000
}

function offsetChange(from: number, to: number, timezone?: string): number {
  const before = zoneOffset(from, timezone)
  let low = Math.floor(from / 1000)
  let high = Math.ceil(to / 1000)
  while (high - low > 1) {
    const mid = Math.floor((low + high) / 2)
    if (zoneOffset(mid * 1000, timezone) === before) low = mid
    else high = mid
  }
  return high * 1000
}

/** Start instant of the local-hour bucket containing `at` (handles DST and fractional offsets). */
export function hourBucketStart(at: number, timezone?: string): number {
  const offset = zoneOffset(at, timezone)
  const mark = at - ((((at + offset) % HOUR_MS) + HOUR_MS) % HOUR_MS)
  return zoneOffset(mark, timezone) === offset ? mark : offsetChange(mark, at, timezone)
}

function nextHourBucket(start: number, timezone?: string): number {
  const offset = zoneOffset(start, timezone)
  const mark = start - ((((start + offset) % HOUR_MS) + HOUR_MS) % HOUR_MS) + HOUR_MS
  return zoneOffset(mark, timezone) === offset ? mark : offsetChange(start, mark, timezone)
}

/** Ordered hourly bucket start instants covering [start, end), matching Evumi's server buckets. */
export function hourBuckets(start: number, end: number, timezone?: string, limit = 10_000): number[] {
  if (!Number.isFinite(start) || !Number.isFinite(end) || end <= start) return []
  const out: number[] = []
  for (let at = hourBucketStart(start, timezone); at < end; at = nextHourBucket(at, timezone)) {
    if (out.length >= limit) break
    out.push(at)
  }
  return out
}

export function resolveAnalyticsRange(
  preset: AnalyticsRangePreset,
  now = Date.now(),
  timezone?: string,
): AnalyticsRange {
  const endNow = Math.floor(now)
  const tz = validTimezone(timezone)
  if (preset === 'today') {
    const start = tz
      ? firstInstantOn(calendarDate(endNow, tz), tz)
      : (() => {
          const d = new Date(endNow)
          d.setHours(0, 0, 0, 0)
          return d.getTime()
        })()
    return { preset, start, end: Math.max(endNow, start + 60_000), interval: 'hour' }
  }
  const durations: Record<Exclude<AnalyticsRangePreset, 'today'>, number> = {
    '24h': 24 * HOUR_MS,
    '7d': 7 * DAY_MS,
    '30d': 30 * DAY_MS,
    '90d': 90 * DAY_MS,
  }
  const interval: ReportInterval = preset === '24h' ? 'hour' : 'day'
  return { preset, start: endNow - durations[preset], end: endNow, interval }
}

/**
 * Parses an Evumi series bucket key into UTC epoch milliseconds:
 * - Hourly/minute buckets are epoch-ms strings (e.g. `"1796832000000"`).
 * - Daily/monthly buckets are calendar dates in the site timezone (e.g. `"2026-12-10"`).
 * - ISO timestamps remain supported as a fallback.
 */
export function parseSeriesTimestamp(date: string, timezone?: string): number {
  const trimmed = date.trim()
  if (!trimmed) return Number.NaN
  if (/^\d+$/.test(trimmed)) {
    const n = Number(trimmed)
    return Number.isFinite(n) ? n : Number.NaN
  }
  if (/^\d{4}-\d{2}-\d{2}$/.test(trimmed)) {
    return firstInstantOn(trimmed, validTimezone(timezone))
  }
  return Date.parse(trimmed)
}

/**
 * Zero-fills missing hourly or daily buckets across `scope` so sparse Evumi overview responses
 * expand into a continuous curve matching Evumi's own dashboard. Empty series remain empty.
 */
export function fillOverviewSeries(
  series: readonly OverviewSeriesPoint[],
  scope: ReportScope,
  timezone?: string,
): OverviewSeriesPoint[] {
  if (series.length === 0) return []
  if (!Number.isFinite(scope.start) || !Number.isFinite(scope.end) || scope.end <= scope.start) {
    return [...series]
  }
  const tz = validTimezone(timezone)
  const interval: ReportInterval = scope.interval ?? (scope.end - scope.start <= 36 * HOUR_MS ? 'hour' : 'day')
  const byKey = new Map<string, OverviewSeriesPoint>()

  const normalizeKey = (raw: string): string => {
    const trimmed = raw.trim()
    if (interval === 'hour' || interval === 'minute') {
      if (/^\d+$/.test(trimmed)) return trimmed
      const instant = Date.parse(trimmed)
      if (!Number.isFinite(instant)) return trimmed
      return String(interval === 'hour' ? hourBucketStart(instant, tz) : Math.floor(instant / 60_000) * 60_000)
    }
    if (/^\d{4}-\d{2}-\d{2}$/.test(trimmed)) {
      return interval === 'month' ? `${trimmed.slice(0, 7)}-01` : trimmed
    }
    const isoMidnight = /^(\d{4}-\d{2}-\d{2})T00:00:00(?:\.0+)?Z?$/.exec(trimmed)
    if (isoMidnight) {
      return interval === 'month' ? `${isoMidnight[1]!.slice(0, 7)}-01` : isoMidnight[1]!
    }
    const instant = Date.parse(trimmed)
    if (Number.isFinite(instant)) {
      const cal = calendarDate(instant, tz)
      return interval === 'month' ? `${cal.slice(0, 7)}-01` : cal
    }
    return trimmed
  }

  for (const point of series) {
    const key = normalizeKey(point.date)
    byKey.set(key, { ...point, date: key })
  }

  const keys: string[] = []
  if (interval === 'hour') {
    for (const at of hourBuckets(scope.start, scope.end, tz)) keys.push(String(at))
  } else if (interval === 'minute') {
    const first = Math.floor(scope.start / 60_000) * 60_000
    for (let at = first; at < scope.end && keys.length < 1_500; at += 60_000) keys.push(String(at))
  } else {
    let cursor = calendarDate(scope.start, tz)
    let last = calendarDate(scope.end - 1, tz)
    if (interval === 'month') {
      cursor = `${cursor.slice(0, 7)}-01`
      last = `${last.slice(0, 7)}-01`
    }
    while (cursor <= last && keys.length < 1_200) {
      keys.push(cursor)
      if (interval === 'month') {
        const [y, m] = cursor.split('-').map(Number)
        cursor = new Date(Date.UTC(y!, m!, 1)).toISOString().slice(0, 10)
      } else {
        cursor = shiftDate(cursor, 1)
      }
    }
  }

  // Zero-filling must never hide a returned bucket that fell outside the generated grid.
  const known = new Set(keys)
  const extra: string[] = []
  for (const key of byKey.keys()) {
    if (!known.has(key)) extra.push(key)
  }
  if (extra.length > 0) {
    keys.push(...extra)
    const numeric = interval === 'hour' || interval === 'minute'
    keys.sort((a, b) => {
      if (numeric) {
        const na = Number(a)
        const nb = Number(b)
        if (Number.isFinite(na) && Number.isFinite(nb)) return na - nb
      }
      return a < b ? -1 : a > b ? 1 : 0
    })
  }

  const hasVisits = series.some((p) => typeof p.visits === 'number')
  const hasPageviews = series.some((p) => typeof p.pageviews === 'number')
  return keys.map(
    (date) =>
      byKey.get(date) ?? {
        date,
        visitors: 0,
        ...(hasVisits ? { visits: 0 } : {}),
        ...(hasPageviews ? { pageviews: 0 } : {}),
      },
  )
}

/** Picks clean clock-aligned tick timestamps across [minT, maxT], or undefined if none fit. */
export function cleanTimeTicks(
  minT: number,
  maxT: number,
  maxTicks = 6,
  timezone?: string,
  interval?: ReportInterval,
): number[] | undefined {
  if (!Number.isFinite(minT) || !Number.isFinite(maxT) || maxT <= minT) return undefined
  const tz = validTimezone(timezone)
  const span = maxT - minT
  const intraday =
    interval === 'minute' || interval === 'hour'
      ? true
      : interval === 'day' || interval === 'month'
        ? false
        : span <= 36 * HOUR_MS
  if (intraday) {
    const steps =
      interval === 'hour'
        ? [HOUR_MS, 2 * HOUR_MS, 3 * HOUR_MS, 4 * HOUR_MS, 6 * HOUR_MS]
        : [15 * 60_000, 30 * 60_000, HOUR_MS, 2 * HOUR_MS, 3 * HOUR_MS, 4 * HOUR_MS, 6 * HOUR_MS]
    const step = steps.find((s) => span / s <= maxTicks) ?? 6 * HOUR_MS
    const base = tz
      ? firstInstantOn(calendarDate(minT, tz), tz)
      : (() => {
          const anchor = new Date(minT)
          anchor.setHours(0, 0, 0, 0)
          return anchor.getTime()
        })()
    const first = base + Math.ceil((minT - base) / step) * step
    const out: number[] = []
    for (let t = first; t <= maxT; t += step) out.push(t)
    return out.length >= 2 ? out : undefined
  }
  const daySteps = [1, 2, 3, 5, 7, 14, 15, 30]
  const days = span / DAY_MS
  const stepDays = daySteps.find((d) => days / d <= maxTicks) ?? 30
  const out: number[] = []
  if (tz) {
    let cur = calendarDate(minT, tz)
    if (firstInstantOn(cur, tz) < minT) cur = shiftDate(cur, 1)
    let ts = firstInstantOn(cur, tz)
    while (ts <= maxT && out.length < 100) {
      out.push(ts)
      cur = shiftDate(cur, stepDays)
      ts = firstInstantOn(cur, tz)
    }
  } else {
    const cursor = new Date(minT)
    cursor.setHours(0, 0, 0, 0)
    if (cursor.getTime() < minT) cursor.setDate(cursor.getDate() + 1)
    while (cursor.getTime() <= maxT && out.length < 100) {
      out.push(cursor.getTime())
      cursor.setDate(cursor.getDate() + stepDays)
    }
  }
  return out.length >= 2 ? out : undefined
}

export interface TimeXAxis {
  domain?: [number, number]
  ticks?: number[]
  span: number
}

/**
 * Computes a non-degenerate X-axis domain and tick list for a sorted time series. When a series
 * has only one point (or collapsed timestamps), expanding to the requested scope avoids a
 * zero-width linear scale that produces bogus axis labels.
 */
export function resolveTimeXAxis(
  timestamps: readonly number[],
  scope: ReportScope,
  timezone?: string,
): TimeXAxis {
  const scopeSpan =
    Number.isFinite(scope.start) && Number.isFinite(scope.end) ? Math.max(0, scope.end - scope.start) : 0
  if (timestamps.length === 0) {
    return { span: scopeSpan }
  }
  const first = timestamps[0]!
  const last = timestamps[timestamps.length - 1]!
  if (!Number.isFinite(first) || !Number.isFinite(last)) {
    return { span: scopeSpan }
  }
  if (last > first) {
    const span = last - first
    return { domain: [first, last], ticks: cleanTimeTicks(first, last, 6, timezone, scope.interval), span }
  }
  let minT = Number.isFinite(scope.start) ? Math.min(scope.start, first) : first
  let maxT = Number.isFinite(scope.end) ? Math.max(scope.end, first) : first
  if (maxT <= minT) {
    const pad = 12 * HOUR_MS
    minT = first - pad
    maxT = first + pad
  }
  const span = maxT - minT
  return { domain: [minT, maxT], ticks: cleanTimeTicks(minT, maxT, 6, timezone, scope.interval) ?? [first], span }
}

export class AnalyticsClientError extends Error {
  readonly status: number
  readonly code: string
  constructor(status: number, code: string, message: string) {
    super(message)
    this.name = 'AnalyticsClientError'
    this.status = status
    this.code = code
  }
}

export interface HostClientOptions {
  base: string
  fetch: (input: string, init?: RequestInit) => Promise<Response>
}

export interface HostClient {
  state(opts?: { signal?: AbortSignal }): Promise<HostState>
  site(opts?: { signal?: AbortSignal }): Promise<AnalyticsSiteInfo>
  connect(input: ConnectRequest, opts?: { signal?: AbortSignal }): Promise<ConnectResponse>
  query(card: 'overview', scope: ReportScope, opts?: { signal?: AbortSignal }): Promise<OverviewReport>
  query(card: `breakdown/${BreakdownDimension}`, scope: ReportScope, opts?: { signal?: AbortSignal }): Promise<BreakdownReport>
  query(card: string, scope: ReportScope, opts?: { signal?: AbortSignal }): Promise<unknown>
}

async function parseResponse<T>(res: Response): Promise<T> {
  if (res.ok) return (await res.json()) as T
  let code = 'request_failed'
  let message = res.statusText || `HTTP ${res.status}`
  try {
    const body = (await res.json()) as { error?: { code?: string; message?: string }; message?: string }
    if (body?.error?.code) code = body.error.code
    if (body?.error?.message) message = body.error.message
    else if (body?.message) message = body.message
  } catch {
    // Non-JSON error body; keep status text.
  }
  throw new AnalyticsClientError(res.status, code, message)
}

export function createHostClient({ base, fetch: doFetch }: HostClientOptions): HostClient {
  const root = base.replace(/\/+$/, '')

  const get = async <T>(suffix: string, signal?: AbortSignal): Promise<T> => {
    const res = await doFetch(`${root}${suffix}`, { method: 'GET', headers: { Accept: 'application/json' }, signal })
    return parseResponse<T>(res)
  }

  const post = async <T>(suffix: string, body: unknown, signal?: AbortSignal): Promise<T> => {
    const res = await doFetch(`${root}${suffix}`, {
      method: 'POST',
      headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
      signal,
    })
    return parseResponse<T>(res)
  }

  function query(card: 'overview', scope: ReportScope, opts?: { signal?: AbortSignal }): Promise<OverviewReport>
  function query(card: `breakdown/${BreakdownDimension}`, scope: ReportScope, opts?: { signal?: AbortSignal }): Promise<BreakdownReport>
  function query(card: string, scope: ReportScope, opts?: { signal?: AbortSignal }): Promise<unknown>
  function query(card: string, scope: ReportScope, opts?: { signal?: AbortSignal }): Promise<unknown> {
    return post(`/reports/${card}`, scope, opts?.signal)
  }

  return {
    state: (opts) => get<HostState>('', opts?.signal),
    site: (opts) => get<AnalyticsSiteInfo>('/site', opts?.signal),
    connect: (input, opts) => post<ConnectResponse>('/connect', input, opts?.signal),
    query,
  }
}
