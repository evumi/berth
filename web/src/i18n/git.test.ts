import { expect, it } from 'vitest'
import { gitEn, gitZh } from './git'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`))).sort()
}
function empties(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.trim() ? [] : [p]
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => empties(v, `${p}.${k}`))
}

it('git text: zh and en have the same keys and no empty strings', () => {
  expect(keys(gitEn)).toEqual(keys(gitZh))
  expect(empties(gitZh)).toEqual([])
  expect(empties(gitEn)).toEqual([])
})
