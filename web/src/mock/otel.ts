import * as F from './fixtures'
import {
  isOtelConfigurableService,
  serviceOtelActive,
  validTraceUrlTemplate,
  type OTelDestination,
  type OTelErrorBucket,
  type OTelErrorCounts,
  type OTelErrorIssue,
  type OTelErrorIssueDetail,
  type OTelNodeStatus,
  type OTelOrgStorage,
  type OTelPlatformSettings,
  type OTelRedResponse,
  type OTelSentryDSNView,
  type OTelServiceMapEdge,
  type OTelSourceMapMeta,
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
  role?: () => string
}

let platformSettings: OTelPlatformSettings = {
  enabled: true,
  cpu_limit: 1,
  memory_limit_mb: 128,
  retention_days: 90,
  warm_retention_days: 365,
  max_storage_mb_per_org: 100,
  grpc_port: 7303,
}

const enabledProjects = new Set<string>(['prj_shop'])

export const otelPluginEnabled = () => platformSettings.enabled
export const getMockOtelWarmDays = () => platformSettings.warm_retention_days ?? 365
export const setMockOtelWarmDays = (days: number) => {
  platformSettings = { ...platformSettings, warm_retention_days: days }
}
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
    const warm = Math.round(4.6 * 1024 * 1024)
    return {
      org_id: orgId,
      org_slug: slug,
      traces_bytes: traces,
      metrics_bytes: metrics,
      warm_bytes: warm,
      warm_retention_days: platformSettings.warm_retention_days ?? 365,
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
    warm_bytes: 0,
    warm_retention_days: platformSettings.warm_retention_days ?? 365,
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
  const span = Math.max(60_000, Math.min(1095 * 86_400_000, toMs - fromMs))
  // Align with internal/panel/otelstore/query.go: >30d -> 1d warm, >48h -> 1h hot, else 1m hot.
  const resolutionSeconds =
    span > 30 * 86_400_000 ? 86400 : span > 48 * 3600_000 ? 3600 : 60
  const points =
    resolutionSeconds === 86400
      ? Math.max(2, Math.round(span / 86_400_000))
      : resolutionSeconds === 3600
        ? Math.max(24, Math.min(180, Math.round(span / 3600_000)))
        : 24
  const startDayMs = Math.floor(fromMs / 86_400_000) * 86_400_000
  const step = resolutionSeconds === 86400 ? 86_400_000 : Math.floor(span / points)
  const scale = serviceId === 'svc_api' ? 1.4 : serviceId === 'svc_worker' ? 0.45 : 1.0
  const series = Array.from({ length: points }, (_, i) => {
    const wave = Math.sin(i * 0.55) * 0.25 + 1
    const requests = Math.round(420 * scale * wave * (resolutionSeconds / 300))
    const spike = i === Math.floor(points * 0.75) || i === Math.floor(points * 0.78) ? 14 : 2
    const errors = Math.round(spike * scale * Math.max(1, resolutionSeconds / 3600))
    const p50 = Math.round((28 + (i % 5) * 4) * (serviceId === 'svc_worker' ? 2.1 : 1))
    const p95 = Math.round(p50 * 4.2 + (i === Math.floor(points * 0.75) ? 280 : 0))
    const p99 = Math.round(p95 * 1.45)
    return {
      bucket: new Date((resolutionSeconds === 86400 ? startDayMs : fromMs) + i * step).toISOString(),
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
    resolution_seconds: resolutionSeconds,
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

export function installOTelMock({ on, json, err, flag, role }: Hooks) {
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
      warm_retention_days:
        body?.warm_retention_days !== undefined
          ? Math.min(1095, Math.max(30, Number(body.warm_retention_days) || 365))
          : (platformSettings.warm_retention_days ?? 365),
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
    const ratio = svc.otel?.traces_sampler_ratio ?? 0.1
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

  // ---------- Built-in Lightweight Error Tracking mock ----------
  const issuesByOrg = new Map<string, OTelErrorIssueDetail[]>()

  const makeMockBuckets = (pattern: number[]): OTelErrorBucket[] => {
    const HOUR = 3_600_000
    const endHour = Math.floor(Date.now() / HOUR) * HOUR
    const out: OTelErrorBucket[] = []
    for (let i = 0; i < pattern.length; i++) {
      const c = pattern[i] ?? 0
      if (c <= 0) continue
      const ts = endHour - (pattern.length - 1 - i) * HOUR
      out.push({ bucket: new Date(ts).toISOString(), count: c })
    }
    return out
  }

  const seedIssues = (org: string): OTelErrorIssueDetail[] => {
    let list = issuesByOrg.get(org)
    if (list) return list
    if (org !== 'org_harbor') {
      list = []
      issuesByOrg.set(org, list)
      return list
    }
    const members = F.membersOf(org)
    const chen = members.find((m) => m.user.id === 'usr_chen')?.user
    const lin = members.find((m) => m.user.id === 'usr_lin')?.user
    const b14Payment = makeMockBuckets([
      ...Array.from({ length: 100 }, (_, i) => (i % 9 === 0 ? 3 : 0)),
      1, 2, 0, 0, 4, 6, 3, 5, 9, 12, 8, 14, 18, 22, 16, 11, 7, 9, 13, 19, 25, 31, 28, 34,
    ])
    const b14Deadlock = makeMockBuckets([
      ...Array.from({ length: 80 }, (_, i) => (i % 12 === 0 ? 2 : 0)),
      0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 3, 5, 8, 11, 9, 6, 12, 15, 19,
    ])
    const b14Smtp = makeMockBuckets([
      0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 1, 0, 3, 2, 4, 1, 2, 0, 1, 2, 3,
    ])
    const b14Null = makeMockBuckets([
      4, 6, 3, 2, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
    ])
    const last24 = (bs: OTelErrorBucket[]) => {
      const cutoff = Date.now() - 24 * 3_600_000
      return bs.filter((b) => Date.parse(b.bucket) >= cutoff)
    }

    list = [
      {
        id: 'err_mock_payment_timeout',
        org_id: 'org_harbor',
        project_id: 'prj_shop',
        service_id: 'svc_worker',
        service_name: 'worker',
        environment_id: 'env_shop_prod',
        fingerprint: 'a94a8fe5ccb19ba61c4c0873d391e987982fbbd3f19001122334455667788990',
        error_type: 'PaymentTimeoutError',
        title: 'stripe charge timed out after 700ms (auth=***)',
        culprit: 'worker/payments.ts:chargeIntent',
        status: 'regressed',
        assigned_to: chen?.id ?? '',
        assignee: chen ? { id: chen.id, name: chen.name, email: chen.email } : undefined,
        resolved_at: F.ago(60 * 14),
        resolved_in_deployment_id: 'dep_worker_01',
        regressed_at: F.ago(38),
        first_seen_at: F.ago(60 * 24 * 6),
        first_deployment_id: 'dep_worker_01',
        first_commit_sha: '8a1f2c9d4e7b3105992a8e41c6b701d9e2f0a11b',
        last_seen_at: F.ago(4),
        last_deployment_id: 'dep_worker_02',
        last_commit_sha: 'f3c91a4b82e7051dd84c20f9e53b771c90a4e821',
        total_count: 248,
        sample_trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
        sample_span_id: 'a100000000000005',
        sample_route: 'charge.stripe.intent',
        sample_message: 'stripe charge timed out after 700ms (auth=***)',
        sample_stacktrace:
          'PaymentTimeoutError: stripe charge timed out after 700ms (auth=***)\n' +
          '    at chargeIntent (worker/payments.ts:84:11)\n' +
          '    at processOrder (worker/orders.ts:42:9)\n' +
          '    at consumeQueue (worker/runtime.ts:118:15)',
        sample_attrs: {
          'rpc.system': 'http',
          'payment.provider': 'stripe',
          'berth.service': 'svc_worker',
          'payment.secret_ref': '***',
        },
        buckets: last24(b14Payment),
        buckets_1h: b14Payment,
      },
      {
        id: 'err_mock_order_deadlock',
        org_id: 'org_harbor',
        project_id: 'prj_shop',
        service_id: 'svc_api',
        service_name: 'api',
        environment_id: 'env_shop_prod',
        fingerprint: 'b72c18aa9044d7e10b223344556677889900aabbccddeeff1122334455667788',
        error_type: 'pgconn.PgError',
        title: 'ERROR: deadlock detected (SQLSTATE 40P01) updating inventory row',
        culprit: 'internal/orders/repo.go:ReserveStock',
        status: 'open',
        assigned_to: lin?.id ?? '',
        assignee: lin ? { id: lin.id, name: lin.name, email: lin.email } : undefined,
        first_seen_at: F.ago(60 * 24 * 2),
        first_deployment_id: 'dep_api_12',
        first_commit_sha: '31b0e7aa9f44120c8d771e66509b221a774c8901',
        last_seen_at: F.ago(12),
        last_deployment_id: 'dep_api_14',
        last_commit_sha: 'c4e98b102d739f4401aa65bc91de2047f3a8120c',
        total_count: 89,
        sample_trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
        sample_span_id: 'a100000000000003',
        sample_route: 'POST /v1/orders',
        sample_message: 'ERROR: deadlock detected (SQLSTATE 40P01) while locking tuple (12,4) in relation "inventory"',
        sample_stacktrace:
          'github.com/harbor/shop/internal/orders.(*Repo).ReserveStock\n' +
          '\t/app/internal/orders/repo.go:142\n' +
          'github.com/harbor/shop/internal/orders.(*Handler).Create\n' +
          '\t/app/internal/orders/handler.go:68',
        sample_attrs: {
          'http.request.method': 'POST',
          'http.route': '/v1/orders',
          'http.response.status_code': '502',
          'db.system': 'postgresql',
        },
        buckets: last24(b14Deadlock),
        buckets_1h: b14Deadlock,
      },
      {
        id: 'err_mock_smtp_421',
        org_id: 'org_harbor',
        project_id: 'prj_shop',
        service_id: 'svc_worker',
        service_name: 'worker',
        environment_id: 'env_shop_prod',
        fingerprint: 'c910f3a47d62e11899aabbccddeeff00112233445566778899aabbccddeeff11',
        error_type: 'SMTPError',
        title: 'SMTP 421 temporary failure sending order receipt',
        culprit: 'jobs.send_receipt',
        status: 'open',
        assigned_to: '',
        first_seen_at: F.ago(60 * 18),
        first_deployment_id: 'dep_worker_02',
        first_commit_sha: 'f3c91a4b82e7051dd84c20f9e53b771c90a4e821',
        last_seen_at: F.ago(37),
        last_deployment_id: 'dep_worker_02',
        last_commit_sha: 'f3c91a4b82e7051dd84c20f9e53b771c90a4e821',
        total_count: 21,
        sample_trace_id: '9a2d55e10c7849f2b14477e08aa30419',
        sample_span_id: 'd400000000000001',
        sample_route: 'jobs.send_receipt',
        sample_message: 'SMTP 421 temporary failure from relay.mail.internal',
        sample_stacktrace: '',
        sample_attrs: {
          'messaging.system': 'berth_queue',
          'messaging.destination.name': 'receipts',
        },
        buckets: last24(b14Smtp),
        buckets_1h: b14Smtp,
      },
      {
        id: 'err_mock_web_hydration',
        org_id: 'org_harbor',
        project_id: 'prj_shop',
        service_id: 'svc_web',
        service_name: 'web',
        environment_id: 'env_shop_prod',
        fingerprint: 'd502a1bb88c34e990011223344556677889900aabbccddeeff22334455667788',
        error_type: 'TypeError',
        title: "Cannot read properties of undefined (reading 'currency')",
        culprit: 'src/checkout/summary.tsx:formatPrice',
        status: 'resolved',
        assigned_to: '',
        resolved_at: F.ago(60 * 19),
        resolved_in_deployment_id: 'dep_web_21',
        first_seen_at: F.ago(60 * 24 * 5),
        first_deployment_id: 'dep_web_19',
        first_commit_sha: '55ab109ce2210f4488a901c2d3e4f5a6b7c8d9e0',
        last_seen_at: F.ago(60 * 20),
        last_deployment_id: 'dep_web_20',
        last_commit_sha: '71ef99a200314b88cc011223344556677889900a',
        total_count: 16,
        sample_trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
        sample_span_id: 'a100000000000001',
        sample_route: 'POST /checkout',
        sample_message: "Cannot read properties of undefined (reading 'currency')",
        sample_stacktrace:
          "TypeError: Cannot read properties of undefined (reading 'currency')\n" +
          '    at formatPrice (src/checkout/summary.tsx:27:19)\n' +
          '    at CheckoutPage (src/routes/checkout.tsx:104:12)',
        sample_attrs: {
          'http.request.method': 'POST',
          'http.route': '/checkout',
          'berth.ingest': 'sentry',
          'sentry.browser': 'Chrome 131',
          'sentry.os': 'macOS 15.1',
          'sentry.user': 'u***@harbor.example',
          'berth.breadcrumbs': JSON.stringify([
            { ts: F.ago(60 * 20 + 2), type: 'navigation', cat: 'navigation', lvl: 'info', msg: '/cart -> /checkout' },
            { ts: F.ago(60 * 20 + 1), type: 'http', cat: 'fetch', lvl: 'info', data: { method: 'GET', url: 'https://api.harbor.example/v1/cart', status_code: 200 } },
            { ts: F.ago(60 * 20), type: 'user', cat: 'ui.click', lvl: 'info', msg: 'button#confirm-order[data-testid="checkout-submit"]' },
            { ts: F.ago(60 * 20), type: 'http', cat: 'fetch', lvl: 'warning', msg: 'POST /checkout returned empty pricing payload', data: { method: 'POST', url: 'https://shop.harbor.example/checkout', status_code: 500 } },
          ]),
        },
        buckets: last24(b14Null),
        buckets_1h: b14Null,
      },
    ]
    issuesByOrg.set(org, list)
    return list
  }

  const listSummary = (d: OTelErrorIssueDetail): OTelErrorIssue => {
    const { sample_message: _m, sample_stacktrace: _s, sample_attrs: _a, buckets_1h: _b, ...rest } = d
    return rest
  }

  const filterErrors = (org: string, url: URL, scope: { project?: string; service?: string; envId: string }) => {
    const all = seedIssues(org)
    const serviceFilter = scope.service || (url.searchParams.get('service_id') || '').trim()
    const statusFilter = (url.searchParams.get('status') || 'unresolved').trim().toLowerCase()
    const qStr = (url.searchParams.get('q') || '').trim().toLowerCase()
    const rangeStr = (url.searchParams.get('range') || '14d').trim().toLowerCase()
    const sortStr = (url.searchParams.get('sort') || 'last_seen').trim().toLowerCase()
    const limit = Math.min(200, Math.max(1, Number(url.searchParams.get('limit') || 50)))
    const cursor = Number(url.searchParams.get('cursor') || 0)

    const rangeMs: Record<string, number> = {
      '24h': 24 * 3_600_000,
      '7d': 7 * 86_400_000,
      '14d': 14 * 86_400_000,
      '30d': 30 * 86_400_000,
    }
    const cutoff = rangeMs[rangeStr] ? Date.now() - rangeMs[rangeStr]! : 0

    const scoped = all.filter((it) => {
      if (scope.project && it.project_id !== scope.project) return false
      if (serviceFilter && it.service_id !== serviceFilter) return false
      if (scope.envId && it.environment_id !== scope.envId) return false
      if (cutoff && Date.parse(it.last_seen_at) < cutoff) return false
      if (qStr) {
        const hay = `${it.error_type} ${it.title} ${it.culprit} ${it.sample_route ?? ''}`.toLowerCase()
        if (!hay.includes(qStr)) return false
      }
      return true
    })

    const counts: OTelErrorCounts = { open: 0, regressed: 0, resolved: 0, ignored: 0 }
    for (const it of scoped) {
      counts[it.status] += 1
    }

    const filtered = scoped.filter((it) => {
      if (statusFilter === 'all') return true
      if (statusFilter === 'unresolved') return it.status === 'open' || it.status === 'regressed'
      return it.status === statusFilter
    })

    filtered.sort((a, b) => {
      if (sortStr === 'first_seen') return Date.parse(b.first_seen_at) - Date.parse(a.first_seen_at)
      if (sortStr === 'count') return b.total_count - a.total_count || Date.parse(b.last_seen_at) - Date.parse(a.last_seen_at)
      return Date.parse(b.last_seen_at) - Date.parse(a.last_seen_at)
    })

    const start = Number.isFinite(cursor) && cursor > 0 ? cursor : 0
    const slice = filtered.slice(start, start + limit)
    const next = start + limit < filtered.length ? String(start + limit) : ''
    return { items: slice.map(listSummary), counts, next }
  }

  on('GET', '/orgs/:org/projects/:project/errors', (m, _b, url) => {
    const project = F.projects.find((p) => p.org_id === m[1] && p.id === m[2])
    if (!project) return err(404, 'not_found', 'project not found')
    const env = resolveEnv(project.id, url.searchParams.get('environment_id') || '')
    if (!env) return err(404, 'not_found', 'environment not found')
    return json(200, filterErrors(m[1]!, url, { project: project.id, envId: env.id }))
  })

  on('GET', '/orgs/:org/services/:service/errors', (m, _b, url) => {
    const svc = F.services.find((s) => s.id === m[2] && F.projects.some((p) => p.id === s.project_id && p.org_id === m[1]))
    if (!svc) return err(404, 'not_found', 'service not found')
    const env = resolveEnv(svc.project_id, url.searchParams.get('environment_id') || '')
    if (!env) return err(404, 'not_found', 'environment not found')
    return json(200, filterErrors(m[1]!, url, { service: svc.id, envId: env.id }))
  })

  on('GET', '/orgs/:org/errors/:issue', (m) => {
    const found = seedIssues(m[1]!).find((x) => x.id === m[2])
    if (!found) return err(404, 'not_found', 'error issue not found')
    return json(200, found)
  })

  on('PATCH', '/orgs/:org/errors/:issue', (m, body) => {
    const list = seedIssues(m[1]!)
    const idx = list.findIndex((x) => x.id === m[2])
    if (idx < 0) return err(404, 'not_found', 'error issue not found')
    if (body?.status === undefined && body?.assigned_to === undefined) {
      return err(422, 'invalid', 'status or assigned_to is required', 'status')
    }
    const cur = { ...list[idx]! }
    if (body?.status !== undefined) {
      const st = String(body.status).trim().toLowerCase()
      if (st !== 'open' && st !== 'resolved' && st !== 'ignored') {
        return err(422, 'invalid', 'status must be open, resolved, or ignored', 'status')
      }
      cur.status = st
      if (st === 'resolved') {
        cur.resolved_at = new Date().toISOString()
        cur.resolved_in_deployment_id = cur.last_deployment_id || 'dep_live'
      } else {
        cur.resolved_at = undefined
        cur.resolved_in_deployment_id = undefined
      }
    }
    if (body?.assigned_to !== undefined) {
      const uid = String(body.assigned_to).trim()
      if (uid === '') {
        cur.assigned_to = ''
        cur.assignee = undefined
      } else {
        const member = F.membersOf(m[1]!).find((mm) => mm.user.id === uid)
        if (!member) return err(422, 'invalid', 'assignee must be a member of this organization', 'assigned_to')
        cur.assigned_to = uid
        cur.assignee = { id: member.user.id, name: member.user.name, email: member.user.email }
      }
    }
    list[idx] = cur
    return json(200, cur)
  })

  on('DELETE', '/orgs/:org/errors/:issue', (m) => {
    const list = seedIssues(m[1]!)
    const idx = list.findIndex((x) => x.id === m[2])
    if (idx < 0) return err(404, 'not_found', 'error issue not found')
    list.splice(idx, 1)
    return new Response(null, { status: 204 })
  })

  // ---------- Sentry-compatible DSN & Source Map mock ----------
  const isViewer = () => (role?.() ?? 'owner') === 'viewer'
  const sentryKeys = new Map<string, OTelSentryDSNView>()
  let sentryProjectNum = 1042
  const makeSentryView = (envId: string, pub: string, num: number, createdAt: string): OTelSentryDSNView => {
    const origin = typeof window !== 'undefined' && window.location?.origin ? window.location.origin : 'https://panel.berth.example'
    const parsed = new URL(origin)
    const dsn = `${parsed.protocol}//${pub}@${parsed.host}/api/v1/sentry/${num}`
    const last4 = pub.slice(-4)
    const dsn_masked = `${parsed.protocol}//****${last4}@${parsed.host}/api/v1/sentry/${num}`
    return {
      enabled: true,
      project_num: num,
      dsn,
      dsn_masked,
      key_last4: last4,
      ingest_url: `${origin}/api/v1/sentry/${num}/envelope/`,
      environment_id: envId,
      created_at: createdAt,
    }
  }
  // Seed one active Sentry DSN on svc_web so the Sentry tab & Source Maps render richly out of the box.
  sentryKeys.set('org_harbor:svc_web:env_shop_prod', makeSentryView('env_shop_prod', 'b84f19c2e6a140d9a77e31c09d42f8a1', 1001, F.ago(60 * 24 * 3)))

  const sourceMapsByKey = new Map<string, OTelSourceMapMeta[]>()
  let smSeq = 1
  const seedSourceMaps = (org: string, serviceId: string): OTelSourceMapMeta[] => {
    const k = `${org}:${serviceId}`
    let items = sourceMapsByKey.get(k)
    if (items) return items
    items =
      org === 'org_harbor' && serviceId === 'svc_web'
        ? [
            {
              id: 'sm_mock_web_1',
              service_id: 'svc_web',
              release: 'dep_web_21',
              deployment_id: 'dep_web_21',
              file_path: 'assets/checkout-C4d81a.js',
              size_bytes: 148_920,
              uploaded_by: 'usr_chen',
              created_at: F.ago(60 * 18),
            },
            {
              id: 'sm_mock_web_2',
              service_id: 'svc_web',
              release: 'dep_web_21',
              deployment_id: 'dep_web_21',
              file_path: 'assets/main-91b0ef.js',
              size_bytes: 312_400,
              uploaded_by: 'usr_chen',
              created_at: F.ago(60 * 18),
            },
          ]
        : []
    sourceMapsByKey.set(k, items)
    return items
  }

  const findServiceAndEnv = (org: string, serviceId: string, envParam: string) => {
    const svc = F.services.find((s) => s.id === serviceId && F.projects.some((p) => p.id === s.project_id && p.org_id === org))
    if (!svc) return null
    const env = resolveEnv(svc.project_id, envParam)
    if (!env) return null
    return { svc, env }
  }

  on('GET', '/orgs/:org/services/:service/otel/sentry-dsn', (m, _b, url) => {
    const found = findServiceAndEnv(m[1]!, m[2]!, url.searchParams.get('environment_id') || '')
    if (!found) return err(404, 'not_found', 'service not found')
    const key = `${m[1]}:${found.svc.id}:${found.env.id}`
    const cur = sentryKeys.get(key)
    if (!cur) return json(200, { enabled: false })
    if (isViewer()) {
      const { dsn: _hidden, ...masked } = cur
      return json(200, masked)
    }
    return json(200, cur)
  })

  on('POST', '/orgs/:org/services/:service/otel/sentry-dsn', (m, body, url) => {
    if (isViewer()) return err(403, 'forbidden', 'member role required')
    const found = findServiceAndEnv(m[1]!, m[2]!, String(body?.environment_id || url.searchParams.get('environment_id') || ''))
    if (!found) return err(404, 'not_found', 'service not found')
    const key = `${m[1]}:${found.svc.id}:${found.env.id}`
    const prev = sentryKeys.get(key)
    const num = prev?.project_num ?? ++sentryProjectNum
    const pub = Array.from({ length: 32 }, (_, i) => ((Date.now() + i * 7919 + num * 31) % 16).toString(16)).join('')
    const view = makeSentryView(found.env.id, pub, num, new Date().toISOString())
    sentryKeys.set(key, view)
    return json(200, view)
  })

  on('DELETE', '/orgs/:org/services/:service/otel/sentry-dsn', (m, _b, url) => {
    if (isViewer()) return err(403, 'forbidden', 'member role required')
    const found = findServiceAndEnv(m[1]!, m[2]!, url.searchParams.get('environment_id') || '')
    if (!found) return err(404, 'not_found', 'service not found')
    sentryKeys.delete(`${m[1]}:${found.svc.id}:${found.env.id}`)
    return new Response(null, { status: 204 })
  })

  on('GET', '/orgs/:org/services/:service/otel/sourcemaps', (m, _b, url) => {
    const svc = F.services.find((s) => s.id === m[2] && F.projects.some((p) => p.id === s.project_id && p.org_id === m[1]))
    if (!svc) return err(404, 'not_found', 'service not found')
    const releaseFilter = (url.searchParams.get('release') || '').trim()
    const items = seedSourceMaps(m[1]!, svc.id).filter((it) => !releaseFilter || it.release === releaseFilter)
    return json(200, { items })
  })

  on('POST', '/orgs/:org/services/:service/otel/sourcemaps', (m, body) => {
    if (isViewer()) return err(403, 'forbidden', 'member role required')
    const svc = F.services.find((s) => s.id === m[2] && F.projects.some((p) => p.id === s.project_id && p.org_id === m[1]))
    if (!svc) return err(404, 'not_found', 'service not found')
    const release = String(body?.release || '').trim()
    const files: { path?: string; map?: string }[] = Array.isArray(body?.files) ? body.files : []
    if (!release) return err(422, 'invalid', 'release is required', 'release')
    if (files.length === 0) return err(422, 'invalid', 'at least one source map file is required', 'files')
    const list = seedSourceMaps(m[1]!, svc.id)
    const created: OTelSourceMapMeta[] = []
    for (const f of files) {
      const fp = String(f.path || '').trim()
      const raw = String(f.map || '')
      if (!fp) return err(422, 'invalid', 'file path is required', 'files')
      try {
        const parsed = JSON.parse(raw)
        if (parsed?.version !== 3 || typeof parsed?.mappings !== 'string') {
          return err(422, 'invalid', `invalid source map v3 JSON for ${fp}`, 'files')
        }
      } catch {
        return err(422, 'invalid', `invalid source map JSON for ${fp}`, 'files')
      }
      const existingIdx = list.findIndex((x) => x.release === release && x.file_path === fp)
      const meta: OTelSourceMapMeta = {
        id: existingIdx >= 0 ? list[existingIdx]!.id : `sm_mock_${++smSeq}`,
        service_id: svc.id,
        release,
        deployment_id: body?.deployment_id ? String(body.deployment_id) : undefined,
        file_path: fp,
        size_bytes: new TextEncoder().encode(raw).length,
        uploaded_by: 'usr_chen',
        created_at: new Date().toISOString(),
      }
      if (existingIdx >= 0) list[existingIdx] = meta
      else list.unshift(meta)
      created.push(meta)
    }
    return json(201, { items: created })
  })

  on('DELETE', '/orgs/:org/services/:service/otel/sourcemaps/:sourcemap', (m) => {
    if (isViewer()) return err(403, 'forbidden', 'member role required')
    const svc = F.services.find((s) => s.id === m[2] && F.projects.some((p) => p.id === s.project_id && p.org_id === m[1]))
    if (!svc) return err(404, 'not_found', 'service not found')
    const list = seedSourceMaps(m[1]!, svc.id)
    const idx = list.findIndex((x) => x.id === m[3])
    if (idx < 0) return err(404, 'not_found', 'source map not found')
    list.splice(idx, 1)
    return new Response(null, { status: 204 })
  })
}
