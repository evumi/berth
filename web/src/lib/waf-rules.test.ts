import { describe, expect, it } from 'vitest'
import type { WAFPreset, WAFRule } from './waf'
import { applyBody, blankCondition, blankRule, cleanInput, conditionError, groupPresets, isCustomRuleCode, paramErrors, parseValues, recommendedToAdd, ruleErrors, ruleUpdate, ruleValid, summarizeCondition, unavailable, validIPValue, valueError } from './waf-rules'

const L = {
  field: { path: 'Path', method: 'Method', user_agent: 'User-Agent', client_ip: 'Client IP', country: 'Country' },
  op: { equals: 'equals', under: 'is under', prefix: 'starts with', suffix: 'ends with', contains: 'contains', in: 'is one of', empty: 'is empty' },
  opNot: { equals: 'does not equal', under: 'is not under', prefix: 'does not start with', suffix: 'does not end with', contains: 'does not contain', in: 'is not one of', empty: 'is not empty' },
  more: (n: number) => `+${n}`,
}
const preset = (p: Partial<WAFPreset> & { id: string }): WAFPreset => ({ version: 1, category: 'probes', kind: 'rules', action: 'block', recommended: false, risk: 'low', params: [], available: true, rules: [], ...p })
const rule = (r: Partial<WAFRule> = {}): WAFRule => ({ id: 'wfr_1', code: 970001, name: 'x', enabled: true, action: 'block', scope: 'all', conditions: [{ field: 'path', op: 'under', values: ['/a'] }], ...r })

describe('values', () => {
  it('splits on lines and commas, trims, drops empties and duplicates', () => {
    expect(parseValues(' /a, /b\n\n/a\r\n /c ')).toEqual(['/a', '/b', '/c'])
  })
  it.each([
    ['path', '/admin', null], ['path', 'admin', 'path'], ['path', '', 'empty'], ['path', '/' + 'x'.repeat(128), 'long'],
    ['method', 'GET', null], ['method', 'get', 'method'], ['method', 'BREW', 'method'],
    ['country', 'DE', null], ['country', 'de', 'country'], ['country', 'DEU', 'country'],
    ['client_ip', '203.0.113.7', null], ['client_ip', '10.0.0.0/8', null], ['client_ip', '2001:db8::/32', null], ['client_ip', '::1', null],
    ['client_ip', '10.0.0.0/33', 'ip'], ['client_ip', '256.1.1.1', 'ip'], ['client_ip', 'example.com', 'ip'], ['client_ip', '1:2:3', 'ip'], ['client_ip', '::1::2', 'ip'],
    ['user_agent', 'curl/', null],
  ] as const)('%s %j → %s', (field, v, want) => { expect(valueError(field, v)).toBe(want) })
  it('accepts an IPv4-mapped IPv6 address', () => { expect(validIPValue('::ffff:192.0.2.1')).toBe(true) })
})

describe('conditions', () => {
  it('rejects an operator the field does not have, and values on empty', () => {
    expect(conditionError({ field: 'method', op: 'under', values: ['GET'] })).toBe('operator')
    expect(conditionError({ field: 'user_agent', op: 'empty', values: ['x'] })).toBe('values')
    expect(conditionError({ field: 'user_agent', op: 'empty' })).toBeNull()
    expect(conditionError({ field: 'path', op: 'under', values: [] })).toBe('values')
    expect(conditionError({ field: 'path', op: 'under', values: Array.from({ length: 101 }, (_, i) => `/p${i}`) })).toBe('many')
  })
  it('summarises with negation and a short value list', () => {
    expect(summarizeCondition({ field: 'path', op: 'under', values: ['/a', '/b', '/c', '/d', '/e'] }, L)).toBe('Path is under /a, /b, /c +2')
    expect(summarizeCondition({ field: 'client_ip', op: 'in', values: ['10.0.0.0/8'], not: true }, L)).toBe('Client IP is not one of 10.0.0.0/8')
    expect(summarizeCondition({ field: 'user_agent', op: 'empty' }, L)).toBe('User-Agent is empty')
  })
})

