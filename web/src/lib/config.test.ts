import { describe, expect, it } from 'vitest'
import { CONFIG_MAX_BYTES, canonical, foldDiff, keyDiff, lineDiff, pretty, sameDocument, validateConfig } from './config'

describe('canonical', () => {
  it('sorts keys at every level and drops whitespace', () => {
    expect(canonical({ b: 1, a: { d: [{ z: 1, y: 2 }], c: null } })).toBe('{"a":{"c":null,"d":[{"y":2,"z":1}]},"b":1}')
  })
  it('does not escape <, > and &', () => {
    expect(canonical({ h: '<a href="x">&</a>' })).toBe('{"h":"<a href=\\"x\\">&</a>"}')
  })
  it('pretty prints sorted with two spaces', () => {
    expect(pretty({ b: 1, a: 2 })).toBe('{\n  "a": 2,\n  "b": 1\n}')
  })
  it('compares documents by content', () => {
    expect(sameDocument({ a: 1, b: [1, 2] }, { b: [1, 2], a: 1 })).toBe(true)
    expect(sameDocument({ a: 1 }, { a: '1' })).toBe(false)
  })
})

describe('validateConfig', () => {
  it('accepts an object and reports its canonical size', () => {
    const r = validateConfig('{ "b": 1,\n "a": "x" }')
    expect(r).toEqual({ ok: true, value: { b: 1, a: 'x' }, size: '{"a":"x","b":1}'.length })
  })
  it('rejects malformed JSON', () => {
    const r = validateConfig('{"a":')
    expect(r.ok).toBe(false)
    if (!r.ok) expect(r.problem.kind).toBe('parse')
  })
  it.each(['[]', '"x"', '1', 'null'])('rejects a non-object top level %s', (s) => {
    const r = validateConfig(s)
    expect(!r.ok && r.problem.kind).toBe('notObject')
  })
  it('rejects bad top-level keys only', () => {
    expect(validateConfig('{"ok.key-1_A": {"any key ok": 1}}').ok).toBe(true)
    const r = validateConfig('{"bad key": 1}')
    expect(!r.ok && r.problem).toEqual({ kind: 'badKey', key: 'bad key' })
    expect(validateConfig('{"": 1}').ok).toBe(false)
    expect(validateConfig(JSON.stringify({ ['k'.repeat(257)]: 1 })).ok).toBe(false)
    expect(validateConfig(JSON.stringify({ ['k'.repeat(256)]: 1 })).ok).toBe(true)
  })
  it('rejects documents over 512 KB canonical', () => {
    const big = { a: 'x'.repeat(CONFIG_MAX_BYTES) }
    const r = validateConfig(JSON.stringify(big))
    expect(!r.ok && r.problem.kind).toBe('tooLarge')
    // whitespace does not count
    const fits = { a: 'x'.repeat(CONFIG_MAX_BYTES - 8) }
    expect(validateConfig(JSON.stringify(fits, null, 8)).ok).toBe(true)
  })
})

describe('keyDiff', () => {
  it('lists added, removed and changed top-level keys', () => {
    expect(keyDiff({ a: 1, b: { x: 1 }, c: 3 }, { b: { x: 2 }, c: 3, d: 4 })).toEqual({ added: ['d'], removed: ['a'], changed: ['b'] })
  })
  it('ignores key order inside values', () => {
    expect(keyDiff({ a: { x: 1, y: 2 } }, { a: { y: 2, x: 1 } })).toEqual({ added: [], removed: [], changed: [] })
  })
})

describe('lineDiff', () => {
  it('marks inserted and removed lines', () => {
    const d = lineDiff('a\nb\nc', 'a\nx\nc\nd')
    expect(d.map((l) => l.op + l.text)).toEqual([' a', '-b', '+x', ' c', '+d'])
  })
  it('handles empty sides', () => {
    expect(lineDiff('', 'a\nb').map((l) => l.op)).toEqual(['+', '+'])
    expect(lineDiff('a', '').map((l) => l.op)).toEqual(['-'])
    expect(lineDiff('same', 'same').map((l) => l.op)).toEqual([' '])
  })
  it('numbers lines on both sides', () => {
    const d = lineDiff('a\nb', 'b')
    expect(d).toEqual([
      { op: '-', text: 'a', a: 1 },
      { op: ' ', text: 'b', a: 2, b: 1 },
    ])
  })
  it('folds long unchanged runs', () => {
    const a = Array.from({ length: 20 }, (_, i) => `l${i}`)
    const b = [...a]
    b[10] = 'changed'
    const rows = foldDiff(lineDiff(a.join('\n'), b.join('\n')), 2)
    expect(rows[0]).toEqual({ op: 'skip', count: 8 })
    expect(rows.filter((r) => r.op === '+' || r.op === '-')).toHaveLength(2)
    expect(rows.at(-1)).toEqual({ op: 'skip', count: 7 })
  })
})
