import type { NodeStorage, ServiceStorage, StorageCleanupRequest, StorageCleanupResult, SystemStorage } from '@/lib/types'

type Hooks = {
  on: (method: string, pattern: string, handler: (match: RegExpMatchArray, body: any, url: URL) => Response) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  admin: () => boolean
  /** ?storage=stale: the measured node's last refresh failed. */
  flag?: (name: string, fallback: string) => string
}

const GB = 1024 ** 3
const MB = 1024 ** 2

export function installSystemStorageMock({ on, json, err, admin, flag }: Hooks) {
  const orphan = 'berth-org_retired-svc_postgres-env_old-data'
  const tokyo: NodeStorage = {
    node_id: 'node_tokyo1', status: 'ok', refreshing: false, measured_at: '2026-10-29T03:00:00Z', disk_path: '/var/lib/docker',
    disk_total_bytes: 200 * GB, disk_used_bytes: 142 * GB, disk_free_bytes: 58 * GB,
    categories: [
      { kind: 'images_in_use', bytes: 18 * GB, reclaimable_bytes: 0, count: 9 },
      { kind: 'images_unused', bytes: 12 * GB, reclaimable_bytes: 9 * GB, count: 14 },
      { kind: 'images_dangling', bytes: 3 * GB, reclaimable_bytes: 3 * GB, count: 6 },
      { kind: 'build_cache', bytes: 26 * GB, reclaimable_bytes: 21 * GB, count: 2 },
      { kind: 'temp', bytes: 800 * MB, reclaimable_bytes: 600 * MB, count: 3 },
      { kind: 'volumes_service', bytes: 48 * GB, reclaimable_bytes: 0, count: 7 },
      { kind: 'volumes_orphaned', bytes: 5 * GB, reclaimable_bytes: 5 * GB, count: 1 },
      { kind: 'volumes_platform', bytes: 2 * GB, reclaimable_bytes: 0, count: 2 },
      { kind: 'containers', bytes: 1 * GB, reclaimable_bytes: 0, count: 12 },
      { kind: 'container_logs', bytes: 4 * GB, reclaimable_bytes: 2 * GB, count: 12 },
      { kind: 'other', bytes: 22 * GB, reclaimable_bytes: 0, count: 0 },
    ],
    orphan_volumes: [{ name: orphan, size_bytes: 5 * GB, created_at: '2026-09-10T12:00:00Z' }],
    warnings: [],
  }
  const nodes: NodeStorage[] = [
    tokyo,
    { node_id: 'node_tokyo2', status: 'agent_too_old', refreshing: false, error: 'agent does not support storage reports', measured_at: '', disk_path: '', disk_total_bytes: 0, disk_used_bytes: 0, disk_free_bytes: 0, categories: [], orphan_volumes: [], warnings: [] },
    { node_id: 'node_home', status: 'offline', refreshing: false, error: 'node is offline', measured_at: '', disk_path: '', disk_total_bytes: 0, disk_used_bytes: 0, disk_free_bytes: 0, categories: [], orphan_volumes: [], warnings: [] },
  ]
  const row = (r: Partial<ServiceStorage> & Pick<ServiceStorage, 'org_id' | 'service_id'>): ServiceStorage => ({
    nodes: ['node_tokyo1'], image_bytes: 0, volume_bytes: 0, log_bytes: 0, container_bytes: 0, reclaimable_bytes: 0, orphan_volume_bytes: 0, visible: true, deleted: false, ...r,
  })
  const services: ServiceStorage[] = [
    row({ org_id: 'org_harbor', service_id: 'svc_pg', org_name: 'Harbor', service_name: 'postgres', project_id: 'prj_shop', image_bytes: 420 * MB, volume_bytes: 31 * GB, log_bytes: 300 * MB, container_bytes: 20 * MB }),
    row({ org_id: 'org_harbor', service_id: 'svc_web', org_name: 'Harbor', service_name: 'web', project_id: 'prj_shop', image_bytes: 6 * GB, log_bytes: 1200 * MB, container_bytes: 80 * MB, reclaimable_bytes: 4 * GB }),
    row({ org_id: 'org_harbor', service_id: 'svc_api', org_name: 'Harbor', service_name: 'api', project_id: 'prj_shop', image_bytes: 3 * GB, log_bytes: 900 * MB, reclaimable_bytes: 2 * GB }),
    row({ org_id: 'org_retired', service_id: 'svc_postgres', visible: false, volume_bytes: 5 * GB, orphan_volume_bytes: 5 * GB }),
    row({ org_id: 'org_harbor', service_id: 'svc_old1', org_name: 'Harbor', deleted: true, image_bytes: 900 * MB }),
  ]
  const state: SystemStorage = {
    nodes, services, log_days: 30, log_mb: 30, keep_deployments: 3, running: false,
    schedule: { enabled: true, weekdays: [], hour: 3, minute: 0, timezone: 'UTC' },
  }
  const forbidden = () => err(403, 'forbidden', 'Platform admin required')
  const freed = (req: StorageCleanupRequest): StorageCleanupResult => {
    const scoped = services.find((s) => s.org_id === req.org_id && s.service_id === req.service_id)
    const share = (n: number) => scoped ? Math.round(n * (scoped.reclaimable_bytes / (12 * GB))) : n
    return {
      node_id: 'node_tokyo1', status: 'ok', warnings: [],
      images: req.images ? (scoped ? 2 : 20) : 0, image_bytes: req.images ? share(12 * GB) : 0,
      build_cache_bytes: req.build_cache && !scoped ? 21 * GB : 0,
      log_files: req.logs ? 8 : 0, log_bytes: req.logs ? (scoped ? 200 * MB : 2 * GB) : 0,
      temp_dirs: req.temp_dirs && !scoped ? 3 : 0, temp_bytes: req.temp_dirs && !scoped ? 600 * MB : 0,
    }
  }
  on('GET', '/platform/storage', () => {
    if (!admin()) return forbidden()
    if (flag?.('storage', '') === 'stale') return json(200, { ...state, nodes: state.nodes.map((n) => n.node_id === tokyo.node_id ? { ...n, refresh_error: 'storage report request failed' } : n) })
    return json(200, state)
  })
  const cleanup = (dryRun: boolean) => (_m: RegExpMatchArray, body: StorageCleanupRequest & Record<string, unknown>) => {
    if (!admin()) return forbidden()
    const known = ['node_id', 'images', 'build_cache', 'logs', 'temp_dirs', 'org_id', 'service_id']
    const unknown = Object.keys(body ?? {}).find((k) => !known.includes(k))
    if (unknown) return err(422, 'invalid', `invalid cleanup request: json: unknown field "${unknown}"`)
    if (!body?.images && !body?.build_cache && !body?.logs && !body?.temp_dirs) return err(422, 'invalid', 'choose at least one cleanup step', 'images')
    if (body.service_id && (body.build_cache || body.temp_dirs)) return err(422, 'invalid', 'build cache and temporary directories are cleaned up for the whole node', 'build_cache')
    const targets = body.node_id ? nodes.filter((n) => n.node_id === body.node_id) : nodes
    if (!targets.length) return err(404, 'not_found', 'Node not found')
    const results = targets.map((n): StorageCleanupResult => n.status === 'ok' ? freed(body) : {
      node_id: n.node_id, status: n.status, error: n.error, images: 0, image_bytes: 0, build_cache_bytes: 0, log_files: 0, log_bytes: 0, temp_dirs: 0, temp_bytes: 0, warnings: [],
    })
    const total = results.reduce((a, r) => a + r.image_bytes + r.build_cache_bytes + r.log_bytes + r.temp_bytes, 0)
    if (!dryRun) {
      // Freed space leaves the reclaimable categories of the measured node.
      for (const c of tokyo.categories) {
        const step = c.kind.startsWith('images_') ? body.images : c.kind === 'build_cache' ? body.build_cache : c.kind === 'container_logs' ? body.logs : c.kind === 'temp' ? body.temp_dirs : false
        if (step && !body.service_id && (!body.node_id || body.node_id === tokyo.node_id)) { c.bytes -= c.reclaimable_bytes; c.reclaimable_bytes = 0 }
      }
      tokyo.disk_used_bytes -= total
      tokyo.disk_free_bytes += total
    }
    return json(200, { dry_run: dryRun, total_bytes: total, results })
  }
  on('POST', '/platform/storage/cleanup/preview', cleanup(true))
  on('POST', '/platform/storage/cleanup', cleanup(false))
  const volume = (match: RegExpMatchArray) => {
    const node = nodes.find((n) => n.node_id === decodeURIComponent(match[1]!))
    const name = decodeURIComponent(match[2]!)
    return { node, name, entry: node?.orphan_volumes.find((v) => v.name === name) }
  }
  on('POST', '/platform/storage/nodes/:node/volumes/:name/preview', (match) => {
    if (!admin()) return forbidden()
    const { node, name, entry } = volume(match)
    if (!node) return err(404, 'not_found', 'Node not found')
    if (!entry) return err(409, 'conflict', 'the volume is no longer an orphan on this node')
    return json(200, { node_id: node.node_id, name, size_bytes: entry.size_bytes, removed: false, dry_run: true })
  })
  on('DELETE', '/platform/storage/nodes/:node/volumes/:name', (match, body) => {
    if (!admin()) return forbidden()
    const { node, name, entry } = volume(match)
    if (body?.confirm !== name) return err(422, 'invalid', 'confirmation must match the volume name', 'confirm')
    if (!node) return err(404, 'not_found', 'Node not found')
    if (!entry) return err(409, 'conflict', 'the volume is no longer an orphan on this node')
    node.orphan_volumes = node.orphan_volumes.filter((v) => v.name !== name)
    const c = node.categories.find((x) => x.kind === 'volumes_orphaned')
    if (c) { c.bytes = 0; c.reclaimable_bytes = 0; c.count = 0 }
    return json(200, { node_id: node.node_id, name, size_bytes: entry.size_bytes, removed: true, dry_run: false })
  })
}
