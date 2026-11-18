// Keeps the terminal's cursor where it belongs through a resize.
//
// When the grid changes width, libghostty (@wterm/ghostty) rewraps the lines but leaves the
// cursor on a wrong column: a prompt at column 21 came back at column 9 after 80 → 65 columns.
// A shell with line editing redraws its prompt after the resize and hides this; one without
// (dash, a program reading stdin) does not, and what is typed next lands in the wrong place.
//
// The core can follow a cell through a reflow (trackPosition). So before a resize the page marks
// the last written cell left of the cursor, and afterwards moves the cursor back to the same
// distance from it.

export interface CursorPosition {
  row: number
  col: number
}

/** The part of the terminal core this needs; GhosttyCore has all of it, the built-in core does not track. */
export interface CursorCore {
  /** Row and column on the screen. */
  getCursor(): CursorPosition
  getCell(row: number, col: number): { char: number }
  usingAltScreen(): boolean
  /** Rows of history above the screen. */
  getScrollbackCount(): number
  /** Follows a cell through a reflow. Its rows count from the oldest row kept, history included. */
  trackPosition?(position: CursorPosition): { resolve(): CursorPosition | null; dispose(): void } | null
}

const SPACE = 32

export interface CursorKeeper {
  /** Call right before the grid is resized. */
  mark(): void
  /** Call right after: the escape sequence that puts the cursor back, or null when it is in place. */
  restore(cols: number, rows: number): string | null
  /** Forget the mark: no resize followed it, and the screen has moved on since. */
  forget(): void
}

export function keepCursor(core: CursorCore): CursorKeeper {
  let anchor: { tracked: { resolve(): CursorPosition | null; dispose(): void }; offset: number } | null = null
  const drop = () => {
    anchor?.tracked.dispose()
    anchor = null
  }
  return {
    mark() {
      drop()
      // A full-screen program repaints itself after a resize and places the cursor with it.
      if (!core.trackPosition || core.usingAltScreen()) return
      const cursor = core.getCursor()
      // A blank cell is not carried through the reflow reliably, a written one is: anchor on
      // the last character before the cursor (the "#" of "root@host:/app# ").
      let col = cursor.col - 1
      while (col >= 0 && core.getCell(cursor.row, col).char === SPACE) col--
      if (col < 0) return
      // The cursor is given by its place on the screen, a tracked cell by its place in the
      // whole buffer: the history above the screen is the difference, before and after.
      const tracked = core.trackPosition({ row: core.getScrollbackCount() + cursor.row, col })
      if (tracked) anchor = { tracked, offset: cursor.col - col }
    },
    restore(cols, rows) {
      if (!anchor) return null
      const at = anchor.tracked.resolve()
      const offset = anchor.offset
      drop()
      if (!at) return null
      const want = { row: at.row - core.getScrollbackCount(), col: at.col + offset }
      // Off the screen, or past the right edge where the cursor wraps: the core's call.
      if (want.row < 0 || want.row >= rows || want.col >= cols) return null
      const now = core.getCursor()
      if (now.row === want.row && now.col === want.col) return null
      return `\x1b[${want.row + 1};${want.col + 1}H`
    },
    forget: drop,
  }
}
