// OpenTelemetry API client, types, waterfall tree builder, and destination form helpers.
import { request } from './api'
import { endpointOrigin, newRowKey, type HeaderRow } from './log-drains'
import type { EnvKind, OTelMode, OTelSignal, Service } from './types'
import { safeHttpUrl } from './utils'

export interface OTelPlatformSettings {
  enabled: boolean
  cpu_limit: number
  memory_limit_mb: number
  retention_days: number
  warm_retention_days?: number
  max_storage_mb_per_org: number
  grpc_port?: number
}

export interface OTelNodeStatus {
  node: string
  state: string
  version: string
  error?: string
  rss_bytes: number
  isolated: boolean
  grpc_port?: number
  edge_tracing?: boolean
  spans_in: number
  metrics_in: number
  logs_in: number
  dropped: number
  rate_limited: number
  batches_sent: number
  batches_failed: number
}

export interface OTelOrgStorage {
  org_id: string
  org_slug: string
  traces_bytes: number
  metrics_bytes: number
  warm_bytes?: number
  warm_retention_days?: number
  total_bytes: number
  max_bytes: number
  retention_days: number
  trace_count: number
  oldest_trace_at?: string
}

export interface OTelPlatformView {
  settings: OTelPlatformSettings
  nodes: OTelNodeStatus[]
  org_storage: OTelOrgStorage[]
}

export type OTelDataStatus = 'receiving' | 'idle' | 'never_received' | 'rate_limited' | 'plugin_offline' | 'disabled' | (string & {})

export interface OTelOverviewItem {
  service_id: string
  service_name: string
  service_slug: string
  mode: OTelMode
  active: boolean
  data_status: OTelDataStatus
  last_received_at?: string
  requests_1h: number
  error_rate_1h: number
  p95_ms_1h: number
}

export interface OTelProjectOverview {
  plugin_enabled: boolean
  capability_enabled: boolean
  items: OTelOverviewItem[]
}

export interface OTelServiceMapEdge {
  source_service_id: string
  source_service_name: string
  target_service_id: string
  target_service_name: string
  calls: number
  errors: number
  error_rate: number
  avg_ms: number
}

export interface OTelServiceMap {
  edges: OTelServiceMapEdge[]
}

export interface OTelEnvPreviewVar {
  key: string
  value: string
  masked?: boolean
}

export interface OTelEnvPreview {
  active: boolean
  reason?: string
  data_status: OTelDataStatus
  last_received_at?: string
  variables: OTelEnvPreviewVar[]
}

export interface OTelRedBucket {
  bucket: string
  requests: number
  errors: number
  error_rate: number
  p50_ms: number
  p95_ms: number
  p99_ms: number
  avg_ms: number
}

export interface OTelOperationStats {
  operation: string
  requests: number
  errors: number
  error_rate: number
  p50_ms: number
  p95_ms: number
  p99_ms: number
  avg_ms: number
  total_time_ms: number
  time_share: number
}

export interface OTelRedResponse {
  from: string
  to: string
  resolution_seconds?: number
  total_requests: number
  total_errors: number
  error_rate: number
  p50_ms: number
  p95_ms: number
  p99_ms: number
  series: OTelRedBucket[]
  operations: OTelOperationStats[]
}

export interface OTelTraceSummary {
  id?: number
  trace_id: string
  request_id?: string
  service_id: string
  service_name?: string
  environment_id?: string
  deployment_id?: string
  root_span_name?: string
  operation?: string
  http_method?: string
  http_route?: string
  http_status?: number
  status: string
  started_at: string
  duration_ms: number
  span_count: number
  error_count?: number
  error_span_count?: number
  error_type?: string
  error_message?: string
  error_group?: string
}

export interface OTelSpanEvent {
  name: string
  time_unix_ns: number
  attributes?: Record<string, unknown>
}

export interface OTelSpan {
  trace_id: string
  span_id: string
  parent_span_id?: string
  service_id: string
  service_name: string
  environment_id: string
  name: string
  kind: string
  start_unix_ns: number
  duration_ms: number
  status: string
  status_message?: string
  attributes?: Record<string, unknown>
  events?: OTelSpanEvent[]
}

export interface OTelTraceDetail {
  trace_id: string
  request_id?: string
  started_at: string
  duration_ms: number
  status: string
  span_count: number
  error_count: number
  services: string[]
  spans: OTelSpan[]
  external_url?: string
}

export type OTelDestTargetType = 'external' | 'service'
export type OTelDestProtocol = 'http' | 'grpc'

export interface OTelDestinationStatus {
  last_success_at?: string
  last_error_at?: string
  last_error_class?: string
  traces_sent: number
  metrics_sent: number
  logs_sent: number
  dropped: number
  failed: number
  queued: number
}

export interface OTelDestination {
  id: string
  name: string
  target_type: OTelDestTargetType
  protocol: OTelDestProtocol
  endpoint?: string
  target_service_id?: string
  target_port?: number
  headers: { name: string; last4: string }[]
  signals: OTelSignal[]
  project_ids: string[]
  include_previews: boolean
  trace_url_template?: string
  enabled: boolean
  created_at: string
  updated_at: string
  status: OTelDestinationStatus
}

export interface OTelDestinationInput {
  name: string
  target_type: OTelDestTargetType
  protocol: OTelDestProtocol
  endpoint?: string
  target_service_id?: string
  target_port?: number
  headers: { name: string; value?: string }[]
  signals: OTelSignal[]
  project_ids: string[]
  include_previews: boolean
  trace_url_template?: string
  enabled: boolean
}

export interface OTelDestinationsView {
  items: OTelDestination[]
  storage: OTelOrgStorage
}

