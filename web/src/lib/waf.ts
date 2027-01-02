import { request } from './api'
import type { WAFTrendResponse } from './types'
import type { BrowserCheckRange, BrowserCheckRecords } from './browser-check'
import { detectionsQuery, type WAFDetection, type WAFDetectionFilters, type WAFDetectionPage, type WAFDetectionPolicy, type WAFEventKey } from './waf-detection'
import { wafLogsQuery, type PlatformWAFEvents, type WAFLogFilters } from './waf-logs'
import type { WAFAPIRoute, WAFAPIRoutePreview, WAFEngineStats, WAFGatewayKey, WAFHealthSummary, WAFHealthView, WAFObservedRoutes, WAFPreviewInput } from './waf-traffic'

export type WAFFailure = 'inherit' | 'open' | 'closed'
export type WAFAdaptive = 'off' | 'observe' | 'on'
/** adaptive: check a visitor by what attack detection makes of them; absent means off. */
export type WAFAttackMode = { enabled: boolean; adaptive?: WAFAdaptive; difficulty?: number; ttl_minutes?: number; auto_trigger_rps?: number; bypass_paths?: string[] }
export type EdgePoWStats = { issued: number; passed: number; failed: number; blocked_non_browser: number; auto_triggered: number }
export type WAFEnvironment = { enabled: boolean; response_headers: boolean; mode: 'log' | 'block'; paranoia: number; fail_mode: WAFFailure; attack_mode?: WAFAttackMode | null; ssrf?: '' | 'log' | 'block' | 'off'; detection?: WAFDetectionPolicy }
/** path_match: how path_prefix is compared; '' (older exclusions) is a literal "starts with". */
export type WAFExclusion = { id?: string; rule_id: number; path_prefix?: string; path_match?: '' | 'exact' | 'segment'; target?: string; note?: string }
export type WAFConditionField = 'path' | 'method' | 'user_agent' | 'client_ip' | 'country'
export type WAFConditionOp = 'equals' | 'under' | 'prefix' | 'suffix' | 'contains' | 'in' | 'empty'
export type WAFCondition = { field: WAFConditionField; op: WAFConditionOp; values?: string[]; not?: boolean }
export type WAFRuleAction = 'log' | 'block'
export type WAFRuleScope = 'all' | 'production' | 'previews'
export type WAFRate = { requests: number; window_seconds: number }
// id, code and preset are server-owned; a preset is only where the rule was copied from.
export type WAFRule = { id: string; code: number; name: string; enabled: boolean; action: WAFRuleAction; scope: WAFRuleScope; conditions: WAFCondition[]; rate?: WAFRate | null; preset?: { id: string; version: number } }
export type WAFRuleInput = { name: string; action: WAFRuleAction; conditions: WAFCondition[]; enabled?: boolean; scope?: WAFRuleScope; rate?: WAFRate | null }
export type WAFPresetCategory = 'compat' | 'probes' | 'bots' | 'rate' | 'access' | 'geo'
export type WAFPresetParamKind = 'paths' | 'cidrs' | 'countries'
export type WAFPresetParam = { name: string; kind: WAFPresetParamKind; required: boolean; default?: string[] }
export type WAFPreset = { id: string; version: number; category: WAFPresetCategory; kind: 'rules' | 'setting'; action?: WAFRuleAction; recommended: boolean; risk: 'low' | 'medium' | 'high'; requires?: ('rate_limit' | 'geo' | 'api_compat')[]; params: WAFPresetParam[]; available: boolean; unavailable_reason?: string; rules: WAFRule[] }
export type WAFSettings = { production: WAFEnvironment; previews: WAFEnvironment; anomaly_threshold: number; body_limit_kb: number; allow_repo_config: boolean; api_compat: boolean; api_routes?: WAFAPIRoute[]; exclusions: WAFExclusion[]; rules?: WAFRule[]; next_rule_code?: number }
export type WAFPlatform = { enabled: boolean; max_paranoia: number; allow_block_mode: boolean; fail_mode: 'open' | 'closed'; inspect_timeout_ms: number; body_limit_kb: number; cpu_limit: number; memory_limit_mb: number; event_retention_days: number; client_ip: { mode: 'direct' | 'cloudflare' | 'custom'; header: string; trusted_cidrs: string[] } }
/** State of a node that enforces custom rules but has no CRS engine installed (docs/WAF.md). Not a failure. */
export const WAF_RULES_ONLY = 'rules_only'
/** The badge tone of a node's WAF state: a rules-only node is a warning, never a failure. */
export function wafStateTone(state: string): 'ok' | 'danger' | 'progress' | 'warn' | 'outline' {
  return state === 'running' ? 'ok' : state === 'failed' ? 'danger' : state === WAF_RULES_ONLY ? 'warn' : state === 'installing' || state === 'starting' ? 'progress' : 'outline'
}
export type WAFNode = { node: string; state: string; version: string; error?: string; rss_bytes: number; inspections: number; blocked: number; logged: number; timeouts: number; failures: number; dropped: number; isolated: boolean; canceled?: number; engine?: WAFEngineStats; timings?: WAFHealthSummary }
export type WAFPlatformView = { settings: WAFPlatform; nodes: WAFNode[]; error?: string; cloudflare_ranges: { source: string; updated_at: string; cidrs: string[]; error?: string }; pow_stats?: EdgePoWStats }
export type WAFProjectView = { settings: WAFSettings; platform_enabled: boolean; max_paranoia: number; allow_block_mode: boolean; effective: { production: { paranoia: number; block: boolean; fail_closed: boolean } | null; previews: { paranoia: number; block: boolean; fail_closed: boolean } | null }; effective_attack_mode?: { production: { enabled: boolean; difficulty: number; ttl_seconds: number; auto_trigger_rps?: number; bypass_paths?: string[] } | null; previews: { enabled: boolean; difficulty: number; ttl_seconds: number; auto_trigger_rps?: number; bypass_paths?: string[] } | null }; geo_available?: boolean; rule_updates?: Record<string, number>; rules_warning?: string; pow_warning?: string; adaptive_warning?: string; routes_warning?: string; api_routes_warning?: string; detection_warning?: string }
export type WAFEvent = { environment_id: string; service_id: string; id: string; at: string; request_id: string; host: string; method: string; client_ip: string; action: string; matches: { rule_id: number }[]; count?: number
  kind?: 'attack' | 'protocol' | 'rule'; source?: string; peer_ip?: string; route?: string; content_type?: string; client_request_id?: string; trace_id?: string }
