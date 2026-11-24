import { describe, expect, it } from 'vitest'
import { q, qk } from './queries'
import type { ProjectValkey, ValkeyCell } from './types'
import {
  MAX_CELL_REGIONS,
  cellKey,
  cellsBusy,
  cellsOf,
  confirmMatches,
  homeRegion,
  movePick,
  needsConfirm,
  normalizePick,
  pickProblem,
  regionQuery,
  removedRegions,
  resolveRegion,
  sameQueryOtherCell,
  selectedCell,
  togglePick,
} from './valkey-cells'

const cell = (region: string, home: boolean, status: ValkeyCell['status'] = 'ready'): ValkeyCell => ({
  region,
  home,
  status,
  memory_limit_mb: 64,
  used_bytes: 0,
  members: 1,
  member_status: [],
})
const valkey = (over: Partial<ProjectValkey> = {}): ProjectValkey => ({
  status: 'ready',
  memory_limit_mb: 64,
  used_bytes: 0,
  members: 1,
  member_status: [],
  ...over,
})
const regional = valkey({ mode: 'regional', home_region: 'hk', cells: [cell('hk', true), cell('sg', false, 'provisioning'), cell('us-west', false)] })

describe('cells', () => {
  it('a single Valkey is one home cell, even from a panel that sends no cells', () => {
    const v = valkey({ home_region: 'hk', members: 3 })
    expect(cellsOf(v)).toHaveLength(1)
    expect(cellsOf(v)[0]).toMatchObject({ home: true, region: 'hk', status: 'ready', members: 3 })
    expect(homeRegion(v)).toBe('hk')
  })
  it('puts the home cell first whatever the order the API sent', () => {
    const v = valkey({ mode: 'regional', cells: [cell('sg', false), cell('hk', true)] })
    expect(cellsOf(v).map((c) => c.region)).toEqual(['hk', 'sg'])
  })
  it('the home cell is the empty region key; the others are named', () => {
    expect(cellsOf(regional).map(cellKey)).toEqual(['', 'sg', 'us-west'])
  })
})

describe('region choice', () => {
  it('follows the URL for a cell that exists', () => {
    expect(resolveRegion(regional, 'sg')).toBe('sg')
    expect(selectedCell(regional, 'us-west').region).toBe('us-west')
  })
  it.each([undefined, '', 'hk', 'gone'])('falls back to the home cell for %j', (r) => {
    expect(resolveRegion(regional, r)).toBe('')
    expect(selectedCell(regional, r).home).toBe(true)
  })
  it('a single project never has a region', () => {
    expect(resolveRegion(valkey({ home_region: 'hk' }), 'sg')).toBe('')
    expect(resolveRegion(undefined, 'sg')).toBe('')
  })
  it('sends ?region= only for another cell', () => {
    expect(regionQuery('')).toBeUndefined()
    expect(regionQuery(undefined)).toBeUndefined()
    expect(regionQuery('sg')).toEqual({ region: 'sg' })
  })
})

describe('polling', () => {
  it('goes on while any cell is being created or deleted, and stops when all have settled', () => {
    expect(cellsBusy(regional)).toBe(true)
    expect(cellsBusy({ ...regional, cells: regional.cells!.map((c) => ({ ...c, status: 'ready' as const })) })).toBe(false)
    expect(cellsBusy({ ...regional, cells: [cell('hk', true), cell('sg', false, 'deleting')] })).toBe(true)
    // A failed cell waits for a retry; it is not a reason to poll.
    expect(cellsBusy({ ...regional, cells: [cell('hk', true), cell('sg', false, 'failed')] })).toBe(false)
    expect(cellsBusy(valkey({ status: 'provisioning' }))).toBe(true)
    expect(cellsBusy(undefined)).toBe(false)
  })
})

describe('region order', () => {
  it('keeps the home region first and drops duplicates', () => {
    expect(normalizePick('hk', [])).toEqual(['hk'])
    expect(normalizePick('hk', ['sg', 'hk', 'sg', 'us-west'])).toEqual(['hk', 'sg', 'us-west'])
  })
  it('never lists more than the limit', () => {
    expect(normalizePick('a', ['b', 'c', 'd', 'e', 'f'])).toHaveLength(MAX_CELL_REGIONS)
  })
  it('adds at the end, removes on a second click, and cannot remove home', () => {
    expect(togglePick(['hk'], 'sg', 'hk')).toEqual(['hk', 'sg'])
    expect(togglePick(['hk', 'sg', 'us-west'], 'sg', 'hk')).toEqual(['hk', 'us-west'])
    expect(togglePick(['hk', 'sg'], 'hk', 'hk')).toEqual(['hk', 'sg'])
    expect(togglePick(['hk', 'a', 'b', 'c'], 'd', 'hk')).toEqual(['hk', 'a', 'b', 'c'])
  })
  it('moves a region one step but never above home', () => {
    const list = ['hk', 'sg', 'us-west']
    expect(movePick(list, 'us-west', -1, 'hk')).toEqual(['hk', 'us-west', 'sg'])
    expect(movePick(list, 'sg', 1, 'hk')).toEqual(['hk', 'us-west', 'sg'])
    expect(movePick(list, 'sg', -1, 'hk')).toEqual(list)
    expect(movePick(list, 'hk', 1, 'hk')).toEqual(list)
    expect(movePick(list, 'us-west', 1, 'hk')).toEqual(list)
  })
  it.each([
    [['hk'], undefined, 'min'],
    [['hk', 'sg'], undefined, undefined],
    [['hk', 'a', 'b', 'c'], undefined, undefined],
    [['hk', 'a', 'b', 'c', 'd'], undefined, 'max'],
    [['sg', 'hk'], undefined, 'home_first'],
  ] as const)('%j → %j', (list, _x, want) => {
    expect(pickProblem(list, 'hk')).toBe(want)
  })
})