export interface OTelDestinationTestResult {
  ok: boolean
  error_class?: string
  status_code?: number
}

export interface OTelTraceQuery {
  environment_id?: string
  service_id?: string
  status?: string
  operation?: string
  http_status?: number
  deployment_id?: string
  min_duration_ms?: number
  trace_id?: string
  request_id?: string
  from?: string
  to?: string
  limit?: number
  before_id?: number
}

// ---------- Built-in Lightweight Error Tracking ----------

export type OTelErrorStatus = 'open' | 'regressed' | 'resolved' | 'ignored'
export type OTelErrorStatusFilter = 'unresolved' | 'open' | 'regressed' | 'resolved' | 'ignored' | 'all'
export const OTEL_ERROR_RANGES = ['24h', '7d', '14d', '30d', 'all'] as const
export type OTelErrorRange = (typeof OTEL_ERROR_RANGES)[number]
export const OTEL_ERROR_SORTS = ['last_seen', 'first_seen', 'count'] as const
export type OTelErrorSort = (typeof OTEL_ERROR_SORTS)[number]

export interface OTelErrorBucket {
  bucket: string
  count: number
}

export interface OTelErrorAssignee {
  id: string
  name: string
  email: string
}

export interface OTelErrorCounts {
  open: number
  regressed: number
  resolved: number
  ignored: number
}

export interface OTelErrorIssue {
  id: string
  org_id: string
  project_id: string
  service_id: string
  service_name?: string
  environment_id: string
  fingerprint: string
  error_type: string
  title: string
  culprit: string
  status: OTelErrorStatus
  assigned_to: string
  assignee?: OTelErrorAssignee
  resolved_at?: string
  resolved_in_deployment_id?: string
  regressed_at?: string
  first_seen_at: string
  first_deployment_id?: string
  first_commit_sha?: string
  last_seen_at: string
  last_deployment_id?: string
  last_commit_sha?: string
  total_count: number
  sample_trace_id?: string
  sample_span_id?: string
  sample_route?: string
  buckets: OTelErrorBucket[]
}

export interface OTelErrorIssueDetail extends OTelErrorIssue {
  sample_message: string
  sample_stacktrace: string
  sample_attrs: Record<string, string>
  buckets_1h: OTelErrorBucket[]
  buckets_1d?: OTelErrorBucket[]
}

export interface OTelErrorIssueList {
  items: OTelErrorIssue[]
  counts: OTelErrorCounts
  next: string
}

export interface OTelErrorQuery {
  environment_id?: string
  service_id?: string
  status?: OTelErrorStatusFilter
  q?: string
  range?: OTelErrorRange
  sort?: OTelErrorSort
  limit?: number
  cursor?: string
}

export interface OTelErrorUpdateInput {
  status?: 'open' | 'resolved' | 'ignored'
  assigned_to?: string
}

export interface OTelSentryDSNView {
  enabled: boolean
  project_num?: number
  dsn?: string
  dsn_masked?: string
  key_last4?: string
  ingest_url?: string
  environment_id?: string
  created_at?: string
}

export interface OTelSourceMapMeta {
  id: string
  service_id: string
  release: string
  deployment_id?: string
  file_path: string
  size_bytes: number
  uploaded_by?: string
  created_at: string
}

export interface OTelSourceMapUploadFile {
  path: string
  map: string
}

const enc = (s: string) => encodeURIComponent(s)
const orgRoot = (org: string) => `/orgs/${enc(org)}`

