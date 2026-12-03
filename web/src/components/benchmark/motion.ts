import * as React from 'react'
import type { TimelineEvent } from '../landing/logic'
import { TOPOLOGY_NODES, type TopologyNodeId } from './data'

/** Numeric targets for the four hero KPI counters, paired 1:1 with i18n kpis[]. */
export const KPI_TARGETS = [6484, 2862, 919, 563] as const
export const KPI_RATIOS = [1, 2862 / 6484, 919 / 6484, 563 / 6484] as const

/**
 * Smoothly counts an array of integers from 0 to target using cubic ease-out, staggered per card.
 * Immediately settles on target when reduced motion is preferred.
 */
export function useCountUp(targets: readonly number[], reduced: boolean): number[] {
  const [values, setValues] = React.useState<number[]>(() =>
    reduced ? [...targets] : targets.map(() => 0),
  )

  React.useEffect(() => {
    if (reduced || typeof window === 'undefined' || typeof requestAnimationFrame === 'undefined') {
      setValues([...targets])
      return
    }
    let raf = 0
    const start = performance.now()
    const duration = 820
    const stagger = 95

    const tick = (now: number) => {
      let allDone = true
      const next = targets.map((target, i) => {
        const elapsed = now - start - i * stagger
        if (elapsed <= 0) {
          allDone = false
          return 0
        }
        const t = Math.min(elapsed / duration, 1)
        if (t < 1) allDone = false
        // Cubic ease-out matches Berth's crisp deceleration curve.
        const eased = 1 - Math.pow(1 - t, 3)
        return Math.round(target * eased)
      })
      setValues(next)
      if (!allDone) raf = requestAnimationFrame(tick)
    }

    raf = requestAnimationFrame(tick)
    return () => cancelAnimationFrame(raf)
  }, [targets, reduced])

  return values
}

/**
 * Flips false -> true on the next animation frame whenever `active` becomes true or `triggerKey`
 * changes, giving GPU `scaleX` bars a reliable 0 -> ratio entrance sweep.
 */
export function useBarSweep(active: boolean, triggerKey: string | number, reduced: boolean): boolean {
  const [filled, setFilled] = React.useState(() => reduced && active)

  React.useEffect(() => {
    if (!active) {
      setFilled(false)
      return
    }
    if (reduced || typeof requestAnimationFrame === 'undefined') {
      setFilled(true)
      return
    }
    setFilled(false)
    let raf1 = 0
    let raf2 = 0
    raf1 = requestAnimationFrame(() => {
      raf2 = requestAnimationFrame(() => setFilled(true))
    })
    return () => {
      cancelAnimationFrame(raf1)
      cancelAnimationFrame(raf2)
    }
  }, [active, triggerKey, reduced])

  return filled
}

// ---------------------------------------------------------------------------------------------
// Section 2: 5-node topology live request trace choreography

export interface TopoState {
  nodeId: TopologyNodeId
  /** 0..4 position along the 5-node rail */
  hop: number
  /** 'moving' (vermilion in-flight) | 'ok' (emerald confirmed) */
  tone: 'moving' | 'ok'
}

export type TopoEvent = { k: 'hop'; index: number; tone: 'moving' | 'ok' }

export function topoInitial(index = 1): TopoState {
  const clamped = Math.min(Math.max(index, 0), TOPOLOGY_NODES.length - 1)
  return { nodeId: TOPOLOGY_NODES[clamped]!.id, hop: clamped, tone: 'ok' }
}

export function topoReducer(_s: TopoState, e: TopoEvent): TopoState {
  const clamped = Math.min(Math.max(e.index, 0), TOPOLOGY_NODES.length - 1)
  return {
    nodeId: TOPOLOGY_NODES[clamped]!.id,
    hop: clamped,
    tone: e.tone,
  }
}

/**
 * Plays one full request journey across dock2 -> pod -> dock -> pod2 -> ctl.
 * Starts at `startIndex` (default 0) so clicking a node resumes naturally from there.
 */
