// Mock of API routes, gateway keys and inspection times. Synthetic data, documentation addresses only.
import type { WAFEvent, WAFSettings } from '@/lib/waf'
import { WAF_MAX_API_ROUTES, WAF_MAX_GATEWAY_KEYS, normalizeRoute, previewRoute, routeErrors, type WAFAPIRoute, type WAFBodyCount, type WAFGatewayKey, type WAFHealthSummary, type WAFHealthView, type WAFObservedRoute } from '@/lib/waf-traffic'
import { ago } from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Err = (status: number, code: string, message: string, field?: string) => Response

export const seededRoutes = (): WAFAPIRoute[] => [
  { id: 'wfa_orders', enabled: true, scope: 'all', service_id: 'svc_api', path: '/api/orders', match: 'segment', methods: ['DELETE', 'PATCH', 'PUT'], content_types: ['application/json'], body: '', note: 'Order API' },
  { id: 'wfa_hooks', enabled: false, scope: 'previews', path: '/hooks/import', match: 'exact', methods: ['POST'], content_types: ['application/x-ndjson'], body: '' },
]

/** The routes of a PUT in stored form, or the message the server would refuse them with. */
export function reconcileRoutes(cur: WAFAPIRoute[], input: WAFAPIRoute[]): WAFAPIRoute[] | string {
  if (input.length > WAF_MAX_API_ROUTES) return 'invalid WAF API routes'
  const out: WAFAPIRoute[] = []
  for (const raw of input) {
    const r = normalizeRoute(raw)
    const bad = Object.keys(routeErrors(r))[0]
    if (bad) return `invalid WAF API route ${bad}`
    out.push({ ...r, id: r.id && cur.some((c) => c.id === r.id) ? r.id : `wfa_${Math.random().toString(36).slice(2, 10)}` })
  }
  return out
}

const LE = [0, 1024, 4096, 16384, 65536, -1]
const bodies = (counts: number[], timeouts: number[] = []): WAFBodyCount[] => LE.map((le, i) => ({ le, requests: counts[i] ?? 0, timeouts: timeouts[i] ?? 0 }))

export const nodeTimings = (): WAFHealthSummary => ({
  requests: 12_840, timeouts: 37, failed_open: 41, failed_closed: 0, outcomes: { ok: 12_719, partial: 12, client_canceled: 68, queue_timeout: 9, engine_run: 28, rpc: 4 },
  wait_ms: { p50: 0.4, p95: 3.2, p99: 11 }, run_ms: { p50: 4.1, p95: 18, p99: 42 }, total_ms: { p50: 5.2, p95: 22, p99: 48 }, bodies: bodies([9000, 2400, 900, 430, 90, 20], [4, 3, 5, 9, 10, 6]),
})
export const engineStats = () => ({ slots: 4, in_use: 1, waiting: 0, abandoned: 1, abandoned_total: 12, abandoned_ms: 940, abandoned_max_ms: 310, profiles: 2, configuring: false, last_configure_ms: 820, goroutines: 31, heap_bytes: 71_303_168, gc_cycles: 210, gc_pause_ms: 14, gc_cpu_percent: 1.4, cpu_seconds: 512, cpu_percent: 23 })

function health(project: string, empty: boolean): WAFHealthView {
  const base = { window_minutes: 60, outcomes: ['ok', 'partial', 'client_canceled', 'buffer_full', 'body_timeout', 'queue_full', 'queue_timeout', 'engine_wait', 'engine_run', 'reload', 'rpc', 'profile', 'engine_error', 'no_engine'] }
  if (empty || project !== 'prj_shop') return { ...base, items: [], nodes_without_timings: [] }
  const all = nodeTimings()
  const api: WAFHealthSummary = { ...all, requests: 3_120, timeouts: 2, failed_open: 0, failed_closed: 5, outcomes: { ok: 3_113, engine_wait: 2, body_timeout: 5 }, total_ms: { p50: 7.4, p95: 31, p99: 55 }, bodies: bodies([800, 1500, 600, 200, 20, 0], [0, 0, 1, 1, 0, 0]) }
  return {
    ...base, nodes_without_timings: ['node_tokyo2'],
    items: [
      { ...all, environment_id: 'env_shop_prod', service_id: 'svc_web', nodes: [{ ...all, node: 'node_tokyo1' }] },
      { ...api, environment_id: 'env_shop_prod', service_id: 'svc_api', nodes: [{ ...api, node: 'node_tokyo1' }] },
    ],
  }
}

