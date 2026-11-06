import { describe, expect, it } from 'vitest'
import {
  clampQuery,
  formatOffset,
  fromLocalInput,
  maybeCut,
  parseLogsSearch,
  presetMs,
  rangeKind,
  resolveRange,
  searchKey,
  searchQuery,
  splitMatches,
  startsBeforeRetention,
  toLocalInput,
} from './log-search'

const NOW = Date.parse('2026-11-06T12:00:00Z')

describe('parseLogsSearch', () => {
  it('is the live tail without view=search, whatever else is there', () => {
    expect(parseLogsSearch({})).toEqual({})
    expect(parseLogsSearch({ q: 'x', range: '6h' })).toEqual({})
  })
  it('keeps valid params and drops the default range', () => {
    expect(parseLogsSearch({ view: 'search', range: '1h', q: 'timeout', regex: 'true', stream: 'stderr', instance: 'ins_a', node: 'node_b' })).toEqual({
      view: 'search', q: 'timeout', regex: true, stream: 'stderr', instance: 'ins_a', node: 'node_b',
    })
    expect(parseLogsSearch({ view: 'search', range: '7d' })).toEqual({ view: 'search', range: '7d' })
  })
  it('rejects unknown values', () => {
    expect(parseLogsSearch({ view: 'search', range: '2y', stream: 'stdin', regex: 'yes' })).toEqual({ view: 'search' })
  })
  it('accepts a custom window only with both ends in order, normalized to UTC', () => {
    expect(parseLogsSearch({ view: 'search', from: '2026-11-06T09:00:00+09:00', to: '2026-11-06T01:00:00Z' })).toEqual({
      view: 'search', from: '2026-11-06T00:00:00.000Z', to: '2026-11-06T01:00:00.000Z',
    })
    expect(parseLogsSearch({ view: 'search', from: '2026-11-06T02:00:00Z', to: '2026-11-06T01:00:00Z', range: '6h' })).toEqual({ view: 'search', range: '6h' })
    expect(parseLogsSearch({ view: 'search', from: 'nope', to: '2026-11-06T01:00:00Z' })).toEqual({ view: 'search' })
  })
  it('drops runtime-only filters for build logs', () => {
    expect(parseLogsSearch({ view: 'search', source: 'build', stream: 'stderr', instance: 'i', node: 'n' })).toEqual({ view: 'search', source: 'build' })
  })
  it('reads numbers the router may have parsed from JSON', () => {
    expect(parseLogsSearch({ view: 'search', q: 404, regex: 1 })).toEqual({ view: 'search', q: '404', regex: true })
  })
})

describe('ranges', () => {
  it('resolves presets against now and keeps custom windows', () => {
    expect(resolveRange({ view: 'search' }, NOW)).toEqual({ from: '2026-11-06T11:00:00.000Z', to: '2026-11-06T12:00:00.000Z' })
    expect(resolveRange({ view: 'search', range: '15m' }, NOW).from).toBe('2026-11-06T11:45:00.000Z')
    expect(resolveRange({ view: 'search', range: '7d' }, NOW).from).toBe('2026-10-30T12:00:00.000Z')
    const custom = { view: 'search' as const, from: '2026-11-01T00:00:00.000Z', to: '2026-11-02T00:00:00.000Z' }
    expect(resolveRange(custom, NOW)).toEqual({ from: custom.from, to: custom.to })
    expect(rangeKind(custom)).toBe('custom')
    expect(rangeKind({ range: '24h' })).toBe('24h')
    expect(rangeKind({})).toBe('1h')
    expect(presetMs('6h')).toBe(6 * 3_600_000)
  })
  it('knows when a window starts before retention', () => {
    const r = resolveRange({ range: '7d' }, NOW)
    expect(startsBeforeRetention(r, 3, NOW)).toBe(true)
    expect(startsBeforeRetention(r, 7, NOW)).toBe(false)
    expect(startsBeforeRetention(r, undefined, NOW)).toBe(false)
  })
})