export const otelAPI = {
  platform: () => request<OTelPlatformView>('/plugins/otel'),
  putPlatform: (body: OTelPlatformSettings) => request<OTelPlatformView>('/plugins/otel', { method: 'PUT', body }),

  projectOverview: (org: string, project: string, environment_id?: string) =>
    request<OTelProjectOverview>(`${orgRoot(org)}/projects/${enc(project)}/otel/overview`, {
      query: { environment_id },
    }),
  projectTraces: (org: string, project: string, q: OTelTraceQuery) =>
    request<{ items: OTelTraceSummary[] }>(`${orgRoot(org)}/projects/${enc(project)}/otel/traces`, {
      query: q as Record<string, string | number | undefined>,
    }),
  projectServiceMap: (org: string, project: string, q: { environment_id?: string; from?: string; to?: string }) =>
    request<OTelServiceMap>(`${orgRoot(org)}/projects/${enc(project)}/otel/service-map`, {
      query: q,
    }),

  serviceEnvPreview: (org: string, service: string, environment_id?: string) =>
    request<OTelEnvPreview>(`${orgRoot(org)}/services/${enc(service)}/otel/env-preview`, {
      query: { environment_id },
    }),
  serviceRed: (org: string, service: string, q: { environment_id?: string; from?: string; to?: string }) =>
    request<OTelRedResponse>(`${orgRoot(org)}/services/${enc(service)}/otel/red`, {
      query: q,
    }),
  serviceTraces: (org: string, service: string, q: OTelTraceQuery) =>
    request<{ items: OTelTraceSummary[] }>(`${orgRoot(org)}/services/${enc(service)}/otel/traces`, {
      query: q as Record<string, string | number | undefined>,
    }),

  trace: (org: string, traceId: string) =>
    request<OTelTraceDetail>(`${orgRoot(org)}/traces/${enc(traceId)}`),

  projectErrors: (org: string, project: string, q: OTelErrorQuery) =>
    request<OTelErrorIssueList>(`${orgRoot(org)}/projects/${enc(project)}/errors`, {
      query: q as Record<string, string | number | undefined>,
    }),
  serviceErrors: (org: string, service: string, q: OTelErrorQuery) =>
    request<OTelErrorIssueList>(`${orgRoot(org)}/services/${enc(service)}/errors`, {
      query: q as Record<string, string | number | undefined>,
    }),
  errorDetail: (org: string, issueId: string) =>
    request<OTelErrorIssueDetail>(`${orgRoot(org)}/errors/${enc(issueId)}`),
  updateError: (org: string, issueId: string, body: OTelErrorUpdateInput) =>
    request<OTelErrorIssueDetail>(`${orgRoot(org)}/errors/${enc(issueId)}`, { method: 'PATCH', body }),
  deleteError: (org: string, issueId: string) =>
    request<void>(`${orgRoot(org)}/errors/${enc(issueId)}`, { method: 'DELETE' }),

  serviceSentryDSN: (org: string, service: string, environment_id?: string) =>
    request<OTelSentryDSNView>(`${orgRoot(org)}/services/${enc(service)}/otel/sentry-dsn`, {
      query: { environment_id },
    }),
  createServiceSentryDSN: (org: string, service: string, environment_id?: string) =>
    request<OTelSentryDSNView>(`${orgRoot(org)}/services/${enc(service)}/otel/sentry-dsn`, {
      method: 'POST',
      body: environment_id ? { environment_id } : {},
    }),
  deleteServiceSentryDSN: (org: string, service: string, environment_id?: string) =>
    request<void>(`${orgRoot(org)}/services/${enc(service)}/otel/sentry-dsn`, {
      method: 'DELETE',
      query: { environment_id },
    }),
  serviceSourceMaps: (org: string, service: string, release?: string) =>
    request<{ items: OTelSourceMapMeta[] }>(`${orgRoot(org)}/services/${enc(service)}/otel/sourcemaps`, {
      query: { release: release || undefined },
    }),
  uploadServiceSourceMaps: (
    org: string,
    service: string,
    body: { release: string; deployment_id?: string; files: OTelSourceMapUploadFile[] },
  ) =>
    request<{ items: OTelSourceMapMeta[] }>(`${orgRoot(org)}/services/${enc(service)}/otel/sourcemaps`, {
      method: 'POST',
      body,
    }),
  deleteServiceSourceMap: (org: string, service: string, sourcemapId: string) =>
    request<void>(`${orgRoot(org)}/services/${enc(service)}/otel/sourcemaps/${enc(sourcemapId)}`, {
      method: 'DELETE',
    }),

  destinations: (org: string) =>
    request<OTelDestinationsView>(`${orgRoot(org)}/otel-destinations`),
  createDestination: (org: string, body: OTelDestinationInput) =>
    request<OTelDestination>(`${orgRoot(org)}/otel-destinations`, { method: 'POST', body }),
  updateDestination: (org: string, id: string, body: OTelDestinationInput) =>
    request<OTelDestination>(`${orgRoot(org)}/otel-destinations/${enc(id)}`, { method: 'PUT', body }),
  deleteDestination: (org: string, id: string) =>
    request<void>(`${orgRoot(org)}/otel-destinations/${enc(id)}`, { method: 'DELETE' }),
  testDestination: (org: string, id: string) =>
    request<OTelDestinationTestResult>(`${orgRoot(org)}/otel-destinations/${enc(id)}/test`, { method: 'POST' }),
}

// ---------- Time range helpers ----------

export const OTEL_RANGES = ['15m', '1h', '6h', '24h', '7d', '30d', '90d', '180d', '1y', '3y'] as const
export type OTelRange = (typeof OTEL_RANGES)[number]

const RANGE_MS: Record<OTelRange, number> = {
  '15m': 15 * 60_000,
  '1h': 60 * 60_000,
  '6h': 6 * 60 * 60_000,
  '24h': 24 * 60 * 60_000,
  '7d': 7 * 86_400_000,
  '30d': 30 * 86_400_000,
  '90d': 90 * 86_400_000,
  '180d': 180 * 86_400_000,
  '1y': 365 * 86_400_000,
  '3y': 1095 * 86_400_000,
}

export function otelRangeWindow(range: OTelRange, now = Date.now()): { from: string; to: string } {
  const end = Math.ceil(now / 60_000) * 60_000
  return {
    from: new Date(end - RANGE_MS[range]).toISOString(),
    to: new Date(end).toISOString(),
  }
}

// ---------- Eligibility & Formatting ----------

/** Mirrors backend eligibility: non-database, non-platform-managed service while platform plugin is on. */
export function isOtelConfigurableService(svc: Pick<Service, 'source' | 'd2'> | undefined): boolean {
  if (!svc) return false
  return svc.source.type !== 'database' && !svc.d2
}

/** Whether a service's OTel tab is active (plugin on + eligible + effective mode + preview opt-in). */
export function serviceOtelActive(
  svc: Pick<Service, 'source' | 'd2' | 'otel'> | undefined,
  pluginEnabled: boolean | undefined,
  capabilityEnabled: boolean | undefined,
  envKind?: EnvKind,
): boolean {
  if (!pluginEnabled || !isOtelConfigurableService(svc)) return false
  const mode = svc?.otel?.mode ?? 'auto'
  if (mode === 'off') return false
  if (mode !== 'on' && !capabilityEnabled) return false
  if (envKind === 'preview' && !svc?.otel?.include_previews) return false
  return true
}

export function fmtDurationMs(ms: number | undefined | null): string {
  if (ms === undefined || ms === null || !Number.isFinite(ms)) return '—'
  if (ms < 1) return `${ms.toFixed(2)} ms`
  if (ms < 100) return `${ms.toFixed(1)} ms`
  if (ms < 1000) return `${Math.round(ms)} ms`
  return `${(ms / 1000).toFixed(2)} s`
}

