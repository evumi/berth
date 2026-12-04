import { describe, expect, it } from 'vitest'
import { sandboxesEn, sandboxesZh } from './sandboxes'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) =>
    typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`),
  )
}

function empties(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.trim() ? [] : [p]
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => empties(v, `${p}.${k}`))
}

function withBackticks(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.includes('`') ? [p] : []
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => withBackticks(v, `${p}.${k}`))
}

describe('sandboxes i18n parity', () => {
  it('zh and en have identical keys and no empty values', () => {
    const z = new Set(keys(sandboxesZh))
    const e = new Set(keys(sandboxesEn))
    expect([...z].filter((k) => !e.has(k))).toEqual([])
    expect([...e].filter((k) => !z.has(k))).toEqual([])
    expect(empties(sandboxesZh)).toEqual([])
    expect(empties(sandboxesEn)).toEqual([])
  })

  it('contains no raw Markdown backticks in plain strings (H11)', () => {
    expect(withBackticks(sandboxesZh)).toEqual([])
    expect(withBackticks(sandboxesEn)).toEqual([])
  })

  it('uses role-neutral wording for read-only file access (L4)', () => {
    expect(sandboxesEn.files.viewerBlocked).not.toMatch(/\bViewers\b/i)
    expect(sandboxesZh.files.viewerBlocked).not.toContain('查看者')
  })
})
