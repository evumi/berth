import { describe, expect, it } from 'vitest'
import { zh } from './zh'
import { en } from './en'
import { strings } from '../../toolbar/src/i18n'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`)))
}
function empties(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.trim() ? [] : [p]
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => empties(v, `${p}.${k}`))
}

// Intentionally empty: icon-only column headers and the "no source" host label.
const ALLOWED_EMPTY = ['.deployments.columns.actions', '.members.columns.actions', '.dbConn.hostSource.']

describe('i18n key parity', () => {
  it('zh and en have the same deep key set', () => {
    const a = new Set(keys(zh))
    const b = new Set(keys(en))
    expect([...a].filter((k) => !b.has(k)), 'missing in en').toEqual([])
    expect([...b].filter((k) => !a.has(k)), 'missing in zh').toEqual([])
  })
  it('no empty strings', () => {
    expect(empties(zh).filter((k) => !ALLOWED_EMPTY.includes(k))).toEqual([])
    expect(empties(en).filter((k) => !ALLOWED_EMPTY.includes(k))).toEqual([])
  })
  it('toolbar zh/en parity', () => {
    const z = new Set(keys(strings('zh-CN')))
    const e = new Set(keys(strings('en-US')))
    expect([...z].filter((k) => !e.has(k))).toEqual([])
    expect([...e].filter((k) => !z.has(k))).toEqual([])
  })
})