export function fmtErrorRate(rate: number | undefined | null): string {
  if (rate === undefined || rate === null || !Number.isFinite(rate)) return '—'
  const pct = rate * 100
  if (pct === 0) return '0%'
  if (pct < 0.1) return '<0.1%'
  if (pct < 10) return `${pct.toFixed(2)}%`
  return `${pct.toFixed(1)}%`
}

export function traceOperation(tr: OTelTraceSummary): string {
  return tr.operation || tr.root_span_name || [tr.http_method, tr.http_route].filter(Boolean).join(' ') || tr.trace_id.slice(0, 12)
}

export function traceErrorCount(tr: OTelTraceSummary): number {
  return tr.error_count ?? tr.error_span_count ?? (tr.status === 'error' ? 1 : 0)
}

export function validTraceUrlTemplate(raw: string): boolean {
  const s = raw.trim()
  if (!s) return true
  const test = s.replaceAll('{{trace_id}}', '0123456789abcdef0123456789abcdef').replaceAll('{trace_id}', '0123456789abcdef0123456789abcdef')
  const safe = safeHttpUrl(test)
  return !!safe && safe.startsWith('https://')
}

// ---------- Span Waterfall Tree & Critical Path ----------

export interface WaterfallRow {
  span: OTelSpan
  depth: number
  offsetPct: number
  widthPct: number
  startOffsetMs: number
  selfMs: number
  hasChildren: boolean
  critical: boolean
}

export interface WaterfallModel {
  rows: WaterfallRow[]
  totalMs: number
  traceStartNs: number
  serviceColors: Map<string, string>
}

// High-contrast warm/cool tones that remain legible in both light and dark themes.
const SERVICE_PALETTE = [
  'var(--info)',
  'var(--success)',
  'var(--accent)',
  '#8b5cf6',
  '#0d9488',
  '#d97706',
]

export function buildSpanTree(spans: OTelSpan[]): WaterfallModel {
  if (!spans.length) return { rows: [], totalMs: 0, traceStartNs: 0, serviceColors: new Map() }

  let minStartNs = Infinity
  let maxEndNs = -Infinity
  for (const sp of spans) {
    const start = sp.start_unix_ns
    const end = start + Math.max(0, sp.duration_ms) * 1e6
    if (start < minStartNs) minStartNs = start
    if (end > maxEndNs) maxEndNs = end
  }
  const totalNs = Math.max(1, maxEndNs - minStartNs)
  const totalMs = totalNs / 1e6

  const byId = new Map<string, OTelSpan>()
  const children = new Map<string, OTelSpan[]>()
  for (const sp of spans) byId.set(sp.span_id, sp)

  const roots: OTelSpan[] = []
  for (const sp of spans) {
    const pid = sp.parent_span_id
    if (pid && pid !== sp.span_id && byId.has(pid)) {
      const list = children.get(pid) ?? []
      list.push(sp)
      children.set(pid, list)
    } else {
      roots.push(sp)
    }
  }
  const byStart = (a: OTelSpan, b: OTelSpan) => a.start_unix_ns - b.start_unix_ns || b.duration_ms - a.duration_ms
  roots.sort(byStart)
  for (const list of children.values()) list.sort(byStart)

  // Compute critical path: walk from the root with the latest end time down through the
  // child that finishes latest (dominant blocking path).
  const critical = new Set<string>()
  const markCritical = (sp: OTelSpan) => {
    critical.add(sp.span_id)
    const kids = children.get(sp.span_id)
    if (!kids?.length) return
    let best = kids[0]!
    let bestEnd = best.start_unix_ns + best.duration_ms * 1e6
    for (const k of kids.slice(1)) {
      const end = k.start_unix_ns + k.duration_ms * 1e6
      if (end > bestEnd) {
        best = k
        bestEnd = end
      }
    }
    if (best.duration_ms >= sp.duration_ms * 0.15) markCritical(best)
  }
  if (roots.length) {
    let mainRoot = roots[0]!
    for (const r of roots.slice(1)) {
      if (r.duration_ms > mainRoot.duration_ms) mainRoot = r
    }
    markCritical(mainRoot)
  }

  const serviceColors = new Map<string, string>()
  const colorFor = (name: string) => {
    let c = serviceColors.get(name)
    if (!c) {
      c = SERVICE_PALETTE[serviceColors.size % SERVICE_PALETTE.length]!
      serviceColors.set(name, c)
    }
    return c
  }

  const rows: WaterfallRow[] = []
  const visited = new Set<string>()
  const walk = (sp: OTelSpan, depth: number) => {
    if (visited.has(sp.span_id)) return
    visited.add(sp.span_id)
    colorFor(sp.service_name || sp.service_id)
    const kids = children.get(sp.span_id) ?? []
    const startOffsetNs = Math.max(0, sp.start_unix_ns - minStartNs)
    const durNs = Math.max(0, sp.duration_ms * 1e6)
    const childSumMs = kids.reduce((acc, k) => acc + Math.max(0, k.duration_ms), 0)
    const selfMs = Math.max(0, sp.duration_ms - childSumMs)
    rows.push({
      span: sp,
      depth,
      startOffsetMs: startOffsetNs / 1e6,
      offsetPct: Math.min(100, (startOffsetNs / totalNs) * 100),
      widthPct: Math.max(0.6, Math.min(100 - (startOffsetNs / totalNs) * 100, (durNs / totalNs) * 100)),
      selfMs,
      hasChildren: kids.length > 0,
      critical: critical.has(sp.span_id),
    })
    for (const k of kids) walk(k, depth + 1)
  }
  for (const r of roots) walk(r, 0)
  for (const sp of spans) if (!visited.has(sp.span_id)) walk(sp, 0)

  return { rows, totalMs, traceStartNs: minStartNs, serviceColors }
}

