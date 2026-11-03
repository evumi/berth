import { request } from './api'
import type { EdgeCacheSettings, EdgeCacheStatus } from './edge-cache'
import type { NodeControl } from './types'

/** "on" | "off", or "unknown" when the panel has no report (not connected, older agent). */
export type TriState = 'on' | 'off' | 'unknown'

export type EdgeOverviewTotals = { ingress: number; activating: number; failed: number; connected: number }
export type EdgeOverviewCache = {
  settings: EdgeCacheSettings
  nodes: number
  entries: number
  memory_bytes: number
  disk_bytes: number
  memory_limit_bytes: number
  disk_limit_bytes: number
}
export type EdgeOverviewWAF = {
  state: string
  version: string
  error?: string
  blocked: number
  /** null: the agent predates the rolling counter. */
  blocked_24h: number | null
  /** null: the agent predates the profile count. */
  profiles: number | null
  dropped_profiles: number
}
export type EdgeOverviewGeo = {
  state: string
  version: string
  revision: string
  error?: string
  bytes: number
  loaded_at: string | null
  /** null unless the database is ready on an agent that reports when it loaded it. */
  age_seconds: number | null
}
export type EdgeOverviewNode = {
  node: string
  name: string
  version: string
  connected: boolean
  ingress: boolean
  ingress_phase?: string
  ingress_error?: string
  edge: { running: boolean; port: number; error?: string } | null
  control: NodeControl | null
  http3: TriState
  compression: TriState
  cache: EdgeCacheStatus | null
  waf: EdgeOverviewWAF | null
  geo: EdgeOverviewGeo | null
  http: { requests_per_second: number; at: string } | null
}
/** GET /platform/edge/overview (docs/EDGE-OVERVIEW.md). */
export type EdgeOverview = {
  totals: EdgeOverviewTotals
  cache: EdgeOverviewCache
  waf: { enabled: boolean } | null
  geo: { enabled: boolean; state: string; database_version: string; error?: string } | null
  nodes: EdgeOverviewNode[]
}

export const edgeOverviewAPI = {
  get: () => request<EdgeOverview>('/platform/edge/overview'),
}

/** Used bytes as a percentage of the limit (one decimal), or null without a limit. */
export function usagePercent(used: number, limit: number): number | null {
  if (!Number.isFinite(used) || !Number.isFinite(limit) || limit <= 0) return null
  return Math.round(Math.max(used, 0) / limit * 1000) / 10
}

/** Requests per second for a row: "0", "0.8", "12", "1.2k". */
export function formatRate(rps: number): string {
  if (!Number.isFinite(rps) || rps < 0) rps = 0
  if (rps >= 1000) return `${(rps / 1000).toFixed(1)}k`
  if (rps >= 10) return String(Math.round(rps))
  return rps.toFixed(1).replace(/\.0$/, '')
}

/** Coarse age: seconds → {unit, n} with the largest unit that is at least 1 (minutes at least). */
export function ageParts(seconds: number): { unit: 'minute' | 'hour' | 'day'; n: number } {
  const s = Math.max(0, Math.floor(seconds))
  if (s >= 86400) return { unit: 'day', n: Math.floor(s / 86400) }
  if (s >= 3600) return { unit: 'hour', n: Math.floor(s / 3600) }
  return { unit: 'minute', n: Math.floor(s / 60) }
}

/** The row's one-word state for the badge: live edge, stopped edge, promoting, failed, offline. */
export type RowState = 'serving' | 'edge_off' | 'activating' | 'failed' | 'offline'
export function rowState(n: Pick<EdgeOverviewNode, 'connected' | 'ingress' | 'ingress_phase' | 'edge'>): RowState {
  if (!n.ingress) return n.ingress_phase === 'failed' ? 'failed' : 'activating'
  if (!n.connected) return 'offline'
  return n.edge?.running ? 'serving' : 'edge_off'
}
