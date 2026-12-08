import { expect, it } from 'vitest'
import { gitEn, gitEs, gitJa, gitZh } from './git'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`))).sort()
}
function empties(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.trim() ? [] : [p]
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => empties(v, `${p}.${k}`))
}

it('git text: zh, en, ja, and es have the same keys and no empty strings', () => {
  for (const d of [gitEn, gitJa, gitEs]) expect(keys(d)).toEqual(keys(gitZh))
  for (const d of [gitZh, gitEn, gitJa, gitEs]) expect(empties(d)).toEqual([])
})
