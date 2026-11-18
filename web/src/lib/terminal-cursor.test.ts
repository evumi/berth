import { describe, expect, it } from 'vitest'
import { type CursorCore, type CursorPosition, keepCursor } from './terminal-cursor'

/**
 * A core with one line of text. `reflow` says where a tracked cell and the cursor are after the
 * resize, as the real core would report them.
 */
function fakeCore(opts: { line: string; cursor: CursorPosition; alt?: boolean; track?: boolean; history?: number }) {
  const state = { cursor: opts.cursor, history: opts.history ?? 0, moved: new Map<number, CursorPosition | null>(), tracked: [] as number[], rows: [] as number[], disposed: 0 }
  const core: CursorCore = {
    getCursor: () => state.cursor,
    getCell: (_row, col) => ({ char: opts.line.charCodeAt(col) || 32 }),
    usingAltScreen: () => !!opts.alt,
    getScrollbackCount: () => state.history,
    ...(opts.track === false
      ? {}
      : {
          trackPosition: (p) => {
            state.tracked.push(p.col)
            state.rows.push(p.row)
            return { resolve: () => (state.moved.has(p.col) ? state.moved.get(p.col)! : p), dispose: () => void state.disposed++ }
          },
        }),
  }
  return { core, state }
}

const PROMPT = 'root@web-web1p:/app# ' // 21 cells; the last written character is "#" at column 19

describe('keepCursor', () => {
  it('puts the cursor back after the prompt when the core moved it (80 → 65 columns)', () => {
    const { core, state } = fakeCore({ line: PROMPT, cursor: { row: 1, col: 21 } })
    const keeper = keepCursor(core)
    keeper.mark()
    expect(state.tracked).toEqual([19])
    state.cursor = { row: 1, col: 9 }
    expect(keeper.restore(65, 24)).toBe('\x1b[2;22H')
    expect(state.disposed).toBe(1)
  })

  it('follows the line to another row when lines above it unwrap', () => {
    const { core, state } = fakeCore({ line: PROMPT + 'ls -la /app', cursor: { row: 2, col: 32 } })
    const keeper = keepCursor(core)
    keeper.mark()
    expect(state.tracked).toEqual([31])
    state.moved.set(31, { row: 1, col: 31 })
    state.cursor = { row: 1, col: 31 }
    expect(keeper.restore(87, 24)).toBe('\x1b[2;33H')
  })

  it('writes nothing when the cursor is already in place', () => {
    const { core } = fakeCore({ line: PROMPT, cursor: { row: 1, col: 21 } })
    const keeper = keepCursor(core)
    keeper.mark()
    expect(keeper.restore(100, 24)).toBeNull()
  })

  it.each([
    ['the line is empty', { line: '', cursor: { row: 3, col: 0 } }],
    ['only blanks are left of the cursor', { line: '      ', cursor: { row: 0, col: 6 } }],
    ['a full-screen program is running', { line: PROMPT, cursor: { row: 1, col: 21 }, alt: true }],
    ['the core cannot track a cell', { line: PROMPT, cursor: { row: 1, col: 21 }, track: false }],
  ])('leaves the cursor to the core when %s', (_name, opts) => {
    const { core, state } = fakeCore(opts)
    const keeper = keepCursor(core)
    keeper.mark()
    state.cursor = { row: 0, col: 0 }
    expect(keeper.restore(65, 24)).toBeNull()
  })

  it('leaves the cursor to the core when it would sit past the right edge', () => {
    const { core, state } = fakeCore({ line: PROMPT, cursor: { row: 1, col: 21 } })
    const keeper = keepCursor(core)
    keeper.mark()
    state.cursor = { row: 2, col: 1 }
    expect(keeper.restore(20, 24)).toBeNull()
  })

  it('a second mark releases the first, and restore works once per mark', () => {
    const { core, state } = fakeCore({ line: PROMPT, cursor: { row: 1, col: 21 } })
    const keeper = keepCursor(core)
    keeper.mark()
    keeper.mark()
    expect(state.disposed).toBe(1)
    state.cursor = { row: 1, col: 9 }
    expect(keeper.restore(65, 24)).toBe('\x1b[2;22H')
    expect(keeper.restore(65, 24)).toBeNull()
  })

  it('counts the history above the screen: a tracked row is a buffer row, the cursor a screen row', () => {
    // 22 rows of history; the prompt is on screen row 9, buffer row 31.
    const { core, state } = fakeCore({ line: PROMPT + 'echo hi', cursor: { row: 9, col: 28 }, history: 22 })
    const keeper = keepCursor(core)
    keeper.mark()
    expect(state.rows).toEqual([31])
    // Widening unwraps three earlier lines: three rows leave the history, the prompt is now
    // buffer row 28 and still screen row 9. The core put the cursor at column 4.
    state.history = 19
    state.moved.set(27, { row: 28, col: 27 })
    state.cursor = { row: 9, col: 4 }
    expect(keeper.restore(120, 10)).toBe('\x1b[10;29H')
  })

  it('leaves the cursor to the core when the line is no longer on the screen', () => {
    const { core, state } = fakeCore({ line: PROMPT, cursor: { row: 1, col: 21 }, history: 0 })
    const keeper = keepCursor(core)
    keeper.mark()
    state.history = 5
    state.cursor = { row: 0, col: 0 }
    expect(keeper.restore(65, 24)).toBeNull()
  })

  it('forget drops a mark that no resize followed', () => {
    const { core, state } = fakeCore({ line: PROMPT, cursor: { row: 1, col: 21 } })
    const keeper = keepCursor(core)
    keeper.mark()
    keeper.forget()
    expect(state.disposed).toBe(1)
    state.cursor = { row: 2, col: 13 }
    expect(keeper.restore(65, 24)).toBeNull()
  })
})
