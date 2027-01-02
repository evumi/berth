// API routes, trusted gateways, event origins and inspection times (docs/WAF.md). The route checks
// mirror internal/core/waf_api_routes.go so a mistake shows before the round trip.

export type WAFRouteMatch = 'exact' | 'segment'
export type WAFRouteScope = 'all' | 'production' | 'previews'
export type WAFAPIRoute = { id?: string; enabled: boolean; scope: WAFRouteScope; service_id?: string; path: string; match: WAFRouteMatch; methods: string[]; content_types?: string[]; body?: '' | 'json'; note?: string }
export type WAFPreviewInput = { api_routes?: WAFAPIRoute[]; kind: 'production' | 'previews'; service_id?: string; method: string; path: string; content_type?: string }
/** by: 'default', 'api_compat', a route's ID, or nothing when refused. */
export type WAFAPIRoutePreview = { method_allowed: boolean; type_allowed: boolean; by?: string; as_json: boolean }
export type WAFObservedRoute = { service_id: string; environment_id: string; method: string; route: string; content_type: string; rules: number[]; events: number; requests: number; last: string; covered: boolean }
export type WAFObservedRoutes = { items: WAFObservedRoute[]; events: number; truncated: boolean }
export type WAFGatewayKey = { id: string; environment_id: string; service_id: string; created_by?: string; created_at: string; key?: string }

export type WAFQuantiles = { p50: number; p95: number; p99: number }
export type WAFBodyCount = { le: number; requests: number; timeouts: number }
export type WAFHealthSummary = { requests: number; timeouts: number; failed_open: number; failed_closed: number; outcomes: Record<string, number>; wait_ms?: WAFQuantiles; run_ms?: WAFQuantiles; total_ms?: WAFQuantiles; bodies: WAFBodyCount[]; sources?: Record<string, number>; gateway?: Record<string, number> }
export type WAFServiceHealth = WAFHealthSummary & { environment_id: string; service_id: string; nodes: (WAFHealthSummary & { node: string })[] }
export type WAFHealthView = { items: WAFServiceHealth[]; window_minutes: number; outcomes: string[]; nodes_without_timings: string[] }
export type WAFEngineStats = { slots: number; in_use: number; waiting: number; abandoned: number; abandoned_total: number; abandoned_ms: number; abandoned_max_ms: number; profiles: number; configuring: boolean; last_configure_ms: number; goroutines: number; heap_bytes: number; gc_cycles: number; gc_pause_ms: number; gc_cpu_percent: number; cpu_seconds: number; cpu_percent: number }