export function topoTimeline(startIndex = 0): TimelineEvent<TopoEvent>[] {
  const out: TimelineEvent<TopoEvent>[] = []
  const count = TOPOLOGY_NODES.length
  let at = 0
  for (let step = 0; step < count; step++) {
    const idx = (startIndex + step) % count
    out.push({ at, e: { k: 'hop', index: idx, tone: 'moving' } })
    out.push({ at: at + 420, e: { k: 'hop', index: idx, tone: 'ok' } })
    at += 1850
  }
  return out
}

// ---------------------------------------------------------------------------------------------
// Section 3: Concurrency sweep auto-stepper

/**
 * Steps the active concurrency crosshair across 0..pointCount-1, then settles on `settleIndex`
 * (typically c=32 or peak c=64) so the chart highlights the key inflection point at rest.
 */
export function sweepTimeline(pointCount: number, settleIndex: number): TimelineEvent<number>[] {
  if (pointCount <= 0) return []
  const out: TimelineEvent<number>[] = []
  let at = 350
  for (let i = 0; i < pointCount; i++) {
    out.push({ at, e: i })
    at += 700
  }
  const safeSettle = Math.min(Math.max(settleIndex, 0), pointCount - 1)
  if (safeSettle !== pointCount - 1) {
    out.push({ at: at + 250, e: safeSettle })
  }
  return out
}

// ---------------------------------------------------------------------------------------------
// Section 4 (Cache tab): 6-lane Singleflight stampede protection choreography

export type SfLanePhase = 'idle' | 'in-flight' | 'coalesced' | 'origin' | 'done'

export interface SingleflightState {
  /** 0 = client start, 50 = Edge LRU gate, 100 = upstream origin */
  pos: [number, number, number, number, number, number]
  phase: [SfLanePhase, SfLanePhase, SfLanePhase, SfLanePhase, SfLanePhase, SfLanePhase]
  hits: number
  misses: number
}

export type SingleflightEvent =
  | { k: 'reset' }
  | { k: 'burst' }
  | { k: 'gate' }
  | { k: 'origin-done' }

export function singleflightFinal(): SingleflightState {
  return {
    pos: [100, 50, 50, 50, 50, 50],
    phase: ['done', 'coalesced', 'coalesced', 'coalesced', 'coalesced', 'coalesced'],
    hits: 24903,
    misses: 1,
  }
}

export function singleflightReducer(s: SingleflightState, e: SingleflightEvent): SingleflightState {
  switch (e.k) {
    case 'reset':
      return {
        pos: [0, 0, 0, 0, 0, 0],
        phase: ['idle', 'idle', 'idle', 'idle', 'idle', 'idle'],
        hits: 0,
        misses: 0,
      }
    case 'burst':
      return {
        pos: [50, 50, 50, 50, 50, 50],
        phase: ['in-flight', 'in-flight', 'in-flight', 'in-flight', 'in-flight', 'in-flight'],
        hits: 0,
        misses: 0,
      }
    case 'gate':
      // Lane 0 crosses to origin (singleflight leader); lanes 1..5 wait & coalesce at Edge LRU.
      return {
        pos: [100, 50, 50, 50, 50, 50],
        phase: ['origin', 'coalesced', 'coalesced', 'coalesced', 'coalesced', 'coalesced'],
        hits: 5,
        misses: 1,
      }
    case 'origin-done':
      return {
        ...s,
        phase: ['done', 'coalesced', 'coalesced', 'coalesced', 'coalesced', 'coalesced'],
        hits: 24903,
        misses: 1,
      }
  }
}

export function singleflightTimeline(): TimelineEvent<SingleflightEvent>[] {
  return [
    { at: 0, e: { k: 'reset' } },
    { at: 260, e: { k: 'burst' } },
    { at: 760, e: { k: 'gate' } },
    { at: 1360, e: { k: 'origin-done' } },
  ]
}