// ---------- Destination Form Helpers ----------

export const MAX_OTEL_DEST_HEADERS = 16
export const ALL_OTEL_SIGNALS: readonly OTelSignal[] = ['traces', 'metrics', 'logs']

export interface OTelDestForm {
  name: string
  targetType: OTelDestTargetType
  protocol: OTelDestProtocol
  endpoint: string
  targetServiceId: string
  targetPort: string
  headers: HeaderRow[]
  signals: OTelSignal[]
  allProjects: boolean
  projectIds: string[]
  includePreviews: boolean
  traceUrlTemplate: string
  enabled: boolean
}

export function otelDestFormFrom(d?: OTelDestination, defaultProjectId?: string): OTelDestForm {
  const scopedDefault = !d && !!defaultProjectId
  return {
    name: d?.name ?? '',
    targetType: d?.target_type ?? 'external',
    protocol: d?.protocol ?? 'http',
    endpoint: d?.endpoint ?? '',
    targetServiceId: d?.target_service_id ?? '',
    targetPort: d?.target_port ? String(d.target_port) : '',
    headers: (d?.headers ?? []).map((h) => ({
      key: newRowKey(),
      name: h.name,
      value: '',
      saved: { last4: h.last4 },
      replacing: false,
    })),
    signals: d?.signals?.length ? [...d.signals] : ['traces', 'metrics', 'logs'],
    allProjects: scopedDefault ? false : !d || d.project_ids.length === 0,
    projectIds: scopedDefault ? [defaultProjectId] : (d?.project_ids ?? []),
    includePreviews: d?.include_previews ?? false,
    traceUrlTemplate: d?.trace_url_template ?? '',
    enabled: d?.enabled ?? true,
  }
}

/** Saved header credentials must be re-entered if target host/service or protocol changes. */
export function otelDestOriginChanged(d: OTelDestination | undefined, f: OTelDestForm): boolean {
  if (!d) return false
  if (d.target_type !== f.targetType || d.protocol !== f.protocol) return true
  if (f.targetType === 'external') {
    return endpointOrigin(d.endpoint ?? '') !== endpointOrigin(f.endpoint)
  }
  return (d.target_service_id ?? '') !== f.targetServiceId.trim() || String(d.target_port ?? '') !== f.targetPort.trim()
}

export function otelDestRowsNeedingValue(d: OTelDestination | undefined, f: OTelDestForm): number[] {
  if (!otelDestOriginChanged(d, f)) return []
  return f.headers.flatMap((h, i) => (h.saved && (!h.replacing || !h.value) ? [i] : []))
}

export function otelDestBody(f: OTelDestForm): OTelDestinationInput {
  return {
    name: f.name.trim(),
    target_type: f.targetType,
    protocol: f.protocol,
    ...(f.targetType === 'external'
      ? { endpoint: f.endpoint.trim() }
      : {
          target_service_id: f.targetServiceId.trim(),
          target_port: Number(f.targetPort) || (f.protocol === 'grpc' ? 4317 : 4318),
        }),
    headers: f.headers.map((h) =>
      h.saved && !h.replacing ? { name: h.name } : { name: h.name.trim(), value: h.value },
    ),
    signals: f.signals.length ? f.signals : ['traces'],
    project_ids: f.allProjects ? [] : f.projectIds,
    include_previews: f.includePreviews,
    ...(f.traceUrlTemplate.trim() ? { trace_url_template: f.traceUrlTemplate.trim() } : {}),
    enabled: f.enabled,
  }
}

export type OTelDestHealth = 'disabled' | 'never' | 'ok' | 'failing'

const tsMs = (iso?: string) => {
  const t = iso ? Date.parse(iso) : NaN
  return Number.isNaN(t) || t <= 0 ? 0 : t
}

export function otelDestHealth(d: Pick<OTelDestination, 'enabled' | 'status'>): OTelDestHealth {
  if (!d.enabled) return 'disabled'
  const ok = tsMs(d.status.last_success_at)
  const bad = tsMs(d.status.last_error_at)
  if (!ok && !bad) return 'never'
  return bad > ok ? 'failing' : 'ok'
}

export function otelDestCurrentError(d: Pick<OTelDestination, 'status'>): string | undefined {
  const ok = tsMs(d.status.last_success_at)
  const bad = tsMs(d.status.last_error_at)
  return bad > ok ? d.status.last_error_class || undefined : undefined
}

// ---------- External OTel Provider Presets ----------

export type OTelProviderId =
  | 'grafana'
  | 'axiom'
  | 'datadog'
  | 'honeycomb'
  | 'betterstack'
  | 'newrelic'
  | 'signoz'
  | 'custom'

export interface OTelProviderRegion {
  id: string
  label: string
  endpoint: string
}

export type OTelProviderAuthFieldKey = 'instanceId' | 'token' | 'dataset'

export interface OTelProviderAuthValues {
  instanceId: string
  token: string
  dataset: string
}

export const EMPTY_OTEL_PROVIDER_AUTH: OTelProviderAuthValues = {
  instanceId: '',
  token: '',
  dataset: '',
}

export interface OTelProviderPreset {
  id: OTelProviderId
  /** Fixed vendor name for brand presets; 'custom' uses a localized label. */
  brand?: string
  defaultName: string
  defaultProtocol: OTelDestProtocol
  /** Recommended project scope when creating from org settings ('project' for Dataset/Source-bound vendors). */
  defaultScope: 'all' | 'project'
  defaultEndpoint: string
  endpointPlaceholder: string
  regions?: readonly OTelProviderRegion[]
  /** Lowercased header names assembled automatically by this preset. */
  managedHeaders: readonly string[]
  /** Display summary chips for headers auto-assembled on save (never includes secret values). */
  headerPreview: readonly string[]
  fields: readonly OTelProviderAuthFieldKey[]
  optionalFields?: readonly OTelProviderAuthFieldKey[]
}

