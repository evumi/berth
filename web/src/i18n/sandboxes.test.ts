import { describe, expect, it } from 'vitest'
import { sandboxesEn, sandboxesEs, sandboxesJa, sandboxesZh } from './sandboxes'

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

const ALL = [
  ['zh', sandboxesZh],
  ['en', sandboxesEn],
  ['ja', sandboxesJa],
  ['es', sandboxesEs],
] as const

describe('sandboxes i18n parity', () => {
  it('zh, en, ja, and es have identical keys and no empty values', () => {
    const base = new Set(keys(sandboxesZh))
    for (const [lang, dict] of ALL.slice(1)) {
      const cur = new Set(keys(dict))
      expect([...base].filter((k) => !cur.has(k)), `missing in ${lang}`).toEqual([])
      expect([...cur].filter((k) => !base.has(k)), `extra in ${lang}`).toEqual([])
    }
    for (const [lang, dict] of ALL) expect(empties(dict), lang).toEqual([])
  })

  it('contains no raw Markdown backticks in plain strings (H11)', () => {
    for (const [lang, dict] of ALL) expect(withBackticks(dict), lang).toEqual([])
  })

  it('uses role-neutral wording for read-only file access (L4)', () => {
    expect(sandboxesEn.files.viewerBlocked).not.toMatch(/\bViewers\b/i)
    expect(sandboxesZh.files.viewerBlocked).not.toContain('查看者')
    expect(sandboxesJa.files.viewerBlocked).not.toContain('閲覧者')
    expect(sandboxesEs.files.viewerBlocked).not.toMatch(/\bespectadores\b/i)
  })
})
