// Alert rules, incidents and uptime monitors (backend contract: feat/alerts-uptime).
// Types follow the API JSON; helpers here are pure so they can be unit tested.

export const ALERT_KINDS = [
  'crash_loop',
  'oom',
  'health_check',
  'edge_no_backend',
  'uptime',
  'http_5xx',
  'waf_ban',
  'cpu',
  'memory',
  'autoscale_blocked',
  'autoscale_at_max',
  'otel_error_rate',
  'otel_p95_latency',
  'otel_dropped',
  'error_new',
  'error_spike',
  'node_disk',
  'node_offline',
  'node_flapping',
  'mesh_control_down',
  'mesh_version_conflict',
  'mesh_cert_expiring',
  'mesh_api_key_expiring',
  'mesh_upgrade_failed',
  'storage_member_offline',
  'storage_no_quorum',
  'storage_no_leader',
  'storage_repair',
  'storage_disk',
  'storage_amplification',
] as const
export type AlertKind = (typeof ALERT_KINDS)[number]

export interface Bounds {
  min: number
  max: number
  default: number
  /** Seconds a window must be a multiple of; absent means 60 (whole minutes). */
  step?: number
}

export interface AlertKindInfo {
  kind: string
  event: string
  threshold: (Bounds & { integer: boolean; unit: 'count' | 'percent' | 'ms' | 'days' }) | null
  window: (Bounds & { integer?: boolean }) | null
  min_requests: Bounds | null
  default_enabled: boolean
  scopable: boolean
}

export interface AlertRule {
  id: string
  kind: string
  event: string
  /** "" when the rule is not scoped to it. */
  project_id: string
  service_id: string
  environment_id: string
  enabled: boolean
  builtin: boolean
  threshold: number
  window_seconds: number
  min_requests: number
  repeat_seconds: number
  created_at: string
  updated_at: string
}

export interface AlertRuleParams {
  enabled?: boolean
  threshold?: number
  window_seconds?: number
  min_requests?: number
  repeat_seconds?: number
}

export interface AlertRuleInput extends AlertRuleParams {
  kind: string
  project_id?: string
  service_id?: string
  environment_id?: string
}

/** acknowledged: still open, but someone took note of it; only `firing` counts as unhandled. */
export type IncidentState = 'firing' | 'acknowledged' | 'resolved'

export interface AlertIncident {
  id: string
  rule_id: string
  kind: string
  event: string
  state: IncidentState
  target_name: string
  project_id?: string
  service_id?: string
  environment_id?: string
  node_id?: string
  monitor_id?: string
  started_at: string
  resolved_at?: string | null
  value: number
  threshold: number
  silenced?: boolean
  /** edge_no_backend only: the ingress nodes that had no backend, the hostname and why. */
  detail?: AlertIncidentDetail
  /** The newest event the incident counts, for kinds that count separate events (node_flapping). */
  evidence_at?: string
  /** The last acknowledgement; kept after new events reopened the incident and after it resolved. */
  acknowledgement?: IncidentAcknowledgement
}

export interface IncidentAcknowledgement {
  user_id: string
  user_name: string
  at: string
  /** When newer events ended it: the incident is firing again. */
  reopened_at?: string
}

export interface AlertIncidentDetail {
  ingress_nodes?: { id: string; name?: string; responses?: number }[]
  host?: string
  /** Why the backends were out: connect, timeout, status. */
  reason?: string
  /** 503 pages the ingress nodes answered. */
  responses?: number
}

export interface AlertSilence {
  id: string
  org_id: string
  rule_id?: string
  project_id?: string
  service_id?: string
  kind?: string
  reason: string
  starts_at: string
  ends_at: string
  created_by: string
  created_at: string
  active: boolean
}

export interface AlertSilenceInput {
  rule_id?: string
  project_id?: string
  service_id?: string
  kind?: string
  reason?: string
  starts_at?: string
  ends_at?: string
}

export type MonitorStatus = 'pending' | 'up' | 'degraded' | 'down' | 'paused'
export type CheckErrorClass = '' | 'timeout' | 'dns' | 'connect' | 'tls' | 'blocked' | 'redirect' | 'status' | 'keyword' | 'error'

export interface UptimeBucket {
  at: string
  total: number
  ok: number
  avg_latency_ms: number
}

export interface UptimeCheck {
  at: string
  ok: boolean
  status_code: number
  latency_ms: number
  error_class: CheckErrorClass
}