export const OTEL_PROVIDER_PRESETS: readonly OTelProviderPreset[] = [
  {
    id: 'grafana',
    brand: 'Grafana Cloud',
    defaultName: 'Grafana Cloud',
    defaultProtocol: 'http',
    defaultScope: 'all',
    defaultEndpoint: 'https://otlp-gateway-prod-us-east-0.grafana.net/otlp',
    endpointPlaceholder: 'https://otlp-gateway-prod-us-east-0.grafana.net/otlp',
    regions: [
      { id: 'us-east-0', label: 'US East (prod-us-east-0)', endpoint: 'https://otlp-gateway-prod-us-east-0.grafana.net/otlp' },
      { id: 'us-central-0', label: 'US Central (prod-us-central-0)', endpoint: 'https://otlp-gateway-prod-us-central-0.grafana.net/otlp' },
      { id: 'eu-west-0', label: 'EU West (prod-eu-west-0)', endpoint: 'https://otlp-gateway-prod-eu-west-0.grafana.net/otlp' },
      { id: 'eu-west-2', label: 'EU West 2 (prod-eu-west-2)', endpoint: 'https://otlp-gateway-prod-eu-west-2.grafana.net/otlp' },
      { id: 'ap-southeast-1', label: 'AP Southeast (prod-ap-southeast-1)', endpoint: 'https://otlp-gateway-prod-ap-southeast-1.grafana.net/otlp' },
    ],
    managedHeaders: ['authorization'],
    headerPreview: ['Authorization: Basic …'],
    fields: ['instanceId', 'token'],
  },
  {
    id: 'axiom',
    brand: 'Axiom',
    defaultName: 'Axiom',
    defaultProtocol: 'http',
    defaultScope: 'project',
    defaultEndpoint: 'https://api.axiom.co',
    endpointPlaceholder: 'https://api.axiom.co',
    regions: [
      { id: 'us', label: 'US (api.axiom.co)', endpoint: 'https://api.axiom.co' },
      { id: 'eu', label: 'EU (api.eu.axiom.co)', endpoint: 'https://api.eu.axiom.co' },
    ],
    managedHeaders: ['authorization', 'x-axiom-dataset'],
    headerPreview: ['Authorization: Bearer …', 'X-Axiom-Dataset'],
    fields: ['token', 'dataset'],
  },
  {
    id: 'datadog',
    brand: 'Datadog',
    defaultName: 'Datadog',
    defaultProtocol: 'http',
    defaultScope: 'all',
    defaultEndpoint: 'https://otlp.datadoghq.com',
    endpointPlaceholder: 'https://otlp.datadoghq.com',
    regions: [
      { id: 'us1', label: 'US1 (datadoghq.com)', endpoint: 'https://otlp.datadoghq.com' },
      { id: 'eu1', label: 'EU1 (datadoghq.eu)', endpoint: 'https://otlp.datadoghq.eu' },
      { id: 'us3', label: 'US3 (us3.datadoghq.com)', endpoint: 'https://otlp.us3.datadoghq.com' },
      { id: 'us5', label: 'US5 (us5.datadoghq.com)', endpoint: 'https://otlp.us5.datadoghq.com' },
      { id: 'ap1', label: 'AP1 (ap1.datadoghq.com)', endpoint: 'https://otlp.ap1.datadoghq.com' },
    ],
    managedHeaders: ['dd-api-key'],
    headerPreview: ['dd-api-key'],
    fields: ['token'],
  },
  {
    id: 'honeycomb',
    brand: 'Honeycomb',
    defaultName: 'Honeycomb',
    defaultProtocol: 'http',
    defaultScope: 'all',
    defaultEndpoint: 'https://api.honeycomb.io',
    endpointPlaceholder: 'https://api.honeycomb.io',
    regions: [
      { id: 'us', label: 'US (api.honeycomb.io)', endpoint: 'https://api.honeycomb.io' },
      { id: 'eu', label: 'EU (api.eu1.honeycomb.io)', endpoint: 'https://api.eu1.honeycomb.io' },
    ],
    managedHeaders: ['x-honeycomb-team', 'x-honeycomb-dataset'],
    headerPreview: ['x-honeycomb-team', 'x-honeycomb-dataset'],
    fields: ['token', 'dataset'],
    optionalFields: ['dataset'],
  },
  {
    id: 'betterstack',
    brand: 'Better Stack',
    defaultName: 'Better Stack',
    defaultProtocol: 'http',
    defaultScope: 'project',
    defaultEndpoint: 'https://in-otel.betterstack.com',
    endpointPlaceholder: 'https://in-otel.betterstack.com',
    managedHeaders: ['authorization'],
    headerPreview: ['Authorization: Bearer …'],
    fields: ['token'],
  },
  {
    id: 'newrelic',
    brand: 'New Relic',
    defaultName: 'New Relic',
    defaultProtocol: 'http',
    defaultScope: 'all',
    defaultEndpoint: 'https://otlp.nr-data.net',
    endpointPlaceholder: 'https://otlp.nr-data.net',
    regions: [
      { id: 'us', label: 'US (otlp.nr-data.net)', endpoint: 'https://otlp.nr-data.net' },
      { id: 'eu', label: 'EU (otlp.eu.nr-data.net)', endpoint: 'https://otlp.eu.nr-data.net' },
    ],
    managedHeaders: ['api-key'],
    headerPreview: ['api-key'],
    fields: ['token'],
  },
  {
    id: 'signoz',
    brand: 'SigNoz',
    defaultName: 'SigNoz',
    defaultProtocol: 'http',
    defaultScope: 'all',
    defaultEndpoint: 'https://ingest.us.signoz.cloud:443',
    endpointPlaceholder: 'https://ingest.us.signoz.cloud:443',
    regions: [
      { id: 'us', label: 'US (ingest.us.signoz.cloud)', endpoint: 'https://ingest.us.signoz.cloud:443' },
      { id: 'eu', label: 'EU (ingest.eu.signoz.cloud)', endpoint: 'https://ingest.eu.signoz.cloud:443' },
      { id: 'in', label: 'IN (ingest.in.signoz.cloud)', endpoint: 'https://ingest.in.signoz.cloud:443' },
    ],
    managedHeaders: ['signoz-ingestion-key'],
    headerPreview: ['signoz-ingestion-key'],
    fields: ['token'],
  },
  {
    id: 'custom',
    defaultName: '',
    defaultProtocol: 'http',
    defaultScope: 'all',
    defaultEndpoint: '',
    endpointPlaceholder: 'https://otlp.example.com',
    managedHeaders: [],
    headerPreview: [],
    fields: [],
  },
] as const

