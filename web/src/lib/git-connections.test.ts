import { describe, expect, it } from 'vitest'
import { checkTrustedHost, connectionsOf, hostOf, pickSource, tokenExpiry } from './git-connections'
import type { GitConnection } from './types'

const NOW = Date.parse('2026-11-21T12:00:00Z')
const day = (n: number) => new Date(NOW + n * 86_400_000).toISOString()

const conn = (id: string, over: Partial<GitConnection> = {}): GitConnection => ({
  id,
  org_id: 'org',
  provider: 'gitlab',
  base_url: 'https://gitlab.com',
  name: id,
  account: 'bot',
  token_last4: 'a1b2',
  status: 'ok',
  created_by: 'usr',
  created_at: day(-1),
  webhook_url: '',
  services: 0,
  ...over,
})

describe('tokenExpiry', () => {
  it.each([
    [undefined, { state: 'none' }],
    ['not a date', { state: 'none' }],
    [day(60), { state: 'ok', days: 60 }],
    [day(15), { state: 'ok', days: 15 }],
    [day(14), { state: 'soon', days: 14 }],
    [day(0.5), { state: 'soon', days: 1 }],
    [day(-0.5), { state: 'expired', days: 0 }],
    [day(-3), { state: 'expired', days: 3 }],
  ])('%s', (at, want) => expect(tokenExpiry(at, NOW)).toEqual(want))
})

describe('pickSource', () => {
  const a = conn('gcn_a')
  const b = conn('gcn_b', { provider: 'gitea' })
  it('keeps a choice that still exists', () => {
    expect(pickSource('gcn_b', true, [a, b])).toBe('gcn_b')
    expect(pickSource('github', true, [a, b])).toBe('github')
  })
  it('falls back to GitHub, then the first usable connection', () => {
    expect(pickSource('', true, [a])).toBe('github')
    expect(pickSource('gcn_gone', true, [a])).toBe('github')
    expect(pickSource('github', false, [a, b])).toBe('gcn_a')
    expect(pickSource('', false, [conn('x', { status: 'error' }), b])).toBe('gcn_b')
    expect(pickSource('', false, [conn('x', { status: 'error' })])).toBe('x')
    expect(pickSource('', false, [])).toBe('')
  })
})

it('connectionsOf and hostOf', () => {
  expect(connectionsOf([conn('a'), conn('b', { provider: 'gitea' })], 'gitea').map((c) => c.id)).toEqual(['b'])
  expect(hostOf('https://git.example.com:8443')).toBe('git.example.com:8443')
  expect(hostOf('gitlab.com/')).toBe('gitlab.com')
})

describe('checkTrustedHost', () => {
  it.each([
    ['git.internal', { ok: true, host: 'git.internal' }],
    ['  Git.Internal:8443 ', { ok: true, host: 'git.internal:8443' }],
    ['https://git.internal/', { ok: true, host: 'git.internal' }],
    ['10.0.0.5:3000', { ok: true, host: '10.0.0.5:3000' }],
    ['[fd00::1]:3000', { ok: true, host: '[fd00::1]:3000' }],
    ['', { ok: false, reason: 'empty' }],
    ['git internal', { ok: false, reason: 'invalid' }],
    ['git.internal/path', { ok: false, reason: 'invalid' }],
    ['git.internal:99999', { ok: false, reason: 'invalid' }],
    ['dup.example.com', { ok: false, reason: 'duplicate' }],
  ])('%s', (input, want) => expect(checkTrustedHost(input, ['dup.example.com'])).toEqual(want))
  it('stops at 100 entries', () => {
    expect(checkTrustedHost('a.example.com', Array.from({ length: 100 }, (_, i) => `h${i}.example.com`))).toEqual({ ok: false, reason: 'limit' })
  })
})
