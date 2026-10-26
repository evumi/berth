import { describe, expect, it } from 'vitest'
import { compactValue, countChanges, escapeSegment, jsonPathDiff, toPointer } from './json-diff'

describe('jsonPathDiff', () => {
  it('lists added, removed and changed paths, nested and in key order', () => {
    const before = {
      name: 'tool',
      version: '1.0.2',
      author: { name: 'Ada', email: 'ada@example.com' },
      keywords: ['json', 'diff'],
      scripts: { dev: 'next dev', lint: 'eslint .' },
    }
    const after = {
      name: 'tool',
      version: '1.0.3',
      author: { name: 'Ada Lovelace', email: 'ada@example.com' },
      keywords: ['json', 'diff', 'compare'],
      scripts: { dev: 'next dev', test: 'node --test' },
      license: 'MIT',
    }
    expect(jsonPathDiff(before, after).map((c) => [c.kind, c.pointer, c.before, c.after])).toEqual([
      ['changed', '/author/name', 'Ada', 'Ada Lovelace'],
      ['added', '/keywords/2', undefined, 'compare'],
      ['added', '/license', undefined, 'MIT'],
      ['removed', '/scripts/lint', 'eslint .', undefined],
      ['added', '/scripts/test', undefined, 'node --test'],
      ['changed', '/version', '1.0.2', '1.0.3'],
    ])
  })

  it('compares arrays by index', () => {
    expect(jsonPathDiff({ a: [1, 2, 3] }, { a: [1, 3] }).map((c) => [c.kind, c.pointer])).toEqual([
      ['changed', '/a/1'],
      ['removed', '/a/2'],
    ])
    expect(jsonPathDiff([{ x: 1 }], [{ x: 2 }])[0]!.pointer).toBe('/0/x')
  })

  it('reports a whole added or removed subtree once, and a type change as changed', () => {
    const d = jsonPathDiff({ old: { deep: { x: 1 } }, t: { a: 1 } }, { neu: { deep: [1] }, t: [1] })
    expect(d.map((c) => [c.kind, c.pointer])).toEqual([
      ['added', '/neu'],
      ['removed', '/old'],
      ['changed', '/t'],
    ])
    expect(d[0]!.after).toEqual({ deep: [1] })
  })

  it('finds nothing for equal documents, whatever the key order', () => {
    expect(jsonPathDiff({ a: { b: 1, c: [null, true] } }, { a: { c: [null, true], b: 1 } })).toEqual([])
  })

  it('treats the root as a path too', () => {
    expect(jsonPathDiff(1, 2)).toEqual([{ kind: 'changed', segments: [], pointer: '', before: 1, after: 2 }])
  })

  it('escapes ~ and / in pointers but keeps segments raw', () => {
    const [c] = jsonPathDiff({}, { 'a/b~c': 1 })
    expect(c!.pointer).toBe('/a~1b~0c')
    expect(c!.segments).toEqual(['a/b~c'])
    expect(escapeSegment('~/')).toBe('~0~1')
    expect(toPointer(['x', '0'])).toBe('/x/0')
  })

  it('stops at the limit and counts by kind', () => {
    const after = Object.fromEntries(Array.from({ length: 50 }, (_, i) => [`k${i}`, i]))
    expect(jsonPathDiff({}, after, 10)).toHaveLength(10)
    expect(countChanges(jsonPathDiff({ a: 1, b: 2 }, { a: 3, c: 4 }))).toEqual({ added: 1, removed: 1, changed: 1 })
  })
})

describe('compactValue', () => {
  it('prints JSON on one line and truncates', () => {
    expect(compactValue('Ada')).toBe('"Ada"')
    expect(compactValue({ a: [1, 2] })).toBe('{"a":[1,2]}')
    expect(compactValue(undefined)).toBe('')
    const long = compactValue('x'.repeat(100), 20)
    expect(long).toHaveLength(20)
    expect(long.endsWith('…')).toBe(true)
  })
})
