import { describe, expect, it } from 'vitest'
import { BROWSER_CHECK, addPath, browserCheckPatch, draftFrom, isDirty, pathError, toAttackMode, BROWSER_CHECK_WHO, checkSummary, conclude, needsDetection, showsWould, whoFrom } from './browser-check'

describe('browser check paths', () => {
  it.each([
    ['/api/webhooks/', null],
    ['/healthz', null],
    ['healthz', 'slash'],
    ['https://example.com/a', 'slash'],
    ['/', 'root'],
    ['/api/*', 'chars'],
    ['/a?b=1', 'chars'],
    ['/a\\b', 'chars'],
    ['/a\nb', 'chars'],
    ['/a/../b', 'dots'],
    [`/${'a'.repeat(255)}`, null],
    [`/${'a'.repeat(256)}`, 'long'],
    // The server counts bytes, not characters.
    [`/${'路'.repeat(86)}`, 'long'],
  ])('%j → %s', (path, want) => expect(pathError(path)).toBe(want))

  it.each([
    ['trims and appends', ['/a'], '  /b ', ['/a', '/b'], null],
    ['ignores a blank line', ['/a'], '   ', ['/a'], null],
    ['ignores a repeat', ['/a'], '/a', ['/a'], null],
    ['reports a bad path and keeps the list', ['/a'], 'b', ['/a'], 'slash'],
  ])('%s', (_name, paths, input, want, error) => expect(addPath(paths, input)).toEqual({ paths: want, error }))

  it('stops at the limit', () => {
    const full = Array.from({ length: BROWSER_CHECK.maxPaths }, (_, i) => `/p${i}`)
    expect(addPath(full, '/one-more').error).toBe('many')
    expect(addPath(full.slice(1), '/one-more').error).toBeNull()
  })
})

describe('browser check numbers', () => {
  const base = { ...draftFrom(), burst: true }
  it.each([
    ['rps', '10', true], ['rps', '100000', true], ['rps', '9', false], ['rps', '100001', false], ['rps', '0', false], ['rps', '', false], ['rps', '10.5', false],
    ['difficulty', '14', true], ['difficulty', '22', true], ['difficulty', '13', false], ['difficulty', '23', false], ['difficulty', '', false],
    ['ttl', '5', true], ['ttl', '1440', true], ['ttl', '4', false], ['ttl', '1441', false], ['ttl', '', false],
  ] as const)('%s=%j valid: %s', (key, raw, valid) => {
    const out = toAttackMode({ ...base, [key]: raw })
    expect(!!out.value).toBe(valid)
    expect(!!out.errors[key]).toBe(!valid)
  })
})

describe('browser check save', () => {
  const saved = { enabled: false, adaptive: 'off' as const, difficulty: 20, ttl_minutes: 60, auto_trigger_rps: 800, bypass_paths: ['/hook'] }

  it('defaults an unset environment to off', () => {
    expect(toAttackMode(draftFrom(null)).value).toEqual({ enabled: false, adaptive: 'off', difficulty: 18, ttl_minutes: 30, auto_trigger_rps: 0, bypass_paths: [] })
    expect(draftFrom(null).rps).toBe('500')
  })

  it.each([
    ['unchanged', {}, saved],
    ['always keeps the threshold', { who: 'always' as const }, { ...saved, enabled: true }],
    ['always ignores an unusable threshold', { who: 'always' as const, rps: '3' }, { ...saved, enabled: true }],
    ['burst off sends 0', { burst: false }, { ...saved, auto_trigger_rps: 0 }],
    ['removing every path sends an empty list', { paths: [] }, { ...saved, bypass_paths: [] }],
    ['a path still in the input is included', { pending: '/new' }, { ...saved, bypass_paths: ['/hook', '/new'] }],
  ])('%s', (_name, change, want) => expect(toAttackMode({ ...draftFrom(saved), ...change }, saved).value).toEqual(want))

  it('a bad path still in the input stops the save', () => {
    expect(toAttackMode({ ...draftFrom(saved), pending: 'nope' }, saved)).toEqual({ errors: { path: 'slash' } })
  })

  it.each(['production', 'previews'] as const)('sends only the attack mode of %s', (env) => {
    expect(browserCheckPatch(env, saved)).toEqual({ [env]: { attack_mode: saved } })
  })

  it('is dirty only after a change that would be saved', () => {
    const draft = draftFrom(saved)
    expect(isDirty(draft, saved)).toBe(false)
    expect(isDirty({ ...draft, pending: '' }, saved)).toBe(false)
    expect(isDirty({ ...draft, pending: '/x' }, saved)).toBe(true)
    expect(isDirty({ ...draft, who: 'always' }, saved)).toBe(true)
    expect(isDirty({ ...draftFrom(null), rps: '900' }, null)).toBe(false)
  })
})

