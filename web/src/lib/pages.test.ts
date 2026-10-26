import { describe, expect, it } from 'vitest'
import { foldHead } from './pages'

const d = (id: string, min: number, status = 'live') => ({ id, status, created_at: new Date(Date.UTC(2026, 0, 1, 0, min)).toISOString() })
const ids = (pages: { items: { id: string }[] }[]) => pages.map((p) => p.items.map((x) => x.id))

describe('foldHead', () => {
  it('replaces the list when only one page is loaded', () => {
    const head = { items: [d('c', 3), d('b', 2)], next: 'cur' }
    expect(foldHead([{ items: [d('b', 2)], next: '' }], head)).toEqual([head])
  })

  it('a head that reaches the end of the list is the whole list', () => {
    const head = { items: [d('c', 3), d('b', 2)], next: '' }
    const loaded = [
      { items: [d('b', 2)], next: 'x' },
      { items: [d('a', 1)], next: '' },
    ]
    expect(ids(foldHead(loaded, head))).toEqual([['c', 'b']])
  })

  it('keeps older pages, drops re-read items, and keeps the last cursor', () => {
    // A new deployment "e" pushed "c" out of the first page; "d" left the filter.
    const loaded = [
      { items: [d('d', 4, 'building'), d('c', 3)], next: 'p1' },
      { items: [d('b', 2), d('a', 1)], next: 'p2' },
    ]
    const head = { items: [d('e', 5, 'building'), d('c9', 3)], next: 'h1' }
    const out = foldHead(loaded, head)
    expect(ids(out)).toEqual([['e', 'c9'], ['c', 'b', 'a']])
    expect(out[1]!.next).toBe('p2')
  })

  it('an item at or after the head’s last one that the head lacks is gone', () => {
    const loaded = [
      { items: [d('c', 3, 'building'), d('b', 2)], next: 'p1' },
      { items: [d('a', 1)], next: '' },
    ]
    const head = { items: [d('b', 2)], next: 'h1' }
    expect(ids(foldHead(loaded, head))).toEqual([['b'], ['a']])
  })

  it('nothing older left: the head keeps a cursor only if there was more to load', () => {
    const loaded = [
      { items: [d('b', 2)], next: 'p1' },
      { items: [d('a', 1)], next: '' },
    ]
    const head = { items: [d('c', 3), d('a', 1)], next: 'h1' }
    expect(foldHead(loaded, head)).toEqual([{ ...head, next: '' }])
  })
})