export function getOTelProviderPreset(id: OTelProviderId): OTelProviderPreset {
  return OTEL_PROVIDER_PRESETS.find((p) => p.id === id) ?? OTEL_PROVIDER_PRESETS[OTEL_PROVIDER_PRESETS.length - 1]!
}

/** Detect a matching built-in provider preset when editing an existing external destination. */
export function detectOTelProvider(d?: Pick<OTelDestination, 'target_type' | 'endpoint' | 'headers'>): OTelProviderId {
  if (!d || d.target_type !== 'external') return 'custom'
  let host = ''
  try {
    host = new URL(d.endpoint ?? '').hostname.toLowerCase()
  } catch {
    host = ''
  }
  const hdrs = new Set((d.headers ?? []).map((h) => h.name.toLowerCase()))
  if (host.endsWith('.grafana.net')) return 'grafana'
  if (host.endsWith('.axiom.co') || host === 'axiom.co' || hdrs.has('x-axiom-dataset')) return 'axiom'
  if (host.endsWith('.datadoghq.com') || host.endsWith('.datadoghq.eu') || hdrs.has('dd-api-key')) return 'datadog'
  if (host.endsWith('.honeycomb.io') || hdrs.has('x-honeycomb-team')) return 'honeycomb'
  if (host.endsWith('.betterstack.com') || host.endsWith('.betterstackdata.com')) return 'betterstack'
  if (host.endsWith('.nr-data.net')) return 'newrelic'
  if (host.endsWith('.signoz.cloud') || hdrs.has('signoz-ingestion-key')) return 'signoz'
  return 'custom'
}

/** UTF-8 safe base64 encoder for HTTP Basic auth headers. */
export function encodeBase64Utf8(raw: string): string {
  const bytes = new TextEncoder().encode(raw)
  let bin = ''
  for (const b of bytes) bin += String.fromCharCode(b)
  return btoa(bin)
}

/** Normalize a Bearer token value without double-prefixing if the user pasted "Bearer ...". */
export function bearerHeaderValue(raw: string): string {
  const v = raw.trim().replace(/^bearer\s+/i, '').trim()
  return v ? `Bearer ${v}` : ''
}

export type OTelPresetAuthErrorCode = 'required' | 'reenter' | 'pair_required'

export interface OTelPresetBuildResult {
  body: OTelDestinationInput
  authErrors: Partial<Record<OTelProviderAuthFieldKey, OTelPresetAuthErrorCode>>
  /** Number of preset-managed headers prepended to body.headers. */
  managedCount: number
}

/**
 * Assemble an OTelDestinationInput from form state plus the active provider preset's auth fields.
 * Managed headers are deduplicated against manual header rows and preserve saved credentials on edit
 * unless the user provides a replacement value or changes target origin/protocol.
 */
