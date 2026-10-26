import { describe, expect, it } from 'vitest'
import { envProtected, loginNext, protectionOf, shareLinkState, toolbarOf } from './protection'

describe('protection defaults', () => {
  it('fills missing settings with the server defaults', () => {
    expect(protectionOf({})).toEqual({ previews: true, production: false, forward_user: false })
    expect(toolbarOf({})).toEqual({ previews: true, production: false })
    expect(protectionOf({ protection: { previews: false, production: true, forward_user: true } })).toEqual({
      previews: false,
      production: true,
      forward_user: true,
    })
  })

  it('picks the setting by environment kind', () => {
    expect(envProtected({}, { kind: 'preview' })).toBe(true)
    expect(envProtected({}, { kind: 'production' })).toBe(false)
    const p = { protection: { previews: false, production: true, forward_user: false } }
    expect(envProtected(p, { kind: 'preview' })).toBe(false)
    expect(envProtected(p, { kind: 'production' })).toBe(true)
  })
})

describe('shareLinkState', () => {
  const now = Date.parse('2026-10-26T12:00:00Z')
  it.each([
    [{ expires_at: '2026-10-26T13:00:00Z' }, 'active'],
    [{ expires_at: '2026-10-26T12:00:00Z' }, 'expired'],
    [{ expires_at: '2026-10-25T12:00:00Z' }, 'expired'],
    [{ expires_at: 'garbage' }, 'expired'],
    [{ expires_at: '2026-10-27T12:00:00Z', revoked_at: '2026-10-26T11:00:00Z' }, 'revoked'],
    [{ expires_at: '2026-10-27T12:00:00Z', revoked_at: null }, 'active'],
  ] as const)('%o → %s', (l, want) => {
    expect(shareLinkState(l, now)).toBe(want)
  })
})

describe('loginNext', () => {
  it.each([
    ['/o/org_harbor', { href: '/o/org_harbor', full: false }],
    ['/gate/authorize?host=web-pr-1.x.dev&rd=%2F', { href: '/gate/authorize?host=web-pr-1.x.dev&rd=%2F', full: true }],
    ['//evil.example', undefined],
    ['/\\evil.example', undefined],
    ['https://evil.example', undefined],
    ['gate/authorize', undefined],
    [42, undefined],
    [undefined, undefined],
  ] as const)('%o', (next, want) => {
    expect(loginNext(next)).toEqual(want)
  })
})
