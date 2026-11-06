import { describe, expect, it } from 'vitest'
import { installLogHistoryMock } from './log-history'
import type { LogContext, LogDrain, LogSearchPage, RuntimeLogHit } from '@/lib/types'

function setup(flags: Record<string, string> = {}) {
  type Handler = (match: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
  const routes: { method: string; re: RegExp; handler: Handler }[] = []
  const json = (status: number, body: unknown) => new Response(body === undefined ? null : JSON.stringify(body), { status })
  installLogHistoryMock({
    on: (method, path, handler) => routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), handler }),
    json,
    err: (status, code, message, field) => json(status, { error: { code, message, field } }),
    flag: (name, fallback) => flags[name] ?? fallback,
    instances: () => [
      { id: 'ins_a', service_id: 'svc_web', environment_id: 'env_p', deployment_id: 'dep_1', node_id: 'node_1' },
      { id: 'ins_b', service_id: 'svc_web', environment_id: 'env_p', deployment_id: 'dep_1', node_id: 'node_2' },
    ],
    deployments: () => [{ id: 'dep_1', service_id: 'svc_web', environment_id: 'env_p', created_at: new Date(Date.now() - 3_600_000).toISOString() }],
    projectIds: () => ['prj_shop'],
  })
  const request = async (method: string, path: string, body?: unknown) => {
    const url = new URL(path, 'https://panel.test')
    const route = routes.find((r) => r.method === method && r.re.test(url.pathname))!
    const res = await route.handler(url.pathname.match(route.re)!, body, url)
    return { status: res.status, body: res.status === 204 ? undefined : await res.json() }
  }
  return { request }
}

const base = '/orgs/org_harbor/services/svc_web/logs'

describe('log search mock', () => {
  it('pages newest first through the window with a cursor', async () => {
    const { request } = setup()
    const first = (await request('GET', `${base}/search?environment=env_p&limit=50`)).body as LogSearchPage<RuntimeLogHit>
    expect(first.items).toHaveLength(50)
    expect(first.next).not.toBe('')
    const times = first.items.map((i) => Date.parse(i.at))
    expect([...times].sort((a, b) => b - a)).toEqual(times)
    const second = (await request('GET', `${base}/search?environment=env_p&limit=50&cursor=${encodeURIComponent(first.next)}`)).body as LogSearchPage<RuntimeLogHit>
    expect(Date.parse(second.items[0]!.at)).toBeLessThan(times[times.length - 1]!)
  })
  it('returns UTF-16 match offsets and filters by stream', async () => {
    const { request } = setup()
    const page = (await request('GET', `${base}/search?environment=env_p&q=ERROR&stream=stderr&from=${new Date(Date.now() - 86_400_000).toISOString()}`)).body as LogSearchPage<RuntimeLogHit>
    expect(page.items.length).toBeGreaterThan(0)
    for (const l of page.items) {
      expect(l.stream).toBe('stderr')
      for (const [a, b] of l.matches!) expect(l.line.slice(a, b).toLowerCase()).toBe('error')
    }
  })
  it('reports partial scans, bad regexes and disabled history', async () => {
    const { request } = setup()
    const rare = (await request('GET', `${base}/search?environment=env_p&q=no-such-text&from=${new Date(Date.now() - 6 * 86_400_000).toISOString()}`)).body as LogSearchPage<RuntimeLogHit>
    expect(rare.partial).toBe(true)
    expect(rare.next).not.toBe('')
    expect((await request('GET', `${base}/search?q=(&regex=1`)).body.error.field).toBe('q')
    const off = setup({ logsearch: 'off' })
    expect((await off.request('GET', `${base}/search`)).status).toBe(503)
    expect((await off.request('GET', `${base}/retention`)).body.enabled).toBe(false)
  })
  it('gives context from the same instance around a hit', async () => {
    const { request } = setup()
    const hit = ((await request('GET', `${base}/search?environment=env_p&limit=1`)).body as LogSearchPage<RuntimeLogHit>).items[0]!
    const older = ((await request('GET', `${base}/search?environment=env_p&limit=1&cursor=${btoa('40')}`)).body as LogSearchPage<RuntimeLogHit>).items[0]!
    const ctx = (await request('GET', `${base}/context?environment=env_p&id=${older.id}&before=5&after=5`)).body as LogContext
    expect(ctx.anchor).toBe(older.id)
    expect(ctx.items.every((l) => l.instance_id === older.instance_id)).toBe(true)
    expect(ctx.items.some((l) => l.id === older.id)).toBe(true)
    expect(hit.id).toBeGreaterThan(older.id)
    expect((await request('GET', `${base}/context?environment=env_p&id=1`)).status).toBe(404)
  })
})

describe('log drains mock', () => {
  it('lists healthy, failing and paused drains without header values', async () => {
    const { request } = setup()
    const items = (await request('GET', '/orgs/org_harbor/log-drains')).body.items as LogDrain[]
    expect(items.map((d) => d.id)).toEqual(['ldr_grafana', 'ldr_collector', 'ldr_paused'])
    expect(JSON.stringify(items)).not.toContain('Bearer')
  })
  it('validates like the server', async () => {
    const { request } = setup()
    const ok = { name: 'n', protocol: 'http', endpoint: 'https://otlp.example.com', headers: [{ name: 'Authorization', value: 'x' }], project_ids: [], include_build_logs: false }
    expect((await request('POST', '/orgs/org_harbor/log-drains', { ...ok, endpoint: 'https://10.0.0.5/v1/logs' })).body.error.field).toBe('endpoint')
    expect((await request('POST', '/orgs/org_harbor/log-drains', { ...ok, headers: [{ name: 'Host', value: 'x' }] })).body.error.field).toBe('headers[0].name')
    expect((await request('POST', '/orgs/org_harbor/log-drains', { ...ok, headers: [{ name: 'Authorization' }] })).body.error.field).toBe('headers[0].value')
    expect((await request('POST', '/orgs/org_harbor/log-drains', { ...ok, name: 'Grafana Cloud' })).status).toBe(409)
    const created = await request('POST', '/orgs/org_harbor/log-drains', ok)
    expect(created.status).toBe(201)
    expect(created.body.endpoint).toBe('https://otlp.example.com/v1/logs')
  })
  it('keeps omitted header values unless the origin moves', async () => {
    const { request } = setup()
    const body = { name: 'Grafana Cloud', protocol: 'http', endpoint: 'https://otlp-gateway-prod-eu-west-2.grafana.net/otlp/v1/logs', headers: [{ name: 'Authorization' }], project_ids: [], include_build_logs: true }
    expect((await request('PUT', '/orgs/org_harbor/log-drains/ldr_grafana', body)).status).toBe(200)
    const moved = await request('PUT', '/orgs/org_harbor/log-drains/ldr_grafana', { ...body, endpoint: 'https://otlp.other.example.com' })
    expect(moved.body.error.field).toBe('headers[0].value')
  })
  it('sends a test log with success and failure results', async () => {
    const { request } = setup()
    expect((await request('POST', '/orgs/org_harbor/log-drains/ldr_grafana/test')).body).toEqual({ ok: true })
    expect((await request('POST', '/orgs/org_harbor/log-drains/ldr_collector/test')).body).toEqual({ ok: false, error_class: 'auth', status_code: 401 })
  })
})