describe('confirm gating', () => {
  it('dropping a region needs the project name; adding or keeping does not', () => {
    expect(removedRegions(['hk', 'sg', 'us-west'], ['hk', 'us-west'])).toEqual(['sg'])
    expect(needsConfirm(['hk', 'sg'], ['hk'])).toBe(true)
    expect(needsConfirm(['hk', 'sg'], ['hk', 'sg', 'us-west'])).toBe(false)
    expect(needsConfirm(['hk', 'sg'], ['hk', 'sg'])).toBe(false)
    // Reordering alone deletes nothing.
    expect(needsConfirm(['hk', 'sg', 'us-west'], ['hk', 'us-west', 'sg'])).toBe(false)
  })
  it('the typed name must match exactly', () => {
    expect(confirmMatches('edge-api', 'edge-api')).toBe(true)
    expect(confirmMatches('Edge-api', 'edge-api')).toBe(false)
    expect(confirmMatches('edge-api ', 'edge-api')).toBe(false)
    expect(confirmMatches('', '')).toBe(false)
  })
})

describe('query keys carry the region', () => {
  it('keys of two regions of the same queue differ, and one region always gives the same key', () => {
    expect(q.queue('o', 'p', 'e', 'emails', 'sg').queryKey).not.toEqual(q.queue('o', 'p', 'e', 'emails', '').queryKey)
    expect(q.queue('o', 'p', 'e', 'emails', 'sg').queryKey).toEqual(q.queue('o', 'p', 'e', 'emails', 'sg').queryKey)
    expect(q.queues('o', 'p', 'e', 'sg').queryKey).not.toEqual(q.queues('o', 'p', 'e', 'hk').queryKey)
    expect(q.queueDeliveries('o', 'p', 'e', 'emails', 'sg').queryKey).not.toEqual(q.queueDeliveries('o', 'p', 'e', 'emails').queryKey)
    expect(qk.kvCell('o', 'p', 'e', 'sg')).not.toEqual(qk.kvCell('o', 'p', 'e', ''))
  })
  it('a cell key sits under the prefix a mutation of the whole queue or environment invalidates', () => {
    const under = (key: readonly unknown[], prefix: readonly unknown[]) => prefix.every((x, i) => key[i] === x)
    expect(under(q.queue('o', 'p', 'e', 'emails', 'sg').queryKey, qk.queue('o', 'p', 'e', 'emails'))).toBe(true)
    expect(under(q.queues('o', 'p', 'e', 'sg').queryKey, qk.queues('o', 'p', 'e'))).toBe(true)
    expect(under(qk.kvCell('o', 'p', 'e', 'sg'), qk.kv('o', 'p', 'e'))).toBe(true)
    // …and a mutation of one cell does not touch another's.
    expect(under(q.queue('o', 'p', 'e', 'emails', 'hk').queryKey, qk.queueCell('o', 'p', 'e', 'emails', 'sg'))).toBe(false)
    expect(under(q.queue('o', 'p', 'e', 'emails', 'sg').queryKey, qk.queueCell('o', 'p', 'e', 'emails', 'sg'))).toBe(true)
  })
  it('previous data stays only across cells of the same query', () => {
    const a = q.queue('o', 'p', 'e', 'emails', 'hk').queryKey
    expect(sameQueryOtherCell(a, q.queue('o', 'p', 'e', 'emails', 'sg').queryKey)).toBe(true)
    expect(sameQueryOtherCell(a, q.queue('o', 'p', 'e', 'orders', 'sg').queryKey)).toBe(false)
    expect(sameQueryOtherCell(a, q.queue('o', 'p', 'e2', 'emails', 'sg').queryKey)).toBe(false)
    expect(sameQueryOtherCell(a, q.queueDeliveries('o', 'p', 'e', 'emails', 'sg').queryKey)).toBe(false)
    expect(sameQueryOtherCell([...qk.kvCell('o', 'p', 'e', ''), 'keys', 'a'], [...qk.kvCell('o', 'p', 'e', 'sg'), 'keys', 'a'])).toBe(true)
    expect(sameQueryOtherCell([...qk.kvCell('o', 'p', 'e', ''), 'keys', 'a'], [...qk.kvCell('o', 'p', 'e', 'sg'), 'keys', 'b'])).toBe(false)
    expect(sameQueryOtherCell(['x'], ['x'])).toBe(false)
  })
})
