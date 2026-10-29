import { describe, expect, it } from 'vitest'
import { installNodeCleanupMock } from './node-cleanup'
import type { NodeCleanupState } from '@/lib/types'

function setup(admin = true) {
  type Handler = (match: RegExpMatchArray, body: any, url: URL) => Response
  const routes: { method: string; re: RegExp; handler: Handler }[] = []
  const json = (status: number, body: unknown) => new Response(body === undefined ? null : JSON.stringify(body), { status })
  installNodeCleanupMock({
    on: (method, path, handler) => routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), handler }),
    json, err: (status, code, message, field) => json(status, { error: { code, message, field } }), admin: () => admin,
  })
  const request = (method: string, path = '/platform/node-cleanup', body?: unknown) => {
    const route = routes.find((r) => r.method === method && r.re.test(path))!
    return route.handler(path.match(route.re)!, body, new URL(path, 'https://panel.test'))
  }
  const state = async () => await request('GET').json() as NodeCleanupState
  return { request, state }
}

describe('node cleanup mock contract', () => {
  it('provides defaults, all node outcomes, and a reviewable orphan volume', async () => {
    const { state } = setup()
    const data = await state()
    expect(data.settings).toMatchObject({ enabled: false, weekdays: [], hour: 3, minute: 0, keep_deployments: 3 })
    expect(data.results.map((r) => r.status)).toEqual(['ok', 'agent_too_old', 'offline', 'failed'])
    expect(data.results[0]!.orphan_volumes).toHaveLength(1)
    expect(data.results[0]!.orphan_volumes[0]!.name).toBe('berth-org_retired-svc_postgres-env_old-data')
    expect(data.results[0]!.warnings.length).toBeGreaterThan(0)
  })

  it('saves daily and weekday schedules and validates retention and capacity', async () => {
    const { request, state } = setup()
    const settings = { ...(await state()).settings, enabled: true, weekdays: [0, 2, 4], hour: 5, minute: 30 }
    expect(request('PUT', undefined, settings).status).toBe(200)
    expect((await state()).settings).toEqual(settings)
    for (const keep_deployments of [0, 21, 1.5]) expect(request('PUT', undefined, { ...settings, keep_deployments }).status).toBe(422)
    expect(request('PUT', undefined, { ...settings, weekdays: [7] }).status).toBe(422)
    expect(request('PUT', undefined, { ...settings, build_cache_keep_gb: -1 }).status).toBe(422)
    expect(request('PUT', undefined, { ...settings, weekdays: [] }).status).toBe(200)
  })

  it('accepts a run, rejects duplicate runs, and completes after polling', async () => {
    const { request, state } = setup()
    expect(request('POST', '/platform/node-cleanup/run').status).toBe(202)
    expect(request('POST', '/platform/node-cleanup/run').status).toBe(409)
    expect((await state()).running).toBe(true)
    expect((await state()).running).toBe(false)
    expect((await state()).running).toBe(false)
  })

  it('requires exact volume confirmation and removes it from subsequent results', async () => {
    const { request, state } = setup()
    const result = (await state()).results[0]!
    const name = result.orphan_volumes[0]!.name
    const path = `/platform/node-cleanup/nodes/${result.node_id}/volumes/${encodeURIComponent(name)}`
    expect(request('DELETE', path, { confirm: `${name} ` }).status).toBe(422)
    expect((await state()).results[0]!.orphan_volumes).toHaveLength(1)
    expect(request('DELETE', path, { confirm: name }).status).toBe(204)
    expect((await state()).results[0]!.orphan_volumes).toEqual([])
    expect(request('DELETE', path, { confirm: name }).status).toBe(404)
  })

  it('protects all cleanup routes from non-admins', () => {
    const { request } = setup(false)
    expect(request('GET').status).toBe(403)
    expect(request('PUT', undefined, {}).status).toBe(403)
    expect(request('POST', '/platform/node-cleanup/run').status).toBe(403)
    expect(request('DELETE', '/platform/node-cleanup/nodes/node_tokyo1/volumes/test', { confirm: 'test' }).status).toBe(403)
  })
})