describe('rule validation', () => {
  it('flags name, empty condition list and each bad condition', () => {
    const e = ruleErrors({ name: ' ', action: 'log', conditions: [blankCondition(), { field: 'path', op: 'equals', values: ['/ok'] }] })
    expect(e.name).toBe('name'); expect(e.perCondition).toEqual(['values', null]); expect(ruleValid(e)).toBe(false)
    expect(ruleErrors({ name: 'a', action: 'log', conditions: [] }).conditions).toBe('none')
    expect(ruleErrors({ name: 'a', action: 'log', conditions: Array.from({ length: 11 }, () => ({ field: 'path' as const, op: 'equals' as const, values: ['/a'] })) }).conditions).toBe('many')
    expect(ruleErrors({ name: 'é'.repeat(51), action: 'log', conditions: [] }).name).toBe('long')
  })
  it('accepts a good rule and checks the rate range', () => {
    const ok = { name: 'Block admin', action: 'block' as const, conditions: [{ field: 'path' as const, op: 'under' as const, values: ['/admin'] }] }
    expect(ruleValid(ruleErrors(ok))).toBe(true)
    expect(ruleErrors({ ...ok, rate: { requests: 0, window_seconds: 60 } }).rate).toBe('rate')
    expect(ruleErrors({ ...ok, rate: { requests: 10, window_seconds: 3601 } }).rate).toBe('rate')
    expect(ruleValid(ruleErrors({ ...ok, rate: { requests: 10, window_seconds: 60 } }))).toBe(true)
  })
  it('cleans the body: upper-case countries, no values for empty, not only when set', () => {
    const body = cleanInput({ ...blankRule(), name: ' Geo ', conditions: [{ field: 'country', op: 'in', values: ['de', ' jp '], not: true }, { field: 'user_agent', op: 'empty', values: [], not: false }] })
    expect(body.name).toBe('Geo')
    expect(body.conditions).toEqual([{ field: 'country', op: 'in', values: ['DE', 'JP'], not: true }, { field: 'user_agent', op: 'empty' }])
  })
  it('knows custom rule codes', () => {
    expect([969999, 970000, 979999, 980000, 941100].map(isCustomRuleCode)).toEqual([false, true, true, false, false])
  })
})

describe('presets', () => {
  const allow = preset({ id: 'admin-allowlist', category: 'access', params: [{ name: 'paths', kind: 'paths', required: false, default: ['/admin'] }, { name: 'allowed', kind: 'cidrs', required: true }] })
  it('requires a required parameter and checks every typed value', () => {
    expect(paramErrors(allow, { paths: ['/admin'], allowed: [] })).toEqual({ allowed: 'required' })
    expect(paramErrors(allow, { paths: ['admin'], allowed: ['10.0.0.0/8'] })).toEqual({ paths: 'path' })
    expect(paramErrors(allow, { paths: [], allowed: ['nope'] })).toEqual({ allowed: 'ip' })
    expect(paramErrors(allow, { paths: ['/admin'], allowed: ['203.0.113.7'] })).toEqual({})
    const countries = preset({ id: 'country-block', category: 'geo', params: [{ name: 'countries', kind: 'countries', required: true }] })
    expect(paramErrors(countries, { countries: ['de'] })).toEqual({})
  })
  it('builds the apply body with only the typed parameters and a changed action', () => {
    expect(applyBody(allow, { paths: [], allowed: ['10.0.0.0/8'] })).toEqual({ params: { allowed: ['10.0.0.0/8'] } })
    expect(applyBody(allow, { paths: ['/a'], allowed: [] }, 'log')).toEqual({ params: { paths: ['/a'] }, action: 'log' })
    expect(applyBody(preset({ id: 'dotfile-probes' }), {}, 'block')).toEqual({})
  })
  it('explains why a preset is unavailable; geo depends on geo_available', () => {
    expect(unavailable(preset({ id: 'r', available: false, requires: ['rate_limit'] }), true)).toBe('rate_limit')
    expect(unavailable(preset({ id: 'a', available: false, requires: ['api_compat'] }), true)).toBe('api_compat')
    const geo = preset({ id: 'g', requires: ['geo'] })
    expect(unavailable(geo, false)).toBe('geo'); expect(unavailable(geo, true)).toBeNull(); expect(unavailable(geo, undefined)).toBeNull()
  })
  it('groups by category in display order and skips empty groups', () => {
    const g = groupPresets([preset({ id: 'a', category: 'geo' }), preset({ id: 'b', category: 'compat' }), preset({ id: 'c', category: 'geo' })])
    expect(g.map(x => [x.category, x.items.map(i => i.id)])).toEqual([['compat', ['b']], ['geo', ['a', 'c']]])
  })
  it('"add recommended" skips what is applied, unavailable, or needs input', () => {
    const items = [
      preset({ id: 'dotfile-probes', recommended: true }), preset({ id: 'wordpress-probes', recommended: true }),
      preset({ id: 'login-rate-limit', recommended: true, available: false, requires: ['rate_limit'] }),
      preset({ id: 'rest-api-compat', kind: 'setting', recommended: true }),
      preset({ id: 'ip-denylist', recommended: true, params: [{ name: 'cidrs', kind: 'cidrs', required: true }] }),
      preset({ id: 'ai-crawlers' }),
    ]
    const applied = [rule({ preset: { id: 'wordpress-probes', version: 1 } })]
    expect(recommendedToAdd(items, applied, false, true).map(p => p.id)).toEqual(['dotfile-probes', 'rest-api-compat'])
    expect(recommendedToAdd(items, applied, true, true).map(p => p.id)).toEqual(['dotfile-probes'])
  })
  it('shows an update only when the catalogue is newer than the rule', () => {
    const r = rule({ preset: { id: 'wordpress-probes', version: 1 } })
    expect(ruleUpdate(r, { wfr_1: 2 })).toBe(2); expect(ruleUpdate(r, { wfr_1: 1 })).toBeUndefined()
    expect(ruleUpdate(r, {})).toBeUndefined(); expect(ruleUpdate(rule(), { wfr_1: 2 })).toBeUndefined()
  })
})
