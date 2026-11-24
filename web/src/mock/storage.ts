import { capabilityScope } from './capability-scope'
import type { Domain } from '@/lib/types'
import type { StorageDomain, StorageObject, StorageView } from '@/lib/storage'
import * as F from './fixtures'
import { installClusterMock, pollCluster, syncCluster } from './storage-cluster'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Hooks = {
  on: (method: string, pattern: string, handler: Handler) => void
  json: (status: number, body?: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  role: () => string | undefined
  flag: (name: string, fallback: string) => string
}
let clusterMode: () => string = () => 'ready'
// ?storageha=read seeds the project's storage with two standbys, one of them serving reads.
let haMode: () => string = () => 'none'
const views = new Map<string, StorageView>()
const objects = new Map<string, StorageObject[]>()
const domains = new Map<string, Domain[]>()
const endpointDomains = new Map<string, StorageDomain[]>()
const defaultEndpoint = 's3.harbor.preview.example.com'
let seq = 0
const now = () => new Date().toISOString()
const rid = (prefix: string) => `${prefix}_storage_${++seq}`

export function storageMockView(project: string, environment = 'env_shop_prod', state = 'ready'): StorageView {
  const key = `${project}/${environment}`
  if (!views.has(key)) {
    const id = `bucket_${environment}`
    const active = project === 'prj_shop' && state !== 'off'
    views.set(key, {
      enabled: active, status: active ? state === 'failed' ? 'failed' : state === 'provisioning' ? 'provisioning' : 'ready' : 'none',
      error: state === 'failed' ? 'The storage node is offline.' : '',
      ownership: 'managed', service_id: active ? 'svc_storage' : '', node_id: active ? 'node_tokyo1' : '', node_name: active ? 'tokyo-1' : '',
      endpoint: active ? `https://${defaultEndpoint}` : '', region: 'us-east-1', default_domain: active ? defaultEndpoint : '', primary_domain: active ? defaultEndpoint : '',
      replica_nodes: [{ id: 'node_tokyo2', name: 'tokyo-2' }, { id: 'node_home', name: 'home-nas' }],
      candidates: [{ service_id: 'svc_vaults3', name: 'vaults3-existing' }],
      buckets: active && environment === 'env_shop_prod' ? [{ id, name: 'uploads', environment_id: environment, public: false, cors: [], created_at: now() }] : [],
      bindings: [], replicas: [], standbys: active && project === 'prj_shop' && haMode() === 'read' ? [
        { node_id: 'node_tokyo2', node_name: 'tokyo-2', status: 'ready', last_sync_at: new Date(Date.now() - 40_000).toISOString(), read: true, read_status: 'ready' },
        { node_id: 'node_home', node_name: 'home-nas', status: 'seeding', read: true, read_status: 'pending' },
      ] : [],
    })
    objects.set(id, [
      { key: 'hello.txt', size: 16, last_modified: now(), content_type: 'text/plain', etag: 'sample-text' },
      { key: 'photo.png', size: 28531, last_modified: now(), content_type: 'image/png', etag: 'sample-image' },
      { key: 'images/中文 + #?.png', size: 1234, last_modified: now(), content_type: 'image/png' },
      ...Array.from({ length: 105 }, (_, i) => ({ key: `reports/report-${String(i + 1).padStart(3, '0')}.txt`, size: i + 1, last_modified: now(), content_type: 'text/plain' })),
    ])
  }
  const view = views.get(key)!
  // The cluster is the project's: every environment's view reflects it.
  syncCluster(view, project, clusterMode())
  return view
}

export function resetStoragePreview(project: string) {
  const v = storageMockView(project, `env_resources_${project}`)
  for (const bucket of v.buckets) objects.set(bucket.id, [])
}

export function installStorageMock({ on, json, err, role, flag }: Hooks) {
  clusterMode = () => flag('cluster', 'ready')
  haMode = () => flag('storageha', 'none')
  const base = '/orgs/:org/projects/:project/storage'
  function view(m: RegExpMatchArray, url: URL): StorageView | Response {
    const project = F.projects.find((p) => p.id === m[2] && p.org_id === m[1])
    const environment = project && capabilityScope(project.id, url.searchParams.get('environment'))?.id
    if (!project || !environment) return err(404, 'not_found', 'Project or environment not found')
    return storageMockView(project.id, environment, flag('storage', 'ready'))
  }
  const register = (method: string, suffix: string, handler: (v: StorageView, m: RegExpMatchArray, b: any, url: URL) => Response) => on(method, base + suffix, (m, b, url) => {
    const v = view(m, url)
    if (v instanceof Response) return v
    if (method !== 'GET' && role() === 'viewer') return err(403, 'forbidden', 'Members only')
    if (suffix && !v.enabled) return err(404, 'capability_disabled', 'Storage is disabled')
    if (suffix && v.status !== 'ready') return err(503, 'unavailable', 'Storage is not ready')
    if (suffix.includes('/buckets/:bucket') && !v.buckets.some((x) => x.id === decodeURIComponent(m[3]!))) return err(404, 'not_found', 'Bucket not found')
    return handler(v, m, b, url)
  })
  // Every read of the view is one poll of a running cluster operation.
  register('GET', '', (v, m) => { pollCluster(m[2]!, clusterMode()); syncCluster(v, m[2]!, clusterMode()); return json(200, v) })
  register('PUT', '', (v, m, b) => {
    if (b.mode === 'attached' && (!b.service_id || !b.access_key || !b.secret_key)) return err(422, 'invalid', 'Administrator credentials are required')
    for (const [key, item] of views) if (key.startsWith(`${m[2]}/`)) Object.assign(item, { enabled: !!b.enabled, status: b.enabled ? 'ready' : 'disabled', ownership: b.mode || item.ownership, service_id: b.service_id || item.service_id || 'svc_storage', node_id: 'node_tokyo1', endpoint: `https://${defaultEndpoint}`, default_domain: defaultEndpoint, primary_domain: defaultEndpoint, error: '' })
    return json(200, v)
  })
  installClusterMock({ on, json, err, role, flag, view })
  register('PUT', '/standbys', (v, m, b) => {
    if (role() !== 'owner') return err(403, 'forbidden', 'Owners only')
    if (!Array.isArray(b.nodes)) return err(422, 'invalid', 'nodes is required', 'nodes')
    if (b.nodes.length > 2 || new Set(b.nodes).size !== b.nodes.length) return err(422, 'invalid', 'Choose at most two different nodes.', 'nodes')
    const nodes = v.replica_nodes ?? []
    if (b.nodes.some((id: string) => !nodes.some((n) => n.id === id))) return err(422, 'invalid', 'Choose online worker nodes other than the primary.', 'nodes')
    if (b.read_nodes !== undefined && (!Array.isArray(b.read_nodes) || b.read_nodes.some((id: string) => !b.nodes.includes(id)))) return err(422, 'invalid', 'Choose read standbys among the standby nodes.', 'read_nodes')
    const standbys = b.nodes.map((id: string) => {
      const s = v.standbys?.find((x) => x.node_id === id) ?? { node_id: id, node_name: nodes.find((n) => n.id === id)?.name, status: 'provisioning' as const }
      if (b.read_nodes === undefined) return s
      const read = b.read_nodes.includes(id)
      return { ...s, read, read_status: read ? (s.status === 'ready' ? 'ready' as const : 'pending' as const) : undefined, read_error: undefined }
    })
    for (const [key, item] of views) if (key.startsWith(`${m[2]}/`)) item.standbys = standbys
    return json(200, v)
  })
  register('POST', '/buckets', (v, _m, b, url) => {
    if (v.buckets.some((x) => x.name === b.name)) return err(409, 'conflict', 'Bucket already registered')
    const bucket = { id: rid('bucket'), name: b.name, environment_id: url.searchParams.get('environment') || 'env_shop_prod', public: false, cors: [], created_at: now() }
    v.buckets.push(bucket); objects.set(bucket.id, [])
    return json(201, bucket)
  })
  register('PATCH', '/buckets/:bucket', (v, m, b) => { const bucket = v.buckets.find((x) => x.id === m[3])!; Object.assign(bucket, b); return json(200, bucket) })
  register('GET', '/buckets/:bucket/objects', (_v, m, _b, url) => {
    const prefix = url.searchParams.get('prefix') || ''
    const matching = (objects.get(m[3]!) || []).filter((o) => o.key.startsWith(prefix) && !(o.key === prefix && o.key.endsWith('/') && o.size === 0)).sort((a, b) => a.key.localeCompare(b.key))
    const folders = [...new Set(matching.filter((o) => o.key.slice(prefix.length).includes('/')).map((o) => prefix + o.key.slice(prefix.length).split('/')[0] + '/'))]
    const direct = matching.filter((o) => !o.key.slice(prefix.length).includes('/'))
    const start = Number(url.searchParams.get('cursor') || 0)
    const limit = Number(url.searchParams.get('limit') || 100)
    return json(200, { items: direct.slice(start, start + limit), prefixes: start ? [] : folders, next: start + limit < direct.length ? String(start + limit) : '' })
  })
  register('PUT', '/buckets/:bucket/objects/content', (_v, m, b) => {
    const list = objects.get(m[3]!) || []
    if (!b?.key) return err(422, 'invalid', 'Object key is required')
    if (!b.overwrite && list.some((object) => object.key === b.key)) return err(409, 'conflict', 'Object already exists')
    if (flag('upload', 'ok') === 'partial' && b.key.includes('fail')) return err(503, 'unavailable', 'Storage unavailable')
    objects.set(m[3]!, [...list.filter((object) => object.key !== b.key), { key: b.key, size: b.size, content_type: b.type, last_modified: now() }])
    return json(204)
  })
  register('POST', '/buckets/:bucket/presign', (_v, m, b) => json(200, { url: `https://storage.mock/${encodeURIComponent(m[3]!)}/${encodeURIComponent(b.key)}`, method: b.method, headers: b.content_type ? { 'Content-Type': b.content_type } : {}, expires_at: new Date(Date.now() + 300_000).toISOString() }))
  register('POST', '/buckets/:bucket/objects/delete', (_v, m, b) => { objects.set(m[3]!, (objects.get(m[3]!) || []).filter((o) => !b.keys.includes(o.key))); return json(204) })
  register('POST', '/bindings', (v, _m, b, url) => {
    if (!v.buckets.some((x) => x.id === b.bucket)) return err(404, 'not_found', 'Bucket not found')
    const binding = { id: rid('binding'), ...b, environment_id: url.searchParams.get('environment') || 'env_shop_prod' }
    v.bindings = v.bindings.filter((x) => x.service_id !== b.service_id); v.bindings.push(binding)
    return json(201, binding)
  })
  register('DELETE', '/bindings/:binding', (v, m) => { v.bindings = v.bindings.filter((x) => x.id !== m[3]); return json(204) })
  const endpointKey = (m: RegExpMatchArray, url: URL) => `${m[1]}/${m[2]}/${url.searchParams.get('environment')}`
  const defaultDomain = (v: StorageView, m: RegExpMatchArray): StorageDomain => ({ id: 'default-s3-domain', org_id: m[1]!, service_id: v.service_id!, environment_id: 'env_shop_prod', hostname: defaultEndpoint, cert_status: 'issued', state: 'certificate_active', generated: false, storage_endpoint: true, is_default: true, is_primary: v.primary_domain === defaultEndpoint, created_at: now() })
  register('GET', '/domains', (v, m, _b, url) => json(200, { items: [defaultDomain(v, m), ...(endpointDomains.get(endpointKey(m, url)) || []).map((d) => ({ ...d, is_primary: v.primary_domain === d.hostname })), ...v.buckets.flatMap((b) => domains.get(b.id) || [])], next: '' }))
  register('POST', '/domains', (v, m, b, url) => {
    if (b.kind === 'endpoint') {
      if (!b.hostname || b.hostname.endsWith('.preview.example.com')) return err(422, 'invalid', 'Use your own hostname outside the platform domain')
      if ([...endpointDomains.values()].flat().some((d) => d.hostname === b.hostname)) return err(409, 'conflict', 'Hostname already in use')
      const domain: StorageDomain = { id: rid('domain'), hostname: b.hostname, org_id: m[1]!, service_id: v.service_id!, environment_id: url.searchParams.get('environment') || 'env_shop_prod', generated: false, storage_endpoint: true, storage_custom: true, is_default: false, is_primary: false, cert_status: 'pending', created_at: now() }
      const key = endpointKey(m, url)
      endpointDomains.set(key, [...(endpointDomains.get(key) || []), domain])
      setTimeout(() => { domain.cert_status = 'issued' }, 1_000)
      return json(201, domain)
    }
    const domain: Domain = { id: rid('domain'), hostname: b.hostname, storage_bucket: v.buckets.find((x) => x.id === b.bucket)?.name, org_id: m[1]!, service_id: v.service_id!, environment_id: url.searchParams.get('environment') || 'env_shop_prod', generated: false, cert_status: 'issued', created_at: now() }
    domains.set(b.bucket, [...(domains.get(b.bucket) || []), domain]); return json(201, domain)
  })
  register('PUT', '/endpoint', (v, m, b, url) => {
    const domain = [defaultDomain(v, m), ...(endpointDomains.get(endpointKey(m, url)) || [])].find((d) => d.id === b.domain_id)
    if (!domain) return err(404, 'not_found', 'Domain not found')
    if (domain.cert_status !== 'issued') return err(422, 'invalid', 'Wait for the certificate')
    v.primary_domain = domain.hostname; v.endpoint = `https://${domain.hostname}`
    return json(200, v)
  })
  register('POST', '/domains/:domain/dns-check', (v, m, _b, url) => {
    const domain = [defaultDomain(v, m), ...(endpointDomains.get(endpointKey(m, url)) || [])].find((d) => d.id === m[3])
    if (!domain) return err(404, 'not_found', 'Domain not found')
    return json(200, { domain: domain.hostname, status: 'ok', resolved: ['203.0.113.10'], expected: [{ ip: '203.0.113.10', node: 'tokyo-1' }], message: 'DNS points to the ingress.' })
  })
  register('DELETE', '/domains/:domain', (v, m, _b, url) => {
    const key = endpointKey(m, url)
    const endpoint = (endpointDomains.get(key) || []).find((d) => d.id === m[3])
    if (m[3] === 'default-s3-domain' || endpoint?.hostname === v.primary_domain) return err(422, 'invalid', 'Cannot remove the default or primary endpoint')
    endpointDomains.set(key, (endpointDomains.get(key) || []).filter((d) => d.id !== m[3]))
    for (const b of v.buckets) domains.set(b.id, (domains.get(b.id) || []).filter((d) => d.id !== m[3]))
    return json(204)
  })
  register('POST', '/replicas', (v, _m, b) => {
    if (b.mode === 'node' && (!b.node_id || b.node_id === v.node_id)) return err(422, 'invalid', 'Choose another online worker')
    const { access_key: _access, secret_key: _secret, ...settings } = b
    const replica = { id: rid('replica'), ...settings, status: 'ready', objects_copied: 0, bytes_copied: 0 }
    v.replicas.push(replica); return json(201, replica)
  })
  register('POST', '/replicas/:replica/sync', (v, m) => { const r = v.replicas.find((x) => x.id === m[3]); if (!r) return err(404, 'not_found', 'Sync target not found'); Object.assign(r, { status: 'ready', last_success_at: now(), objects_copied: 2, bytes_copied: 2048 }); return json(202) })
  register('DELETE', '/replicas/:replica', (v, m) => { v.replicas = v.replicas.filter((x) => x.id !== m[3]); return json(204) })
}
