import { describe, expect, it } from 'vitest'
import { installWAFMock } from './waf'
import type { PlatformWAFEvents } from '@/lib/waf-logs'
import type { WAFPreset, WAFProjectView, WAFRule } from '@/lib/waf'

function setup(opts: { role?: string; flags?: Record<string, string> } = {}) {
  type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
  const routes: { method: string; re: RegExp; handler: Handler }[] = []
  installWAFMock((method, path, handler) => routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), handler }), (n, f) => opts.flags?.[n] ?? f, { role: () => opts.role ?? 'owner' })
  const call = async (method: string, path: string, body?: unknown) => {
    const url = new URL(path, 'https://panel.test')
    const route = routes.find(r => r.method === method && r.re.test(url.pathname))
    if (!route) throw new Error(`no route ${method} ${path}`)
    const res = await route.handler(url.pathname.match(route.re)!, body, url)
    const text = await res.text()
    return { status: res.status, body: text ? JSON.parse(text) : undefined }
  }
  return { call }
}
const W = '/orgs/org_harbor/projects/prj_shop/waf'
const view = async (call: ReturnType<typeof setup>['call'], p = W) => (await call('GET', p)).body as WAFProjectView

describe('waf rules mock contract', () => {
  it('lists the catalogue; rate presets are unavailable, the setting preset is a setting', async () => {
    const { call } = setup()
    const items = (await call('GET', `${W}/presets`)).body.items as WAFPreset[]
    expect(items).toHaveLength(17)
    expect(items.find(p => p.id === 'login-rate-limit')).toMatchObject({ available: false, unavailable_reason: 'rate limiting is not available yet', requires: ['rate_limit'] })
    expect(items.find(p => p.id === 'rest-api-compat')).toMatchObject({ kind: 'setting', available: true, rules: [] })
    expect(items.find(p => p.id === 'admin-allowlist')!.rules).toEqual([])
    expect(items.find(p => p.id === 'wordpress-probes')!.rules[0]!.conditions[0]!.values).toContain('/wp-admin')
  })
  it('returns seeded rules, rule_updates, geo_available and no rules for other projects', async () => {
    const { call } = setup()
    const v = await view(call)
    expect(v.settings.rules!.map(r => r.code)).toEqual([970001, 970002, 970003, 970004])
    expect(v.rule_updates).toEqual({ wfr_a1: 2 })
    expect(v.geo_available).toBe(true)
    expect((await view(call, '/orgs/org_harbor/projects/prj_blog/waf')).settings.rules).toEqual([])
    expect((await view(setup({ flags: { geo: 'failed' } }).call)).geo_available).toBe(false)
    expect((await view(setup({ flags: { wafrules: 'empty' } }).call)).settings.rules).toEqual([])
    expect((await view(setup({ flags: { wafrules: 'warn' } }).call)).rules_warning).toMatch(/cannot evaluate/)
  })
  it('applies a preset: copies rules with codes that only grow, honours params and action', async () => {
    const { call } = setup()
    const r = await call('POST', `${W}/presets/admin-allowlist/apply`, { params: { allowed: ['198.51.100.0/24'] }, action: 'log' })
    expect(r.status).toBe(201)
    const [rule] = r.body.rules as WAFRule[]
    expect(rule).toMatchObject({ code: 970005, action: 'log', preset: { id: 'admin-allowlist', version: 1 } })
    expect(rule!.conditions[1]).toMatchObject({ field: 'client_ip', not: true, values: ['198.51.100.0/24'] })
    await call('DELETE', `${W}/rules/${rule!.id}`)
    const again = await call('POST', `${W}/presets/dotfile-probes/apply`, {})
    expect(again.body.rules[0].code).toBe(970006)
  })
  it('refuses with 404, 422, 501 and 409 like the API', async () => {
    const { call } = setup()
    expect((await call('POST', `${W}/presets/nope/apply`, {})).status).toBe(404)
    expect((await call('POST', `${W}/presets/admin-allowlist/apply`, {})).status).toBe(422)
    expect((await call('POST', `${W}/presets/admin-allowlist/apply`, { params: { allowed: ['nope'] } })).status).toBe(422)
    expect((await call('POST', `${W}/presets/login-rate-limit/apply`, {})).status).toBe(501)
    for (let i = 0; i < 46; i++) expect((await call('POST', `${W}/rules`, { name: `r${i}`, action: 'log', conditions: [{ field: 'path', op: 'equals', values: ['/x'] }] })).status).toBe(201)
    expect((await call('POST', `${W}/presets/dotfile-probes/apply`, {})).status).toBe(409)
  })
  it('turns on API compatibility through the setting preset', async () => {
    const { call } = setup()
    expect((await view(call)).settings.api_compat).toBe(false)
    expect((await call('POST', `${W}/presets/rest-api-compat/apply`, {})).status).toBe(201)
    expect((await view(call)).settings.api_compat).toBe(true)
  })
  it('creates, patches and deletes rules; validates input', async () => {
    const { call } = setup()
    const input = { name: ' Block ', action: 'block', conditions: [{ field: 'country', op: 'in', values: ['de'] }] }
    const made = await call('POST', `${W}/rules`, input)
    expect(made.status).toBe(201); expect(made.body).toMatchObject({ name: 'Block', enabled: true, scope: 'all', code: 970005 })
    expect(made.body.conditions[0].values).toEqual(['DE'])
    const patched = await call('PATCH', `${W}/rules/${made.body.id}`, { enabled: false, scope: 'previews' })
    expect(patched.body).toMatchObject({ enabled: false, scope: 'previews', name: 'Block' })
    expect((await call('PATCH', `${W}/rules/${made.body.id}`, { code: 1 })).status).toBe(422)
    expect((await call('PATCH', `${W}/rules/${made.body.id}`, { conditions: [] })).status).toBe(422)
    expect((await call('POST', `${W}/rules`, { ...input, name: '' })).status).toBe(422)
    expect((await call('POST', `${W}/rules`, { ...input, conditions: [{ field: 'path', op: 'under', values: ['admin'] }] })).status).toBe(422)
    expect((await call('POST', `${W}/rules`, { ...input, rate: { requests: 1, window_seconds: 1 } })).status).toBe(501)
    expect((await call('DELETE', `${W}/rules/${made.body.id}`)).status).toBe(204)
    expect((await call('DELETE', `${W}/rules/${made.body.id}`)).status).toBe(404)
  })
  it('PUT merges settings and keeps rules unless the list is sent', async () => {
    const { call } = setup()
    const v = await call('PUT', W, { allow_repo_config: true })
    expect(v.body.settings.allow_repo_config).toBe(true); expect(v.body.settings.rules).toHaveLength(4)
    const kept = (await view(call)).settings.rules!.slice(0, 2)
    const replaced = await call('PUT', W, { rules: [...kept, { name: 'New', action: 'log', scope: 'all', enabled: true, conditions: [{ field: 'path', op: 'equals', values: ['/n'] }] }] })
    expect(replaced.body.settings.rules.map((r: WAFRule) => r.code)).toEqual([970001, 970002, 970005])
  })
  it('viewers cannot write', async () => {
    const { call } = setup({ role: 'viewer' })
    expect((await call('POST', `${W}/rules`, {})).status).toBe(403)
    expect((await call('POST', `${W}/presets/dotfile-probes/apply`, {})).status).toBe(403)
    expect((await call('DELETE', `${W}/rules/wfr_a1`)).status).toBe(403)
    expect((await call('GET', W)).status).toBe(200)
  })
  it('events carry custom rule codes', async () => {
    const { call } = setup()
    const items = (await call('GET', `${W}/events`)).body.items
    expect(items.flatMap((e: any) => e.matches.map((m: any) => m.rule_id))).toContain(970001)
  })
})

