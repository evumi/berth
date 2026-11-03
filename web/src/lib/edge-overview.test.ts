import { describe, expect, it } from 'vitest'
import { ageParts, formatRate, rowState, usagePercent } from './edge-overview'

describe('edge overview helpers', () => {
  it('usage percent against a limit', () => {
    expect(usagePercent(0, 0)).toBeNull()
    expect(usagePercent(100, 0)).toBeNull()
    expect(usagePercent(80 * 1024 * 1024, 256 * 1024 * 1024)).toBe(31.3)
    expect(usagePercent(-5, 100)).toBe(0)
    expect(usagePercent(300, 100)).toBe(300)
  })
  it('formats request rates', () => {
    expect(formatRate(0)).toBe('0')
    expect(formatRate(0.84)).toBe('0.8')
    expect(formatRate(2)).toBe('2')
    expect(formatRate(12.4)).toBe('12')
    expect(formatRate(1234)).toBe('1.2k')
    expect(formatRate(-1)).toBe('0')
    expect(formatRate(NaN)).toBe('0')
  })
  it('picks the largest whole age unit, minutes at least', () => {
    expect(ageParts(30)).toEqual({ unit: 'minute', n: 0 })
    expect(ageParts(90)).toEqual({ unit: 'minute', n: 1 })
    expect(ageParts(3600 * 5 + 10)).toEqual({ unit: 'hour', n: 5 })
    expect(ageParts(86400 * 3)).toEqual({ unit: 'day', n: 3 })
    expect(ageParts(-1)).toEqual({ unit: 'minute', n: 0 })
  })
  it('classifies rows', () => {
    const edge = { running: true, port: 8090 }
    expect(rowState({ connected: true, ingress: true, edge })).toBe('serving')
    expect(rowState({ connected: true, ingress: true, edge: { running: false, port: 8090, error: 'port busy' } })).toBe('edge_off')
    expect(rowState({ connected: true, ingress: true, edge: null })).toBe('edge_off')
    expect(rowState({ connected: false, ingress: true, edge: null })).toBe('offline')
    expect(rowState({ connected: true, ingress: false, ingress_phase: 'preparing', edge: null })).toBe('activating')
    expect(rowState({ connected: false, ingress: false, ingress_phase: 'failed', edge: null })).toBe('failed')
  })
})
