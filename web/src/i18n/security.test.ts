import { expect, it } from 'vitest'
import { securityEn, securityEs, securityJa, securityZh } from './security'

function keys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => (typeof v === 'function' ? [`${p}.${k}()`] : keys(v, `${p}.${k}`))).sort()
}
function empties(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.trim() ? [] : [p]
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => empties(v, `${p}.${k}`))
}

const ALL = [securityZh, securityEn, securityJa, securityEs] as const

it('security text: zh, en, ja, and es have the same keys and no empty strings', () => {
  const base = keys(securityZh)
  for (const d of [securityEn, securityJa, securityEs]) expect(keys(d)).toEqual(base)
  for (const d of ALL) expect(empties(d)).toEqual([])
})

it('covers every sso_error code the contract lists', () => {
  for (const d of ALL) {
    for (const c of ['unbound', 'cancelled', 'expired', 'mismatch', 'failed', 'rate_limited', 'unavailable']) expect(d.ssoErrors).toHaveProperty(c)
    for (const c of ['taken', 'mismatch', 'cancelled', 'failed', 'expired', 'rate_limited']) expect(d.linkErrors).toHaveProperty(c)
  }
})