describe('platform waf logs mock contract', () => {
  const page = async (call: ReturnType<typeof setup>['call'], query = '') => (await call('GET', `/platform/waf/events${query}`)).body as PlatformWAFEvents
  it('merges two organizations newest first, with an older page', async () => {
    const { call } = setup()
    const first = await page(call)
    expect(first.items).toHaveLength(50)
    expect(new Set(first.items.map(e => e.org_id))).toEqual(new Set(['org_harbor', 'org_side']))
    expect(first.items.map(e => e.id)).toEqual([...first.items.map(e => e.id)].sort().reverse())
    const rest = await page(call, `?before=${encodeURIComponent(first.next)}`)
    expect(rest.next).toBe('')
    const ids = [...first.items, ...rest.items].map(e => e.id)
    expect(new Set(ids).size).toBe(ids.length)
    expect(ids).toHaveLength(70)
  })
  it('filters by action, org and request id', async () => {
    const { call } = setup()
    expect((await page(call, '?action=log&limit=200')).items.every(e => e.action === 'log')).toBe(true)
    const side = (await page(call, '?org=org_side&limit=200')).items
    expect(side.length).toBeGreaterThan(0)
    expect(side.every(e => e.org_id === 'org_side' && e.org_name === 'Side Projects')).toBe(true)
    const one = (await page(call)).items[3]!
    expect((await page(call, `?request_id=${one.request_id}`)).items.map(e => e.id)).toEqual([one.id])
    expect((await page(call, '?org=org_nope')).items).toEqual([])
  })
})
