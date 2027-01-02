import { describe, expect, it } from 'vitest'
import { installAlertsMock } from './alerts'
import type { AlertIncident, AlertKindInfo, AlertRule, UptimeMonitor } from '@/lib/alerts'

function setup(opts: { role?: string; flags?: Record<string, string>; now?: () => number } = {}) {
  type Handler = (match: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
  const routes: { method: string; re: RegExp; handler: Handler }[] = []
  const json = (status: number, body: unknown) => new Response(body === undefined ? null : JSON.stringify(body), { status })
  installAlertsMock({
    on: (method, path, handler) => routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), handler }),
    json,
    err: (status, code, message, field) => json(status, { error: { code, message, field } }),
    role: () => opts.role ?? 'owner',
    flag: (name, fallback) => opts.flags?.[name] ?? fallback,
    now: opts.now,
  })
  const call = async (method: string, path: string, body?: unknown) => {
    const url = new URL(path, 'https://panel.test')
    const route = routes.find((r) => r.method === method && r.re.test(url.pathname))
    if (!route) throw new Error(`no route ${method} ${path}`)
    const res = await route.handler(url.pathname.match(route.re)!, body, url)
    const text = await res.text()
    return { status: res.status, body: text ? JSON.parse(text) : undefined }
  }
  return { call }
}

const ORG = '/orgs/org_harbor'

