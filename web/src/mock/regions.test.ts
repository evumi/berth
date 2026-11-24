import { describe, expect, it } from 'vitest'
import { installRegionsMock } from './regions'
import type { PlacementPlan, Service } from '@/lib/types'

function setup(role = 'owner') {
  type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
  const routes: { method: string; re: RegExp; h: Handler }[] = []
  const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status })
  const svc = (p: Partial<Service>) => ({ org_id: 'o', project_id: 'p', replicas: 1, source: { type: 'image', image: 'x' }, deployment_regions: [], ...p }) as Service
  const services = [
    svc({ id: 'web', replicas: 2 }),
    svc({ id: 'blog', stateful: true, volumes: [{ name: 'u', mount_path: '/u' }] }),
    svc({ id: 'pg', replicas: 3, source: { type: 'database', database_kind: 'postgres' } }),
  ]
  const instances = [
    { id: 'w1', service_id: 'web', environment_id: 'prod', node_id: 'node_tokyo1', state: 'healthy' },
    { id: 'w2', service_id: 'web', environment_id: 'prod', node_id: 'node_tokyo2', state: 'healthy' },
    { id: 'b1', service_id: 'blog', environment_id: 'prod', node_id: 'node_sg1', state: 'healthy' },
    { id: 'p1', service_id: 'pg', environment_id: 'prod', node_id: 'node_tokyo1', state: 'healthy' },
    { id: 'p2', service_id: 'pg', environment_id: 'prod', node_id: 'node_tokyo2', state: 'healthy' },
  ]
  const nodes = [
    { id: 'node_tokyo1', name: 'tokyo-1', status: 'online', worker: true, container_engine: 'docker' },
    { id: 'node_tokyo2', name: 'tokyo-2', status: 'online', worker: true, container_engine: 'docker' },
    { id: 'node_home', name: 'home-nas', status: 'online', worker: false, container_engine: 'podman' },
    { id: 'node_sg1', name: 'singapore-1', status: 'offline', worker: true, cordoned: true, container_engine: 'podman' },
  ]
  const valkey = { status: 'ready', node_id: 'node_tokyo1', members: 1 }
  const mock = installRegionsMock({
    on: (method, path, h) => routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), h }),
    json, err: (status, code, message, field) => json(status, { error: { code, message, field } }),
    role: () => role, services: () => services, nodes: () => nodes, instances: () => instances,
    environments: () => [{ id: 'prod', project_id: 'p', name: 'production', kind: 'production' }],
    externalNode: () => undefined, valkey: () => valkey, capView: (p) => ({ project: p, regions: mock.valkeyRegions(p) }),
  })
  const call = async (method: string, path: string, body?: unknown) => {
    const url = new URL(path, 'https://panel.test')
    const r = routes.find((x) => x.method === method && x.re.test(url.pathname))!
    const res = await r.h(url.pathname.match(r.re)!, body, url)
    return { status: res.status, body: await res.json() }
  }
  return { call, mock, services }
}

describe('deployment regions mock contract', () => {
  it('lists hk, sg and us-west with the engines of their nodes; sg has no schedulable worker', async () => {
    const { call } = setup()
    expect((await call('GET', '/orgs/o/regions')).body.items).toEqual([
      { region: 'hk', workers: 1, available: true, engines: ['docker', 'podman'] },
      { region: 'sg', workers: 0, available: false, engines: ['podman'] },
      { region: 'us-west', workers: 1, available: true, engines: ['docker'] },
    ])
  })
  it('placement and check give redeploy, replication, data migration and warnings', async () => {
    const { call } = setup()
    const auto = (await call('GET', '/orgs/o/services/web/placement?environment=prod')).body as PlacementPlan
    expect(auto).toMatchObject({ mode: 'auto', requirement: 'none', replicas: 2 })
    const web = (await call('POST', '/orgs/o/services/web/placement/check', { deployment_regions: ['hk', 'sg', 'us-west'], environment_id: 'prod' })).body as PlacementPlan
    expect(web.requirement).toBe('none')
    expect(web.warnings.map((w) => w.code)).toEqual(['replicas_below_regions', 'region_unschedulable'])
    expect((await call('POST', '/orgs/o/services/web/placement/check', { deployment_regions: ['hk'] })).body.requirement).toBe('redeploy')
    expect((await call('POST', '/orgs/o/services/pg/placement/check', { deployment_regions: ['hk'] })).body.requirement).toBe('replication')
    const blog = (await call('POST', '/orgs/o/services/blog/placement/check', { deployment_regions: ['hk', 'us-west'] })).body as PlacementPlan
    expect(blog.requirement).toBe('data_migration_required')
    expect(blog.conflicts).toMatchObject([{ kind: 'volume', node_name: 'singapore-1', region: 'sg', environment_name: 'production' }])
    expect(blog.volume).toMatchObject({ node_name: 'singapore-1', container_engine: 'podman' })
    expect(blog.warnings.map((w) => w.code)).toContain('volume_single_region')
    expect((await call('POST', '/orgs/o/services/web/placement/check', { deployment_regions: ['mars'] })).status).toBe(422)
  })
  it('matches the API on null lists, warnings and the environment', async () => {
    const { call, mock, services } = setup()
    expect(mock.patch(services[0]!, { deployment_regions: null })).toEqual([])
    expect((await call('POST', '/orgs/o/services/web/placement/check', { deployment_regions: null })).body.mode).toBe('auto')
    const blog = (await call('POST', '/orgs/o/services/blog/placement/check', { deployment_regions: ['hk', 'us-west'] })).body as PlacementPlan
    expect(blog.warnings.map((w) => w.code).slice(0, 2)).toEqual(['volume_single_region', 'replicas_below_regions'])
    expect((await call('GET', '/orgs/o/services/web/placement?environment=elsewhere')).status).toBe(404)
    expect((await call('POST', '/orgs/o/services/web/placement/check', { deployment_regions: [], environment_id: 'elsewhere' })).status).toBe(404)
  })
  it('the PATCH guard answers 409 with conflicts and saves a valid list without duplicates', async () => {
    const { mock, services } = setup()
    const blog = services.find((s) => s.id === 'blog')!
    const res = mock.patch(blog, { deployment_regions: ['hk'] }) as Response
    expect(res.status).toBe(409)
    expect((await res.json()).error).toMatchObject({ code: 'data_migration_required', field: 'deployment_regions', conflicts: [{ kind: 'volume' }] })
    expect(mock.patch(services[0]!, { deployment_regions: ['us-west', 'hk', 'us-west'] })).toEqual(['us-west', 'hk'])
    expect(mock.patch(services[0]!, {})).toBeUndefined()
  })
  it('the project Valkey: owners only, 409 when its one member would be left outside', async () => {
    expect((await setup('member').call('PUT', '/orgs/o/projects/p/capabilities/valkey/regions', { deployment_regions: ['hk'] })).status).toBe(403)
    const { call } = setup()
    expect((await call('PUT', '/orgs/o/projects/p/capabilities/valkey/regions', { deployment_regions: ['us-west'] })).body.error.code).toBe('data_migration_required')
    expect((await call('PUT', '/orgs/o/projects/p/capabilities/valkey/regions', { deployment_regions: ['hk'] })).body).toEqual({ project: 'p', regions: ['hk'] })
  })
})
