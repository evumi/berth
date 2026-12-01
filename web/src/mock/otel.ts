import * as F from './fixtures'
import {
  isOtelConfigurableService,
  serviceOtelActive,
  validTraceUrlTemplate,
  type OTelDestination,
  type OTelNodeStatus,
  type OTelOrgStorage,
  type OTelPlatformSettings,
  type OTelRedResponse,
  type OTelServiceMapEdge,
  type OTelSpan,
  type OTelTraceDetail,
  type OTelTraceSummary,
} from '@/lib/otel'
import { endpointOrigin } from '@/lib/log-drains'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Hooks = {
  on: (method: string, pattern: string, handler: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  flag: (name: string, fallback: string) => string
}

let platformSettings: OTelPlatformSettings = {
  enabled: true,
  cpu_limit: 1,
  memory_limit_mb: 128,
  retention_days: 90,
  max_storage_mb_per_org: 100,
  grpc_port: 7303,
}

const enabledProjects = new Set<string>(['prj_shop'])

export const otelPluginEnabled = () => platformSettings.enabled
export const otelCapabilityEnabled = (project: string) => enabledProjects.has(project)
export const setOtelCapability = (project: string, on: boolean) => {
  if (on) enabledProjects.add(project)
  else enabledProjects.delete(project)
}

interface StoredDestination extends OTelDestination {
  /** Secret header values kept only in mock memory — never returned by list/get/update. */
  _secretHeaders: Record<string, string>
}

let destSeq = 1
const destinationsByOrg = new Map<string, StoredDestination[]>()

function seedDestinations(org: string): StoredDestination[] {
  let list = destinationsByOrg.get(org)
  if (list) return list
  if (org === 'org_harbor') {
    list = [
      {
        id: 'otd_axiom_prod',
        name: 'Axiom EU',
        target_type: 'external',
        protocol: 'http',
        endpoint: 'https://api.axiom.co/v1',
        headers: [{ name: 'Authorization', last4: '9f4a' }],
        signals: ['traces', 'metrics'],
        project_ids: [],
        include_previews: false,
        trace_url_template: 'https://app.axiom.co/harbor/traces/{trace_id}',
        enabled: true,
        created_at: F.ago(60 * 24 * 12),
        updated_at: F.ago(180),
        status: {
          last_success_at: F.ago(2),
          traces_sent: 184_210,
          metrics_sent: 42_900,
          logs_sent: 0,
          dropped: 0,
          failed: 2,
          queued: 0,
        },
        _secretHeaders: { Authorization: 'Bearer xaat-mock-9f4a' },
      },
    ]
  } else {
    list = []
  }
  destinationsByOrg.set(org, list)
  return list
}

function publicDest(d: StoredDestination): OTelDestination {
  const { _secretHeaders: _, ...rest } = d
  return rest
}

function orgStorageFor(orgId: string): OTelOrgStorage {
  const org = F.orgs.find((o) => o.id === orgId)
  const slug = org?.slug ?? orgId
  const maxBytes = platformSettings.max_storage_mb_per_org * 1024 * 1024
  if (orgId === 'org_harbor') {
    const traces = Math.round(21.4 * 1024 * 1024)
    const metrics = Math.round(3.2 * 1024 * 1024)
    return {
      org_id: orgId,
      org_slug: slug,
      traces_bytes: traces,
      metrics_bytes: metrics,
      total_bytes: traces + metrics,
      max_bytes: maxBytes,
      retention_days: platformSettings.retention_days,
      trace_count: 14_820,
      oldest_trace_at: F.ago(60 * 24 * 42),
    }
  }
  return {
    org_id: orgId,
    org_slug: slug,
    traces_bytes: 0,
    metrics_bytes: 0,
    total_bytes: 0,
    max_bytes: maxBytes,
    retention_days: platformSettings.retention_days,
    trace_count: 0,
  }
}

function mockNodes(): OTelNodeStatus[] {
  if (!platformSettings.enabled) return []
  return F.nodes
    .filter((n) => n.worker)
    .map((n, i) => ({
      node: n.id,
      state: n.status === 'online' ? 'running' : 'stopped',
      version: n.version,
      rss_bytes: (54 + i * 11) * 1024 * 1024,
      isolated: true,
      grpc_port: platformSettings.grpc_port || 0,
      edge_tracing: i === 0,
      spans_in: 128_400 + i * 31_200,
      metrics_in: 32_100 + i * 7_400,
      logs_in: 14_900 + i * 2_800,
      dropped: i === 0 ? 0 : 12,
      rate_limited: 0,
      batches_sent: 4_820 + i * 910,
      batches_failed: i === 0 ? 0 : 1,
    }))
}

interface MockTraceRecord {
  summary: OTelTraceSummary
  detail: OTelTraceDetail
}

function buildMockTraces(): MockTraceRecord[] {
  const baseNs = Date.now() * 1e6
  const make = (
    id: number,
    traceId: string,
    minsAgo: number,
    svcId: string,
    svcName: string,
    op: string,
    method: string,
    route: string,
    httpStatus: number,
    status: 'ok' | 'error',
    durationMs: number,
    spans: OTelSpan[],
    errType?: string,
    errMsg?: string,
  ): MockTraceRecord => {
    const startedAt = new Date(Date.now() - minsAgo * 60_000).toISOString()
    const errorCount = spans.filter((s) => s.status === 'error').length
    const services = Array.from(new Set(spans.map((s) => s.service_name)))
    return {
      summary: {
        id,
        trace_id: traceId,
        service_id: svcId,
        service_name: svcName,
        environment_id: 'env_shop_prod',
        root_span_name: op,
        operation: op,
        http_method: method,
        http_route: route,
        http_status: httpStatus,
        status,
        started_at: startedAt,
        duration_ms: durationMs,
        span_count: spans.length,
        error_count: errorCount,
        error_span_count: errorCount,
        ...(errType ? { error_type: errType } : {}),
        ...(errMsg ? { error_message: errMsg } : {}),
      },
      detail: {
        trace_id: traceId,
        started_at: startedAt,
        duration_ms: durationMs,
        status,
        span_count: spans.length,
        error_count: errorCount,
        services,
        spans,
      },
    }
  }

  const t1Start = baseNs - 4 * 60_000 * 1e6
  const t1 = make(
    1005,
    '4bf92f3577b34da6a3ce929d0e0e4736',
    4,
    'svc_web',
    'web',
    'POST /checkout',
    'POST',
    '/checkout',
    502,
    'error',
    842,
    [
      {
        trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
        span_id: 'a100000000000001',
        service_id: 'svc_web',
        service_name: 'web',
        environment_id: 'env_shop_prod',
        name: 'POST /checkout',
        kind: 'server',
        start_unix_ns: t1Start,
        duration_ms: 842,
        status: 'error',
        status_message: 'upstream payment timeout',
        attributes: { 'http.request.method': 'POST', 'http.route': '/checkout', 'http.response.status_code': 502, 'berth.service': 'svc_web', 'berth.node': 'node_hk1' },
      },
      {
        trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
        span_id: 'a100000000000002',
        parent_span_id: 'a100000000000001',
        service_id: 'svc_web',
        service_name: 'web',
        environment_id: 'env_shop_prod',
        name: 'HTTP POST http://api:8080/v1/orders',
        kind: 'client',
        start_unix_ns: t1Start + 18 * 1e6,
        duration_ms: 805,
        status: 'error',
        attributes: { 'http.request.method': 'POST', 'server.address': 'api', 'http.response.status_code': 502 },
      },
      {
        trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
        span_id: 'a100000000000003',
        parent_span_id: 'a100000000000002',
        service_id: 'svc_api',
        service_name: 'api',
        environment_id: 'env_shop_prod',
        name: 'POST /v1/orders',
        kind: 'server',
        start_unix_ns: t1Start + 24 * 1e6,
        duration_ms: 790,
        status: 'error',
        status_message: 'payment gateway deadline exceeded',
        attributes: { 'http.request.method': 'POST', 'http.route': '/v1/orders', 'http.response.status_code': 502, 'berth.service': 'svc_api', 'berth.node': 'node_sg1' },
      },
      {
        trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
        span_id: 'a100000000000004',
        parent_span_id: 'a100000000000003',
        service_id: 'svc_api',
        service_name: 'api',
        environment_id: 'env_shop_prod',
        name: 'INSERT INTO orders',
        kind: 'client',
        start_unix_ns: t1Start + 38 * 1e6,
        duration_ms: 46,
        status: 'ok',
        attributes: { 'db.system': 'postgresql', 'db.operation.name': 'INSERT', 'db.sql.table': 'orders' },
      },
      {
        trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
        span_id: 'a100000000000005',
        parent_span_id: 'a100000000000003',
        service_id: 'svc_worker',
        service_name: 'worker',
        environment_id: 'env_shop_prod',
        name: 'charge.stripe.intent',
        kind: 'consumer',
        start_unix_ns: t1Start + 92 * 1e6,
        duration_ms: 710,
        status: 'error',
        status_message: 'context deadline exceeded (key=***)',
        attributes: { 'rpc.system': 'http', 'payment.provider': 'stripe', 'berth.service': 'svc_worker', 'payment.secret_ref': '***' },
        events: [
          {
            name: 'exception',
            time_unix_ns: t1Start + 798 * 1e6,
            attributes: {
              'exception.type': 'PaymentTimeoutError',
              'exception.message': 'stripe charge timed out after 700ms (auth=***)',
              'exception.stacktrace': 'PaymentTimeoutError: stripe charge timed out\n  at chargeIntent (worker/payments.ts:84:11)\n  at processOrder (worker/orders.ts:42:9)',
            },
          },
        ],
      },
    ],
    'PaymentTimeoutError',
    'stripe charge timed out after 700ms (auth=***)',
  )

  const t2Start = baseNs - 11 * 60_000 * 1e6
  const t2 = make(
    1004,
    '7c9e6679742540de944be07fc1f90ae7',
    11,
    'svc_web',
    'web',
    'GET /products/:slug',
    'GET',
    '/products/:slug',
    200,
    'ok',
    612,
    [
      {
        trace_id: '7c9e6679742540de944be07fc1f90ae7',
        span_id: 'b200000000000001',
        service_id: 'svc_web',
        service_name: 'web',
        environment_id: 'env_shop_prod',
        name: 'GET /products/:slug',
        kind: 'server',
        start_unix_ns: t2Start,
        duration_ms: 612,
        status: 'ok',
        attributes: { 'http.request.method': 'GET', 'http.route': '/products/:slug', 'http.response.status_code': 200 },
      },
      {
        trace_id: '7c9e6679742540de944be07fc1f90ae7',
        span_id: 'b200000000000002',
        parent_span_id: 'b200000000000001',
        service_id: 'svc_api',
        service_name: 'api',
        environment_id: 'env_shop_prod',
        name: 'GET /v1/catalog/items',
        kind: 'server',
        start_unix_ns: t2Start + 25 * 1e6,
        duration_ms: 540,
        status: 'ok',
        attributes: { 'http.request.method': 'GET', 'http.route': '/v1/catalog/items', 'http.response.status_code': 200 },
      },
      {
        trace_id: '7c9e6679742540de944be07fc1f90ae7',
        span_id: 'b200000000000003',
        parent_span_id: 'b200000000000002',
        service_id: 'svc_api',
        service_name: 'api',
        environment_id: 'env_shop_prod',
        name: 'SELECT products JOIN inventory',
        kind: 'client',
        start_unix_ns: t2Start + 42 * 1e6,
        duration_ms: 488,
        status: 'ok',
        attributes: { 'db.system': 'postgresql', 'db.operation.name': 'SELECT', 'db.sql.table': 'products' },
      },
    ],
  )

  const t3Start = baseNs - 22 * 60_000 * 1e6
  const t3 = make(
    1003,
    '1f3a8c902b4445d19e7a00b2c5d88112',
    22,
    'svc_api',
    'api',
    'GET /v1/orders',
    'GET',
    '/v1/orders',
    200,
    'ok',
    74,
    [
      {
        trace_id: '1f3a8c902b4445d19e7a00b2c5d88112',
        span_id: 'c300000000000001',
        service_id: 'svc_api',
        service_name: 'api',
        environment_id: 'env_shop_prod',
        name: 'GET /v1/orders',
        kind: 'server',
        start_unix_ns: t3Start,
        duration_ms: 74,
        status: 'ok',
        attributes: { 'http.request.method': 'GET', 'http.route': '/v1/orders', 'http.response.status_code': 200 },
      },
      {
        trace_id: '1f3a8c902b4445d19e7a00b2c5d88112',
        span_id: 'c300000000000002',
        parent_span_id: 'c300000000000001',
        service_id: 'svc_api',
        service_name: 'api',
        environment_id: 'env_shop_prod',
        name: 'SELECT orders WHERE user_id = $1',
        kind: 'client',
        start_unix_ns: t3Start + 12 * 1e6,
        duration_ms: 44,
        status: 'ok',
        attributes: { 'db.system': 'postgresql', 'db.operation.name': 'SELECT', 'db.sql.table': 'orders' },
      },
    ],
  )

  const t4Start = baseNs - 37 * 60_000 * 1e6
  const t4 = make(
    1002,
    '9a2d55e10c7849f2b14477e08aa30419',
    37,
    'svc_worker',
    'worker',
    'jobs.send_receipt',
    'POST',
    '/jobs/receipt',
    500,
    'error',
    315,
    [
      {
        trace_id: '9a2d55e10c7849f2b14477e08aa30419',
        span_id: 'd400000000000001',
        service_id: 'svc_worker',
        service_name: 'worker',
        environment_id: 'env_shop_prod',
        name: 'jobs.send_receipt',
        kind: 'consumer',
        start_unix_ns: t4Start,
        duration_ms: 315,
        status: 'error',
        status_message: 'SMTP 421 temporary failure',
        attributes: { 'messaging.system': 'berth_queue', 'messaging.destination.name': 'receipts' },
      },
    ],
    'SMTPError',
    'SMTP 421 temporary failure',
  )

  const t5Start = baseNs - 51 * 60_000 * 1e6
  const t5 = make(
    1001,
    '5e11c409aa334d2088c1e7429901ab7c',
    51,
    'svc_web',
    'web',
    'GET /',
    'GET',
    '/',
    200,
    'ok',
    38,
    [
      {
        trace_id: '5e11c409aa334d2088c1e7429901ab7c',
        span_id: 'e500000000000001',
        service_id: 'svc_web',
        service_name: 'web',
        environment_id: 'env_shop_prod',
        name: 'GET /',
        kind: 'server',
        start_unix_ns: t5Start,
        duration_ms: 38,
        status: 'ok',
        attributes: { 'http.request.method': 'GET', 'http.route': '/', 'http.response.status_code': 200 },
      },
    ],
  )

  return [t1, t2, t3, t4, t5]
}

function mockRed(serviceId: string, fromStr: string, toStr: string): OTelRedResponse {
  const toMs = toStr ? Date.parse(toStr) : Date.now()
  const fromMs = fromStr ? Date.parse(fromStr) : toMs - 3600_000
  const span = Math.max(60_000, toMs - fromMs)
  const points = 24
  const step = Math.floor(span / points)
  const scale = serviceId === 'svc_api' ? 1.4 : serviceId === 'svc_worker' ? 0.45 : 1.0
  const series = Array.from({ length: points }, (_, i) => {
    const wave = Math.sin(i * 0.55) * 0.25 + 1
    const requests = Math.round(420 * scale * wave)
    const spike = i === 18 || i === 19 ? 14 : 2
    const errors = Math.round(spike * scale)
    const p50 = Math.round((28 + (i % 5) * 4) * (serviceId === 'svc_worker' ? 2.1 : 1))
    const p95 = Math.round(p50 * 4.2 + (i === 18 ? 280 : 0))
    const p99 = Math.round(p95 * 1.45)
    return {
      bucket: new Date(fromMs + i * step).toISOString(),
      requests,
      errors,
      error_rate: requests > 0 ? errors / requests : 0,
      p50_ms: p50,
      p95_ms: p95,
      p99_ms: p99,
      avg_ms: Math.round(p50 * 1.6),
    }
  })
  const totalRequests = series.reduce((a, b) => a + b.requests, 0)
  const totalErrors = series.reduce((a, b) => a + b.errors, 0)
  const opsByService: Record<string, { op: string; share: number; err: number; p50: number; p95: number; p99: number }[]> = {
    svc_web: [
      { op: 'POST /checkout', share: 0.38, err: 0.032, p50: 148, p95: 780, p99: 1120 },
      { op: 'GET /products/:slug', share: 0.31, err: 0.004, p50: 44, p95: 590, p99: 820 },
      { op: 'GET /', share: 0.19, err: 0.001, p50: 21, p95: 68, p99: 110 },
      { op: 'GET /cart', share: 0.12, err: 0.002, p50: 32, p95: 115, p99: 195 },
    ],
    svc_api: [
      { op: 'POST /v1/orders', share: 0.42, err: 0.028, p50: 112, p95: 690, p99: 980 },
      { op: 'GET /v1/catalog/items', share: 0.33, err: 0.002, p50: 38, p95: 480, p99: 710 },
      { op: 'GET /v1/orders', share: 0.15, err: 0.001, p50: 26, p95: 84, p99: 140 },
      { op: 'POST /v1/auth/session', share: 0.1, err: 0.008, p50: 19, p95: 62, p99: 98 },
    ],
    svc_worker: [
      { op: 'charge.stripe.intent', share: 0.56, err: 0.041, p50: 240, p95: 720, p99: 990 },
      { op: 'jobs.send_receipt', share: 0.28, err: 0.018, p50: 115, p95: 340, p99: 520 },
      { op: 'jobs.sync_inventory', share: 0.16, err: 0.0, p50: 64, p95: 180, p99: 290 },
    ],
  }
  const templates = opsByService[serviceId] ?? opsByService.svc_web!
  const operations = templates.map((t) => {
    const reqs = Math.max(1, Math.round(totalRequests * t.share))
    const errs = Math.round(reqs * t.err)
    return {
      operation: t.op,
      requests: reqs,
      errors: errs,
      error_rate: errs / reqs,
      p50_ms: t.p50,
      p95_ms: t.p95,
      p99_ms: t.p99,
      avg_ms: Math.round(t.p50 * 1.7),
      total_time_ms: Math.round(reqs * t.p50 * 1.7),
      time_share: t.share,
    }
  })

  return {
    from: new Date(fromMs).toISOString(),
    to: new Date(toMs).toISOString(),
    total_requests: totalRequests,
    total_errors: totalErrors,
    error_rate: totalRequests > 0 ? totalErrors / totalRequests : 0,
    p50_ms: operations[0] ? Math.round(operations.reduce((s, o) => s + o.p50_ms * o.time_share, 0)) : 0,
    p95_ms: operations[0] ? Math.round(operations.reduce((s, o) => s + o.p95_ms * o.time_share, 0)) : 0,
    p99_ms: operations[0] ? Math.round(operations.reduce((s, o) => s + o.p99_ms * o.time_share, 0)) : 0,
    series,
    operations,
  }
}

function resolveEnv(projectId: string, envParam: string) {
  const envs = F.environments.filter((e) => e.project_id === projectId && e.status !== 'deleted')
  if (envParam) return envs.find((e) => e.id === envParam)
  return envs.find((e) => e.kind === 'production' && !e.capability_scope) ?? envs[0]
}

function filterTraces(records: MockTraceRecord[], url: URL, scope: { project?: string; service?: string; envId?: string }): OTelTraceSummary[] {
  const serviceId = scope.service || url.searchParams.get('service_id') || ''
  const envId = scope.envId || url.searchParams.get('environment_id') || ''
  const status = (url.searchParams.get('status') || '').trim().toLowerCase()
  const op = (url.searchParams.get('operation') || '').trim()
  const httpStatus = Number(url.searchParams.get('http_status') || 0)
  const deploymentId = (url.searchParams.get('deployment_id') || '').trim()
  const minMs = Number(url.searchParams.get('min_duration_ms') || 0)
  const traceId = (url.searchParams.get('trace_id') || '').trim().toLowerCase()
  const fromStr = (url.searchParams.get('from') || '').trim()
  const toStr = (url.searchParams.get('to') || '').trim()
  const fromMs = fromStr ? Date.parse(fromStr) : NaN
  const toMs = toStr ? Date.parse(toStr) : NaN
  const beforeId = Number(url.searchParams.get('before_id') || 0)
  const limit = Math.min(200, Math.max(1, Number(url.searchParams.get('limit') || 50)))

  return records
    .filter((r) => {
      const s = r.summary
      if (scope.project && !F.services.some((svc) => svc.project_id === scope.project && (svc.id === s.service_id || r.detail.spans.some((sp) => sp.service_id === svc.id)))) {
        return false
      }
      if (serviceId) {
        if (envId) {
          const matchRoot = s.service_id === serviceId && s.environment_id === envId
          const matchSpan = r.detail.spans.some((sp) => sp.service_id === serviceId && sp.environment_id === envId)
          if (!matchRoot && !matchSpan) return false
        } else if (s.service_id !== serviceId && !r.detail.spans.some((sp) => sp.service_id === serviceId)) {
          return false
        }
      } else if (envId && s.environment_id !== envId) {
        return false
      }
      if (status && s.status !== status) return false
      if (op) {
        const methodRoute = s.http_method && s.http_route ? `${s.http_method} ${s.http_route}` : ''
        if (s.root_span_name !== op && s.http_route !== op && methodRoute !== op) return false
      }
      if (httpStatus && s.http_status !== httpStatus) return false
      if (deploymentId && s.deployment_id !== deploymentId) return false
      if (minMs > 0 && s.duration_ms < minMs) return false
      if (traceId && s.trace_id.toLowerCase() !== traceId) return false
      const startedMs = Date.parse(s.started_at)
      if (!Number.isNaN(fromMs) && startedMs < fromMs) return false
      if (!Number.isNaN(toMs) && startedMs > toMs) return false
      if (beforeId && (s.id ?? 0) >= beforeId) return false
      return true
    })
    .slice(0, limit)
    .map((r) => r.summary)
}

export function installOTelMock({ on, json, err, flag }: Hooks) {
  if (flag('otel', 'on') === 'off') {
    platformSettings = { ...platformSettings, enabled: false }
  }

  const platformView = () => ({
    settings: platformSettings,
    nodes: mockNodes(),
    org_storage: platformSettings.enabled ? F.orgs.map((o) => orgStorageFor(o.id)) : [],
  })

  on('GET', '/plugins/otel', () => json(200, platformView()))
  on('PUT', '/plugins/otel', (_m, body) => {
    platformSettings = {
      enabled: !!body?.enabled,
      cpu_limit: Math.min(16, Math.max(1, Number(body?.cpu_limit) || 1)),
      memory_limit_mb: Math.min(4096, Math.max(64, Number(body?.memory_limit_mb) || 128)),
      retention_days: Math.min(90, Math.max(1, Number(body?.retention_days) || 90)),
      max_storage_mb_per_org: Math.min(102400, Math.max(32, Number(body?.max_storage_mb_per_org) || 100)),
      grpc_port: body?.grpc_port !== undefined ? Number(body.grpc_port) || 0 : platformSettings.grpc_port,
    }
    return json(200, platformView())
  })

  on('GET', '/orgs/:org/projects/:project/otel/overview', (m, _b, url) => {
    const project = F.projects.find((p) => p.org_id === m[1] && p.id === m[2])
    if (!project) return err(404, 'not_found', 'project not found')
    const env = resolveEnv(project.id, url.searchParams.get('environment_id') || '')
    if (!env) return err(404, 'not_found', 'environment not found')
    const capOn = enabledProjects.has(project.id)
    const items = F.services
      .filter((s) => s.project_id === project.id && isOtelConfigurableService(s))
      .map((s) => {
        const mode = s.otel?.mode ?? 'auto'
        const active = serviceOtelActive(s, platformSettings.enabled, capOn, env.kind)
        const hasTraffic = active && project.id === 'prj_shop' && env.kind === 'production'
        const stats =
          s.id === 'svc_web'
            ? { req: 9840, errRate: 0.014, p95: 420 }
            : s.id === 'svc_api'
              ? { req: 14120, errRate: 0.011, p95: 345 }
              : s.id === 'svc_worker'
                ? { req: 4320, errRate: 0.024, p95: 580 }
                : { req: 0, errRate: 0, p95: 0 }
        return {
          service_id: s.id,
          service_name: s.name,
          service_slug: s.slug,
          mode,
          active,
          data_status: !platformSettings.enabled ? 'plugin_offline' : !active ? 'disabled' : hasTraffic ? 'receiving' : 'never_received',
          ...(hasTraffic ? { last_received_at: F.ago(1) } : {}),
          requests_1h: hasTraffic ? stats.req : 0,
          error_rate_1h: hasTraffic ? stats.errRate : 0,
          p95_ms_1h: hasTraffic ? stats.p95 : 0,
        }
      })
    return json(200, { plugin_enabled: platformSettings.enabled, capability_enabled: capOn, items })
  })

  on('GET', '/orgs/:org/projects/:project/otel/traces', (m, _b, url) => {
    const project = F.projects.find((p) => p.org_id === m[1] && p.id === m[2])
    if (!project) return err(404, 'not_found', 'project not found')
    const env = resolveEnv(project.id, url.searchParams.get('environment_id') || '')
    if (!env) return err(404, 'not_found', 'environment not found')
    return json(200, { items: filterTraces(buildMockTraces(), url, { project: project.id, envId: env.id }) })
  })

  on('GET', '/orgs/:org/projects/:project/otel/service-map', (m) => {
    const project = F.projects.find((p) => p.org_id === m[1] && p.id === m[2])
    if (!project) return err(404, 'not_found', 'project not found')
    const edges: OTelServiceMapEdge[] =
      project.id === 'prj_shop' && platformSettings.enabled && enabledProjects.has(project.id)
        ? [
            { source_service_id: 'svc_web', source_service_name: 'web', target_service_id: 'svc_api', target_service_name: 'api', calls: 9420, errors: 132, error_rate: 132 / 9420, avg_ms: 118 },
            { source_service_id: 'svc_api', source_service_name: 'api', target_service_id: 'svc_worker', target_service_name: 'worker', calls: 3810, errors: 91, error_rate: 91 / 3810, avg_ms: 264 },
            { source_service_id: 'svc_api', source_service_name: 'api', target_service_id: 'svc_pg', target_service_name: 'main-db', calls: 12640, errors: 4, error_rate: 4 / 12640, avg_ms: 24 },
          ]
        : []
    return json(200, { edges })
  })

  on('GET', '/orgs/:org/services/:service/otel/env-preview', (m, _b, url) => {
    const svc = F.services.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!svc) return err(404, 'not_found', 'service not found')
    const env = resolveEnv(svc.project_id, url.searchParams.get('environment_id') || '')
    if (!env) return err(404, 'not_found', 'environment not found')
    const capOn = enabledProjects.has(svc.project_id)
    const active = serviceOtelActive(svc, platformSettings.enabled, capOn, env.kind)
    const mode = svc.otel?.mode ?? 'auto'
    const reason = !platformSettings.enabled
      ? 'plugin_disabled'
      : svc.source.type === 'database' || svc.d2
        ? 'database_service'
        : mode === 'off'
          ? 'service_off'
          : mode !== 'on' && !capOn
            ? 'capability_disabled'
            : env.kind === 'preview' && !svc.otel?.include_previews
              ? 'preview_disabled'
              : undefined
    const protocol = svc.otel?.protocol === 'grpc' && (platformSettings.grpc_port ?? 0) > 0 ? 'grpc' : 'http/protobuf'
    const svcName = svc.otel?.service_name || svc.slug
    const signals = svc.otel?.signals?.length ? svc.otel.signals : ['traces', 'metrics', 'logs']
    const ratio = svc.otel?.traces_sampler_ratio ?? (env.kind === 'preview' ? 0.1 : 1.0)
    const endpoint = protocol === 'grpc' ? `http://172.20.0.1:${platformSettings.grpc_port}` : 'http://172.20.0.1:7300/v1/otel'
    const attrs = [
      `deployment.environment.name=${env.name}`,
      `berth.org=${svc.org_id}`,
      `berth.project=${svc.project_id}`,
      `berth.environment=${env.id}`,
      `berth.service=${svc.id}`,
    ].join(',')
    const variables = active
      ? [
          { key: 'OTEL_EXPORTER_OTLP_ENDPOINT', value: endpoint },
          { key: 'OTEL_EXPORTER_OTLP_HEADERS', value: 'authorization=Bearer botel_••••••••', masked: true },
          { key: 'OTEL_EXPORTER_OTLP_PROTOCOL', value: protocol },
          { key: 'OTEL_LOGS_EXPORTER', value: signals.includes('logs') ? 'otlp' : 'none' },
          { key: 'OTEL_METRICS_EXPORTER', value: signals.includes('metrics') ? 'otlp' : 'none' },
          { key: 'OTEL_RESOURCE_ATTRIBUTES', value: attrs },
          { key: 'OTEL_SERVICE_NAME', value: svcName },
          { key: 'OTEL_TRACES_EXPORTER', value: signals.includes('traces') ? 'otlp' : 'none' },
          { key: 'OTEL_TRACES_SAMPLER', value: 'parentbased_traceidratio' },
          { key: 'OTEL_TRACES_SAMPLER_ARG', value: String(ratio) },
        ]
      : []
    const hasTraffic = active && svc.project_id === 'prj_shop' && env.kind === 'production'
    return json(200, {
      active,
      ...(reason ? { reason } : {}),
      data_status: !platformSettings.enabled ? 'plugin_offline' : !active ? 'disabled' : hasTraffic ? 'receiving' : 'never_received',
      ...(hasTraffic ? { last_received_at: F.ago(1) } : {}),
      variables,
    })
  })

  on('GET', '/orgs/:org/services/:service/otel/red', (m, _b, url) => {
    const svc = F.services.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!svc) return err(404, 'not_found', 'service not found')
    return json(200, mockRed(svc.id, url.searchParams.get('from') || '', url.searchParams.get('to') || ''))
  })

  on('GET', '/orgs/:org/services/:service/otel/traces', (m, _b, url) => {
    const svc = F.services.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!svc) return err(404, 'not_found', 'service not found')
    const env = resolveEnv(svc.project_id, url.searchParams.get('environment_id') || '')
    if (!env) return err(404, 'not_found', 'environment not found')
    return json(200, { items: filterTraces(buildMockTraces(), url, { service: svc.id, envId: env.id }) })
  })

  on('GET', '/orgs/:org/traces/:trace_id', (m) => {
    const rec = buildMockTraces().find((r) => r.summary.trace_id === m[2])
    if (!rec) return err(404, 'not_found', 'trace not found')
    const dest = seedDestinations(m[1]!).find((d) => d.enabled && d.trace_url_template)
    const externalUrl = dest?.trace_url_template?.replaceAll('{{trace_id}}', rec.detail.trace_id).replaceAll('{trace_id}', rec.detail.trace_id)
    return json(200, { ...rec.detail, ...(externalUrl ? { external_url: externalUrl } : {}) })
  })

  on('GET', '/orgs/:org/otel-destinations', (m) => {
    const orgId = m[1]!
    return json(200, {
      items: seedDestinations(orgId).map(publicDest),
      storage: orgStorageFor(orgId),
    })
  })

  on('POST', '/orgs/:org/otel-destinations', (m, body) => {
    const orgId = m[1]!
    const list = seedDestinations(orgId)
    const name = String(body?.name ?? '').trim()
    if (!name) return err(422, 'invalid', 'name is required', 'name')
    if (list.some((d) => d.name.toLowerCase() === name.toLowerCase())) return err(409, 'conflict', 'destination name already exists')
    const targetType = body?.target_type === 'service' ? 'service' : 'external'
    const protocol = body?.protocol === 'grpc' ? 'grpc' : 'http'
    const endpoint = String(body?.endpoint ?? '').trim()
    if (targetType === 'external' && !endpoint.startsWith('https://')) {
      return err(422, 'invalid', 'endpoint must use https://', 'endpoint')
    }
    if (body?.trace_url_template && !validTraceUrlTemplate(String(body.trace_url_template))) {
      return err(422, 'invalid', 'trace_url_template must use https://', 'trace_url_template')
    }
    const secretHeaders: Record<string, string> = {}
    const headers = Array.isArray(body?.headers)
      ? body.headers.map((h: { name?: string; value?: string }) => {
          const hn = String(h.name ?? '').trim()
          const hv = String(h.value ?? '')
          secretHeaders[hn] = hv
          return { name: hn, last4: hv.slice(-4) }
        })
      : []
    const nowIso = new Date().toISOString()
    const created: StoredDestination = {
      id: `otd_mock_${++destSeq}`,
      name,
      target_type: targetType,
      protocol,
      ...(targetType === 'external'
        ? { endpoint }
        : { target_service_id: String(body?.target_service_id ?? ''), target_port: Number(body?.target_port) || (protocol === 'grpc' ? 4317 : 4318) }),
      headers,
      signals: Array.isArray(body?.signals) && body.signals.length ? body.signals : ['traces', 'metrics', 'logs'],
      project_ids: Array.isArray(body?.project_ids) ? body.project_ids : [],
      include_previews: !!body?.include_previews,
      ...(body?.trace_url_template ? { trace_url_template: String(body.trace_url_template).trim() } : {}),
      enabled: body?.enabled !== false,
      created_at: nowIso,
      updated_at: nowIso,
      status: { traces_sent: 0, metrics_sent: 0, logs_sent: 0, dropped: 0, failed: 0, queued: 0 },
      _secretHeaders: secretHeaders,
    }
    list.push(created)
    return json(201, publicDest(created))
  })

  on('PUT', '/orgs/:org/otel-destinations/:dest', (m, body) => {
    const orgId = m[1]!
    const list = seedDestinations(orgId)
    const idx = list.findIndex((d) => d.id === m[2])
    if (idx < 0) return err(404, 'not_found', 'destination not found')
    const cur = list[idx]!
    const name = String(body?.name ?? '').trim()
    if (!name) return err(422, 'invalid', 'name is required', 'name')
    const targetType = body?.target_type === 'service' ? 'service' : 'external'
    const protocol = body?.protocol === 'grpc' ? 'grpc' : 'http'
    const endpoint = String(body?.endpoint ?? '').trim()
    if (targetType === 'external' && !endpoint.startsWith('https://')) {
      return err(422, 'invalid', 'endpoint must use https://', 'endpoint')
    }
    if (body?.trace_url_template && !validTraceUrlTemplate(String(body.trace_url_template))) {
      return err(422, 'invalid', 'trace_url_template must use https://', 'trace_url_template')
    }
    const targetChanged =
      cur.target_type !== targetType ||
      cur.protocol !== protocol ||
      (targetType === 'external' && endpointOrigin(cur.endpoint ?? '') !== endpointOrigin(endpoint)) ||
      (targetType === 'service' && (cur.target_service_id !== body?.target_service_id || cur.target_port !== Number(body?.target_port)))
    const secretHeaders: Record<string, string> = {}
    const headers: { name: string; last4: string }[] = []
    for (let i = 0; i < (body?.headers ?? []).length; i++) {
      const h = body.headers[i] as { name?: string; value?: string }
      const hn = String(h.name ?? '').trim()
      if (h.value === undefined) {
        if (targetChanged || cur._secretHeaders[hn] === undefined) {
          return err(422, 'invalid', 're-enter header value after changing target or protocol', `headers[${i}].value`)
        }
        secretHeaders[hn] = cur._secretHeaders[hn]!
        headers.push({ name: hn, last4: cur._secretHeaders[hn]!.slice(-4) })
      } else {
        secretHeaders[hn] = h.value
        headers.push({ name: hn, last4: h.value.slice(-4) })
      }
    }
    const updated: StoredDestination = {
      ...cur,
      name,
      target_type: targetType,
      protocol,
      endpoint: targetType === 'external' ? endpoint : undefined,
      target_service_id: targetType === 'service' ? String(body?.target_service_id ?? '') : undefined,
      target_port: targetType === 'service' ? Number(body?.target_port) || (protocol === 'grpc' ? 4317 : 4318) : undefined,
      headers,
      signals: Array.isArray(body?.signals) && body.signals.length ? body.signals : ['traces'],
      project_ids: Array.isArray(body?.project_ids) ? body.project_ids : [],
      include_previews: !!body?.include_previews,
      trace_url_template: body?.trace_url_template ? String(body.trace_url_template).trim() : undefined,
      enabled: body?.enabled !== false,
      updated_at: new Date().toISOString(),
      _secretHeaders: secretHeaders,
    }
    list[idx] = updated
    return json(200, publicDest(updated))
  })

  on('DELETE', '/orgs/:org/otel-destinations/:dest', (m) => {
    const list = seedDestinations(m[1]!)
    const idx = list.findIndex((d) => d.id === m[2])
    if (idx < 0) return err(404, 'not_found', 'destination not found')
    list.splice(idx, 1)
    return new Response(null, { status: 204 })
  })

  on('POST', '/orgs/:org/otel-destinations/:dest/test', (m) => {
    const list = seedDestinations(m[1]!)
    const d = list.find((x) => x.id === m[2])
    if (!d) return err(404, 'not_found', 'destination not found')
    if (d.target_type === 'external' && d.endpoint?.includes('fail')) {
      d.status.last_error_at = new Date().toISOString()
      d.status.last_error_class = 'auth'
      d.status.failed += 1
      return json(200, { ok: false, error_class: 'auth', status_code: 401 })
    }
    d.status.last_success_at = new Date().toISOString()
    d.status.traces_sent += 1
    return json(200, { ok: true, status_code: 200 })
  })
}
