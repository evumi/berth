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

export interface ReportScope {
  start: number
  end: number
}

export interface OverviewSeriesPoint {
  date: string
  visitors: number
  visits?: number
  pageviews?: number
  viewsPerVisit?: number
  bounceRate?: number
  visitDuration?: number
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
}

export function resolveAnalyticsRange(preset: AnalyticsRangePreset, now = Date.now()): AnalyticsRange {
  if (preset === 'today') {
    const startOfDay = new Date(now)
    startOfDay.setHours(0, 0, 0, 0)
    return { preset, start: startOfDay.getTime(), end: Math.max(now, startOfDay.getTime() + 60_000) }
  }
  const durations: Record<Exclude<AnalyticsRangePreset, 'today'>, number> = {
    '24h': 24 * 3600_000,
    '7d': 7 * 86400_000,
    '30d': 30 * 86400_000,
    '90d': 90 * 86400_000,
  }
  return { preset, start: now - durations[preset], end: now }
}

/** Picks clean clock-aligned tick timestamps across [minT, maxT], or undefined if none fit. */
export function cleanTimeTicks(minT: number, maxT: number, maxTicks = 6): number[] | undefined {
  if (!Number.isFinite(minT) || !Number.isFinite(maxT) || maxT <= minT) return undefined
  const span = maxT - minT
  if (span <= 36 * 3600_000) {
    const steps = [15 * 60_000, 30 * 60_000, 3600_000, 2 * 3600_000, 3 * 3600_000, 4 * 3600_000, 6 * 3600_000]
    const step = steps.find((s) => span / s <= maxTicks) ?? 6 * 3600_000
    const anchor = new Date(minT)
    anchor.setHours(0, 0, 0, 0)
    const base = anchor.getTime()
    const first = base + Math.ceil((minT - base) / step) * step
    const out: number[] = []
    for (let t = first; t <= maxT; t += step) out.push(t)
    return out.length >= 2 ? out : undefined
  }
  const daySteps = [1, 2, 3, 5, 7, 14, 15, 30]
  const days = span / 86400_000
  const stepDays = daySteps.find((d) => days / d <= maxTicks) ?? 30
  const cursor = new Date(minT)
  cursor.setHours(0, 0, 0, 0)
  if (cursor.getTime() < minT) cursor.setDate(cursor.getDate() + 1)
  const out: number[] = []
  while (cursor.getTime() <= maxT) {
    out.push(cursor.getTime())
    cursor.setDate(cursor.getDate() + stepDays)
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
export function resolveTimeXAxis(timestamps: readonly number[], scope: ReportScope): TimeXAxis {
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
    return { domain: [first, last], ticks: cleanTimeTicks(first, last), span }
  }
  let minT = Number.isFinite(scope.start) ? Math.min(scope.start, first) : first
  let maxT = Number.isFinite(scope.end) ? Math.max(scope.end, first) : first
  if (maxT <= minT) {
    const pad = 12 * 3600_000
    minT = first - pad
    maxT = first + pad
  }
  const span = maxT - minT
  return { domain: [minT, maxT], ticks: cleanTimeTicks(minT, maxT) ?? [first], span }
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