export function otelDestBodyWithPreset(
  form: OTelDestForm,
  provider: OTelProviderId,
  auth: OTelProviderAuthValues,
  dest?: OTelDestination,
): OTelPresetBuildResult {
  const base = otelDestBody(form)
  if (form.targetType !== 'external' || provider === 'custom') {
    return { body: base, authErrors: {}, managedCount: 0 }
  }

  const preset = getOTelProviderPreset(provider)
  const managedSet = new Set(preset.managedHeaders)
  const reentry = otelDestOriginChanged(dest, form)
  const savedRow = (lower: string) => form.headers.find((h) => h.saved && h.name.trim().toLowerCase() === lower)

  const managedOut: { name: string; value?: string }[] = []
  const authErrors: Partial<Record<OTelProviderAuthFieldKey, OTelPresetAuthErrorCode>> = {}

  const applySingle = (
    field: OTelProviderAuthFieldKey,
    headerName: string,
    rawValue: string,
    format: (v: string) => string = (v) => v.trim(),
    optional = false,
  ) => {
    const val = format(rawValue)
    const saved = savedRow(headerName.toLowerCase())
    if (val) {
      managedOut.push({ name: headerName, value: val })
    } else if (saved && !reentry) {
      managedOut.push({ name: saved.name })
    } else if (!optional) {
      authErrors[field] = saved && reentry ? 'reenter' : 'required'
    }
  }

  switch (provider) {
    case 'grafana': {
      const id = auth.instanceId.trim()
      const tok = auth.token.trim()
      const saved = savedRow('authorization')
      if (!id && !tok) {
        if (saved && !reentry) {
          managedOut.push({ name: saved.name })
        } else {
          const code: OTelPresetAuthErrorCode = saved && reentry ? 'reenter' : 'required'
          authErrors.instanceId = code
          authErrors.token = code
        }
      } else if (!id) {
        authErrors.instanceId = 'pair_required'
      } else if (!tok) {
        authErrors.token = 'pair_required'
      } else {
        managedOut.push({ name: 'Authorization', value: `Basic ${encodeBase64Utf8(`${id}:${tok}`)}` })
      }
      break
    }
    case 'axiom':
      applySingle('token', 'Authorization', auth.token, bearerHeaderValue)
      applySingle('dataset', 'X-Axiom-Dataset', auth.dataset)
      break
    case 'datadog':
      applySingle('token', 'dd-api-key', auth.token)
      break
    case 'honeycomb':
      applySingle('token', 'x-honeycomb-team', auth.token)
      applySingle('dataset', 'x-honeycomb-dataset', auth.dataset, (v) => v.trim(), true)
      break
    case 'betterstack':
      applySingle('token', 'Authorization', auth.token, bearerHeaderValue)
      break
    case 'newrelic':
      applySingle('token', 'api-key', auth.token)
      break
    case 'signoz':
      applySingle('token', 'signoz-ingestion-key', auth.token)
      break
  }

  const extraOut = form.headers
    .filter((h) => !managedSet.has(h.name.trim().toLowerCase()))
    .map((h) => (h.saved && !h.replacing ? { name: h.name } : { name: h.name.trim(), value: h.value }))

  return {
    body: { ...base, headers: [...managedOut, ...extraOut] },
    authErrors,
    managedCount: managedOut.length,
  }
}

// ---------- SDK Quickstart Snippets (zero-config OTEL_* env auto-injection) ----------

export const OTEL_SDK_SNIPPETS = [
  {
    id: 'go',
    label: 'Go',
    lang: 'go',
    code: `// Berth injects OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_EXPORTER_OTLP_HEADERS,
// OTEL_EXPORTER_OTLP_PROTOCOL and OTEL_SERVICE_NAME automatically.
exp, err := otlptracehttp.New(ctx) // zero config — reads OTEL_* env vars
if err != nil {
    return err
}
tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
otel.SetTracerProvider(tp)
defer tp.Shutdown(ctx)`,
  },
  {
    id: 'node',
    label: 'Node.js',
    lang: 'javascript',
    code: `// Start with: node --import ./telemetry.mjs server.mjs
// Berth injects OTEL_* variables automatically — no endpoint hardcoding.
import { NodeSDK } from '@opentelemetry/sdk-node'
import { getNodeAutoInstrumentations } from '@opentelemetry/auto-instrumentations-node'

const sdk = new NodeSDK({
  instrumentations: [getNodeAutoInstrumentations()],
})
sdk.start()`,
  },
  {
    id: 'python',
    label: 'Python',
    lang: 'python',
    code: `# pip install opentelemetry-distro opentelemetry-exporter-otlp
# opentelemetry-bootstrap -a install
# Berth auto-injects OTEL_* env vars; wrap your start command:
opentelemetry-instrument uvicorn app:app --host 0.0.0.0 --port 8000`,
  },
  {
    id: 'worker',
    label: 'Worker',
    lang: 'javascript',
    code: `// Berth Workers expose OTEL_EXPORTER_OTLP_ENDPOINT & headers in env.
// W3C traceparent headers propagate automatically across services.
export default {
  async fetch(request, env) {
    const traceparent = request.headers.get('traceparent')
    return Response.json({ ok: true, traceparent })
  },
}`,
  },
] as const

export type OTelSnippetId = (typeof OTEL_SDK_SNIPPETS)[number]['id']

// ---------- Error tracking presentation helpers ----------

export function shortCommitSha(sha?: string): string {
  const s = (sha ?? '').trim()
  return s.length > 7 ? s.slice(0, 7) : s
}

export interface OTelErrorTrendBar {
  ts: number
  endTs: number
  iso: string
  count: number
}

/**
 * Projects sparse hourly buckets onto a dense fixed-width timeline ending at the current UTC hour.
 * Used for both 24h row sparklines (stepHours=1) and 14d detail trend charts (stepHours=6).
 */
export function buildErrorTrendBars(
  buckets: readonly OTelErrorBucket[] | undefined,
  totalHours: number,
  stepHours = 1,
  now = Date.now(),
): OTelErrorTrendBar[] {
  const HOUR = 3_600_000
  const stepMs = Math.max(1, stepHours) * HOUR
  const numBars = Math.max(1, Math.ceil(totalHours / Math.max(1, stepHours)))
  const endAligned = Math.floor(now / HOUR) * HOUR + HOUR
  const startAligned = endAligned - numBars * stepMs
  const bars: OTelErrorTrendBar[] = Array.from({ length: numBars }, (_, i) => {
    const ts = startAligned + i * stepMs
    return { ts, endTs: ts + stepMs, iso: new Date(ts).toISOString(), count: 0 }
  })
  if (!buckets?.length) return bars
  for (const b of buckets) {
    const t = Date.parse(b.bucket)
    if (Number.isNaN(t) || t < startAligned || t >= endAligned) continue
    const idx = Math.floor((t - startAligned) / stepMs)
    if (idx >= 0 && idx < bars.length) {
      bars[idx]!.count += Math.max(0, b.count)
    }
  }
  return bars
}

export function unresolvedErrorCount(counts?: OTelErrorCounts): number {
  if (!counts) return 0
  return (counts.open ?? 0) + (counts.regressed ?? 0)
}
