import { describe, expect, it } from 'vitest'
import { encodeQr, qrPath, type QrMatrix } from './qr'

const rows = (q: QrMatrix) => Array.from({ length: q.size }, (_, y) => Array.from({ length: q.size }, (_, x) => (q.dark(x, y) ? '#' : '.')).join(''))

describe('encodeQr', () => {
  // Decoded back to "HELLO" with an independent QR reader when this snapshot was taken; a change
  // here means the symbol changed, so decode the new one again before updating it.
  it('HELLO is the same symbol as before (version 1, level M)', () => {
    const q = encodeQr('HELLO')!
    expect(q.version).toBe(1)
    expect(rows(q)).toEqual([
      '#######.##.#..#######', '#.....#..##.#.#.....#', '#.###.#..####.#.###.#', '#.###.#.#..#..#.###.#', '#.###.#.#...#.#.###.#',
      '#.....#.#.##..#.....#', '#######.#.#.#.#######', '........#####........', '#...#.######.#####..#', '...###..#.###..#.####',
      '#.##..#.#.##..###..#.', '###..#...#...##.#....', '..#.###..#..###...##.', '........###.###..#.##', '#######.##..##...#.#.',
      '#.....#....##..#...#.', '#.###.#.#..#..###.#.#', '#.###.#....##....#.##', '#.###.#..###..####...', '#.....#..#...##......',
      '#######.#...#####.#.#',
    ])
  })

  it('picks the smallest version that fits (level M: 14 bytes in version 1, 26 in version 2)', () => {
    for (const [len, version] of [[1, 1], [14, 1], [15, 2], [26, 2], [27, 3], [42, 3], [43, 4]] as const) {
      expect(encodeQr('a'.repeat(len))!.version, `${len} bytes`).toBe(version)
    }
  })

  it('counts UTF-8 bytes, not characters', () => {
    expect(encodeQr('é'.repeat(7))!.version).toBe(1) // 14 bytes
    expect(encodeQr('é'.repeat(8))!.version).toBe(2) // 16 bytes
  })

  it('returns null for text that does not fit', () => {
    expect(encodeQr('a'.repeat(666))).not.toBeNull()
    expect(encodeQr('a'.repeat(700))).toBeNull()
  })

  it('draws the function patterns', () => {
    for (const len of [5, 120, 400]) {
      const q = encodeQr('a'.repeat(len))!
      const n = q.size
      expect(n).toBe(q.version * 4 + 17)
      // Finder patterns: 7x7 rings with a 3x3 centre, in three corners; separators are light.
      for (const [ox, oy] of [[0, 0], [n - 7, 0], [0, n - 7]] as const) {
        for (let d = 0; d < 7; d++) for (const e of [0, 6]) {
          expect(q.dark(ox + d, oy + e)).toBe(true)
          expect(q.dark(ox + e, oy + d)).toBe(true)
        }
        expect(q.dark(ox + 1, oy + 1)).toBe(false)
        expect(q.dark(ox + 3, oy + 3)).toBe(true)
      }
      // Timing patterns alternate between the finders.
      for (let i = 8; i < n - 8; i++) {
        expect(q.dark(i, 6)).toBe(i % 2 === 0)
        expect(q.dark(6, i)).toBe(i % 2 === 0)
      }
      // The always-dark module.
      expect(q.dark(8, n - 8)).toBe(true)
    }
  })

  it('is deterministic and depends on the text', () => {
    expect(rows(encodeQr('same')!)).toEqual(rows(encodeQr('same')!))
    expect(rows(encodeQr('same')!)).not.toEqual(rows(encodeQr('sama')!))
  })
})

describe('qrPath', () => {
  it('draws exactly the dark modules, shifted by the quiet zone', () => {
    const q = encodeQr('otpauth://totp/Berth:ada@example.com?secret=GEZDGNBVGY3TQOJQ')!
    const path = qrPath(q, 4)
    let drawn = 0
    for (const m of path.matchAll(/M(\d+) (\d+)h(\d+)v1h-\d+z/g)) {
      const [x, y, w] = [Number(m[1]) - 4, Number(m[2]) - 4, Number(m[3])]
      for (let i = 0; i < w; i++) { expect(q.dark(x + i, y)).toBe(true); drawn++ }
    }
    let dark = 0
    for (let y = 0; y < q.size; y++) for (let x = 0; x < q.size; x++) if (q.dark(x, y)) dark++
    expect(drawn).toBe(dark)
  })
})