describe('alerts mock contract', () => {
  it('lists kinds in display order; node kinds only in the platform org', async () => {
    const { call } = setup()
    const kinds = (await call('GET', `${ORG}/alerts/kinds`)).body.items as AlertKindInfo[]
    expect(kinds.map((k) => k.kind)).toEqual([
      'crash_loop', 'oom', 'health_check', 'edge_no_backend', 'uptime', 'http_5xx', 'waf_ban', 'cpu', 'memory',
      'otel_error_rate', 'otel_p95_latency', 'otel_dropped', 'error_new', 'error_spike', 'node_disk', 'node_offline', 'node_flapping',
      'mesh_control_down', 'mesh_version_conflict', 'mesh_cert_expiring', 'mesh_api_key_expiring', 'mesh_upgrade_failed',
      'storage_member_offline', 'storage_no_quorum', 'storage_no_leader', 'storage_repair', 'storage_disk', 'storage_amplification',
    ])
    const side = (await call('GET', '/orgs/org_side/alerts/kinds')).body.items as AlertKindInfo[]
    expect(side.map((k) => k.kind)).not.toContain('node_disk')
    expect(side.map((k) => k.kind)).not.toContain('node_offline')
    expect(side.map((k) => k.kind)).not.toContain('node_flapping')
    expect(side.filter((k) => k.kind.startsWith('mesh_'))).toEqual([])
    expect(side.map((k) => k.kind)).toContain('edge_no_backend')
  })

  it('creates the defaults on first read and keeps one built-in per kind', async () => {
    const { call } = setup()
    const rules = (await call('GET', `${ORG}/alerts/rules`)).body.items as AlertRule[]
    expect(rules.filter((r) => r.builtin)).toHaveLength(28)
    expect(rules.filter((r) => !r.builtin).length).toBeGreaterThan(0)
    const side = (await call('GET', '/orgs/org_side/alerts/rules')).body.items as AlertRule[]
    expect(side.every((r) => r.builtin)).toBe(true)
  })

  it('validates overrides like the API and refuses deleting a default', async () => {
    const { call } = setup()
    const rules = (await call('GET', `${ORG}/alerts/rules`)).body.items as AlertRule[]
    expect((await call('POST', `${ORG}/alerts/rules`, { kind: 'node_disk', project_id: 'prj_shop' })).body.error.field).toBe('kind')
    expect((await call('POST', `${ORG}/alerts/rules`, { kind: 'cpu' })).body.error.field).toBe('service_id')
    expect((await call('POST', `${ORG}/alerts/rules`, { kind: 'cpu', project_id: 'prj_shop', environment_id: 'env_shop_prod' })).body.error.field).toBe('environment_id')
    expect((await call('POST', `${ORG}/alerts/rules`, { kind: 'oom', service_id: 'svc_web', threshold: 3 })).body.error.field).toBe('threshold')
    expect((await call('POST', `${ORG}/alerts/rules`, { kind: 'cpu', service_id: 'svc_web', window_seconds: 150 })).body.error.field).toBe('window_seconds')
    const ok = await call('POST', `${ORG}/alerts/rules`, { kind: 'cpu', service_id: 'svc_web', threshold: 80 })
    expect(ok.status).toBe(201)
    expect(ok.body).toMatchObject({ kind: 'cpu', service_id: 'svc_web', threshold: 80, window_seconds: 600, enabled: true, builtin: false })
    expect((await call('POST', `${ORG}/alerts/rules`, { kind: 'cpu', service_id: 'svc_web' })).body.error.field).toBe('service_id')
    const base = rules.find((r) => r.builtin && r.kind === 'cpu')!
    expect((await call('DELETE', `${ORG}/alerts/rules/${base.id}`)).status).toBe(409)
    expect((await call('PATCH', `${ORG}/alerts/rules/${base.id}`, { enabled: true, repeat_seconds: 3600 })).body).toMatchObject({ enabled: true, repeat_seconds: 3600 })
    expect((await call('PATCH', `${ORG}/alerts/rules/${base.id}`, { repeat_seconds: 60 })).body.error.field).toBe('repeat_seconds')
    expect((await call('DELETE', `${ORG}/alerts/rules/${ok.body.id}`)).status).toBe(204)
  })

  it('lets only owners write rules', async () => {
    const { call } = setup({ role: 'member' })
    expect((await call('POST', `${ORG}/alerts/rules`, { kind: 'cpu', service_id: 'svc_web' })).status).toBe(403)
    expect((await call('GET', `${ORG}/alerts/rules`)).status).toBe(200)
  })

  it('pages incidents newest first with firing and resolved ones', async () => {
    const { call } = setup()
    const first = (await call('GET', `${ORG}/alerts/incidents`)).body
    const items = first.items as AlertIncident[]
    expect(items).toHaveLength(50)
    expect(first.next).toBeTruthy()
    expect(new Set(items.map((i) => i.state))).toEqual(new Set(['firing', 'resolved']))
    expect([...items].sort((a, b) => b.started_at.localeCompare(a.started_at))).toEqual(items)
    const second = (await call('GET', `${ORG}/alerts/incidents?before=${encodeURIComponent(first.next)}`)).body
    expect(second.items.length).toBeGreaterThan(0)
    expect(second.next).toBe('')
    const firing = (await call('GET', `${ORG}/alerts/incidents?state=firing`)).body.items as AlertIncident[]
    expect(firing.every((i) => i.state === 'firing' && !i.resolved_at)).toBe(true)
  })

  it('acknowledges one firing incident and keeps it on record', async () => {
    const { call } = setup()
    const list = async (state = '') => (await call('GET', `${ORG}/alerts/incidents?limit=200&state=${state}`)).body.items as AlertIncident[]
    const [all, firing] = [await list(), await list('firing')]
    const flapping = firing.find((i) => i.kind === 'node_flapping')!
    expect(flapping).toMatchObject({ value: 14, threshold: 3 })
    const path = `${ORG}/alerts/incidents/${flapping.id}/acknowledge`
    const done = await call('POST', path, { evidence_at: flapping.evidence_at })
    expect(done.body).toMatchObject({ id: flapping.id, state: 'acknowledged', resolved_at: null, value: 14, acknowledgement: { user_id: 'usr_lin' } })
    expect((await call('POST', path, {})).body.acknowledgement).toEqual(done.body.acknowledgement)
    expect((await list('firing')).map((i) => i.id)).toEqual(firing.filter((i) => i.id !== flapping.id).map((i) => i.id))
    expect((await list('acknowledged')).map((i) => i.id)).toEqual([flapping.id])
    expect((await list()).map((i) => i.id)).toEqual(all.map((i) => i.id))
    const ended = all.find((i) => i.state === 'resolved')!
    expect((await call('POST', `${ORG}/alerts/incidents/${ended.id}/acknowledge`, {})).status).toBe(409)
    expect((await call('POST', `${ORG}/alerts/incidents/nope/acknowledge`, {})).status).toBe(404)
    expect((await setup({ role: 'viewer' }).call('POST', path, {})).status).toBe(403)
  })

  it('has empty and error switches', async () => {
    expect((await setup({ flags: { alerts: 'empty' } }).call('GET', `${ORG}/alerts/incidents`)).body.items).toEqual([])
    expect((await setup({ flags: { alerts: 'error' } }).call('GET', `${ORG}/alerts/rules`)).status).toBe(500)
    expect((await setup({ flags: { uptime: 'empty' } }).call('GET', `${ORG}/uptime/monitors`)).body.items).toEqual([])
    expect((await setup({ flags: { uptime: 'error' } }).call('GET', `${ORG}/uptime/monitors`)).status).toBe(500)
  })
})

