import { describe, expect, it } from 'vitest'
import { autoscaleBlock, autoscaleProblem, sameAutoscale, toAutoscale, toAutoscaleForm } from './autoscale'

const form = (over: Partial<ReturnType<typeof toAutoscaleForm>> = {}) => ({ ...toAutoscaleForm(undefined), cpu: '70', ...over })

describe('autoscaleBlock', () => {
  const git = { source: { type: 'git' as const }, stateful: false }
  it('blocks databases and volumes, not Workers', () => {
    expect(autoscaleBlock({ ...git, source: { type: 'database' } })).toBe('database')
    expect(autoscaleBlock({ ...git, source: { type: 'worker' } })).toBeUndefined()
    expect(autoscaleBlock({ ...git, volumes: [{ name: 'd', mount_path: '/d' }] })).toBe('volumes')
    expect(autoscaleBlock(git)).toBeUndefined()
  })
})

describe('autoscaleProblem', () => {
  it.each([
    [form(), undefined],
    [form({ min: '0' }), 'min'],
    [form({ min: '3', max: '2' }), 'max'],
    [form({ max: '21' }), 'max'],
    [form({ cpu: '' }), 'targets'],
    [form({ cpu: '5' }), 'cpu'],
    [form({ cpu: '', memory: '96' }), 'memory'],
    [form({ cpu: '', qps: '0' }), 'qps'],
    [form({ cpu: '', qps: '100000' }), undefined],
    [form({ cpu: '', p95LatencyMs: '5' }), 'p95LatencyMs'],
    [form({ cpu: '', p95LatencyMs: '250' }), undefined],
    [form({ cpu: '', inFlightPerReplica: '0' }), 'inFlightPerReplica'],
    [form({ cpu: '', inFlightPerReplica: '40' }), undefined],
  ])('%j -> %s', (f, expected) => {
    expect(autoscaleProblem(f)).toBe(expected)
  })
})

describe('autoscale form', () => {
  it('sends only the targets that are filled in', () => {
    expect(toAutoscale(form({ min: '2', max: '6', qps: '200', p95LatencyMs: '300', inFlightPerReplica: '25' }))).toEqual({
      min: 2,
      max: 6,
      cpu_percent: 70,
      qps_per_replica: 200,
      p95_latency_ms: 300,
      in_flight_per_replica: 25,
    })
  })
  it('round-trips a saved setting', () => {
    const a = { min: 2, max: 6, memory_percent: 80 }
    expect(toAutoscale(toAutoscaleForm(a))).toEqual(a)
    expect(sameAutoscale(a, toAutoscaleForm(a))).toBe(true)
    expect(sameAutoscale(a, { ...toAutoscaleForm(a), max: '7' })).toBe(false)
  })
})