const root = (org: string, project: string) => `/orgs/${encodeURIComponent(org)}/projects/${encodeURIComponent(project)}/waf`
export const wafAPI = {
 platform: () => request<WAFPlatformView>('/platform/waf'),
 putPlatform: (body: WAFPlatform) => request<WAFPlatformView>('/platform/waf', { method: 'PUT', body }),
 platformEvents: (f: WAFLogFilters, before: string) => request<PlatformWAFEvents>(`/platform/waf/events${wafLogsQuery(f, before)}`),
 reinstall: () => request('/platform/waf/reinstall', { method: 'POST' }),
 project: (org: string, project: string) => request<WAFProjectView>(root(org, project)),
 putProject: (org: string, project: string, body: Partial<WAFSettings>) => request<WAFProjectView>(root(org, project), { method: 'PUT', body }),
 putDetection: (org: string, project: string, kind: 'production' | 'previews', detection: Partial<WAFDetectionPolicy>) => request<WAFProjectView>(root(org, project), { method: 'PUT', body: { [kind]: { detection } } }),
 detections: (org: string, project: string, filters: WAFDetectionFilters, before: string, limit: number) => request<WAFDetectionPage>(`${root(org, project)}/detections${detectionsQuery(filters, before, limit)}`),
 releaseBan: (org: string, project: string, id: string) => request<WAFDetection>(`${root(org, project)}/detections/${encodeURIComponent(id)}/release`, { method: 'POST' }),
 eventKeys: (org: string, project: string) => request<{ items: WAFEventKey[] }>(`${root(org, project)}/event-keys`),
 createEventKey: (org: string, project: string, environment_id: string) => request<WAFEventKey>(`${root(org, project)}/event-keys`, { method: 'POST', body: { environment_id } }),
 deleteEventKey: (org: string, project: string, key: string) => request<void>(`${root(org, project)}/event-keys/${encodeURIComponent(key)}`, { method: 'DELETE' }),
 browserCheck: (org: string, project: string, env: 'production' | 'previews', range: BrowserCheckRange) =>
  request<BrowserCheckRecords>(`${root(org, project)}/browser-check`, { query: { env, range } }),
 stats: (org:string,project:string) => request<{total:number;blocked:number;logged:number;blocked_requests?:number;logged_requests?:number}>(`${root(org,project)}/stats`),
 trend: (org: string, project: string, range: '7d' | '30d' | '90d' | '180d' | '1y' | '3y' = '30d') =>
  request<WAFTrendResponse>(`${root(org, project)}/trend`, { query: { range } }),
 presets: (org: string, project: string) => request<{ items: WAFPreset[] }>(`${root(org, project)}/presets`),
 applyPreset: (org: string, project: string, preset: string, body: { params?: Record<string, string[]>; action?: WAFRuleAction }) => request<{ rules: WAFRule[] }>(`${root(org, project)}/presets/${encodeURIComponent(preset)}/apply`, { method: 'POST', body }),
 createRule: (org: string, project: string, body: WAFRuleInput) => request<WAFRule>(`${root(org, project)}/rules`, { method: 'POST', body }),
 patchRule: (org: string, project: string, rule: string, body: Partial<WAFRuleInput>) => request<WAFRule>(`${root(org, project)}/rules/${encodeURIComponent(rule)}`, { method: 'PATCH', body }),
 deleteRule: (org: string, project: string, rule: string) => request<void>(`${root(org, project)}/rules/${encodeURIComponent(rule)}`, { method: 'DELETE' }),
 previewRoute: (org: string, project: string, body: WAFPreviewInput) => request<WAFAPIRoutePreview>(`${root(org, project)}/api-routes/preview`, { method: 'POST', body }),
 observedRoutes: (org: string, project: string) => request<WAFObservedRoutes>(`${root(org, project)}/api-routes/observed`),
 gatewayKeys: (org: string, project: string) => request<{ items: WAFGatewayKey[] }>(`${root(org, project)}/gateway-keys`),
 createGatewayKey: (org: string, project: string, environment_id: string, service_id: string) => request<WAFGatewayKey>(`${root(org, project)}/gateway-keys`, { method: 'POST', body: { environment_id, service_id } }),
 deleteGatewayKey: (org: string, project: string, key: string) => request<void>(`${root(org, project)}/gateway-keys/${encodeURIComponent(key)}`, { method: 'DELETE' }),
 health: (org: string, project: string) => request<WAFHealthView>(`${root(org, project)}/health`),
 events: (org: string, project: string, requestID: string, before: string) => request<{ items: WAFEvent[]; next: string }>(`${root(org, project)}/events?request_id=${encodeURIComponent(requestID)}&before=${encodeURIComponent(before)}`),
}
