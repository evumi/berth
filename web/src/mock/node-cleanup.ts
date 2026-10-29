import type { NodeCleanupResult, NodeCleanupSettings, NodeCleanupState } from '@/lib/types'

type Hooks = {
  on: (method: string, pattern: string, handler: (match: RegExpMatchArray, body: any, url: URL) => Response) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  admin: () => boolean
}

export function installNodeCleanupMock({ on, json, err, admin }: Hooks) {
  const base: NodeCleanupResult = {
    node_id: 'node_tokyo1', status: 'ok', started_at: '2026-10-29T03:00:00Z', finished_at: '2026-10-29T03:00:12Z',
    containers_removed: 4, images_removed: 6, image_bytes: 1_610_612_736, build_cache_bytes: 3_221_225_472,
    temp_dirs_removed: 2, temp_bytes: 268_435_456, log_files_removed: 5, log_bytes: 94_371_840,
    orphan_volumes: [{ name: 'berth-org_retired-svc_postgres-env_old-data', size_bytes: 536_870_912, created_at: '2026-09-10T12:00:00Z' }],
    warnings: ['One unused volume needs manual review.'],
  }
  const skipped = (node_id: string, status: NodeCleanupResult['status']): NodeCleanupResult => ({ ...base, node_id, status, containers_removed: 0, images_removed: 0, image_bytes: 0, build_cache_bytes: 0, temp_dirs_removed: 0, temp_bytes: 0, log_files_removed: 0, log_bytes: 0, orphan_volumes: [], warnings: [] })
  const state: NodeCleanupState = {
    settings: { enabled: false, weekdays: [], hour: 3, minute: 0, keep_deployments: 3, build_cache: true, build_cache_keep_gb: 0, stopped_containers: true, temp_dirs: true, log_days: 30, log_mb: 30 },
    running: false, timezone: 'UTC',
    results: [base, skipped('node_tokyo2', 'agent_too_old'), skipped('node_home', 'offline'), { ...skipped('node_sg1', 'failed'), error: 'Build cache cleanup failed. Check the node agent logs.', warnings: ['Temporary directories could not all be removed.'] }],
  }
  let remainingPolls = 0
  const forbidden = () => err(403, 'forbidden', 'Platform admin required')
  on('GET', '/platform/node-cleanup', () => {
    if (!admin()) return forbidden()
    // Deterministic progress without background timers: one running response, then complete.
    if (state.running && remainingPolls-- <= 0) state.running = false
    return json(200, state)
  })
  on('PUT', '/platform/node-cleanup', (_m, body: NodeCleanupSettings) => {
    if (!admin()) return forbidden()
    if (state.running) return err(409, 'conflict', 'Cleanup is running')
    if (!body || !Number.isInteger(body.keep_deployments) || body.keep_deployments < 1 || body.keep_deployments > 20) return err(422, 'invalid', 'Keep 1–20 deployments', 'keep_deployments')
    if (!Array.isArray(body.weekdays) || new Set(body.weekdays).size !== body.weekdays.length || body.weekdays.some((day) => !Number.isInteger(day) || day < 0 || day > 6)) return err(422, 'invalid', 'Invalid weekday', 'weekdays')
    if (!Number.isInteger(body.hour) || body.hour < 0 || body.hour > 23 || !Number.isInteger(body.minute) || body.minute < 0 || body.minute > 59) return err(422, 'invalid', 'Invalid time', 'hour')
    if (!Number.isInteger(body.build_cache_keep_gb) || body.build_cache_keep_gb < 0 || body.build_cache_keep_gb > 1_048_576) return err(422, 'invalid', 'Invalid cache capacity', 'build_cache_keep_gb')
    if (!Number.isInteger(body.log_days) || body.log_days < 1 || body.log_days > 365) return err(422, 'invalid', 'Keep logs 1–365 days', 'log_days')
    if (!Number.isInteger(body.log_mb) || body.log_mb < 1 || body.log_mb > 10240) return err(422, 'invalid', 'Keep 1–10240 MB of logs', 'log_mb')
    state.settings = { ...body, weekdays: [...body.weekdays] }
    return json(200, state)
  })
  on('POST', '/platform/node-cleanup/run', () => {
    if (!admin()) return forbidden()
    if (state.running) return err(409, 'conflict', 'Cleanup is already running')
    state.running = true
    remainingPolls = 1
    return json(202, undefined)
  })
  on('DELETE', '/platform/node-cleanup/nodes/:node/volumes/:name', (match, body) => {
    if (!admin()) return forbidden()
    if (state.running) return err(409, 'conflict', 'Cleanup is running')
    const node = decodeURIComponent(match[1]!)
    const name = decodeURIComponent(match[2]!)
    if (body?.confirm !== name) return err(422, 'invalid', 'Type the exact volume name', 'confirm')
    const result = state.results.find((r) => r.node_id === node)
    if (!result?.orphan_volumes.some((v) => v.name === name)) return err(404, 'not_found', 'Volume not found')
    if (result.status !== 'ok') return err(409, 'conflict', 'Node unavailable')
    result.orphan_volumes = result.orphan_volumes.filter((v) => v.name !== name)
    result.warnings = []
    return json(204, undefined)
  })
}
