import { describe, expect, it } from 'vitest'
import { benchmarkText } from '@/i18n/benchmark'
import {
  BENCH_META,
  CEILING_ITEMS,
  SWEEP_GROUPS,
  TOPOLOGY_NODES,
  filterCeilings,
  formatQps,
  maxCeilingQps,
  maxSweepQps,
  pctDelta,
  type SweepGroupId,
} from './data'
import {
  singleflightFinal,
  singleflightReducer,
  singleflightTimeline,
  sweepTimeline,
  topoInitial,
  topoReducer,
  topoTimeline,
} from './motion'

describe('benchmark data integrity', () => {
  it('filters ceiling workloads by category cleanly', () => {
    expect(filterCeilings('all')).toHaveLength(CEILING_ITEMS.length)
    expect(filterCeilings('edge').every((i) => i.category === 'edge')).toBe(true)
    expect(filterCeilings('data').every((i) => i.category === 'data')).toBe(true)
    expect(filterCeilings('security').every((i) => i.category === 'security')).toBe(true)
    expect(
      filterCeilings('edge').length +
        filterCeilings('data').length +
        filterCeilings('security').length,
    ).toBe(CEILING_ITEMS.length)
  })

  it('computes max QPS and percentage deltas accurately', () => {
    expect(maxCeilingQps(CEILING_ITEMS)).toBe(6484)
    expect(maxSweepQps(SWEEP_GROUPS.cache)).toBe(6484)
    expect(maxSweepQps(SWEEP_GROUPS.http)).toBe(4013)
    expect(formatQps(6484)).toBe('6,484')
    expect(pctDelta(563, 648)).toBe('-13.1%')
    expect(pctDelta(446, 446)).toBe('~0%')
    expect(pctDelta(4467, 2171)).toBe('+105.8%')
  })

  it('has complete localized copy for every ceiling, topology node, and sweep group', () => {
    for (const lang of ['zh', 'en', 'ja', 'es'] as const) {
      const copy = benchmarkText[lang]
      for (const item of CEILING_ITEMS) {
        expect(copy.ceilingNames[item.noteKey].title.length).toBeGreaterThan(0)
        expect(copy.ceilingNotes[item.noteKey].length).toBeGreaterThan(0)
      }
      for (const node of TOPOLOGY_NODES) {
        expect(copy.topoRoles[node.id].role.length).toBeGreaterThan(0)
        expect(copy.topoRoles[node.id].detail.length).toBeGreaterThan(0)
      }
      for (const groupId of Object.keys(SWEEP_GROUPS) as SweepGroupId[]) {
        expect(copy.sweepGroups[groupId].tab.length).toBeGreaterThan(0)
        expect(copy.sweepGroups[groupId].takeaway.length).toBeGreaterThan(0)
      }
    }
    expect(BENCH_META.runs).toBe(167)
    expect(BENCH_META.totalRequests).toBe(1_692_629)
  })

  it('produces valid choreography timelines for topology, concurrency sweep, and singleflight', () => {
    const topoEvents = topoTimeline(0)
    expect(topoEvents).toHaveLength(TOPOLOGY_NODES.length * 2)
    let ts = topoInitial(0)
    for (const ev of topoEvents) ts = topoReducer(ts, ev.e)
    expect(ts.nodeId).toBe('ctl')
    expect(ts.tone).toBe('ok')

    const sweepEvents = sweepTimeline(6, 2)
    expect(sweepEvents[0]?.e).toBe(0)
    expect(sweepEvents.at(-1)?.e).toBe(2)

    const sfEvents = singleflightTimeline()
    let sf = singleflightFinal()
    for (const ev of sfEvents) sf = singleflightReducer(sf, ev.e)
    expect(sf.hits).toBe(24903)
    expect(sf.misses).toBe(1)
    expect(sf.pos).toEqual([100, 50, 50, 50, 50, 50])
  })
})
