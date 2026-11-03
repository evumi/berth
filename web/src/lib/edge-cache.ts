import { request } from './api'

export type EdgeCacheSettings = { enabled: boolean; memory_mb: number; disk_mb: number; max_object_mb: number }
export type EdgeCacheHost = { host: string; hits: number; misses: number }
/** One node's cache as of its last heartbeat (docs/EDGE-CACHE.md). */
export type EdgeCacheStatus = {
  enabled: boolean
  hits: number
  misses: number
  stale: number
  revalidated: number
  bypass: number
  memory_bytes: number
  disk_bytes: number
  entries: number
  evictions: number
  hosts: EdgeCacheHost[]
}
export type EdgeCacheNode = { node: string; name: string } & EdgeCacheStatus
export type EdgeCacheView = { settings: EdgeCacheSettings; nodes: EdgeCacheNode[] }
export type ServiceEdgeCache = { off: boolean }
export type ServiceEdgeCacheView = { settings: ServiceEdgeCache; platform_enabled: boolean }

const servicePath = (org: string, service: string) =>
  `/orgs/${encodeURIComponent(org)}/services/${encodeURIComponent(service)}/cache`

export const edgeCacheAPI = {
  platform: () => request<EdgeCacheView>('/platform/edge-cache'),
  putPlatform: (body: EdgeCacheSettings) => request<EdgeCacheView>('/platform/edge-cache', { method: 'PUT', body }),
  service: (org: string, service: string) => request<ServiceEdgeCacheView>(servicePath(org, service)),
  putService: (org: string, service: string, body: ServiceEdgeCache) =>
    request<ServiceEdgeCacheView>(servicePath(org, service), { method: 'PUT', body }),
  purge: (org: string, service: string, prefix: string) =>
    request<{ accepted: boolean; hosts: number }>(`${servicePath(org, service)}/purge`, { method: 'POST', body: { prefix } }),
}

/** Bounds mirror core.EdgeCachePlatform.Validate. */
export const EDGE_CACHE_LIMITS = { memory_mb: [16, 65536], disk_mb: [0, 1048576], max_object_mb: [1, 256] } as const
export type EdgeCacheNumberKey = keyof typeof EDGE_CACHE_LIMITS
export const edgeCacheOutOfRange = (key: EdgeCacheNumberKey, v: number) =>
  !Number.isInteger(v) || v < EDGE_CACHE_LIMITS[key][0] || v > EDGE_CACHE_LIMITS[key][1]

/** Hit rate in percent (hits, stale and revalidated count as hits), or null before any lookup. */
export function hitRate(s: Pick<EdgeCacheStatus, 'hits' | 'misses' | 'stale' | 'revalidated'>): number | null {
  const hits = s.hits + s.stale + s.revalidated
  const total = hits + s.misses
  if (total <= 0) return null
  return Math.round((hits / total) * 1000) / 10
}

/** 0 → "0 B", 1536 → "1.5 KiB", 5 MiB → "5.0 MiB". */
export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) n = 0
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let i = 0
  let v = n
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return i === 0 ? `${Math.round(v)} B` : `${v.toFixed(1)} ${units[i]}`
}

/** A purge prefix is empty (whole host) or an absolute path without query or fragment. */
export function validPurgePrefix(p: string): boolean {
  if (p === '') return true
  return p.startsWith('/') && p.length <= 512 && !/[?#\u0000-\u001f\u007f]/.test(p)
}
