import { expect, it } from 'vitest'
import { releaseEn, releaseEs, releaseJa, releaseZh } from './release'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`))).sort()
}

it('release text: zh, en, ja, and es have the same keys and no empty strings', () => {
  const base = keys(releaseZh)
  for (const d of [releaseEn, releaseJa, releaseEs]) expect(keys(d)).toEqual(base)
  const empty = (o: unknown): boolean => (typeof o === 'string' ? !o.trim() : !!o && typeof o === 'object' && Object.values(o).some(empty))
  expect([releaseZh, releaseEn, releaseJa, releaseEs].some(empty)).toBe(false)
})
