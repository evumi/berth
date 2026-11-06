import { expect, it } from 'vitest'
import { securityEn, securityZh } from './security'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`))).sort()
}
function empties(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.trim() ? [] : [p]
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => empties(v, `${p}.${k}`))
}

it('security text: zh and en have the same keys and no empty strings', () => {
  expect(keys(securityEn)).toEqual(keys(securityZh))
  expect(empties(securityZh)).toEqual([])
  expect(empties(securityEn)).toEqual([])
})

it('covers every sso_error code the contract lists', () => {
  for (const d of [securityZh, securityEn]) {
    for (const c of ['unbound', 'cancelled', 'expired', 'mismatch', 'failed', 'rate_limited', 'unavailable']) expect(d.ssoErrors).toHaveProperty(c)
    for (const c of ['taken', 'mismatch', 'cancelled', 'failed', 'expired', 'rate_limited']) expect(d.linkErrors).toHaveProperty(c)
  }
})
