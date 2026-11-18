import { describe, expect, it } from 'vitest'
import type { BerthNode } from './types'
import { appendSamples, cpuReading, diskReading, healthCounts, level, memoryReading, nodeHealth, pct, sumReadings } from './node-usage'

const base: BerthNode = {
  id: 'n1', name: 'n1', status: 'online', ingress: false, worker: true, backend_ip: '', arch: 'amd64', builder: false,
  cordoned: false, mesh_relayed: false, runsc: true, version: '1', container_engine: 'docker', engine_version: '29.5.2', cpu_milli: 4000, memory_mb: 8192, last_seen: '', created_at: '',
}
const node = (o: Partial<BerthNode>): BerthNode => ({ ...base, ...o })
const usage = (at: string, cpu: number, total = 1000, free = 250) => ({ at, cpu_used_milli: cpu, disk_total_mb: total, disk_free_mb: free })

describe('nodeHealth', () => {
  it.each([
    [{}, 'healthy'],
    [{ warnings: ['x'] }, 'attention'],
    [{ cordoned: true }, 'attention'],
    [{ offline_state: 'moving' as const }, 'attention'],
    [{ offline_state: 'offline' as const }, 'offline'],
    [{ status: 'offline' as const }, 'offline'],
    [{ status: 'pending' as const }, 'joining'],
  ])('%j → %s', (o, want) => expect(nodeHealth(node(o))).toBe(want))

  it('counts every bucket', () => {
    expect(healthCounts([node({}), node({ status: 'offline' }), node({ cordoned: true }), node({})])).toEqual({ healthy: 2, attention: 1, joining: 0, offline: 1 })
  })
})

describe('readings', () => {
  it('reads CPU, memory and disk of an online node', () => {
    const n = node({
      usage: usage('2026-11-12T10:00:00Z', 1000),
      memory: { at: '', detailed: true, total_mb: 0, used_mb: 6000, workloads_mb: 0, buildkit_mb: 0, ingress_mb: 0, proxies_mb: 0, registry_mb: 0, agent_mb: 0, panel_mb: 0, other_mb: 0 },
    })
    expect(cpuReading(n)).toEqual({ used: 1000, total: 4000 })
    expect(memoryReading(n)).toEqual({ used: 6000, total: 8192 }) // total_mb 0 falls back to the node's memory
    expect(diskReading(n)).toEqual({ used: 750, total: 1000 })
  })
  it('knows nothing of offline nodes and agents without a disk size', () => {
    expect(cpuReading(node({ status: 'offline', usage: usage('2026-11-12T10:00:00Z', 1) }))).toBeNull()
    expect(diskReading(node({ usage: usage('2026-11-12T10:00:00Z', 1, 0, 0) }))).toBeNull()
    expect(cpuReading(node({}))).toBeNull()
  })
  it('clamps and levels', () => {
    expect(pct({ used: 5, total: 0 })).toBe(0)
    expect(pct({ used: 12, total: 10 })).toBe(100)
    expect([level(69.9), level(70), level(89.9), level(90)]).toEqual(['ok', 'warn', 'warn', 'critical'])
  })
  it('sums only known readings', () => {
    expect(sumReadings([null, null])).toBeNull()
    expect(sumReadings([{ used: 1, total: 4 }, null, { used: 2, total: 4 }])).toEqual({ used: 3, total: 8 })
  })
})

describe('appendSamples', () => {
  it('adds new heartbeats once, caps the history and drops removed nodes', () => {
    const a = node({ id: 'a', usage: usage('2026-11-12T10:00:00Z', 2000) })
    let h = appendSamples({}, [a])
    expect(h.a).toEqual([{ at: Date.parse('2026-11-12T10:00:00Z'), cpu: 50, disk: 75 }])
    expect(appendSamples(h, [a])).toBe(h) // same heartbeat: unchanged
    for (let i = 1; i <= 5; i++) h = appendSamples(h, [node({ id: 'a', usage: usage(`2026-11-12T10:00:0${i}Z`, 1000) })], 3)
    expect(h.a!.map((s) => s.cpu)).toEqual([25, 25, 25])
    expect(appendSamples(h, [node({ id: 'b' })])).toEqual({ b: [] })
  })

  it('starts over when the clock steps back', () => {
    let h = appendSamples({}, [node({ id: 'a', usage: usage('2026-11-12T10:00:30Z', 2000) })])
    h = appendSamples(h, [node({ id: 'a', usage: usage('2026-11-12T10:00:10Z', 1000) })])
    expect(h.a).toEqual([{ at: Date.parse('2026-11-12T10:00:10Z'), cpu: 25, disk: 75 }])
    h = appendSamples(h, [node({ id: 'a', usage: usage('2026-11-12T10:00:20Z', 3000) })])
    expect(h.a!.map((s) => s.cpu)).toEqual([25, 75])
  })

  it('breaks the line once per outage', () => {
    let h = appendSamples({}, [node({ id: 'a', usage: usage('2026-11-12T10:00:00Z', 2000) })])
    h = appendSamples(h, [node({ id: 'a', usage: null })])
    const gapped = appendSamples(h, [node({ id: 'a', status: 'offline' })])
    expect(gapped).toBe(h) // one gap is enough
    h = appendSamples(h, [node({ id: 'a', usage: usage('2026-11-12T10:01:00Z', 1000) })])
    expect(h.a!.map((s) => s.cpu)).toEqual([50, null, 25])
  })

  it('reads cpu 0 (agent cannot read CPU counters) as no data', () => {
    expect(cpuReading(node({ usage: usage('2026-11-12T10:00:00Z', 0) }))).toBeNull()
    expect(appendSamples({}, [node({ id: 'a', usage: usage('2026-11-12T10:00:00Z', 0) })]).a).toEqual([
      { at: Date.parse('2026-11-12T10:00:00Z'), cpu: null, disk: 75 },
    ])
  })
})