export interface UptimeMonitor {
  id: string
  name: string
  url: string
  method: 'GET' | 'HEAD'
  interval_seconds: number
  timeout_seconds: number
  status_min: number
  status_max: number
  keyword: string
  failures_before_alert: number
  enabled: boolean
  service_id?: string
  environment_id?: string
  status: MonitorStatus
  consecutive_failures: number
  last_checked_at?: string | null
  last_status_code: number
  last_latency_ms: number
  last_error: CheckErrorClass
  uptime_24h: number | null
  uptime_7d: number | null
  avg_latency_ms_24h: number | null
  series: UptimeBucket[]
  /** Only on GET of one monitor: newest 50, newest first. */
  checks?: UptimeCheck[]
  created_at: string
  updated_at: string
}

export interface MonitorInput {
  name?: string
  url?: string
  method?: 'GET' | 'HEAD'
  interval_seconds?: number
  timeout_seconds?: number
  status_min?: number
  status_max?: number
  keyword?: string
  failures_before_alert?: number
  enabled?: boolean
  service_id?: string
  environment_id?: string
}

// ---------- rules ----------

/** Reminder choices the UI offers (seconds; 0 = off). */
export const REPEAT_OPTIONS = [0, 3600, 4 * 3600, 24 * 3600] as const

export type RuleScope = 'org' | 'project' | 'service' | 'service_env'

export function ruleScope(r: Pick<AlertRule, 'project_id' | 'service_id' | 'environment_id'>): RuleScope {
  if (r.service_id) return r.environment_id ? 'service_env' : 'service'
  if (r.project_id) return 'project'
  return 'org'
}

const SCOPE_RANK: Record<RuleScope, number> = { org: 0, project: 1, service: 2, service_env: 3 }

export interface RuleGroup {
  info: AlertKindInfo
  /** The built-in org-wide rule (always present once the API created the defaults). */
  base?: AlertRule
  /** Scoped overrides, broadest first. */
  overrides: AlertRule[]
}

/** Rules grouped by kind in the API's display order; kinds the API did not list are dropped. */
export function groupRules(kinds: AlertKindInfo[], rules: AlertRule[]): RuleGroup[] {
  return kinds.map((info) => {
    const mine = rules.filter((r) => r.kind === info.kind)
    const base = mine.find((r) => r.builtin) ?? mine.find((r) => ruleScope(r) === 'org')
    const overrides = mine
      .filter((r) => r !== base)
      .sort((a, b) => SCOPE_RANK[ruleScope(a)] - SCOPE_RANK[ruleScope(b)] || a.created_at.localeCompare(b.created_at))
    return { info, base, overrides }
  })
}

export interface RuleForm {
  enabled: boolean
  threshold: string
  /** In windowScale units: minutes, or seconds for kinds whose bounds start under a minute. */
  window: string
  minRequests: string
  repeat: number
}

export type RuleFieldError = 'required' | 'range' | 'integer' | 'step'
export type RuleFormErrors = Partial<Record<'threshold' | 'window_seconds' | 'min_requests', RuleFieldError>>

export function ruleForm(info: AlertKindInfo, rule?: AlertRule): RuleForm {
  return {
    enabled: rule?.enabled ?? true,
    threshold: info.threshold ? String(rule?.threshold || info.threshold.default) : '',
    window: info.window ? String(Math.round((rule?.window_seconds || info.window.default) / windowScale(info.window))) : '',
    minRequests: info.min_requests ? String(rule?.min_requests || info.min_requests.default) : '',
    repeat: rule?.repeat_seconds ?? 0,
  }
}

function num(s: string): number | null {
  if (!s.trim()) return null
  const n = Number(s)
  return Number.isFinite(n) ? n : null
}

export function validateRuleForm(info: AlertKindInfo, f: RuleForm): RuleFormErrors {
  const out: RuleFormErrors = {}
  if (info.threshold) {
    const v = num(f.threshold)
    if (v === null) out.threshold = 'required'
    else if (info.threshold.integer && !Number.isInteger(v)) out.threshold = 'integer'
    else if (v < info.threshold.min || v > info.threshold.max) out.threshold = 'range'
  }
  if (info.window) {
    const v = num(f.window)
    if (v === null) out.window_seconds = 'required'
    else if (!Number.isInteger(v)) out.window_seconds = 'integer'
    else if (v * windowScale(info.window) < info.window.min || v * windowScale(info.window) > info.window.max) out.window_seconds = 'range'
    else if ((v * windowScale(info.window)) % (info.window.step ?? 60) !== 0) out.window_seconds = 'step'
  }
  if (info.min_requests) {
    const v = num(f.minRequests)
    if (v === null) out.min_requests = 'required'
    else if (!Number.isInteger(v)) out.min_requests = 'integer'
    else if (v < info.min_requests.min || v > info.min_requests.max) out.min_requests = 'range'
  }
  return out
}

