import { afterEach, expect, it, vi } from 'vitest'

afterEach(() => { vi.unstubAllGlobals(); vi.resetModules(); vi.restoreAllMocks() })

async function setup(flags = '') {
  vi.stubGlobal('window', {})
  vi.stubGlobal('document', { cookie: '' })
  vi.stubGlobal('location', { origin: 'https://panel.test', search: flags })
  const storage = new Map<string, string>()
  vi.stubGlobal('sessionStorage', { getItem: (key: string) => storage.get(key) ?? null, setItem: (key: string, value: string) => storage.set(key, value) })
  const { mockFetch } = await import('./server')
  return (path: string, method = 'GET', body?: unknown) => mockFetch(`https://panel.test/api/v1${path}`, { method, headers: { 'X-Berth-CSRF': 'mock-csrf' }, ...(body === undefined ? {} : { body: JSON.stringify(body) }) })
}

it('requires exact confirmation and exposes a flat moving report until the node is offline', async () => {
  const request = await setup()
  const path = '/nodes/node_tokyo1'
  expect((await request(`${path}/offline`, 'POST', { confirm: 'tokyo-1 ' })).status).toBe(422)
  const response = await request(`${path}/offline`, 'POST', { confirm: 'tokyo-1' })
  expect(response.status).toBe(200)
  const node = await response.json()
  expect(node.offline_state).toBe('moving')
  expect(node.offline_report).toMatchObject({ node_id: 'node_tokyo1', state: 'moving', items: expect.any(Array) })
  expect(node.offline_report.items.length).toBeGreaterThan(0)
  expect(node.offline_report.items[0]).toMatchObject({ org_id: 'org_harbor', status: 'moving' })
  expect((await request(`${path}/online`, 'POST')).status).toBe(409)
  const later = Date.now() + 7000
  vi.spyOn(Date, 'now').mockReturnValue(later)
  const list = await (await request('/nodes')).json()
  expect(list.items.find((n: { id: string }) => n.id === 'node_tokyo1').offline_report.items[0].status).toBe('moved')
  expect(await (await request(`${path}/online`, 'POST')).json()).toMatchObject({ offline_state: '', cordoned: false })
})

it('seeds actionable failure reports and restricts node controls to admins', async () => {
  let request = await setup('?nodeops=failed')
  const list = await (await request('/nodes')).json()
  expect(list.items.find((n: { id: string }) => n.id === 'node_tokyo2')).toMatchObject({ offline_state: 'failed', offline_report: { items: [{ status: 'failed', reason: expect.any(String) }] } })
  vi.resetModules()
  request = await setup('?admin=0')
  expect((await request('/nodes/panel-backends')).status).toBe(403)
  expect((await request('/nodes/node_tokyo1/offline', 'POST', { confirm: 'tokyo-1' })).status).toBe(403)
})

it('validates standby origins and round trips the saved list', async () => {
  const request = await setup()
  expect((await request('/nodes/panel-backends', 'PUT', { backends: ['http://panel:7000/path'] })).status).toBe(422)
  expect(await (await request('/nodes/panel-backends', 'PUT', { backends: ['https://standby.example.com'] })).json()).toEqual({ backends: ['https://standby.example.com'] })
  expect(await (await request('/nodes/panel-backends')).json()).toEqual({ backends: ['https://standby.example.com'] })
})

it('saves allowlists while disabled, returns TLS metadata and downloads only certificate material', async () => {
  const request = await setup()
  const path = '/orgs/org_harbor/services/svc_pg'
  const saved = await (await request(`${path}/external-access`, 'PUT', { enabled: false, port: 0, allow_cidrs: ['203.0.113.5/32'] })).json()
  expect(saved.connection.external).toMatchObject({ enabled: false, allow_cidrs: ['203.0.113.5/32'], tls_supported: true })
  const enabled = await (await request(`${path}/external-access`, 'PUT', { enabled: true, port: 0, allow_cidrs: ['203.0.113.5/32'] })).json()
  expect(enabled.connection.external).toMatchObject({ tls: true, tls_required: true, tls_expires_at: expect.any(String) })
  expect(enabled.connection.external.url_template).toContain('sslmode=verify-full')
  const ca = await request(`${path}/external-access/ca.pem`)
  expect(ca.status).toBe(200)
  const pem = await ca.text()
  expect(pem).toContain('BEGIN CERTIFICATE')
  expect(pem).not.toContain('PRIVATE KEY')
})
