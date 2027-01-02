// Alert rules, incidents and uptime monitors for VITE_MOCK=1, following the backend contract
// (feat/alerts-uptime). Switches, persisted per tab like the other mock flags:
//   ?alerts=empty → no incidents yet; ?alerts=error → every alerts endpoint answers 500
//   ?uptime=empty → no monitors;      ?uptime=error → every uptime endpoint answers 500
// Loading states: localStorage berth.mockDelay (ms) slows every mock response.
import type { AlertIncident, AlertKindInfo, AlertRule, MonitorInput, UptimeBucket, UptimeCheck, UptimeMonitor } from '@/lib/alerts'
import { domains, environments, nodes, orgs, projects, services } from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Hooks = {
  on: (method: string, pattern: string, h: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  role: () => string
  flag: (name: string, fallback: string) => string
  /** Fixed clock for tests. */
  now?: () => number
}

const KINDS: AlertKindInfo[] = [
  { kind: 'crash_loop', event: 'container.crash_loop', threshold: { min: 1, max: 100, default: 3, integer: true, unit: 'count' }, window: { min: 60, max: 3600, default: 300, integer: true }, min_requests: null, default_enabled: true, scopable: true },
  { kind: 'oom', event: 'container.oom', threshold: null, window: { min: 60, max: 86400, default: 600, integer: true }, min_requests: null, default_enabled: true, scopable: true },
  { kind: 'health_check', event: 'service.health_failing', threshold: null, window: { min: 60, max: 7200, default: 180, integer: true }, min_requests: null, default_enabled: true, scopable: true },
  { kind: 'edge_no_backend', event: 'service.edge_no_backend', threshold: null, window: { min: 15, max: 3600, default: 30, step: 15, integer: true }, min_requests: null, default_enabled: true, scopable: true },
  { kind: 'uptime', event: 'uptime.down', threshold: null, window: null, min_requests: null, default_enabled: true, scopable: true },
  { kind: 'http_5xx', event: 'service.http_errors', threshold: { min: 0.1, max: 100, default: 5, integer: false, unit: 'percent' }, window: { min: 60, max: 3600, default: 300, integer: true }, min_requests: { min: 1, max: 1_000_000, default: 100 }, default_enabled: false, scopable: true },
  { kind: 'waf_ban', event: 'service.waf_ban', threshold: { min: 1, max: 1000, default: 1, integer: true, unit: 'count' }, window: null, min_requests: null, default_enabled: true, scopable: true },
  { kind: 'cpu', event: 'service.cpu_high', threshold: { min: 1, max: 100, default: 90, integer: false, unit: 'percent' }, window: { min: 120, max: 7200, default: 600, integer: true }, min_requests: null, default_enabled: false, scopable: true },
  { kind: 'memory', event: 'service.memory_high', threshold: { min: 1, max: 100, default: 90, integer: false, unit: 'percent' }, window: { min: 120, max: 7200, default: 600, integer: true }, min_requests: null, default_enabled: false, scopable: true },
  { kind: 'otel_error_rate', event: 'service.otel_error_rate', threshold: { min: 0.1, max: 100, default: 5, integer: false, unit: 'percent' }, window: { min: 60, max: 3600, default: 300, integer: true }, min_requests: { min: 1, max: 1_000_000, default: 20 }, default_enabled: false, scopable: true },
  { kind: 'otel_p95_latency', event: 'service.otel_p95_latency', threshold: { min: 50, max: 60000, default: 1000, integer: false, unit: 'ms' }, window: { min: 60, max: 3600, default: 300, integer: true }, min_requests: { min: 1, max: 1_000_000, default: 20 }, default_enabled: false, scopable: true },
  { kind: 'otel_dropped', event: 'service.otel_dropped', threshold: { min: 1, max: 1_000_000, default: 10, integer: true, unit: 'count' }, window: { min: 60, max: 3600, default: 300, integer: true }, min_requests: null, default_enabled: false, scopable: true },
  { kind: 'error_new', event: 'service.error_new', threshold: null, window: { min: 60, max: 86400, default: 300, integer: true }, min_requests: null, default_enabled: false, scopable: true },
  { kind: 'error_spike', event: 'service.error_spike', threshold: { min: 1, max: 1_000_000, default: 50, integer: true, unit: 'count' }, window: { min: 60, max: 3600, default: 300, integer: true }, min_requests: null, default_enabled: false, scopable: true },
  { kind: 'node_disk', event: 'node.disk_high', threshold: { min: 1, max: 99, default: 90, integer: false, unit: 'percent' }, window: null, min_requests: null, default_enabled: false, scopable: false },
  { kind: 'node_offline', event: 'node.unreachable', threshold: null, window: { min: 15, max: 3600, default: 30, step: 15, integer: true }, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'node_flapping', event: 'node.flapping', threshold: { min: 2, max: 100, default: 3, integer: true, unit: 'count' }, window: { min: 600, max: 604800, default: 86400, integer: true }, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'mesh_control_down', event: 'mesh.control_down', threshold: null, window: { min: 60, max: 3600, default: 120, integer: true }, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'mesh_version_conflict', event: 'mesh.version_conflict', threshold: null, window: null, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'mesh_cert_expiring', event: 'mesh.cert_expiring', threshold: { min: 1, max: 60, default: 14, integer: true, unit: 'days' }, window: null, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'mesh_api_key_expiring', event: 'mesh.api_key_expiring', threshold: { min: 1, max: 60, default: 14, integer: true, unit: 'days' }, window: null, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'mesh_upgrade_failed', event: 'mesh.upgrade_failed', threshold: null, window: null, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'storage_member_offline', event: 'storage.member_offline', threshold: null, window: { min: 60, max: 3600, default: 300, integer: true }, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'storage_no_quorum', event: 'storage.no_quorum', threshold: null, window: { min: 60, max: 3600, default: 60, integer: true }, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'storage_no_leader', event: 'storage.no_leader', threshold: null, window: { min: 60, max: 3600, default: 120, integer: true }, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'storage_repair', event: 'storage.repair_unrecoverable', threshold: null, window: { min: 60, max: 86400, default: 600, integer: true }, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'storage_disk', event: 'storage.disk_low', threshold: { min: 1, max: 50, default: 10, integer: false, unit: 'percent' }, window: { min: 60, max: 3600, default: 300, integer: true }, min_requests: null, default_enabled: true, scopable: false },
  { kind: 'storage_amplification', event: 'storage.amplification', threshold: { min: 10, max: 1000, default: 50, integer: false, unit: 'percent' }, window: { min: 300, max: 86400, default: 1800, integer: true }, min_requests: null, default_enabled: false, scopable: false },
]

// Node and mesh rules: only the platform admin team's org has them.
const PLATFORM_ONLY = new Set(['node_disk', 'node_offline', 'node_flapping', 'mesh_control_down', 'mesh_version_conflict', 'mesh_cert_expiring', 'mesh_api_key_expiring', 'mesh_upgrade_failed'])

// Hosts the mock "resolves" to private addresses, like the panel's outbound guard.
const PRIVATE_HOST = /^(localhost|.*\.local|.*\.internal|metadata\.google\.internal|10\.\d+\.\d+\.\d+|127\.\d+\.\d+\.\d+|192\.168\.\d+\.\d+|172\.(1[6-9]|2\d|3[01])\.\d+\.\d+|169\.254\.\d+\.\d+|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.\d+\.\d+|\[?::1\]?|\[?f[cd][0-9a-f]*:.*)$/i

export function installAlertsMock({ on, json, err, role, flag, now = Date.now }: Hooks) {
  const alertsMode = flag('alerts', 'default')
  const uptimeMode = flag('uptime', 'default')
  const iso = (msAgo: number) => new Date(now() - msAgo).toISOString()
  const MIN = 60_000
  const HOUR = 60 * MIN
  let seq = 1
  const rid = (p: string) => `${p}_${(seq++).toString(36).padStart(4, '0')}mk`
  const platformOrg = orgs[0]?.id
  const kindsOf = (org: string) => KINDS.filter((k) => !PLATFORM_ONLY.has(k.kind) || org === platformOrg)
  const info = (kind: string) => KINDS.find((k) => k.kind === kind)

  // ---------- rules ----------
  const rules = new Map<string, AlertRule[]>()
  const rule = (kind: string, patch: Partial<AlertRule> = {}): AlertRule => {
    const k = info(kind)!
    return {
      id: rid('alr'), kind, event: k.event, project_id: '', service_id: '', environment_id: '',
      enabled: k.default_enabled, builtin: false, threshold: k.threshold?.default ?? 0, window_seconds: k.window?.default ?? 0,
      min_requests: k.min_requests?.default ?? 0, repeat_seconds: 0, created_at: iso(30 * 24 * HOUR), updated_at: iso(30 * 24 * HOUR), ...patch,
    }
  }
  // Defaults are created on first read, as the API does.
  const rulesOf = (org: string) => {
    let list = rules.get(org)
    if (!list) {
      list = kindsOf(org).map((k) => rule(k.kind, { builtin: true }))
      if (org === 'org_harbor') {
        list.find((r) => r.kind === 'http_5xx')!.enabled = true
        list.find((r) => r.kind === 'crash_loop')!.repeat_seconds = 3600
        list.push(
          rule('cpu', { service_id: 'svc_api', enabled: true, threshold: 75, created_at: iso(5 * 24 * HOUR) }),
          rule('crash_loop', { service_id: 'svc_worker', environment_id: 'env_shop_prod', enabled: false, created_at: iso(3 * 24 * HOUR) }),
          rule('http_5xx', { project_id: 'prj_blog', threshold: 2, window_seconds: 600, min_requests: 50, repeat_seconds: 4 * 3600, created_at: iso(4 * 24 * HOUR) }),
          rule('health_check', { service_id: 'svc_web', environment_id: 'env_shop_pr42', window_seconds: 300, created_at: iso(24 * HOUR) }),
        )
      }
      rules.set(org, list)
    }
    return list
  }
  const order = (list: AlertRule[]) => {
    const idx = (k: string) => KINDS.findIndex((x) => x.kind === k)
    return [...list].sort((a, b) => idx(a.kind) - idx(b.kind) || Number(b.builtin) - Number(a.builtin))
  }

  // Shared parameter validation for POST/PATCH; returns an error response or null.
  const checkParams = (kind: string, b: any) => {
    const k = info(kind)!
    const num = (v: unknown) => typeof v === 'number' && Number.isFinite(v)
    if (b.threshold !== undefined) {
      if (!k.threshold) return err(422, 'invalid', `${kind} has no threshold`, 'threshold')
      if (!num(b.threshold) || b.threshold < k.threshold.min || b.threshold > k.threshold.max || (k.threshold.integer && !Number.isInteger(b.threshold)))
        return err(422, 'invalid', `threshold must be ${k.threshold.min}–${k.threshold.max}`, 'threshold')
    }
    if (b.window_seconds !== undefined) {
      if (!k.window) return err(422, 'invalid', `${kind} has no window`, 'window_seconds')
      if (!num(b.window_seconds) || b.window_seconds % (k.window.step ?? 60) !== 0 || b.window_seconds < k.window.min || b.window_seconds > k.window.max)
        return err(422, 'invalid', `window_seconds must be a multiple of ${k.window.step ?? 60} within ${k.window.min}–${k.window.max}`, 'window_seconds')
    }
    if (b.min_requests !== undefined) {
      if (!k.min_requests) return err(422, 'invalid', `${kind} has no min_requests`, 'min_requests')
      if (!Number.isInteger(b.min_requests) || b.min_requests < k.min_requests.min || b.min_requests > k.min_requests.max)
        return err(422, 'invalid', 'min_requests out of range', 'min_requests')
    }
    if (b.repeat_seconds !== undefined && b.repeat_seconds !== 0 && (!Number.isInteger(b.repeat_seconds) || b.repeat_seconds < 300 || b.repeat_seconds > 604800))
      return err(422, 'invalid', 'repeat_seconds must be 0 or 300–604800', 'repeat_seconds')
    return null
  }
  const alertsGuard = () => (alertsMode === 'error' ? err(500, 'internal', 'alerts store unavailable') : null)

  on('GET', '/orgs/:org/alerts/kinds', (m) => alertsGuard() ?? json(200, { items: kindsOf(m[1]!) }))
  on('GET', '/orgs/:org/alerts/rules', (m) => alertsGuard() ?? json(200, { items: order(rulesOf(m[1]!)), next: '' }))
  on('POST', '/orgs/:org/alerts/rules', (m, b) => {
    const guard = alertsGuard()
    if (guard) return guard
    if (role() !== 'owner') return err(403, 'forbidden', 'owner role required')
    const org = m[1]!
    const k = kindsOf(org).find((x) => x.kind === b?.kind)
    if (!k) return err(422, 'invalid', 'unknown kind', 'kind')
    if (!k.scopable) return err(422, 'invalid', `${k.kind} rules are org-wide only`, 'kind')
    if (!b.project_id && !b.service_id) return err(422, 'invalid', 'give a project_id or a service_id', 'service_id')
    if (b.environment_id && !b.service_id) return err(422, 'invalid', 'an environment needs a service', 'environment_id')
    if (b.project_id && !projects.some((p) => p.id === b.project_id && p.org_id === org)) return err(404, 'not_found', 'project not found')
    const svc = b.service_id ? services.find((s) => s.id === b.service_id && s.org_id === org) : undefined
    if (b.service_id && !svc) return err(404, 'not_found', 'service not found')
    if (b.environment_id && !environments.some((e) => e.id === b.environment_id && e.project_id === svc!.project_id)) return err(404, 'not_found', 'environment not found')
    const list = rulesOf(org)
    if (list.length >= 200) return err(422, 'invalid', 'at most 200 rules', 'kind')
    const scope = { project_id: b.service_id ? '' : b.project_id ?? '', service_id: b.service_id ?? '', environment_id: b.environment_id ?? '' }
    if (list.some((r) => r.kind === k.kind && r.project_id === scope.project_id && r.service_id === scope.service_id && r.environment_id === scope.environment_id))
      return err(422, 'invalid', 'a rule of this kind already exists for this scope', 'service_id')
    const bad = checkParams(k.kind, b)
    if (bad) return bad
    const base = list.find((r) => r.kind === k.kind && r.builtin)!
    const created = rule(k.kind, {
      ...scope, enabled: b.enabled ?? true,
      threshold: b.threshold ?? base.threshold, window_seconds: b.window_seconds ?? base.window_seconds,
      min_requests: b.min_requests ?? base.min_requests, repeat_seconds: b.repeat_seconds ?? base.repeat_seconds,
      created_at: iso(0), updated_at: iso(0),
    })
    list.push(created)
    return json(201, created)
  })
  on('PATCH', '/orgs/:org/alerts/rules/:rule', (m, b) => {
    const guard = alertsGuard()
    if (guard) return guard
    if (role() !== 'owner') return err(403, 'forbidden', 'owner role required')
    const r = rulesOf(m[1]!).find((x) => x.id === m[2])
    if (!r) return err(404, 'not_found', 'rule not found')
    if (b?.kind !== undefined && b.kind !== r.kind) return err(422, 'invalid', 'kind and scope cannot change', 'kind')
    const bad = checkParams(r.kind, b ?? {})
    if (bad) return bad
    for (const key of ['enabled', 'threshold', 'window_seconds', 'min_requests', 'repeat_seconds'] as const) if (b[key] !== undefined) (r as any)[key] = b[key]
    r.updated_at = iso(0)
    return json(200, r)
  })
  on('DELETE', '/orgs/:org/alerts/rules/:rule', (m) => {
    const guard = alertsGuard()
    if (guard) return guard
    if (role() !== 'owner') return err(403, 'forbidden', 'owner role required')
    const list = rulesOf(m[1]!)
    const i = list.findIndex((x) => x.id === m[2])
    if (i < 0) return err(404, 'not_found', 'rule not found')
    if (list[i]!.builtin) return err(409, 'conflict', 'default rules cannot be deleted; disable them instead')
    list.splice(i, 1)
    return json(204, undefined)
  })

  // ---------- incidents ----------
  const ruleOf = (kind: string) => rulesOf('org_harbor').find((r) => r.kind === kind && r.builtin)!.id
  const inc = (kind: string, minsAgo: number, lastedMin: number | null, value: number, threshold: number, target: Partial<AlertIncident> & { target_name: string }): AlertIncident => ({
    id: rid('inc'), rule_id: ruleOf(kind), kind, event: info(kind)!.event, state: lastedMin === null ? 'firing' : 'resolved',
    started_at: iso(minsAgo * MIN), resolved_at: lastedMin === null ? null : iso((minsAgo - lastedMin) * MIN), value, threshold, ...target,
  })
  const svcTarget = (svc: string, env = 'env_shop_prod') => {
    const s = services.find((x) => x.id === svc)!
    const p = projects.find((x) => x.id === s.project_id)!
    const e = environments.find((x) => x.id === env)!
    return { target_name: `${p.name} / ${s.name} (${e.name})`, project_id: p.id, service_id: s.id, environment_id: e.id }
  }
  const incidents: AlertIncident[] = alertsMode === 'empty' ? [] : [
    inc('crash_loop', 12, null, 5, 3, svcTarget('svc_worker')),
    inc('uptime', 9, null, 4, 3, { target_name: 'api · api.harbor.dev', monitor_id: 'upm_api', service_id: 'svc_api', environment_id: 'env_shop_prod', project_id: 'prj_shop' }),
    inc('cpu', 34, null, 92.4, 75, svcTarget('svc_api')),
    inc('oom', 140, 10, 1, 0, svcTarget('svc_api')),
    inc('http_5xx', 60 * 20, 25, 7.42, 5, svcTarget('svc_web')),
    inc('health_check', 60 * 30, 6, 240, 0, svcTarget('svc_web', 'env_shop_pr42')),
    inc('node_disk', 60 * 50, 180, 93.1, 90, { target_name: nodes.find((n) => n.id === 'node_tokyo2')?.name ?? 'tokyo-2', node_id: 'node_tokyo2' }),
    inc('memory', 60 * 70, 45, 95.8, 90, svcTarget('svc_blog', 'env_blog_prod')),
    inc('storage_member_offline', 25, null, 0, 0, { target_name: 'Internal tools / hk-2', project_id: 'prj_internal', node_id: 'node_cl_hk2' }),
    inc('node_flapping', 60 * 9, null, 14, 3, { target_name: nodes.find((n) => n.id === 'node_tokyo2')?.name ?? 'tokyo-2', node_id: 'node_tokyo2', evidence_at: iso(5 * HOUR) }),
    inc('storage_disk', 60 * 3, 40, 6.2, 10, { target_name: 'Internal tools / hk-3', project_id: 'prj_internal', node_id: 'node_cl_hk3' }),
    // Older history, enough for a second page.
    ...Array.from({ length: 52 }, (_, i) =>
      inc(i % 3 === 0 ? 'crash_loop' : i % 3 === 1 ? 'uptime' : 'http_5xx', 60 * (80 + i * 11), 4 + (i % 7) * 3, i % 3 === 1 ? 3 : i % 3 === 0 ? 4 : 6.1, i % 3 === 2 ? 5 : 3,
        i % 3 === 1 ? { target_name: 'web · shop.harbor.dev', monitor_id: 'upm_shop', service_id: 'svc_web', environment_id: 'env_shop_prod', project_id: 'prj_shop' } : svcTarget(i % 2 ? 'svc_web' : 'svc_api')),
    ),
  ]
  on('GET', '/orgs/:org/alerts/incidents', (m, _b, url) => {
    const guard = alertsGuard()
    if (guard) return guard
    if (m[1] !== 'org_harbor') return json(200, { items: [], next: '' })
    const state = url.searchParams.get('state') ?? ''
    if (state && !['firing', 'acknowledged', 'resolved'].includes(state)) return err(422, 'invalid', 'state must be firing, acknowledged or resolved', 'state')
    const limit = Number(url.searchParams.get('limit') ?? 50)
    if (!Number.isInteger(limit) || limit < 1 || limit > 200) return err(422, 'invalid', 'limit must be 1–200', 'limit')
    const before = url.searchParams.get('before')
    const sorted = incidents
      .filter((i) => !state || i.state === state)
      .filter((i) => !before || i.started_at < before)
      .sort((a, b) => b.started_at.localeCompare(a.started_at))
    const page = sorted.slice(0, limit)
    return json(200, { items: page, next: sorted.length > limit ? page[page.length - 1]!.started_at : '' })
  })
  on('POST', '/orgs/:org/alerts/incidents/:incident/acknowledge', (m) => {
    const guard = alertsGuard()
    if (guard) return guard
    if (role() !== 'owner' && role() !== 'member') return err(403, 'forbidden', 'viewers cannot manage monitors or alert silences')
    const i = m[1] === 'org_harbor' ? incidents.find((x) => x.id === m[2]) : undefined
    if (!i) return err(404, 'not_found', 'alert incident not found')
    if (i.acknowledgement && !i.acknowledgement.reopened_at) return json(200, i)
    if (i.state === 'resolved') return err(409, 'conflict', 'the incident has already ended')
    i.state = 'acknowledged'
    i.acknowledgement = { user_id: 'usr_lin', user_name: '林小舟', at: iso(0) }
    return json(200, i)
  })

  // ---------- monitors ----------
  const BUCKET = 30 * MIN
  const series = (pattern: (i: number) => { total: number; ok: number; ms: number } | null): UptimeBucket[] => {
    const end = Math.floor(now() / BUCKET) * BUCKET
    const out: UptimeBucket[] = []
    for (let i = 0; i < 48; i++) {
      const p = pattern(i)
      if (p) out.push({ at: new Date(end - (47 - i) * BUCKET).toISOString(), total: p.total, ok: p.ok, avg_latency_ms: p.ok ? p.ms : 0 })
    }
    return out
  }
  const checks = (m: UptimeMonitor, failLast: number, failClass: UptimeCheck['error_class'], base: number): UptimeCheck[] =>
    Array.from({ length: 50 }, (_, i) => {
      const ok = i >= failLast
      return {
        at: iso(i * m.interval_seconds * 1000 + 3000),
        ok,
        status_code: ok ? 200 : failClass === 'status' ? 503 : 0,
        latency_ms: ok ? base + ((i * 37) % 60) : failClass === 'timeout' ? m.timeout_seconds * 1000 : 40,
        error_class: ok ? '' : failClass,
      }
    })
  const monitor = (p: Partial<UptimeMonitor> & { id: string; name: string; url: string }): UptimeMonitor => ({
    method: 'GET', interval_seconds: 60, timeout_seconds: 10, status_min: 200, status_max: 399, keyword: '', failures_before_alert: 3,
    enabled: true, status: 'up', consecutive_failures: 0, last_checked_at: iso(20_000), last_status_code: 200, last_latency_ms: 120,
    last_error: '', uptime_24h: 100, uptime_7d: 100, avg_latency_ms_24h: 120, series: [], created_at: iso(10 * 24 * HOUR), updated_at: iso(2 * 24 * HOUR), ...p,
  })
  const monitors: UptimeMonitor[] = uptimeMode === 'empty' ? [] : [
    monitor({ id: 'upm_api', name: 'api · api.harbor.dev', url: 'https://api.harbor.dev/health', service_id: 'svc_api', environment_id: 'env_shop_prod', keyword: '"ok":true',
      status: 'down', consecutive_failures: 4, last_status_code: 0, last_latency_ms: 85, last_error: 'tls', uptime_24h: 96.52, uptime_7d: 99.48, avg_latency_ms_24h: 212,
      series: series((i) => (i >= 46 ? { total: 30, ok: i === 46 ? 22 : 0, ms: 230 } : { total: 30, ok: 30, ms: 190 + ((i * 13) % 50) })) }),
    monitor({ id: 'upm_status', name: 'Status page', url: 'https://status.harbor.dev/', method: 'HEAD', interval_seconds: 300, timeout_seconds: 5,
      enabled: false, status: 'paused', last_checked_at: iso(3 * 24 * HOUR), uptime_24h: null, uptime_7d: 100, avg_latency_ms_24h: null, series: [] }),
    monitor({ id: 'upm_docs', name: 'docs.harbor.dev', url: 'https://docs.harbor.dev/', status: 'pending', last_checked_at: null, last_status_code: 0, last_latency_ms: 0,
      uptime_24h: null, uptime_7d: null, avg_latency_ms_24h: null, series: [], created_at: iso(2_000) }),
    monitor({ id: 'upm_blog', name: 'site · site-production', url: 'https://site-production.harbor.berth.example.com/', service_id: 'svc_blog', environment_id: 'env_blog_prod',
      interval_seconds: 30, timeout_seconds: 5, status: 'degraded', consecutive_failures: 1, last_status_code: 0, last_latency_ms: 5000, last_error: 'timeout',
      uptime_24h: 99.13, uptime_7d: 99.82, avg_latency_ms_24h: 340, series: series((i) => (i % 9 === 4 ? { total: 60, ok: 57, ms: 420 } : { total: 60, ok: 60, ms: 300 + ((i * 29) % 90) })) }),
    monitor({ id: 'upm_shop', name: 'web · shop.harbor.dev', url: 'https://shop.harbor.dev/', service_id: 'svc_web', environment_id: 'env_shop_prod',
      uptime_24h: 99.95, uptime_7d: 99.99, avg_latency_ms_24h: 96, last_latency_ms: 88,
      series: series((i) => (i < 6 ? null : { total: 30, ok: i === 20 ? 29 : 30, ms: 80 + ((i * 17) % 40) })) }),
  ]
  const details: Record<string, UptimeCheck[]> = {}
  const detail = (m: UptimeMonitor): UptimeCheck[] => {
    if (!details[m.id]) {
      if (m.status === 'pending') details[m.id] = []
      else if (m.status === 'down') details[m.id] = checks(m, m.consecutive_failures, m.last_error || 'error', 180)
      else if (m.status === 'degraded') details[m.id] = checks(m, m.consecutive_failures, m.last_error || 'error', 300)
      else details[m.id] = checks(m, 0, '', m.last_latency_ms || 100)
    }
    return details[m.id]!
  }
  // A new monitor gets its first check ~5 s after creation, like the real prober.
  const settle = (m: UptimeMonitor) => {
    if (m.status !== 'pending' || !m.enabled || now() - Date.parse(m.created_at) < 5000) return
    const blocked = m.url.includes('blocked-after-redirect')
    Object.assign(m, {
      status: blocked ? 'degraded' : 'up', consecutive_failures: blocked ? 1 : 0, last_checked_at: iso(0), last_status_code: blocked ? 0 : 200,
      last_latency_ms: 140, last_error: blocked ? 'blocked' : '', uptime_24h: blocked ? 0 : 100, uptime_7d: blocked ? 0 : 100, avg_latency_ms_24h: blocked ? null : 140,
      series: series((i) => (i === 47 ? { total: 1, ok: blocked ? 0 : 1, ms: 140 } : null)),
    })
    details[m.id] = [{ at: iso(0), ok: !blocked, status_code: blocked ? 0 : 200, latency_ms: 140, error_class: blocked ? 'blocked' : '' }]
  }
  const sorted = () => [...monitors].sort((a, b) => a.name.localeCompare(b.name))
  const listView = (m: UptimeMonitor) => {
    settle(m)
    const { checks: _c, ...rest } = m
    return rest
  }
  const uptimeGuard = () => (uptimeMode === 'error' ? err(500, 'internal', 'uptime store unavailable') : null)
  const canWrite = () => role() === 'owner' || role() === 'member'

  // Validation as the contract lists it; returns the normalized fields or an error response.
  const validate = (b: MonitorInput, current?: UptimeMonitor): Response | Partial<UptimeMonitor> => {
    const out: Partial<UptimeMonitor> = {}
    if (b.url !== undefined || !current) {
      const raw = typeof b.url === 'string' ? b.url.trim() : ''
      if (!raw) return err(422, 'invalid', 'url is required', 'url')
      if (raw.length > 2048) return err(422, 'invalid', 'url is longer than 2048 characters', 'url')
      let u: URL
      try {
        u = new URL(raw)
      } catch {
        return err(422, 'invalid', 'url must be an absolute http(s) URL', 'url')
      }
      if (u.protocol !== 'http:' && u.protocol !== 'https:') return err(422, 'invalid', 'url must be an absolute http(s) URL', 'url')
      if (u.username || u.password) return err(422, 'invalid', 'url must not contain credentials', 'url')
      if (PRIVATE_HOST.test(u.hostname)) return err(422, 'invalid', `url resolves to a non-public address (${u.hostname})`, 'url')
      if (monitors.some((m) => m.url === raw && m.id !== current?.id)) return err(422, 'invalid', 'a monitor for this URL already exists', 'url')
      if (!current && monitors.length >= 50) return err(422, 'invalid', 'at most 50 monitors per organization', 'url')
      out.url = raw
      if (!current && !b.name) out.name = u.hostname
    }
    if (b.name !== undefined) {
      if (b.name.length > 100) return err(422, 'invalid', 'name is longer than 100 characters', 'name')
      if (b.name.trim()) out.name = b.name.trim()
    }
    if (b.method !== undefined) {
      if (b.method !== 'GET' && b.method !== 'HEAD') return err(422, 'invalid', 'method must be GET or HEAD', 'method')
      out.method = b.method
    }
    if (b.interval_seconds !== undefined) {
      if (![30, 60, 300].includes(b.interval_seconds)) return err(422, 'invalid', 'interval_seconds must be 30, 60 or 300', 'interval_seconds')
      out.interval_seconds = b.interval_seconds
    }
    const interval = out.interval_seconds ?? current?.interval_seconds ?? 60
    const timeout = b.timeout_seconds ?? current?.timeout_seconds ?? 10
    if (!Number.isInteger(timeout) || timeout < 1 || timeout > 30 || timeout >= interval)
      return err(422, 'invalid', 'timeout_seconds must be 1–30 and shorter than the interval', 'timeout_seconds')
    out.timeout_seconds = timeout
    const min = b.status_min ?? current?.status_min ?? 200
    const max = b.status_max ?? current?.status_max ?? 399
    if (!Number.isInteger(min) || !Number.isInteger(max) || min < 100 || max > 599 || max < 100 || min > 599 || min > max)
      return err(422, 'invalid', 'status range must be within 100–599 with min ≤ max', 'status_min')
    out.status_min = min
    out.status_max = max
    const method = out.method ?? current?.method ?? 'GET'
    const keyword = b.keyword ?? current?.keyword ?? ''
    if (new TextEncoder().encode(keyword).length > 256) return err(422, 'invalid', 'keyword is longer than 256 bytes', 'keyword')
    if (keyword && method === 'HEAD') return err(422, 'invalid', 'keyword needs method GET', 'keyword')
    out.keyword = keyword
    if (b.failures_before_alert !== undefined) {
      if (!Number.isInteger(b.failures_before_alert) || b.failures_before_alert < 1 || b.failures_before_alert > 10)
        return err(422, 'invalid', 'failures_before_alert must be 1–10', 'failures_before_alert')
      out.failures_before_alert = b.failures_before_alert
    }
    if (b.enabled !== undefined) out.enabled = !!b.enabled
    if (b.service_id !== undefined || b.environment_id !== undefined) {
      if (!b.service_id !== !b.environment_id) return err(422, 'invalid', 'service_id and environment_id go together', 'environment_id')
      if (b.service_id) {
        const s = services.find((x) => x.id === b.service_id)
        if (!s || !environments.some((e) => e.id === b.environment_id && e.project_id === s.project_id)) return err(404, 'not_found', 'service or environment not found')
      }
      out.service_id = b.service_id || undefined
      out.environment_id = b.environment_id || undefined
    }
    return out
  }
  const create = (fields: Partial<UptimeMonitor>) => {
    const m = monitor({
      id: rid('upm'), name: fields.name ?? '', url: fields.url ?? '', ...fields, status: fields.enabled === false ? 'paused' : 'pending',
      consecutive_failures: 0, last_checked_at: null, last_status_code: 0, last_latency_ms: 0, last_error: '', uptime_24h: null, uptime_7d: null,
      avg_latency_ms_24h: null, series: [], created_at: iso(0), updated_at: iso(0),
    })
    monitors.push(m)
    return m
  }

  on('GET', '/orgs/:org/uptime/monitors', (m) => uptimeGuard() ?? json(200, { items: m[1] === 'org_harbor' ? sorted().map(listView) : [], next: '' }))
  on('POST', '/orgs/:org/uptime/monitors', (_m, b) => {
    const guard = uptimeGuard()
    if (guard) return guard
    if (!canWrite()) return err(403, 'forbidden', 'member role required')
    const v = validate(b ?? {})
    if (v instanceof Response) return v
    return json(201, create(v))
  })
  const find = (m: RegExpMatchArray) => (m[1] === 'org_harbor' ? monitors.find((x) => x.id === m[2]) : undefined)
  on('GET', '/orgs/:org/uptime/monitors/:monitor', (m) => {
    const guard = uptimeGuard()
    if (guard) return guard
    const mon = find(m)
    if (!mon) return err(404, 'not_found', 'monitor not found')
    settle(mon)
    return json(200, { ...mon, checks: detail(mon) })
  })
  on('PATCH', '/orgs/:org/uptime/monitors/:monitor', (m, b) => {
    const guard = uptimeGuard()
    if (guard) return guard
    if (!canWrite()) return err(403, 'forbidden', 'member role required')
    const mon = find(m)
    if (!mon) return err(404, 'not_found', 'monitor not found')
    const v = validate(b ?? {}, mon)
    if (v instanceof Response) return v
    Object.assign(mon, v, { updated_at: iso(0) })
    if (v.enabled === false) mon.status = 'paused'
    else if (v.enabled === true && mon.status === 'paused') mon.status = mon.last_checked_at ? 'up' : 'pending'
    return json(200, listView(mon))
  })
  on('DELETE', '/orgs/:org/uptime/monitors/:monitor', (m) => {
    const guard = uptimeGuard()
    if (guard) return guard
    if (!canWrite()) return err(403, 'forbidden', 'member role required')
    const i = monitors.findIndex((x) => x.id === m[2])
    if (m[1] !== 'org_harbor' || i < 0) return err(404, 'not_found', 'monitor not found')
    monitors.splice(i, 1)
    delete details[m[2]!]
    return json(204, undefined)
  })
  on('GET', '/orgs/:org/services/:service/uptime', (m, _b, url) => {
    const guard = uptimeGuard()
    if (guard) return guard
    const svc = services.find((s) => s.id === m[2] && s.org_id === m[1])
    if (!svc) return err(404, 'not_found', 'service not found')
    const env = url.searchParams.get('environment') ?? ''
    const hosts = new Set(domains.filter((d) => d.service_id === svc.id && (!env || d.environment_id === env)).map((d) => d.hostname))
    const host = (u: string) => {
      try {
        return new URL(u).hostname
      } catch {
        return ''
      }
    }
    const items = sorted().filter((x) => (x.service_id === svc.id && (!env || x.environment_id === env)) || hosts.has(host(x.url)))
    return json(200, { items: items.map(listView), next: '' })
  })
  on('POST', '/orgs/:org/services/:service/uptime', (m, b) => {
    const guard = uptimeGuard()
    if (guard) return guard
    if (!canWrite()) return err(403, 'forbidden', 'member role required')
    const svc = services.find((s) => s.id === m[2] && s.org_id === m[1])
    const d = domains.find((x) => x.id === b?.domain_id && x.service_id === m[2])
    if (!svc || !d) return err(404, 'not_found', 'domain not found')
    if (environments.find((e) => e.id === d.environment_id)?.kind !== 'production') return err(422, 'invalid', 'only production domains can be monitored this way', 'domain_id')
    const url = `https://${d.hostname}/`
    if (monitors.some((x) => x.url === url)) return err(422, 'invalid', 'a monitor for this URL already exists', 'url')
    return json(201, create({ url, name: `${svc.name} · ${d.hostname}`, service_id: svc.id, environment_id: d.environment_id }))
  })
}
