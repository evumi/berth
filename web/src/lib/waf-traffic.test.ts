import { describe, expect, it } from 'vitest'
import { RouteGoneError, blankRoute, bodyRange, canMakeRoute, changeRoutes, writeRouteChange, formatQuantiles, normalizeWAFPath, outcomeRows, parseContentTypes, pathMatches, previewRoute, routeErrors, routeFromObserved, sourceIdentifies, sourceLabel, type WAFAPIRoute, type WAFObservedRoute } from './waf-traffic'
import { wafTrafficEn, wafTrafficEs, wafTrafficJa, wafTrafficZh } from '@/i18n/waf-traffic'

const route = (p: Partial<WAFAPIRoute> = {}): WAFAPIRoute => ({ ...blankRoute(), id: 'r1', path: '/api/track', ...p })
const seen = (p: Partial<WAFObservedRoute> = {}): WAFObservedRoute => ({ service_id: 'svc_web', environment_id: 'env', method: 'post', route: '/api/track', content_type: 'text/plain', rules: [920420], events: 1, requests: 3, last: '', covered: false, ...p })

describe('API routes', () => {
  it('takes literal paths only', () => {
    expect(normalizeWAFPath('/api/x/')).toBe('/api/x')
    expect(normalizeWAFPath('/')).toBe('/')
    for (const p of ['', 'api', '/a?b=1', '/a//b', '/a/../b', '/a%20', '/a;b']) expect(normalizeWAFPath(p)).toBeNull()
  })
  it('flags what the server refuses', () => {
    expect(routeErrors(route())).toEqual({})
    expect(routeErrors(route({ methods: [] })).methods).toBe('methods')
    expect(routeErrors(route({ content_types: ['json'] })).content_types).toBe('type')
    expect(routeErrors(route({ body: 'json' })).content_types).toBe('jsonNeedsType')
    expect(routeErrors(route({ body: 'json', content_types: ['multipart/form-data'] })).content_types).toBe('jsonParsed')
    expect(parseContentTypes('Text/Plain; charset=utf-8, text/plain application/json')).toEqual(['text/plain', 'application/json'])
  })
  it('prefills from the log: text/plain is read as JSON, IDs cut the path', () => {
    expect(routeFromObserved(seen()).route).toMatchObject({ path: '/api/track', match: 'exact', methods: ['POST'], content_types: ['text/plain'], body: 'json', service_id: 'svc_web' })
    expect(routeFromObserved(seen({ route: '/api/carts/:id/items', content_type: 'application/json' }))).toMatchObject({ cut: true, route: { path: '/api/carts', match: 'segment', body: '' } })
    // Nothing fixed left: the path stays empty rather than becoming "/".
    expect(routeFromObserved(seen({ route: '/:id', content_type: 'invalid' })).route).toMatchObject({ path: '', content_types: [] })
  })
  it('changes the fresh list by ID and keeps what others saved', async () => {
    const theirs = route({ id: 'theirs', path: '/api/other' })
    const mine = route({ enabled: false })
    expect(changeRoutes([mine, theirs], { toggle: 'r1', enabled: true })).toEqual([{ ...mine, enabled: true }, theirs])
    // An edit made from an older copy does not switch a rolled-back route on again.
    expect(changeRoutes([mine, theirs], { save: route({ path: '/new' }) })).toEqual([{ ...mine, path: '/new' }, theirs])
    expect(changeRoutes([theirs], { save: route({ id: undefined }) })).toHaveLength(2)
    expect(changeRoutes([mine, theirs], { remove: 'r1' })).toEqual([theirs])
    expect(changeRoutes([theirs], { save: mine })).toBeNull()
    let wrote: WAFAPIRoute[] = []
    const write = async (next: WAFAPIRoute[]) => { wrote = next }
    await writeRouteChange(async () => [mine, theirs], write, { remove: 'r1' })
    expect(wrote).toEqual([theirs])
    await expect(writeRouteChange(async () => [theirs], write, { toggle: 'r1', enabled: true })).rejects.toBeInstanceOf(RouteGoneError)
  })
  it('offers no route for a method a route cannot name', () => {
    expect(canMakeRoute(seen({ method: 'PROPFIND' }))).toBe(false)
    expect(canMakeRoute(seen({ method: 'put' }))).toBe(true)
    expect(routeFromObserved(seen({ method: 'TRACE' })).route.methods).toEqual([])
  })
  it('matches paths like the engine', () => {
    expect(pathMatches('segment', '/api/event', '/api/event/1')).toBe(true)
    expect(pathMatches('segment', '/api/event', '/api/event-other')).toBe(false)
    expect(pathMatches('', '/api/event', '/api/event-other')).toBe(true)
    expect(pathMatches('exact', '/api/event', '/api/event/')).toBe(true)
    expect(pathMatches('exact', '/api/event', '/api/event/1')).toBe(false)
  })
  it('says what allows a request', () => {
    const q = { kind: 'production' as const, method: 'POST', path: '/api/track', content_type: 'text/plain' }
    expect(previewRoute([], false, q)).toMatchObject({ type_allowed: false, by: '' })
    expect(previewRoute([route({ content_types: ['text/plain'], body: 'json' })], false, q)).toMatchObject({ type_allowed: true, by: 'r1', as_json: true })
    expect(previewRoute([route({ enabled: false, content_types: ['text/plain'] })], false, q).type_allowed).toBe(false)
    expect(previewRoute([], true, q)).toMatchObject({ type_allowed: true, by: 'api_compat' })
  })
})

describe('events and inspection time', () => {
  it('never reads a shared or proxy address as a visitor', () => {
    expect(sourceIdentifies('shared')).toBe(false)
    expect(sourceIdentifies('proxy')).toBe(false)
    expect(sourceIdentifies(undefined)).toBe(true)
    expect(sourceLabel('shared', '2a06:98c0:3600::103')).toBe('workers')
    expect(sourceLabel('shared', '203.0.113.4')).toBe('shared')
    expect(sourceLabel(undefined, '203.0.113.4')).toBeUndefined()
  })
  it('formats quantiles, outcomes and body buckets', () => {
    expect(formatQuantiles({ p50: 0.44, p95: 18.4, p99: 42 })).toBe('0.4 / 18 / 42 ms')
    expect(formatQuantiles(undefined)).toBe('—')
    expect(outcomeRows({ ok: 5, rpc: 1, engine_run: 2, reload: 0 }, ['ok', 'engine_run', 'reload', 'rpc'])).toEqual([['engine_run', 2], ['rpc', 1]])
    const bodies = [0, 1024, -1].map((le) => ({ le, requests: 0, timeouts: 0 }))
    expect([0, 1, 2].map((i) => bodyRange(bodies, i))).toEqual([{ from: 0, to: 0 }, { from: 0, to: 1 }, { from: 1, to: null }])
  })
  it('has the same copy in every language', () => {
    const keys = (o: object, p = ''): string[] => Object.entries(o).flatMap(([k, v]) => (v && typeof v === 'object' ? keys(v, `${p}.${k}`) : [`${p}.${k}`]))
    for (const other of [wafTrafficEn, wafTrafficJa, wafTrafficEs]) expect(keys(other).sort()).toEqual(keys(wafTrafficZh).sort())
  })
})