/** Only the parameters the kind has: sending one it lacks is 422. */
export function ruleParams(info: AlertKindInfo, f: RuleForm): AlertRuleParams {
  const p: AlertRuleParams = { enabled: f.enabled, repeat_seconds: f.repeat }
  if (info.threshold) p.threshold = Number(f.threshold)
  if (info.window) p.window_seconds = Number(f.window) * windowScale(info.window)
  if (info.min_requests) p.min_requests = Number(f.minRequests)
  return p
}

/** Seconds per form unit: minutes, except kinds that allow windows under a minute (seconds). */
export function windowScale(b: Bounds): number {
  return b.min < 60 || (b.step ?? 60) < 60 ? 1 : 60
}

/** Window bounds in the form's unit (the API bounds are seconds). */
export function windowMinutes(b: Bounds): { min: number; max: number } {
  const s = windowScale(b)
  return { min: Math.ceil(b.min / s), max: Math.floor(b.max / s) }
}

// ---------- incidents ----------

export function incidentDurationMs(i: Pick<AlertIncident, 'started_at' | 'resolved_at'>, now = Date.now()): number {
  const start = Date.parse(i.started_at)
  const end = i.resolved_at ? Date.parse(i.resolved_at) : now
  return Math.max(0, end - start)
}

// ---------- monitors ----------

export const MONITOR_INTERVALS = [30, 60, 300] as const

export interface MonitorForm {
  name: string
  url: string
  method: 'GET' | 'HEAD'
  interval: number
  timeout: string
  statusMin: string
  statusMax: string
  keyword: string
  failures: string
  enabled: boolean
  service_id?: string
  environment_id?: string
}

export type MonitorField = 'url' | 'name' | 'timeout_seconds' | 'status_min' | 'status_max' | 'keyword' | 'failures_before_alert'
export type MonitorFieldError = 'required' | 'url' | 'credentials' | 'too_long' | 'range' | 'timeout' | 'status_order' | 'keyword_head'
export type MonitorFormErrors = Partial<Record<MonitorField, MonitorFieldError>>

export function monitorForm(m?: Partial<UptimeMonitor>): MonitorForm {
  return {
    name: m?.name ?? '',
    url: m?.url ?? '',
    method: m?.method ?? 'GET',
    interval: m?.interval_seconds ?? 60,
    timeout: String(m?.timeout_seconds ?? 10),
    statusMin: String(m?.status_min ?? 200),
    statusMax: String(m?.status_max ?? 399),
    keyword: m?.keyword ?? '',
    failures: String(m?.failures_before_alert ?? 3),
    enabled: m?.enabled ?? true,
    service_id: m?.service_id,
    environment_id: m?.environment_id,
  }
}

const isInt = (s: string) => /^\d+$/.test(s.trim())

/** Client checks mirror the server's bounds; the server stays the authority (DNS, duplicates). */
export function validateMonitorForm(f: MonitorForm): MonitorFormErrors {
  const out: MonitorFormErrors = {}
  const url = f.url.trim()
  if (!url) out.url = 'required'
  else if (url.length > 2048) out.url = 'too_long'
  else {
    try {
      const u = new URL(url)
      if (u.protocol !== 'http:' && u.protocol !== 'https:') out.url = 'url'
      else if (!u.hostname) out.url = 'url'
      else if (u.username || u.password) out.url = 'credentials'
    } catch {
      out.url = 'url'
    }
  }
  if (f.name.length > 100) out.name = 'too_long'
  if (!isInt(f.timeout) || +f.timeout < 1 || +f.timeout > 30) out.timeout_seconds = 'range'
  else if (+f.timeout >= f.interval) out.timeout_seconds = 'timeout'
  const okStatus = (s: string) => isInt(s) && +s >= 100 && +s <= 599
  if (!okStatus(f.statusMin)) out.status_min = 'range'
  if (!okStatus(f.statusMax)) out.status_max = 'range'
  if (!out.status_min && !out.status_max && +f.statusMin > +f.statusMax) out.status_min = 'status_order'
  if (new TextEncoder().encode(f.keyword).length > 256) out.keyword = 'too_long'
  else if (f.keyword && f.method === 'HEAD') out.keyword = 'keyword_head'
  if (!isInt(f.failures) || +f.failures < 1 || +f.failures > 10) out.failures_before_alert = 'range'
  return out
}

