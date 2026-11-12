import type { BerthNode } from './types'

/** How a node counts in the status summary. */
export type NodeHealth = 'healthy' | 'attention' | 'joining' | 'offline'
export const HEALTH_ORDER: readonly NodeHealth[] = ['healthy', 'attention', 'joining', 'offline']

/** Online with warnings, cordoned or a take-offline in progress needs attention. */
export function nodeHealth(n: BerthNode): NodeHealth {
  if (n.status === 'pending') return 'joining'
  if (n.status !== 'online' || n.offline_state === 'offline') return 'offline'
  if (n.warnings?.length || n.cordoned || n.offline_state === 'moving' || n.offline_state === 'failed') return 'attention'
  return 'healthy'
}

export function healthCounts(nodes: BerthNode[]): Record<NodeHealth, number> {
  const out: Record<NodeHealth, number> = { healthy: 0, attention: 0, joining: 0, offline: 0 }
  for (const n of nodes) out[nodeHealth(n)]++
  return out
}

/** A resource reading: used of total in the resource's unit (milli-CPU or MiB). */
export interface Reading {
  used: number
  total: number
}

export const pct = (r: Reading) => (r.total > 0 ? Math.min(100, Math.max(0, (r.used / r.total) * 100)) : 0)

/** Meter thresholds: warn from 70 %, critical from 90 %. */
export type Level = 'ok' | 'warn' | 'critical'
export function level(percent: number): Level {
  return percent >= 90 ? 'critical' : percent >= 70 ? 'warn' : 'ok'
}

/** 0 is what an agent reports when it cannot read CPU counters: no reading, not an idle host. */
export function cpuReading(n: BerthNode): Reading | null {
  if (n.status !== 'online' || !n.usage || n.usage.cpu_used_milli <= 0 || n.cpu_milli <= 0) return null
  return { used: Math.min(n.usage.cpu_used_milli, n.cpu_milli), total: n.cpu_milli }
}

export function memoryReading(n: BerthNode): Reading | null {
  const m = n.memory
  if (n.status !== 'online' || !m) return null
  const total = m.total_mb || n.memory_mb
  return total > 0 ? { used: Math.min(m.used_mb, total), total } : null
}

export function diskReading(n: BerthNode): Reading | null {
  const u = n.usage
  if (n.status !== 'online' || !u || u.disk_total_mb <= 0) return null
  return { used: Math.max(0, u.disk_total_mb - u.disk_free_mb), total: u.disk_total_mb }
}

/** Sum of the readings that are known; null when none is. */
export function sumReadings(rs: (Reading | null)[]): Reading | null {
  const known = rs.filter((r): r is Reading => !!r)
  if (!known.length) return null
  return known.reduce((a, r) => ({ used: a.used + r.used, total: a.total + r.total }), { used: 0, total: 0 })
}

/** One polled sample of a node's live percentages. */
export interface UsageSample {
  at: number
  cpu: number | null
  disk: number | null
}

/** Samples kept per node: about 15 minutes at the 15 s poll. */
export const HISTORY_LIMIT = 60

const isGap = (s: UsageSample | undefined) => !!s && s.cpu == null && s.disk == null

/**
 * Adds each node's newest heartbeat to its rolling history. A heartbeat already recorded (same
 * `at`) is skipped, so refetches between heartbeats add nothing. A node without live usage gets
 * one empty sample, so an outage breaks the line instead of joining across it. A heartbeat
 * older than the last one (a clock stepped back) starts the history over rather than
 * freezing it. Removed nodes are dropped.
 */
export function appendSamples(prev: Record<string, UsageSample[]>, nodes: BerthNode[], limit = HISTORY_LIMIT): Record<string, UsageSample[]> {
  const next: Record<string, UsageSample[]> = {}
  let changed = Object.keys(prev).length !== nodes.length
  for (const n of nodes) {
    const list = prev[n.id] ?? []
    const last = list[list.length - 1]
    const at = n.usage && n.status === 'online' ? Date.parse(n.usage.at) : NaN
    let out = list
    if (!Number.isFinite(at)) {
      if (last && !isGap(last)) out = [...list, { at: last.at, cpu: null, disk: null }].slice(-limit)
    } else if (!last || at !== last.at || isGap(last)) {
      const cpu = cpuReading(n), disk = diskReading(n)
      const sample = { at, cpu: cpu && pct(cpu), disk: disk && pct(disk) }
      if (!last || at > last.at) out = [...list, sample].slice(-limit)
      else if (at < last.at) out = [sample]
    }
    next[n.id] = out
    if (out !== list || !prev[n.id]) changed = true
  }
  return changed ? next : prev
}
