import { request } from './api'

export type WAFFailure = 'inherit' | 'open' | 'closed'
export type WAFEnvironment = { enabled: boolean; response_headers: boolean; mode: 'log' | 'block'; paranoia: number; fail_mode: WAFFailure }
export type WAFExclusion = { id?: string; rule_id: number; path_prefix?: string; target?: string; note?: string }
export type WAFSettings = { production: WAFEnvironment; previews: WAFEnvironment; anomaly_threshold: number; body_limit_kb: number; allow_repo_config: boolean; exclusions: WAFExclusion[] }
export type WAFPlatform = { enabled: boolean; max_paranoia: number; allow_block_mode: boolean; fail_mode: 'open' | 'closed'; inspect_timeout_ms: number; body_limit_kb: number; cpu_limit: number; memory_limit_mb: number; event_retention_days: number; client_ip: { mode: 'direct' | 'cloudflare' | 'custom'; header: string; trusted_cidrs: string[] } }
export type WAFNode = { node: string; state: string; version: string; error?: string; rss_bytes: number; inspections: number; blocked: number; logged: number; timeouts: number; failures: number; dropped: number; isolated: boolean }
export type WAFPlatformView = { settings: WAFPlatform; nodes: WAFNode[]; error?: string; cloudflare_ranges: { source: string; updated_at: string; cidrs: string[]; error?: string } }
export type WAFProjectView = { settings: WAFSettings; platform_enabled: boolean; max_paranoia: number; allow_block_mode: boolean; effective: { production: { paranoia: number; block: boolean; fail_closed: boolean } | null; previews: { paranoia: number; block: boolean; fail_closed: boolean } | null }; routes_warning?: string }
export type WAFEvent = { environment_id: string; service_id: string; id: string; at: string; request_id: string; host: string; method: string; client_ip: string; action: string; matches: { rule_id: number }[] }
const root = (org: string, project: string) => `/orgs/${encodeURIComponent(org)}/projects/${encodeURIComponent(project)}/waf`
export const wafAPI = {
 platform: () => request<WAFPlatformView>('/platform/waf'),
 putPlatform: (body: WAFPlatform) => request<WAFPlatformView>('/platform/waf', { method: 'PUT', body }),
 reinstall: () => request('/platform/waf/reinstall', { method: 'POST' }),
 project: (org: string, project: string) => request<WAFProjectView>(root(org, project)),
 putProject: (org: string, project: string, body: WAFSettings) => request<WAFProjectView>(root(org, project), { method: 'PUT', body }),
 stats: (org:string,project:string) => request<{total:number;blocked:number;logged:number}>(`${root(org,project)}/stats`),
 events: (org: string, project: string, requestID: string, before: string) => request<{ items: WAFEvent[]; next: string }>(`${root(org, project)}/events?request_id=${encodeURIComponent(requestID)}&before=${encodeURIComponent(before)}`),
}