describe('uptime mock contract', () => {
  it('lists monitors in every status, sorted by name, without checks', async () => {
    const { call } = setup()
    const items = (await call('GET', `${ORG}/uptime/monitors`)).body.items as UptimeMonitor[]
    expect(new Set(items.map((m) => m.status))).toEqual(new Set(['up', 'degraded', 'down', 'paused', 'pending']))
    expect(items.map((m) => m.name)).toEqual([...items.map((m) => m.name)].sort((a, b) => a.localeCompare(b)))
    expect(items.every((m) => !('checks' in m))).toBe(true)
    const one = (await call('GET', `${ORG}/uptime/monitors/upm_api`)).body as UptimeMonitor
    expect(one.checks!.length).toBe(50)
    expect(one.checks!.slice(0, 4).every((c) => !c.ok)).toBe(true)
  })

  it('rejects private, credentialed and duplicate URLs on the url field', async () => {
    const { call } = setup()
    for (const url of ['http://10.0.0.5/', 'https://localhost:8080/', 'http://169.254.169.254/latest', 'https://db.internal/', 'https://u:p@example.com/', 'ftp://example.com/', 'https://shop.harbor.dev/']) {
      const res = await call('POST', `${ORG}/uptime/monitors`, { url })
      expect(res.status, url).toBe(422)
      expect(res.body.error.field, url).toBe('url')
    }
    expect((await call('POST', `${ORG}/uptime/monitors`, { url: 'https://x.example.com/', interval_seconds: 30, timeout_seconds: 30 })).body.error.field).toBe('timeout_seconds')
    expect((await call('POST', `${ORG}/uptime/monitors`, { url: 'https://x.example.com/', method: 'HEAD', keyword: 'ok' })).body.error.field).toBe('keyword')
    expect((await call('POST', `${ORG}/uptime/monitors`, { url: 'https://x.example.com/', status_min: 500, status_max: 400 })).body.error.field).toBe('status_min')
  })

  it('creates with defaults, settles the first check, edits and deletes', async () => {
    let clock = Date.parse('2026-11-06T12:00:00Z')
    const { call } = setup({ now: () => clock })
    const created = await call('POST', `${ORG}/uptime/monitors`, { url: 'https://new.example.com/health' })
    expect(created.status).toBe(201)
    expect(created.body).toMatchObject({ name: 'new.example.com', method: 'GET', interval_seconds: 60, timeout_seconds: 10, status_min: 200, status_max: 399, failures_before_alert: 3, status: 'pending' })
    clock += 6000
    const settled = (await call('GET', `${ORG}/uptime/monitors/${created.body.id}`)).body as UptimeMonitor
    expect(settled.status).toBe('up')
    expect(settled.checks).toHaveLength(1)
    const paused = await call('PATCH', `${ORG}/uptime/monitors/${created.body.id}`, { enabled: false })
    expect(paused.body.status).toBe('paused')
    expect((await call('DELETE', `${ORG}/uptime/monitors/${created.body.id}`)).status).toBe(204)
    expect((await call('GET', `${ORG}/uptime/monitors/${created.body.id}`)).status).toBe(404)
  })

  it('lets viewers read but not write', async () => {
    const { call } = setup({ role: 'viewer' })
    expect((await call('GET', `${ORG}/uptime/monitors`)).status).toBe(200)
    expect((await call('POST', `${ORG}/uptime/monitors`, { url: 'https://a.example.com/' })).status).toBe(403)
  })

  it('finds a service’s monitors by link or domain and monitors a production domain', async () => {
    const { call } = setup()
    const web = (await call('GET', `${ORG}/services/svc_web/uptime?environment=env_shop_prod`)).body.items as UptimeMonitor[]
    expect(web.map((m) => m.id)).toEqual(['upm_shop'])
    expect((await call('POST', `${ORG}/services/svc_web/uptime`, { domain_id: 'dom_web_pr42' })).body.error.field).toBe('domain_id')
    expect((await call('POST', `${ORG}/services/svc_web/uptime`, { domain_id: 'dom_web_shop' })).body.error.field).toBe('url')
    const made = await call('POST', `${ORG}/services/svc_web/uptime`, { domain_id: 'dom_web_www' })
    expect(made.status).toBe(201)
    expect(made.body).toMatchObject({ url: 'https://www.harbor-shop.cn/', name: 'web · www.harbor-shop.cn', service_id: 'svc_web', environment_id: 'env_shop_prod' })
  })
})
