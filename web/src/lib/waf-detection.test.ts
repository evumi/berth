import { describe, expect, it } from 'vitest'
import { banActive, banState, detectionError, detectionForm, detectionFormErrors, detectionPatch, detectionsQuery, signalSummary, timeLeft, topSignals, type WAFDetectionPolicy } from './waf-detection'

const NOW = Date.parse('2027-01-02T00:00:00Z')
const ban = { level: 'ban' as const, shadow: false, released_at: undefined, expires_at: '2027-01-02T00:15:00Z' }
const policy: WAFDetectionPolicy = {
  mode: 'observe', ban_scope: 'environment', observe_score: 30, limit_score: 60, ban_score: 100, limit_rpm: 30,
  ban_minutes: 15, repeat_ban_minutes: 60, max_ban_minutes: 1440, group_clients: 5, min_signals: 2, min_error_percent: 30,
  weights: { crs: 12, probe: 8, method: 6, rate_limited: 2, auth: 2, notfound: 1, app: 2, routes: 2 }, allow_ips: [], exempt_paths: [], app_events_off: [],
}

describe('ban state', () => {
  it('is in force only for an unreleased, unexpired, real ban', () => {
    expect(banActive(ban, NOW)).toBe(true)
    expect(banState(ban, NOW)).toBe('active')
    expect(banState(ban, Date.parse(ban.expires_at))).toBe('expired')
    expect(banState({ ...ban, released_at: '2027-01-01T23:59:00Z' }, NOW)).toBe('released')
    expect(banState({ ...ban, shadow: true }, NOW)).toBeNull()
    expect(banActive({ ...ban, shadow: true }, NOW)).toBe(false)
    expect(banState({ ...ban, level: 'limit' as const, expires_at: undefined }, NOW)).toBeNull()
  })
  it('counts the time left, never below zero', () => {
    expect(timeLeft('2027-01-02T01:02:03Z', NOW)).toEqual({ h: 1, m: 2, s: 3 })
    expect(timeLeft('2027-01-02T00:00:00.400Z', NOW)).toEqual({ h: 0, m: 0, s: 1 })
    expect(timeLeft('2026-01-01T00:00:00Z', NOW)).toEqual({ h: 0, m: 0, s: 0 })
    expect(timeLeft(undefined, NOW)).toEqual({ h: 0, m: 0, s: 0 })
  })
})

describe('signals', () => {
  it('lists the heaviest first and keeps unknown kinds', () => {
    const signals = [{ kind: 'auth', count: 9, points: 18 }, { kind: 'probe', count: 12, points: 80 }, { kind: 'new', count: 1, points: 1 }]
    expect(signalSummary(signals, { probe: 'Scanner paths', auth: '401/403' })).toBe('Scanner paths ×12, 401/403 ×9, new ×1')
    expect(signalSummary([], {})).toBe('')
  })
})

describe('advanced form', () => {
  it('sends only what changed', () => {
    const f = detectionForm(policy)
    expect(detectionPatch(policy, f)).toEqual({})
    expect(detectionPatch(policy, { ...f, ban_scope: 'project', numbers: { ...f.numbers, ban_score: '120' }, weights: { ...f.weights, auth: '0' }, allow_ips: '203.0.113.0/24\n 2001:db8::/32 ,' })).toEqual({
      ban_scope: 'project', ban_score: 120, weights: { auth: 0 }, allow_ips: ['203.0.113.0/24', '2001:db8::/32'],
    })
  })
  it('flags values outside the server bounds, including blanks that would mean the default', () => {
    const f = detectionForm(policy)
    expect(detectionFormErrors(f)).toEqual({})
    expect(Object.keys(detectionFormErrors({ ...f, numbers: { ...f.numbers, limit_rpm: '', min_signals: '11' }, weights: { ...f.weights, crs: '51' } }))).toEqual(['limit_rpm', 'min_signals', 'weights.crs'])
  })
  it('finds the field in an API message', () => {
    expect(detectionError('detection.allow_ips "x" is not an IP address or CIDR range: invalid argument', 'settings')).toEqual({ field: 'allow_ips', message: '"x" is not an IP address or CIDR range' })
    expect(detectionError('the platform WAF is disabled')).toEqual({ field: '', message: 'the platform WAF is disabled' })
  })
  it('builds the list query', () => {
    expect(detectionsQuery({ env: 'env_1', level: 'ban', active: true }, 'wdt_9')).toBe('?env=env_1&level=ban&active=1&before=wdt_9&limit=20')
    expect(detectionsQuery({ level: '' })).toBe('?limit=20')
  })
})

it('keeps the heaviest signals and counts the rest', () => {
  const s = [{ kind: 'auth', count: 9, points: 18 }, { kind: 'probe', count: 12, points: 80 }, { kind: 'routes', count: 10, points: 20 }]
  expect(topSignals(s)).toEqual({ top: [s[1], s[2]], rest: 1 })
  expect(topSignals([])).toEqual({ top: [], rest: 0 })
})

it('sends the turned-off event types only when they changed', () => {
  const p = { ...policy, app_events_off: ['login_failure', 'invite_limit'] }
  const f = detectionForm(p)
  expect(detectionPatch(p, { ...f, app_events_off: ['invite_limit', 'login_failure'] })).toEqual({})
  expect(detectionPatch(p, { ...f, app_events_off: [] })).toEqual({ app_events_off: [] })
})
