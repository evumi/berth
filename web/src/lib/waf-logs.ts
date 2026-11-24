import type { WAFEvent } from './waf'

/** One item of GET /platform/waf/events: a project event plus the names that place it. */
export type PlatformWAFEvent = WAFEvent & { org_id: string; project_id: string; org_name: string; project_name: string; service_name: string; environment_name: string }
export type PlatformWAFEvents = { items: PlatformWAFEvent[]; next: string }
export type WAFLogAction = '' | 'block' | 'log'
export type WAFLogFilters = { action: WAFLogAction; org: string; requestID: string }
export const NO_WAF_LOG_FILTERS: WAFLogFilters = { action: '', org: '', requestID: '' }

/** The query string of one page: empty filters are left out, so "all" is the server default. */
export function wafLogsQuery(f: WAFLogFilters, before = ''): string {
  const p = new URLSearchParams()
  if (f.action) p.set('action', f.action)
  if (f.org) p.set('org', f.org)
  const id = f.requestID.trim()
  if (id) p.set('request_id', id)
  if (before) p.set('before', before)
  const s = p.toString()
  return s ? `?${s}` : ''
}

/** Another filter shows a different list, so its cursor no longer applies: paging restarts at the latest page. */
export function changeWAFLogFilters(state: { filters: WAFLogFilters; before: string }, patch: Partial<WAFLogFilters>): { filters: WAFLogFilters; before: string } {
  return { filters: { ...state.filters, ...patch }, before: '' }
}
