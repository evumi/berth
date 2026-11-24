import { describe, expect, it } from 'vitest'
import { normalizeEmail, passwordProblem, sameSitePath, signInMethodCount } from './account-security'
import type { AccountSecurity } from './types'

describe('passwordProblem', () => {
  it.each([
    ['', 'short'], ['1234567', 'short'], ['12345678', undefined], ['密码密码密码密码', undefined],
    ['x'.repeat(1024), undefined], ['x'.repeat(1025), 'long'], ['密'.repeat(342), 'long'],
  ] as const)('%j → %s', (p, want) => expect(passwordProblem(p)).toBe(want))
})

it('normalizes emails like the server', () => expect(normalizeEmail('  Ada@Example.COM ')).toBe('ada@example.com'))

it.each([
  ['/o/abc/account', '/o/abc/account'], ['//evil.example', undefined], ['/\\evil', undefined], ['https://x', undefined], [undefined, undefined],
])('sameSitePath(%j)', (p, want) => expect(sameSitePath(p)).toBe(want))

describe('signInMethodCount', () => {
  const s = (o: Partial<AccountSecurity>): AccountSecurity => ({
    email: 'a@x', name: 'A', password_set: true, two_factor: { enabled: false, pending: false, recovery_codes_remaining: 0, enabled_at: null }, reauth_until: null, step_up_window_seconds: 600,
    passkeys: { available: true, rp_id: 'x', items: [] }, sso: [], ...o,
  })
  const pk = { id: 'p', name: 'p', rp_id: 'x', transports: [], backup_eligible: false, backup_state: false, created_at: '' }
  const linked = { email: 'a@gmail.com', created_at: '' }
  it('counts password, passkeys and linked enabled providers', () => {
    expect(signInMethodCount(s({}))).toBe(1)
    expect(signInMethodCount(s({ password_set: false, passkeys: { available: true, rp_id: 'x', items: [pk, pk] } }))).toBe(2)
    expect(signInMethodCount(s({ sso: [{ id: 'google', name: 'Google', enabled: true, linked }, { id: 'oidc', name: 'Corp', enabled: true, linked: null }] }))).toBe(2)
  })
  it('ignores identities of disabled providers', () => {
    expect(signInMethodCount(s({ password_set: false, sso: [{ id: 'oidc', name: 'Corp', enabled: false, linked }] }))).toBe(0)
  })
})