describe('searchQuery', () => {
  const r = { from: '2026-11-06T11:00:00.000Z', to: '2026-11-06T12:00:00.000Z' }
  it('maps the URL state to API params', () => {
    expect(searchQuery({ q: 'err', regex: true, stream: 'stderr', instance: 'ins_1', node: 'node_1' }, r, 'env_p', 200, 'abc')).toEqual({
      environment: 'env_p', source: undefined, from: r.from, to: r.to, q: 'err', regex: '1', stream: 'stderr', instance: 'ins_1', node: 'node_1', limit: 200, cursor: 'abc',
    })
  })
  it('sends regex only with a query and no runtime filters for builds', () => {
    const p = searchQuery({ regex: true, source: 'build', stream: 'stderr' }, r, 'env_p', 50)
    expect(p.regex).toBeUndefined()
    expect(p.stream).toBeUndefined()
    expect(p.source).toBe('build')
    expect(p.cursor).toBeUndefined()
  })
  it('keys ignore the cursor but not the filters', () => {
    expect(searchKey({ q: 'a' }, r, 'e')).toBe(searchKey({ q: 'a' }, r, 'e'))
    expect(searchKey({ q: 'a' }, r, 'e')).not.toBe(searchKey({ q: 'b' }, r, 'e'))
    expect(searchKey({ q: 'a' }, r, 'e')).not.toBe(searchKey({ q: 'a' }, r, 'f'))
  })
})

describe('clampQuery', () => {
  it('cuts at 256 UTF-8 bytes without splitting characters', () => {
    expect(clampQuery('abc')).toBe('abc')
    expect(clampQuery('a'.repeat(300))).toHaveLength(256)
    const zh = clampQuery('日'.repeat(100)) // 3 bytes each
    expect(zh).toBe('日'.repeat(85))
    const emoji = clampQuery('a' + '😀'.repeat(100)) // 4 bytes each, 2 UTF-16 units
    expect(new TextEncoder().encode(emoji).length).toBeLessThanOrEqual(256)
    expect(emoji.endsWith('\ud83d')).toBe(false)
  })
})

describe('splitMatches', () => {
  const join = (segs: { text: string; hit: boolean }[]) => segs.map((s) => (s.hit ? `[${s.text}]` : s.text)).join('')
  it('highlights the ranges', () => {
    expect(join(splitMatches('ERROR db timeout after 30s', [[0, 5], [9, 16]]))).toBe('[ERROR] db [timeout] after 30s')
  })
  it('returns plain text without matches', () => {
    expect(splitMatches('hello', undefined)).toEqual([{ text: 'hello', hit: false }])
    expect(splitMatches('', [[0, 1]])).toEqual([])
  })
  it('sorts, merges overlaps and touching ranges, and clamps', () => {
    expect(join(splitMatches('abcdefghij', [[6, 8], [0, 2], [1, 3], [3, 4], [8, 99], [-5, 0], [5, 5]]))).toBe('[abcd]ef[ghij]')
  })
  it('never repeats or drops text', () => {
    const text = 'the quick brown fox'
    const segs = splitMatches(text, [[4, 9], [2, 6], [10, 15], [10, 15]])
    expect(segs.map((s) => s.text).join('')).toBe(text)
  })
  it('uses UTF-16 offsets as the server sends them', () => {
    // "café ✓ 😀 ok": the emoji is two code units.
    const text = 'café ✓ 😀 ok'
    const at = text.indexOf('ok')
    expect(join(splitMatches(text, [[at, at + 2], [7, 9]]))).toBe('café ✓ [😀] [ok]')
  })
  it('ignores malformed ranges', () => {
    expect(join(splitMatches('abc', [[NaN, 2] as unknown as [number, number], [1, 2]]))).toBe('a[b]c')
  })
})

describe('line helpers', () => {
  it('flags lines at the 16 KiB storage cut', () => {
    expect(maybeCut('short')).toBe(false)
    expect(maybeCut('x'.repeat(16 * 1024))).toBe(true)
    expect(maybeCut('x'.repeat(16 * 1024 - 1))).toBe(false)
    expect(maybeCut('日'.repeat(5462))).toBe(true) // 16,386 bytes
  })
})

describe('local time inputs', () => {
  it('round-trips through datetime-local in any timezone (minute precision)', () => {
    for (const iso of ['2026-11-06T12:34:56.789Z', '2026-03-29T01:30:00.000Z', '2026-01-01T00:00:00.000Z']) {
      const local = toLocalInput(iso)
      expect(local).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/)
      const back = fromLocalInput(local)!
      expect(Date.parse(back)).toBe(Math.floor(Date.parse(iso) / 60_000) * 60_000)
    }
  })
  it('rejects garbage', () => {
    expect(fromLocalInput('')).toBeUndefined()
    expect(fromLocalInput('2026-11-06')).toBeUndefined()
    expect(toLocalInput('nope')).toBe('')
  })
  it('formats UTC offsets', () => {
    expect(formatOffset(540)).toBe('UTC+09:00')
    expect(formatOffset(-210)).toBe('UTC-03:30')
    expect(formatOffset(0)).toBe('UTC+00:00')
  })
})
