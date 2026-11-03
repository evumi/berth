// Pure helpers behind the traffic-flow canvas (components/flow-canvas.tsx): how a measured
// rate becomes particles per second, how a new sample eases in, how a particle picks a branch,
// and how the WAF overview turns cumulative counters into a rate. No DOM here, so vitest runs
// them in node.

/** Particles per second for a lane whose rate is 0: a faint drift so an idle system looks alive. */
export const IDLE_PPS = 0.25
/** Particles per second at the lowest non-zero rate and at the cap. */
export const MIN_PPS = 0.3
export const MAX_PPS = 12
/** Milliseconds a lane takes to ease from its old rate to a new sample. */
export const EASE_MS = 1000

/**
 * Particles per second for a lane. null means the lane is off (nothing moves), 0 means idle
 * drift, and anything else grows with log2 of the rate so a 1 req/s lane and a 1k req/s lane
 * both read as traffic without the busy one turning into a solid line.
 */
export function particlesPerSecond(rate: number | null): number {
  if (rate === null || !Number.isFinite(rate) || rate < 0) return 0
  if (rate === 0) return IDLE_PPS
  return Math.min(MAX_PPS, Math.max(MIN_PPS, 0.3 + 1.6 * Math.log2(1 + rate)))
}

/** Linear ease from one particle rate to another over EASE_MS; never overshoots. */
export function easeRate(from: number, to: number, elapsedMs: number, durationMs = EASE_MS): number {
  if (durationMs <= 0 || elapsedMs >= durationMs) return to
  if (elapsedMs <= 0) return from
  return from + (to - from) * (elapsedMs / durationMs)
}

export type FlowNext = { lane: string; p: number }

/**
 * The lane a particle continues on when it reaches the end of its current one, for a uniform
 * random draw in [0, 1). Branches are taken in order by their probabilities; whatever is left
 * over ends the particle (null). Probabilities over 1 are clamped by order.
 */
export function pickNext(next: FlowNext[] | undefined, draw: number): string | null {
  if (!next || next.length === 0) return null
  let edge = 0
  for (const n of next) {
    edge += Math.max(0, n.p)
    if (draw < edge) return n.lane
  }
  return null
}

/** The share of particles that branch: NaN, negatives and values over 1 are clamped to [0, 1]. */
export function share(part: number, whole: number): number {
  if (!Number.isFinite(part) || !Number.isFinite(whole) || whole <= 0 || part <= 0) return 0
  return Math.min(1, part / whole)
}

export type CounterSample = { at: number; inspections: number; blocked: number }

/**
 * The WAF overview polls cumulative counters. The flow needs a rate: the difference between the
 * two latest samples over their interval. One sample (or a counter that went backwards, which is
 * an agent restart) gives no rate yet, so the lane idles.
 */
export function counterRate(samples: CounterSample[]): { rate: number | null; blockedShare: number } {
  if (samples.length < 2) return { rate: null, blockedShare: 0 }
  const a = samples[samples.length - 2]!, b = samples[samples.length - 1]!
  const seconds = (b.at - a.at) / 1000
  const inspections = b.inspections - a.inspections, blocked = b.blocked - a.blocked
  if (!(seconds > 0) || inspections < 0 || blocked < 0) return { rate: null, blockedShare: 0 }
  return { rate: inspections / seconds, blockedShare: share(blocked, inspections) }
}

/** Keeps the latest samples only; a sample with the same timestamp replaces the last one. */
export function pushSample(samples: CounterSample[], sample: CounterSample, keep = 4): CounterSample[] {
  const last = samples[samples.length - 1]
  const next = last && last.at === sample.at ? [...samples.slice(0, -1), sample] : [...samples, sample]
  return next.slice(-keep)
}

/** Cache hits as a share of hits and misses from the node's latest counters; 0 without traffic. */
export function cacheHitShare(cache: { hits: number; misses: number; stale?: number; revalidated?: number } | null | undefined): number {
  if (!cache) return 0
  const hits = cache.hits + (cache.stale ?? 0) + (cache.revalidated ?? 0)
  return share(hits, hits + cache.misses)
}

/**
 * The share of a node's requests the WAF blocks, from its 24 h block count spread over the day
 * at the current rate. Real shares are tiny; the cap keeps a quiet node from turning all red.
 */
export function wafDropShare(blocked24h: number | null | undefined, rate: number | null, cap = 0.2): number {
  if (blocked24h === null || blocked24h === undefined || rate === null || !(rate > 0)) return 0
  return Math.min(cap, share(blocked24h, 86400 * rate))
}

/** The particle rate for an edge node's ingress lane: off unless connected with a running edge. */
export function edgeLaneRate(n: { connected: boolean; edge: { running: boolean } | null; http: { requests_per_second: number } | null }): number | null {
  if (!n.connected || !n.edge?.running) return null
  if (!n.http) return 0
  return Math.max(0, n.http.requests_per_second)
}

export type FlowState = 'live' | 'idle' | 'off' | 'reduced' | 'paused'

/** The state the canvas exposes as data-flow-state, from its lanes' rates and the environment. */
export function flowState(rates: (number | null)[], opts: { reduced: boolean; paused: boolean }): FlowState {
  const on = rates.filter((r): r is number => r !== null)
  if (on.length === 0) return 'off'
  if (opts.reduced) return 'reduced'
  if (opts.paused) return 'paused'
  return on.some((r) => r > 0) ? 'live' : 'idle'
}