export function installWAFTrafficMock(
  on: (method: string, path: string, h: Handler) => void,
  deps: { fail: Err; json: (body: unknown, status?: number) => Response; role: () => string; flag: (name: string, fallback: string) => string; settings: (project: string) => WAFSettings; events: (project: string) => WAFEvent[] },
) {
  const { fail, json, role, flag } = deps
  on('POST', '/orgs/:org/projects/:project/waf/api-routes/preview', (m, body) => {
    const s = deps.settings(m[2]!)
    let routes = s.api_routes ?? []
    if (body?.api_routes) {
      routes = (body.api_routes as WAFAPIRoute[]).map(normalizeRoute)
      const bad = routes.map((r) => Object.keys(routeErrors(r))[0]).find(Boolean)
      if (bad) return fail(422, 'invalid_argument', `invalid WAF API route ${bad}`, 'api_routes')
    }
    const path = String(body?.path ?? '').split('?')[0]!
    if (!path.startsWith('/') || !body?.method) return fail(422, 'invalid_argument', 'method and a path starting with / are required', 'request')
    return json(previewRoute(routes, s.api_compat, { kind: body.kind === 'previews' ? 'previews' : 'production', service_id: body.service_id, method: body.method, path, content_type: body.content_type }))
  })
  on('GET', '/orgs/:org/projects/:project/waf/api-routes/observed', (m) => {
    const s = deps.settings(m[2]!)
    // The events the rule set matched for their method or content type alone.
    const seen = deps.events(m[2]!).filter((e) => e.kind === 'protocol' && e.route && e.route !== '*')
    const items: WAFObservedRoute[] = seen.map((e) => {
      const p = previewRoute(s.api_routes ?? [], s.api_compat, { kind: 'production', service_id: e.service_id, method: e.method, path: e.route!, content_type: e.content_type })
      return { service_id: e.service_id, environment_id: e.environment_id, method: e.method, route: e.route!, content_type: e.content_type ?? '', rules: e.matches.map((x) => x.rule_id), events: 1, requests: e.count ?? 1, last: e.at, covered: p.method_allowed && p.type_allowed }
    })
    return json({ items: items.sort((a, b) => b.requests - a.requests), events: seen.length, truncated: false })
  })

  let keys: (WAFGatewayKey & { project: string })[] = []
  const shown = ({ id, environment_id, service_id, created_by, created_at }: WAFGatewayKey): WAFGatewayKey => ({ id, environment_id, service_id, created_by, created_at })
  on('GET', '/orgs/:org/projects/:project/waf/gateway-keys', (m) => json({ items: keys.filter((k) => k.project === m[2]).map(shown) }))
  on('POST', '/orgs/:org/projects/:project/waf/gateway-keys', (m, body) => {
    if (role() === 'viewer') return fail(403, 'forbidden', 'member role required')
    if (keys.filter((k) => k.environment_id === body?.environment_id && k.service_id === body?.service_id).length >= WAF_MAX_GATEWAY_KEYS) return fail(409, 'conflict', 'a service has at most two gateway keys in an environment; delete one first')
    const k = { id: `wgk_${Math.random().toString(36).slice(2, 12)}`, project: m[2]!, environment_id: String(body?.environment_id), service_id: String(body?.service_id), created_by: 'usr_owner', created_at: ago(0) }
    keys = [k, ...keys]
    return json({ ...shown(k), key: `${k.id}.${'fedcba9876543210'.repeat(4)}` }, 201)
  })
  on('DELETE', '/orgs/:org/projects/:project/waf/gateway-keys/:key', (m) => {
    if (role() === 'viewer') return fail(403, 'forbidden', 'member role required')
    if (!keys.some((k) => k.id === m[3] && k.project === m[2])) return fail(404, 'not_found', 'key not found')
    keys = keys.filter((k) => k.id !== m[3])
    return new Response(null, { status: 204 })
  })
  // ?waf-health=empty → nothing was inspected in the last hour.
  on('GET', '/orgs/:org/projects/:project/waf/health', (m) => json(health(m[2]!, flag('waf-health', 'seeded') === 'empty')))
}