export const WAF_MAX_API_ROUTES = 50
export const WAF_MAX_GATEWAY_KEYS = 2
export const WAF_ROUTE_METHODS = ['GET', 'HEAD', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS'] as const
const DEFAULT_METHODS = ['GET', 'HEAD', 'POST', 'OPTIONS']
const DEFAULT_TYPES = ['application/x-www-form-urlencoded', 'multipart/form-data', 'text/xml', 'application/xml', 'application/soap+xml', 'application/json']
const COMPAT_METHODS = [...DEFAULT_METHODS, 'PUT', 'PATCH', 'DELETE']
const COMPAT_TYPES = [...DEFAULT_TYPES, 'application/merge-patch+json', 'application/json-patch+json', 'application/vnd.api+json', 'application/x-ndjson', 'application/graphql', 'application/octet-stream', 'text/plain']
// Bodies with a format of their own, which cannot be read as JSON.
const PARSED_TYPES = ['application/x-www-form-urlencoded', 'multipart/form-data', 'text/xml', 'application/xml', 'application/soap+xml']
const MEDIA_TYPE = /^[a-z0-9][a-z0-9.+_-]{0,63}\/[a-z0-9][a-z0-9.+_-]{0,63}$/

/** A literal path without its closing slash, or null when it is not one. */
export function normalizeWAFPath(p: string): string | null {
  // eslint-disable-next-line no-control-regex
  if (!p.startsWith('/') || new TextEncoder().encode(p).length > 256 || p.includes('//') || p.includes('..') || /[\\?#%;"\x00-\x1f\x7f]/.test(p)) return null
  return p.length > 1 && p.endsWith('/') ? p.slice(0, -1) : p
}

// A pasted header may carry parameters ("; charset=utf-8"): they are not part of the type.
export const parseContentTypes = (text: string): string[] =>
  [...new Set(text.replace(/;\s*[\w-]+=("[^"]*"|[^\s,;]*)/g, '').split(/[\s,;]+/).map((v) => v.toLowerCase()).filter(Boolean))]

export function normalizeRoute(r: WAFAPIRoute): WAFAPIRoute {
  return { ...r, path: normalizeWAFPath(r.path.trim()) ?? r.path.trim(), methods: [...new Set(r.methods.map((m) => m.toUpperCase()))].sort(), content_types: [...new Set((r.content_types ?? []).map((v) => v.toLowerCase()))].sort(), note: r.note?.trim() }
}

export type RouteErrors = { path?: 'path'; methods?: 'methods'; content_types?: 'type' | 'tooMany' | 'jsonNeedsType' | 'jsonParsed'; note?: 'note' }

export function routeErrors(route: WAFAPIRoute): RouteErrors {
  const r = normalizeRoute(route), out: RouteErrors = {}, types = r.content_types ?? []
  if (normalizeWAFPath(r.path) === null) out.path = 'path'
  if (r.methods.length === 0 || r.methods.some((m) => !(WAF_ROUTE_METHODS as readonly string[]).includes(m))) out.methods = 'methods'
  if (types.some((v) => !MEDIA_TYPE.test(v))) out.content_types = 'type'
  else if (types.length > 10) out.content_types = 'tooMany'
  else if (r.body === 'json' && types.length === 0) out.content_types = 'jsonNeedsType'
  else if (r.body === 'json' && types.some((v) => PARSED_TYPES.includes(v))) out.content_types = 'jsonParsed'
  if (new TextEncoder().encode(r.note ?? '').length > 256) out.note = 'note'
  return out
}

export const blankRoute = (): WAFAPIRoute => ({ enabled: true, scope: 'all', service_id: '', path: '', match: 'exact', methods: ['POST'], content_types: [], body: '', note: '' })

/** A change to the stored routes, made by ID so what others saved stays. */
export type RouteChange = { save: WAFAPIRoute } | { toggle: string; enabled: boolean } | { remove: string }

/** The list with the change applied, or null when the route it is about is gone. */
export function changeRoutes(routes: WAFAPIRoute[], c: RouteChange): WAFAPIRoute[] | null {
  if ('save' in c && !c.save.id) return [...routes, c.save]
  const id = 'save' in c ? c.save.id : 'toggle' in c ? c.toggle : c.remove
  if (!routes.some((r) => r.id === id)) return null
  if ('remove' in c) return routes.filter((r) => r.id !== id)
  // Whether it is on is the switch's to say: an edit must not undo a rollback made meanwhile.
  return routes.map((r) => (r.id !== id ? r : 'toggle' in c ? { ...r, enabled: c.enabled } : { ...c.save, enabled: r.enabled }))
}

export class RouteGoneError extends Error {}

/** Reads the routes just before writing them: the API takes the whole list. */
export async function writeRouteChange<V>(read: () => Promise<WAFAPIRoute[]>, write: (next: WAFAPIRoute[]) => Promise<V>, c: RouteChange): Promise<V> {
  const next = changeRoutes(await read(), c)
  if (!next) throw new RouteGoneError()
  return write(next)
}

/** A route can only name these methods; a PROPFIND or TRACE seen in the log cannot be allowed. */
export const canMakeRoute = (o: WAFObservedRoute) => (WAF_ROUTE_METHODS as readonly string[]).includes(o.method.toUpperCase())

/**
 * A route prefilled from what was seen. A recorded path has IDs taken out (":id", "..."), which a
 * literal route cannot name: it stops before the first one and covers what is below. With nothing
 * left the path stays empty, so nobody opens "/" by accident.
 */
export function routeFromObserved(o: WAFObservedRoute): { route: WAFAPIRoute; cut: boolean } {
  const parts = o.route.split('/')
  const stop = parts.findIndex((s) => s.startsWith(':') || s === '...' || s === '*')
  const cut = stop >= 0
  const path = cut ? parts.slice(0, stop).join('/') : o.route
  const type = MEDIA_TYPE.test(o.content_type) ? o.content_type : ''
  return {
    cut,
    route: {
      ...blankRoute(), path, match: cut ? 'segment' : 'exact', methods: canMakeRoute(o) ? [o.method.toUpperCase()] : [], service_id: o.service_id,
      content_types: type ? [type] : [], body: type === 'text/plain' ? 'json' : '',
    },
  }
}

export function pathMatches(match: string, route: string, path: string): boolean {
  // An exact path is the same with or without a slash at its end.
  if (match === 'exact') return path === route || path === `${route}/`
  if (match === 'segment') {
    if (path.includes('..') || path.includes('//') || /[\\;]/.test(path)) return false
    return path === route || route === '/' || path.startsWith(`${route}/`)
  }
  return path.startsWith(route)
}

/** What the rule set's two allow-lists make of one request (PreviewWAFAPIRoute); used by the mock. */
export function previewRoute(routes: WAFAPIRoute[], apiCompat: boolean, q: WAFPreviewInput): WAFAPIRoutePreview {
  const method = q.method.toUpperCase(), type = (q.content_type ?? '').split(';')[0]!.trim().toLowerCase()
  const methods = apiCompat ? COMPAT_METHODS : DEFAULT_METHODS, types = apiCompat ? COMPAT_TYPES : DEFAULT_TYPES
  let by = apiCompat && (!DEFAULT_METHODS.includes(method) || (type && !DEFAULT_TYPES.includes(type))) ? 'api_compat' : 'default'
  const out = { method_allowed: methods.includes(method), type_allowed: !type || types.includes(type), as_json: type === 'application/json' || (type.startsWith('application/') && type.endsWith('+json')) }
  for (const r of routes) {
    const inScope = r.enabled && !(r.scope === 'production' && q.kind !== 'production') && !(r.scope === 'previews' && q.kind === 'production') && (!r.service_id || r.service_id === (q.service_id ?? ''))
    if (!inScope || !r.methods.includes(method) || !pathMatches(r.match, r.path, q.path)) continue
    const typed = !!type && (r.content_types ?? []).includes(type)
    if (!out.method_allowed || (typed && !out.type_allowed) || (typed && r.body === 'json')) by = r.id ?? ''
    out.method_allowed = true
    if (typed) { out.type_allowed = true; out.as_json = out.as_json || r.body === 'json' }
  }
  return { ...out, by: out.method_allowed && out.type_allowed ? by : '' }
}

// ---------- events ----------

/** Shared and proxy addresses stand for many visitors: nothing may be held against them. */
export const sourceIdentifies = (source: string | undefined) => source !== 'shared' && source !== 'proxy'

export type SourceLabel = 'workers' | 'shared' | 'proxy' | 'gateway' | 'forwarded' | 'cloudflare' | 'direct'

export function sourceLabel(source: string | undefined, ip: string): SourceLabel | undefined {
  // 2a06:98c0:3600::/48 is what every Cloudflare Worker sends.
  if (source === 'shared') return ip.toLowerCase().startsWith('2a06:98c0:3600:') ? 'workers' : 'shared'
  return source === 'proxy' || source === 'gateway' || source === 'forwarded' || source === 'cloudflare' || source === 'direct' ? source : undefined
}

// ---------- inspection time ----------

/** Milliseconds as read: one decimal below 10, whole above. */
export function formatMs(v: number): string {
  return v < 10 ? String(Math.round(v * 10) / 10) : Math.round(v).toLocaleString()
}

export const formatQuantiles = (q: WAFQuantiles | undefined): string => (q ? `${formatMs(q.p50)} / ${formatMs(q.p95)} / ${formatMs(q.p99)} ms` : '—')

const TIMEOUTS = ['queue_timeout', 'engine_wait', 'engine_run', 'reload']
export const isTimeoutOutcome = (o: string) => TIMEOUTS.includes(o)

/** Outcomes that happened, other than a finished inspection, in the order the panel lists them. */
export function outcomeRows(outcomes: Record<string, number>, order: string[]): [string, number][] {
  const keys = [...order, ...Object.keys(outcomes).filter((k) => !order.includes(k))]
  return keys.filter((k) => k !== 'ok' && (outcomes[k] ?? 0) > 0).map((k) => [k, outcomes[k]!])
}

/** The bounds of a body size bucket in KiB: from is the bucket before, to is null in the last one. */
export function bodyRange(bodies: WAFBodyCount[], i: number): { from: number; to: number | null } {
  const prev = i > 0 ? bodies[i - 1]!.le : 0
  return { from: prev / 1024, to: bodies[i]!.le < 0 ? null : bodies[i]!.le / 1024 }
}
