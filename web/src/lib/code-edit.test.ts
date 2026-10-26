import { describe, expect, it } from 'vitest'
import { applyEdit, autoClose, deletePair, indent, jsonErrorLine, lineAt, newline, outdent } from './code-edit'

/** Runs an edit on text where `|` marks the caret (or two `|` a selection); returns the same notation. */
function run(src: string, f: (v: string, s: number, e: number) => ReturnType<typeof indent> | null): string | null {
  const s = src.indexOf('|')
  const e2 = src.indexOf('|', s + 1)
  const v = src.replace(/\|/g, '')
  const e = e2 < 0 ? s : e2 - 1
  const ed = f(v, s, e)
  if (!ed) return null
  const out = applyEdit(v, ed)
  return ed.selStart === ed.selEnd
    ? out.slice(0, ed.selStart) + '|' + out.slice(ed.selStart)
    : out.slice(0, ed.selStart) + '|' + out.slice(ed.selStart, ed.selEnd) + '|' + out.slice(ed.selEnd)
}

describe('indent / outdent', () => {
  it('inserts two spaces at the caret', () => {
    expect(run('{|}', indent)).toBe('{  |}')
  })
  it('indents every selected line and keeps the selection on them', () => {
    expect(run('a\n|b\nc|\nd', indent)).toBe('a\n  |b\n  c|\nd')
  })
  it('leaves out a line the selection only touches at its start', () => {
    expect(run('|a\nb\n|c', indent)).toBe('  |a\n  b\n|c')
  })
  it('outdents the caret line by up to one unit', () => {
    expect(run('    x|', outdent)).toBe('  x|')
    expect(run(' x|', outdent)).toBe('x|')
    expect(run('\tx|', outdent)).toBe('x|')
  })
  it('outdents a block and returns null when nothing moves', () => {
    expect(run('  |a\n    b|', outdent)).toBe('|a\n  b|')
    expect(run('a|', outdent)).toBeNull()
  })
})

describe('newline', () => {
  it('keeps indentation', () => {
    expect(run('  "a": 1,|', (v, s, e) => newline(v, s, e, 'json'))).toBe('  "a": 1,\n  |')
  })
  it('opens a block between brackets', () => {
    expect(run('  "a": {|}', (v, s, e) => newline(v, s, e, 'json'))).toBe('  "a": {\n    |\n  }')
  })
  it('indents after an opener without a closer', () => {
    expect(run('[|', (v, s, e) => newline(v, s, e, 'json'))).toBe('[\n  |')
  })
  it('indents after a YAML key, not after a comment', () => {
    expect(run('services:|', (v, s, e) => newline(v, s, e, 'yaml'))).toBe('services:\n  |')
    expect(run('# a:|', (v, s, e) => newline(v, s, e, 'yaml'))).toBe('# a:\n|')
  })
  it('plain text only keeps indentation', () => {
    expect(run('  {|}', (v, s, e) => newline(v, s, e, 'plain'))).toBe('  {\n  |}')
  })
})

describe('autoClose / deletePair', () => {
  const ac = (ch: string) => (v: string, s: number, e: number) => autoClose(v, s, e, ch)
  it('pairs openers and quotes where the next character is free', () => {
    expect(run('|', ac('{'))).toBe('{|}')
    expect(run('[|]', ac('"'))).toBe('["|"]')
    expect(run('|abc', ac('{'))).toBeNull()
    expect(run('a|', ac('"'))).toBeNull()
  })
  it('steps over a closer or quote that is already there', () => {
    expect(run('{"a|"}', ac('"'))).toBe('{"a"|}')
    expect(run('{|}', ac('}'))).toBe('{}|')
  })
  it('wraps a selection', () => {
    expect(run('|abc|', ac('"'))).toBe('"|abc|"')
  })
  it('backspace removes an empty pair', () => {
    expect(run('[|]', deletePair)).toBe('|')
    expect(run('[a|]', deletePair)).toBeNull()
  })
})

describe('json errors', () => {
  const text = '{\n  "a": 1,\n  "b" 2\n}'
  it('reads V8 positions and line/column messages', () => {
    expect(jsonErrorLine(text, `Expected ':' after property name in JSON at position 18 (line 3 column 7)`)).toBe(3)
    expect(jsonErrorLine(text, 'Unexpected number in JSON at position 18')).toBe(3)
    expect(jsonErrorLine(text, 'JSON.parse: expected \':\' after property name in object at line 3 column 7 of the JSON data')).toBe(3)
    expect(jsonErrorLine(text, 'Unexpected end of JSON input')).toBe(4)
    expect(jsonErrorLine(text, 'nope')).toBeUndefined()
  })
  it('lineAt counts newlines before an offset', () => {
    expect(lineAt('a\nb\nc', 0)).toBe(1)
    expect(lineAt('a\nb\nc', 2)).toBe(2)
    expect(lineAt('a\nb\nc', 4)).toBe(3)
  })
})