describe('who to check', () => {
  const base = { enabled: false, difficulty: 18, ttl_minutes: 30, auto_trigger_rps: 0, bypass_paths: [] }

  it.each([
    ['nothing saved', null, 'off'],
    ['saved before adaptive existed', { enabled: false }, 'off'],
    ['observe', { enabled: false, adaptive: 'observe' }, 'observe'],
    ['on', { enabled: false, adaptive: 'on' }, 'auto'],
    ['enabled goes before adaptive', { enabled: true, adaptive: 'on' }, 'always'],
  ] as const)('reads %s', (_name, am, who) => expect(whoFrom(am)).toBe(who))

  it.each([
    ['off', undefined, false, 'off'],
    ['observe', undefined, false, 'observe'],
    ['auto', undefined, false, 'on'],
    ['always', 'on', true, 'on'],
    ['always', 'observe', true, 'observe'],
    ['always', undefined, true, 'off'],
  ] as const)('%s over saved %s', (who, adaptive, enabled, want) => {
    const saved = { ...base, adaptive }
    expect(toAttackMode({ ...draftFrom(saved), who }, saved).value).toMatchObject({ enabled, adaptive: want })
  })

  it('only observe and auto need attack detection', () => {
    expect(BROWSER_CHECK_WHO.filter(needsDetection)).toEqual(['observe', 'auto'])
  })
})

describe('browser check records', () => {
  const counts = { pages: 1000, observed: 500, light: 30, full: 10, refused: 4, would_light: 3, would_full: 1, would_refuse: 7, passed_light: 20, passed_full: 10 }

  it.each([
    ['observe', counts, true],
    ['on', counts, false],
    ['always', counts, false],
    ['off', counts, false],
    ['off', { pages: 5, would_light: 1 }, true],
    ['off', {}, false],
  ] as const)('mode %s shows would: %#', (mode, total, would) => expect(showsWould(mode, total)).toBe(would))

  it.each([
    ['asked', false, { pages: 1000, light: 30, full: 10, refused: 4, lightShare: 0.03, fullShare: 0.01, passRate: 0.75 }],
    ['would', true, { pages: 500, light: 3, full: 1, refused: 7, lightShare: 0.006, fullShare: 0.002, passRate: null }],
  ])('sums what was %s', (_name, would, want) => expect(checkSummary(counts, would)).toEqual(want))

  it('has no shares or pass rate without page views', () => {
    expect(checkSummary({}, false)).toMatchObject({ lightShare: null, fullShare: null, passRate: null })
    expect(checkSummary({ light: 1, passed_light: 2 }, false).passRate).toBe(1)
  })

  it.each([
    ['too few days', 3, { observed: 100 }, { kind: 'wait', days: 4 }],
    ['no data', 0, {}, { kind: 'wait', days: 7 }],
    ['quiet week', 7, {}, { kind: 'quiet' }],
    ['under 1%', 7, { observed: 1000, would_light: 5, would_full: 4 }, { kind: 'ready', share: 0.009 }],
    ['exactly 1%', 7, { observed: 1000, would_light: 10 }, { kind: 'high', share: 0.01 }],
    ['refused requests are not page views', 7, { observed: 1000, would_refuse: 500 }, { kind: 'ready', share: 0 }],
  ] as const)('%s', (_name, observed_days, total, want) => expect(conclude({ observed_days, total })).toEqual(want))
})
