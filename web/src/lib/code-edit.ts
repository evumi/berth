// Pure text edits behind the code editor's keys (Tab, Shift-Tab, Enter, brackets). Each returns
// the range of the original text to replace, the replacement and the selection afterwards, so
// the editor can apply it as one native, undoable insertion.

export interface TextEdit {
  start: number
  end: number
  text: string
  selStart: number
  selEnd: number
}

export const INDENT = '  '

const lineStartOf = (v: string, i: number) => v.lastIndexOf('\n', i - 1) + 1

/** The lines a selection touches; a selection ending at the very start of a line leaves it out. */
function blockOf(v: string, s: number, e: number): { from: number; to: number } {
  const from = lineStartOf(v, s)
  let last = e > s && v[e - 1] === '\n' ? e - 1 : e
  if (last < from) last = from
  const nl = v.indexOf('\n', last)
  return { from, to: nl < 0 ? v.length : nl }
}

/** Tab: two spaces at the caret, or every selected line indented when the selection spans lines. */
export function indent(v: string, s: number, e: number, unit = INDENT): TextEdit {
  if (!v.slice(s, e).includes('\n')) return { start: s, end: e, text: unit, selStart: s + unit.length, selEnd: s + unit.length }
  const { from, to } = blockOf(v, s, e)
  const lines = v.slice(from, to).split('\n')
  const text = lines.map((l) => unit + l).join('\n')
  return { start: from, end: to, text, selStart: s + unit.length, selEnd: e + unit.length * lines.length }
}

/** Shift-Tab: up to one indent unit (or one tab) off each touched line. Null when nothing moves. */
export function outdent(v: string, s: number, e: number, unit = INDENT): TextEdit | null {
  const { from, to } = blockOf(v, s, e)
  const lines = v.slice(from, to).split('\n')
  let moved = false
  let selStart = s
  let selEnd = e
  let pos = from
  const out = lines.map((l) => {
    const m = l.startsWith('\t') ? 1 : (l.match(new RegExp(`^ {1,${unit.length}}`))?.[0].length ?? 0)
    if (m) {
      moved = true
      // Shift the selection ends that sit after the removed characters on this line.
      if (s > pos) selStart -= Math.min(m, s - pos)
      if (e > pos) selEnd -= Math.min(m, e - pos)
    }
    pos += l.length + 1
    return l.slice(m)
  })
  if (!moved) return null
  return { start: from, end: to, text: out.join('\n'), selStart: Math.max(selStart, from), selEnd: Math.max(selEnd, from) }
}

const PAIRS: Record<string, string> = { '{': '}', '[': ']', '(': ')' }

/** Enter keeps the line's indentation, adds one level after an opener (or a YAML key), and puts a
 *  closer that sits right after the caret on its own line. */
export function newline(v: string, s: number, e: number, lang: string, unit = INDENT): TextEdit {
  const ls = lineStartOf(v, s)
  const ws = v.slice(ls, s).match(/^[ \t]*/)![0]
  const before = v.slice(ls, s).trimEnd()
  const prev = before[before.length - 1] ?? ''
  const next = v[e] ?? ''
  const opens = (lang === 'json' || lang === 'yaml' || lang === 'shell') && prev in PAIRS
  const yamlKey = lang === 'yaml' && /:$/.test(before) && !before.trimStart().startsWith('#')
  if (opens && next === PAIRS[prev]) {
    const head = '\n' + ws + unit
    return { start: s, end: e, text: head + '\n' + ws, selStart: s + head.length, selEnd: s + head.length }
  }
  const text = '\n' + ws + (opens || yamlKey ? unit : '')
  return { start: s, end: e, text, selStart: s + text.length, selEnd: s + text.length }
}

const CLOSERS = new Set(['}', ']', ')'])

/** JSON typing help: openers and quotes come in pairs, typing a closer over an identical one steps
 *  over it, and a selection gets wrapped. Null means "type the character normally". */
export function autoClose(v: string, s: number, e: number, ch: string): TextEdit | null {
  const next = v[e] ?? ''
  const prev = v[s - 1] ?? ''
  if (s !== e && (ch in PAIRS || ch === '"')) {
    const close = PAIRS[ch] ?? '"'
    return { start: s, end: e, text: ch + v.slice(s, e) + close, selStart: s + 1, selEnd: e + 1 }
  }
  if (s !== e) return null
  if ((CLOSERS.has(ch) || ch === '"') && next === ch && prev !== '\\') return { start: s, end: s, text: '', selStart: s + 1, selEnd: s + 1 }
  const free = next === '' || /[\s,:}\]]/.test(next)
  if (ch in PAIRS && free) return { start: s, end: s, text: ch + PAIRS[ch], selStart: s + 1, selEnd: s + 1 }
  if (ch === '"' && free && !/[\w\\"]/.test(prev)) return { start: s, end: s, text: '""', selStart: s + 1, selEnd: s + 1 }
  return null
}

/** Backspace between an empty pair removes both halves. */
export function deletePair(v: string, s: number, e: number): TextEdit | null {
  if (s !== e || s === 0) return null
  const a = v[s - 1]!
  const b = v[s]
  if ((PAIRS[a] && PAIRS[a] === b) || (a === '"' && b === '"')) return { start: s - 1, end: s + 1, text: '', selStart: s - 1, selEnd: s - 1 }
  return null
}

export function applyEdit(v: string, ed: TextEdit): string {
  return v.slice(0, ed.start) + ed.text + v.slice(ed.end)
}

/** 1-based line of a UTF-16 offset. */
export function lineAt(v: string, offset: number): number {
  let n = 1
  for (let i = v.indexOf('\n'); i >= 0 && i < offset; i = v.indexOf('\n', i + 1)) n++
  return n
}

/**
 * Where JSON.parse stopped, from its message. V8 names "line L column C" (newer) or "position N",
 * Firefox "at line L column C", Safari nothing useful (then the last line is a fair guess for
 * "unexpected end").
 */
export function jsonErrorLine(text: string, message: string): number | undefined {
  const lc = message.match(/line (\d+) column (\d+)/i)
  if (lc) return Number(lc[1])
  const pos = message.match(/position (\d+)/i)
  if (pos) return lineAt(text, Number(pos[1]))
  if (/end of (json )?(input|data)/i.test(message)) return text.split('\n').length
  return undefined
}

/** A value that reads as a JSON object or array (for picking highlighting, not validation). */
export function looksLikeJson(v: string): boolean {
  return /^\s*[[{]/.test(v)
}
