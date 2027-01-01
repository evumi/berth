import { describe, expect, it } from 'vitest'
import { installSandboxesMock } from './sandboxes'

function setup(opts: { admin?: boolean; role?: string } = {}) {
  type Handler = (match: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
  const routes: { method: string; re: RegExp; handler: Handler }[] = []
  const json = (status: number, body: unknown) =>
    new Response(body === undefined ? null : JSON.stringify(body), { status })
  installSandboxesMock({
    on: (method, path, handler) =>
      routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), handler }),
    json,
    err: (status, code, message, field) => json(status, { error: { code, message, field } }),
    admin: () => opts.admin ?? true,
    role: () => opts.role ?? 'owner',
  })
  const call = async (method: string, path: string, body?: unknown) => {
    const url = new URL(path, 'https://panel.test')
    const route = routes.find((r) => r.method === method && r.re.test(url.pathname))
    if (!route) throw new Error(`no route ${method} ${path}`)
    const res = await route.handler(url.pathname.match(route.re)!, body, url)
    const text = await res.text()
    return { status: res.status, data: text ? JSON.parse(text) : undefined }
  }
  return { call }
}

describe('sandboxes mock API contract', () => {
  it('supports templates, sandbox lifecycle, files, exec, preview ports, snapshots, and platform settings', async () => {
    const { call } = setup()

    const tpls = await call('GET', '/orgs/org_harbor/sandboxes/templates')
    expect(tpls.status).toBe(200)
    expect(tpls.data.items.length).toBeGreaterThanOrEqual(7)

    const created = await call('POST', '/orgs/org_harbor/sandboxes', {
      name: 'unit-test-sbx',
      template: 'python',
      network_mode: 'allowlist',
      egress_allowlist: ['pypi.org'],
      env: { SECRET_TOKEN: 'supersecret1234' },
    })
    expect(created.status).toBe(201)
    expect(created.data.env).toEqual([{ key: 'SECRET_TOKEN', last4: '1234' }])
    const sbxId = created.data.id as string

    const writeRes = await call('PUT', `/orgs/org_harbor/sandboxes/${sbxId}/files`, {
      path: '/home/user/hello.py',
      content: 'print(1)\n',
      encoding: 'utf8',
    })
    expect(writeRes.status).toBe(200)

    const readRes = await call('GET', `/orgs/org_harbor/sandboxes/${sbxId}/files?path=/home/user/hello.py&encoding=utf8`)
    expect(readRes.status).toBe(200)
    expect(readRes.data.content).toBe('print(1)\n')

    const readB64Res = await call('GET', `/orgs/org_harbor/sandboxes/${sbxId}/files?path=/home/user/hello.py&encoding=base64`)
    expect(readB64Res.status).toBe(200)
    expect(readB64Res.data.encoding).toBe('base64')
    expect(Buffer.from(readB64Res.data.content as string, 'base64').toString('utf8')).toBe('print(1)\n')

    const execRes = await call('POST', `/orgs/org_harbor/sandboxes/${sbxId}/exec`, {
      cmd: 'python3 hello.py',
      cwd: '/home/user',
    })
    expect(execRes.status).toBe(200)
    expect(execRes.data.exit_code).toBe(0)

    const portRes = await call('POST', `/orgs/org_harbor/sandboxes/${sbxId}/ports`, {
      container_port: 8000,
      protected: true,
    })
    expect(portRes.status).toBe(201)
    expect(portRes.data.port.container_port).toBe(8000)
    expect(portRes.data.access_token).toBeTruthy()

    const unexposeRes = await call('DELETE', `/orgs/org_harbor/sandboxes/${sbxId}/ports/8000`)
    expect(unexposeRes.status).toBe(204)

    const snapRes = await call('POST', `/orgs/org_harbor/sandboxes/${sbxId}/snapshots`, { name: 'test-snap' })
    expect(snapRes.status).toBe(201)
    const delSnapRes = await call('DELETE', `/orgs/org_harbor/sandboxes/snapshots/${snapRes.data.id}`)
    expect(delSnapRes.status).toBe(204)

    const timeoutRes = await call('PATCH', `/orgs/org_harbor/sandboxes/${sbxId}/timeout`, {
      idle_timeout_seconds: 1200,
    })
    expect(timeoutRes.status).toBe(200)
    expect(timeoutRes.data.idle_timeout_seconds).toBe(1200)

    const killRes = await call('POST', `/orgs/org_harbor/sandboxes/${sbxId}/kill`)
    expect(killRes.status).toBe(200)
    expect(killRes.data.status).toBe('stopped')

    const delRes = await call('DELETE', `/orgs/org_harbor/sandboxes/${sbxId}`)
    expect(delRes.status).toBe(204)

    const settingsPut = await call('PUT', '/platform/sandboxes/settings', {
      allow_standard_runtime: true,
      prepull_templates: ['python'],
      warm_pool: { python: 1 },
    })
    expect(settingsPut.status).toBe(200)
    expect(settingsPut.data.allow_standard_runtime).toBe(true)
    expect(settingsPut.data.warm_pool).toEqual({ python: 1 })
  })

  it('changes the image only for a stopped volume sandbox', async () => {
    const { call } = setup()
    const base = '/orgs/org_harbor/sandboxes'

    const ok = await call('PATCH', `${base}/sbx_bosundemo012345678`, { image: 'ghcr.io/acme/box:2' })
    expect(ok.status).toBe(200)
    expect(ok.data.image).toBe('ghcr.io/acme/box:2')
    expect(ok.data.volume_name).toBe('bsx-vol-bosundemo')

    const tmpfs = await call('PATCH', `${base}/sbx_node029876543210wxyz`, { image: 'node:24-slim' })
    expect(tmpfs.status).toBe(409)

    const created = await call('POST', base, { template: 'bosun-codex' })
    expect(created.data.storage_mode).toBe('volume')
    expect(created.data.startup.argv).toEqual(['/usr/local/bin/bosun', 'daemon'])
    const running = await call('PATCH', `${base}/${created.data.id}`, { image: 'ghcr.io/acme/box:3' })
    expect(running.status).toBe(409)
    await call('DELETE', `${base}/${created.data.id}`)
  })

  it('rejects viewer mutations and non-admin platform settings writes', async () => {
    const viewer = setup({ admin: false, role: 'viewer' })
    const createRes = await viewer.call('POST', '/orgs/org_harbor/sandboxes', { template: 'python' })
    expect(createRes.status).toBe(403)
    const platformRes = await viewer.call('GET', '/platform/sandboxes/settings')
    expect(platformRes.status).toBe(403)
  })
})
