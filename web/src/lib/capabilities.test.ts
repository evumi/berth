import { describe, expect, it } from 'vitest'
import { base64ToUtf8, capabilityTabs, disablesValkey, expires, isBase64, parseTtl, utf8ToBase64 } from './capabilities'
import type { ProjectCapabilities } from './types'

const caps = (on: Partial<Record<'cron' | 'kv' | 'queues' | 'alarms', boolean>>): ProjectCapabilities => ({
  cron: { enabled: !!on.cron },
  kv: { enabled: !!on.kv },
  queues: { enabled: !!on.queues },
  alarms: { enabled: !!on.alarms },
  valkey: { status: 'ready', error: '', memory_limit_mb: 64, used_bytes: 0, members: 1, member_status: [] },
})

describe('capabilityTabs', () => {
  it.each([
    [{}, []],
    [{ cron: true }, ['cron']],
    [{ kv: true, cron: true }, ['cron', 'kv']],
    [{ alarms: true }, ['queues']],
    [{ queues: true, alarms: true, kv: true, cron: true }, ['cron', 'kv', 'queues']],
  ] as const)('%o → %o', (on, want) => {
    expect(capabilityTabs(caps(on))).toEqual(want)
  })
  it('no data, no tabs', () => expect(capabilityTabs(undefined)).toEqual([]))
  it('d2 adds its tab last and is optional for older backends', () => {
    expect(capabilityTabs({ ...caps({ kv: true }), d2: { enabled: true } })).toEqual(['kv', 'd2'])
    expect(capabilityTabs(caps({ kv: true }))).toEqual(['kv'])
  })
  it('storage adds its own tab and never participates in Valkey deletion', () => {
    const c = { ...caps({ kv: true }), storage: { enabled: true } }
    expect(capabilityTabs(c)).toEqual(['kv', 'storage'])
    expect(disablesValkey(c, 'storage')).toBe(false)
    expect(disablesValkey(c, 'kv')).toBe(true)
  })
})

describe('disablesValkey', () => {
  it('only the last Valkey capability on needs the confirm', () => {
    expect(disablesValkey(caps({ kv: true }), 'kv')).toBe(true)
    expect(disablesValkey(caps({ kv: true, cron: true }), 'kv')).toBe(true)
    expect(disablesValkey(caps({ kv: true, alarms: true }), 'kv')).toBe(false)
    expect(disablesValkey(caps({ cron: true }), 'cron')).toBe(false)
    // Already off: nothing to delete.
    expect(disablesValkey(caps({ alarms: true }), 'kv')).toBe(false)
  })
})

describe('parseTtl / isBase64 / expires', () => {
  it.each([
    ['', 0],
    [' 0 ', 0],
    ['60', 60],
    ['-1', undefined],
    ['1.5', undefined],
    ['abc', undefined],
  ] as const)('parseTtl(%j) = %j', (s, want) => expect(parseTtl(s)).toBe(want))
  it('base64', () => {
    expect(isBase64('aGVsbG8=')).toBe(true)
    expect(isBase64('aGVs\nbG8=')).toBe(true)
    expect(isBase64('')).toBe(true)
    expect(isBase64('not base64!')).toBe(false)
    expect(isBase64('abc')).toBe(false)
  })
  it('utf8 ↔ base64 round-trips text and refuses bytes that are not text', () => {
    expect(utf8ToBase64('你好, Berth')).toBe('5L2g5aW9LCBCZXJ0aA==')
    expect(base64ToUtf8('5L2g5aW9LCBCZXJ0aA==')).toBe('你好, Berth')
    expect(base64ToUtf8('/w==')).toBeUndefined()
    expect(base64ToUtf8('%%')).toBeUndefined()
  })
  it('expires', () => {
    expect(expires(30)).toBe(true)
    expect(expires(-1)).toBe(false)
    expect(expires(0)).toBe(false)
    expect(expires(null)).toBe(false)
    expect(expires(undefined)).toBe(false)
  })
})
