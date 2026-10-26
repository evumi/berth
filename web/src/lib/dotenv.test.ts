import { describe, expect, it } from 'vitest'
import { MASK, parseEnv, tokenizeEnv } from './dotenv'
import { envDocument, maskedCopy, planEnv } from './env-doc'

describe('parseEnv', () => {
  it('reads the dotenv forms', () => {
    const { entries, errors } = parseEnv(
      [
        '# comment',
        '',
        'export API_URL=https://api.example.com',
        'A = spaced  # trailing comment',
        "B='single # not a comment'",
        'C="line1\\nline2 \\"q\\""',
        'D=pa#ss',
        'E=`tick`',
        'PEM="-----BEGIN-----',
        'abc',
        '-----END-----"',
        'lower_case=ok',
      ].join('\n'),
    )
    expect(errors).toEqual([])
    expect(entries.map((e) => [e.key, e.value, e.line, e.endLine])).toEqual([
      ['API_URL', 'https://api.example.com', 3, 3],
      ['A', 'spaced', 4, 4],
      ['B', 'single # not a comment', 5, 5],
      ['C', 'line1\nline2 "q"', 6, 6],
      ['D', 'pa#ss', 7, 7],
      ['E', 'tick', 8, 8],
      ['PEM', '-----BEGIN-----\nabc\n-----END-----', 9, 11],
      ['lower_case', 'ok', 12, 12],
    ])
  })

  it('reports errors per line', () => {
    const { entries, errors } = parseEnv(
      ['not a pair', '1BAD=x', 'BERTH_TOKEN=x', 'berth_x=y', 'OK=1', 'OK=2', 'EMPTY=', 'Q="open', 'R=never closed'].join('\n'),
    )
    expect(entries.map((e) => e.key)).toEqual(['OK'])
    expect(errors).toEqual([
      { line: 1, code: 'syntax' },
      { line: 2, code: 'badKey', key: '1BAD' },
      { line: 3, code: 'reserved', key: 'BERTH_TOKEN' },
      { line: 4, code: 'reserved', key: 'berth_x' },
      { line: 6, code: 'duplicate', key: 'OK', other: 5 },
      { line: 7, code: 'empty', key: 'EMPTY' },
      { line: 8, code: 'unterminated', key: 'Q' },
    ])
  })

  it('rejects text after a closing quote and values over 64 KiB', () => {
    const big = 'x'.repeat(64 * 1024 + 1)
    const { errors } = parseEnv(`A="v" extra\nB=${big}`)
    expect(errors).toEqual([
      { line: 1, code: 'trailing', key: 'A' },
      { line: 2, code: 'tooLong', key: 'B' },
    ])
  })
})

describe('tokenizeEnv', () => {
  it('colours keys, values, quotes, escapes, comments and masked placeholders', () => {
    const lines = tokenizeEnv(`# c\nexport K="a\\nb"\nM=${MASK}ab12 # x\nV=plain\nP="x\ny"`)
    const kinds = (i: number) => lines[i]!.map((t) => [t.text, t.kind ?? ''])
    expect(kinds(0)).toEqual([['# c', 'comment']])
    expect(kinds(1)).toEqual([
      ['export ', 'keyword'],
      ['K', 'key'],
      ['=', 'punct'],
      ['"', 'string'],
      ['a', 'string'],
      ['\\n', 'escape'],
      ['b"', 'string'],
    ])
    expect(kinds(2)).toEqual([
      ['M', 'key'],
      ['=', 'punct'],
      [`${MASK}ab12`, 'masked'],
      [' ', ''],
      ['# x', 'comment'],
    ])
    expect(kinds(3)).toEqual([
      ['V', 'key'],
      ['=', 'punct'],
      ['plain', 'value'],
    ])
    // The second line of a multi-line quoted value is still a string.
    expect(kinds(5)).toEqual([['y"', 'string']])
  })
})

describe('raw variables document', () => {
  const stored = [
    { id: 'v1', key: 'DATABASE_URL', last4: 'ab12', build_time: false },
    { id: 'v2', key: 'API_KEY', last4: '', build_time: true },
    { id: 'v3', key: 'OLD', last4: 'zz99', build_time: false },
  ]
  it('renders stored keys with masked values only', () => {
    expect(envDocument(stored)).toBe(`API_KEY=${MASK}\nDATABASE_URL=${MASK}ab12\nOLD=${MASK}zz99\n`)
    expect(envDocument([])).toBe('')
  })

  it('plans added, changed, removed and unchanged keys', () => {
    const doc = `API_KEY=${MASK}\nDATABASE_URL=postgres://new\nNEW_ONE=hello\n`
    const p = planEnv(doc, stored)
    expect(p.errors).toEqual([])
    expect(p.unchanged).toEqual(['API_KEY'])
    expect(p.changed.map((c) => [c.key, c.value, c.prev.id])).toEqual([['DATABASE_URL', 'postgres://new', 'v1']])
    expect(p.added).toEqual([{ key: 'NEW_ONE', value: 'hello', line: 3 }])
    expect(p.removed.map((r) => r.id)).toEqual(['v3'])
  })

  it('an untouched document has no changes', () => {
    const p = planEnv(envDocument(stored), stored)
    expect(p.added.length + p.changed.length + p.removed.length + p.errors.length).toBe(0)
    expect(p.unchanged.sort()).toEqual(['API_KEY', 'DATABASE_URL', 'OLD'])
  })

  it('an edited placeholder is an error, and a key with an error is not removed', () => {
    const p = planEnv(`DATABASE_URL=${MASK}ab1\nNEWK=${MASK}x\nOLD=\n`, stored)
    expect(p.errors).toEqual([
      { line: 1, code: 'maskEdited', key: 'DATABASE_URL' },
      { line: 2, code: 'maskNew', key: 'NEWK' },
      { line: 3, code: 'empty', key: 'OLD' },
    ])
    expect(p.removed.map((r) => r.key)).toEqual(['API_KEY'])
  })

  it('a quoted value that looks like a placeholder is a real value', () => {
    const p = planEnv(`DATABASE_URL="${MASK}ab12"\nAPI_KEY=${MASK}\nOLD=${MASK}zz99`, stored)
    expect(p.changed.map((c) => c.key)).toEqual(['DATABASE_URL'])
  })

  it('copies keys with masked values only, typed values included', () => {
    const doc = `API_KEY=${MASK}\nDATABASE_URL=postgres://user:hunter2@db\n# SECRET=in-a-comment\nNEW="multi\nline-secret"\n`
    const copy = maskedCopy(doc, stored)
    expect(copy).toBe(`API_KEY=${MASK}\nDATABASE_URL=${MASK}\nNEW=${MASK}\n`)
    expect(copy).not.toContain('hunter2')
    expect(copy).not.toContain('in-a-comment')
    expect(copy).not.toContain('line-secret')
  })
})
