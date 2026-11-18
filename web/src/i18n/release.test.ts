import { expect, it } from 'vitest'
import { releaseEn, releaseZh } from './release'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`))).sort()
}

it('release text: zh and en have the same keys and no empty strings', () => {
  expect(keys(releaseEn)).toEqual(keys(releaseZh))
  const empty = (o: unknown): boolean => (typeof o === 'string' ? !o.trim() : !!o && typeof o === 'object' && Object.values(o).some(empty))
  expect(empty(releaseZh) || empty(releaseEn)).toBe(false)
})
