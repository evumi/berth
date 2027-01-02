import { describe, expect, it } from 'vitest'
import { BROWSER_CHECK, addPath, browserCheckPatch, draftFrom, isDirty, pathError, toAttackMode } from './browser-check'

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
  const saved = { enabled: false, difficulty: 20, ttl_minutes: 60, auto_trigger_rps: 800, bypass_paths: ['/hook'] }

  it('defaults an unset environment to off', () => {
    expect(toAttackMode(draftFrom(null)).value).toEqual({ enabled: false, difficulty: 18, ttl_minutes: 30, auto_trigger_rps: 0, bypass_paths: [] })
    expect(draftFrom(null).rps).toBe('500')
  })

  it.each([
    ['unchanged', {}, saved],
    ['always keeps the threshold', { always: true }, { ...saved, enabled: true }],
    ['always ignores an unusable threshold', { always: true, rps: '3' }, { ...saved, enabled: true }],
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
    expect(isDirty({ ...draft, always: true }, saved)).toBe(true)
    expect(isDirty({ ...draftFrom(null), rps: '900' }, null)).toBe(false)
  })
})