export function monitorInput(f: MonitorForm): MonitorInput {
  const input: MonitorInput = {
    name: f.name.trim() || undefined,
    url: f.url.trim(),
    method: f.method,
    interval_seconds: f.interval,
    timeout_seconds: Number(f.timeout),
    status_min: Number(f.statusMin),
    status_max: Number(f.statusMax),
    keyword: f.method === 'GET' ? f.keyword : '',
    failures_before_alert: Number(f.failures),
    enabled: f.enabled,
  }
  if (f.service_id && f.environment_id) {
    input.service_id = f.service_id
    input.environment_id = f.environment_id
  }
  return input
}

/** Maps a server 422 field onto the dialog field that shows it. */
export function monitorErrorField(field: string | undefined): MonitorField | 'other' {
  switch (field) {
    case 'url':
    case 'name':
    case 'timeout_seconds':
    case 'status_min':
    case 'status_max':
    case 'keyword':
    case 'failures_before_alert':
      return field
    default:
      return 'other'
  }
}

export function monitorUrlForHost(hostname: string): string {
  return `https://${hostname}/`
}

/** Monitors whose URL host is this hostname. */
export function monitorsForHost(monitors: UptimeMonitor[], hostname: string): UptimeMonitor[] {
  const h = hostname.toLowerCase()
  return monitors.filter((m) => {
    try {
      return new URL(m.url).hostname.toLowerCase() === h
    } catch {
      return false
    }
  })
}

export type Tone = 'ok' | 'warn' | 'danger' | 'neutral'

export function monitorTone(s: MonitorStatus): Tone {
  return s === 'up' ? 'ok' : s === 'degraded' ? 'warn' : s === 'down' ? 'danger' : 'neutral'
}

export function uptimeTone(pct: number | null): Tone {
  if (pct === null) return 'neutral'
  if (pct >= 99.9) return 'ok'
  if (pct >= 99) return 'warn'
  return 'danger'
}

/** Percent with up to 2 decimals, never rounded up to 100. */
export function fmtPercent(pct: number | null): string {
  if (pct === null) return '—'
  const floored = Math.floor(pct * 100) / 100
  return `${floored.toFixed(floored === 100 || Number.isInteger(floored) ? 0 : 2)}%`
}

export const BUCKET_MS = 30 * 60_000
export const BUCKETS_24H = 48

export interface Bar {
  at: number
  /** Share of successful checks, null for a bucket without checks. */
  ratio: number | null
  total: number
}

/** The 24 h series as 48 fixed 30-minute slots (the API omits empty buckets). */
export function uptimeBars(series: UptimeBucket[], now = Date.now()): Bar[] {
  const end = Math.floor(now / BUCKET_MS) * BUCKET_MS
  const start = end - (BUCKETS_24H - 1) * BUCKET_MS
  const bars: Bar[] = Array.from({ length: BUCKETS_24H }, (_, i) => ({ at: start + i * BUCKET_MS, ratio: null, total: 0 }))
  for (const b of series) {
    const i = Math.floor((Date.parse(b.at) - start) / BUCKET_MS)
    if (i < 0 || i >= BUCKETS_24H || b.total <= 0) continue
    bars[i] = { at: bars[i]!.at, ratio: b.ok / b.total, total: b.total }
  }
  return bars
}

/** SVG path for the latency sparkline; buckets without a successful check are skipped. */
export function sparklinePath(series: UptimeBucket[], width: number, height: number, now = Date.now()): string {
  const pts = series.filter((b) => b.ok > 0 && b.avg_latency_ms > 0)
  if (pts.length === 0) return ''
  const end = now
  const start = end - 24 * 3600_000
  const max = Math.max(...pts.map((p) => p.avg_latency_ms))
  const pad = 1.5
  const x = (at: string) => Math.min(width, Math.max(0, ((Date.parse(at) - start) / (end - start)) * width))
  const y = (v: number) => pad + (height - 2 * pad) * (1 - v / (max || 1))
  if (pts.length === 1) {
    const yy = y(pts[0]!.avg_latency_ms).toFixed(1)
    return `M0 ${yy}L${width} ${yy}`
  }
  return pts.map((p, i) => `${i ? 'L' : 'M'}${x(p.at).toFixed(1)} ${y(p.avg_latency_ms).toFixed(1)}`).join('')
}
