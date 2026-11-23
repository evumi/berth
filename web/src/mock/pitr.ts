import type { PitrBase, PitrRestore, PitrRestoreStatus, PitrView } from '@/lib/types'

type Hooks = {
  on: (method: string, pattern: string, handler: (match: RegExpMatchArray, body: any, url: URL) => Response) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  flag: (name: string, fallback: string) => string
  /** The database kind of a service id, or undefined when it is not a database. */
  kindOf: (service: string) => string | undefined
  /** Registers a database service for a finished restore and returns its id. */
  newService: (source: string, name: string) => string
}

const STEPS: PitrRestoreStatus[] = ['preparing', 'deploying', 'replaying', 'finalizing', 'succeeded']
const iso = (ms: number) => new Date(ms).toISOString().replace('.000Z', 'Z')

/**
 * Point-in-time recovery for every PostgreSQL service. `?pitr=off` starts disabled, `?pitr=gap`
 * adds an archive gap, `?pitr=fail` makes restores fail after replaying.
 */
export function installPitrMock({ on, json, err, flag, kindOf, newService }: Hooks) {
  const views = new Map<string, PitrView>()
  const restores = new Map<string, { r: PitrRestore; polls: number; name: string }>()
  let seq = 0

  const seed = (service: string): PitrView => {
    const mode = flag('pitr', 'on')
    const now = Date.now()
    const d = 24 * 3600_000
    const enabled = mode !== 'off'
    const gap = mode === 'gap'
    const start = now - 5 * d
    const ranges = !enabled
      ? []
      : gap
        ? [{ from: iso(start), to: iso(now - 3 * d) }, { from: iso(now - 2 * d), to: iso(now - 20_000) }]
        : [{ from: iso(start), to: iso(now - 20_000) }]
    const base = (id: string, age: number, trigger: PitrBase['trigger']): PitrBase => ({
      id, status: 'succeeded', trigger, size_bytes: 412_000_000, started_at: iso(now - age), finished_at: iso(now - age + 90_000),
      start_lsn: '0/5000028', timeline: 1, server_version: '17.2',
    })
    return {
      service_id: service, environment_id: '', enabled, window_days: 7,
      status: enabled ? 'streaming' : 'disabled', lag_bytes: 32_768, lag_seconds: 4,
      recoverable_until: enabled ? ranges[ranges.length - 1]!.to : null, ranges,
      gaps: gap ? [{ id: 'gap_1', timeline: 1, from_lsn: '0/9000000', to_lsn: '0/9800000', from: iso(now - 3 * d), to: iso(now - 2 * d), reason: 'archiver offline', detected_at: iso(now - 2 * d) }] : [],
      storage_bytes: enabled ? 1_840_000_000 : 0, reported_at: iso(now),
      bases: enabled ? [base('pbk_3', 6 * 3600_000, 'scheduled'), base('pbk_2', 30 * 3600_000, 'manual'), base('pbk_1', 5 * d, 'enable')] : [],
      restores: [],
    }
  }
  const view = (service: string) => {
    let v = views.get(service)
    if (!v) views.set(service, (v = seed(service)))
    return v
  }
  const guard = (service: string) => (kindOf(service) === 'postgres' ? null : err(422, 'pitr_unsupported', 'point-in-time recovery is only available for PostgreSQL databases'))

  on('GET', '/orgs/:org/services/:s/pitr', (m) => guard(m[2]!) ?? json(200, view(m[2]!)))
  on('PUT', '/orgs/:org/services/:s/pitr', (m, body) => {
    const g = guard(m[2]!)
    if (g) return g
    const days = body?.window_days ?? 7
    if (!Number.isInteger(days) || days < 1 || days > 30) return err(422, 'pitr_window', 'window_days must be between 1 and 30')
    const v = view(m[2]!)
    const now = Date.now()
    Object.assign(v, { enabled: true, window_days: days, status: 'starting', ranges: [], recoverable_until: null, bases: [{ id: `pbk_${++seq}`, status: 'running', trigger: 'enable', size_bytes: 0, started_at: iso(now), start_lsn: '0/0', timeline: 1, server_version: '17.2' }] })
    // The first base backup finishes on its own, like the agent would report.
    setTimeout(() => {
      Object.assign(v.bases[0]!, { status: 'succeeded', size_bytes: 52_000_000, finished_at: iso(Date.now()) })
      Object.assign(v, { status: 'streaming', ranges: [{ from: iso(now), to: iso(Date.now()) }], recoverable_until: iso(Date.now()) })
    }, 4000)
    return json(200, v)
  })
  on('DELETE', '/orgs/:org/services/:s/pitr', (m) => {
    const g = guard(m[2]!)
    if (g) return g
    const v = view(m[2]!)
    Object.assign(v, { enabled: false, status: 'disabled' })
    return json(200, v)
  })
  on('POST', '/orgs/:org/services/:s/pitr/base-backups', (m) => {
    const g = guard(m[2]!)
    if (g) return g
    const v = view(m[2]!)
    if (!v.enabled) return err(409, 'conflict', 'point-in-time recovery is not enabled')
    if (v.bases.some((b) => b.status === 'running')) return err(409, 'conflict', 'a base backup is already running')
    const b: PitrBase = { id: `pbk_${++seq}`, status: 'running', trigger: 'manual', size_bytes: 0, started_at: iso(Date.now()), start_lsn: '0/A000028', timeline: 1, server_version: '17.2' }
    v.bases.unshift(b)
    setTimeout(() => Object.assign(b, { status: 'succeeded', size_bytes: 415_000_000, finished_at: iso(Date.now()) }), 4000)
    return json(201, b)
  })
  on('POST', '/orgs/:org/services/:s/pitr/restore', (m, body) => {
    const g = guard(m[2]!)
    if (g) return g
    const v = view(m[2]!)
    const at = Date.parse(body?.target_time ?? '')
    if (!Number.isFinite(at)) return err(422, 'invalid', 'target_time must be RFC 3339', 'target_time')
    if (!v.ranges.some((r) => at >= Date.parse(r.from) && at <= Date.parse(r.to)))
      return err(422, 'pitr_out_of_range', `target_time is outside the recoverable ranges: ${v.ranges.map((r) => `${r.from} to ${r.to}`).join(', ')}`)
    if ([...restores.values()].some((x) => x.r.source_service_id === m[2] && !['succeeded', 'failed'].includes(x.r.status))) return err(409, 'conflict', 'a restore of this database is already running')
    const r: PitrRestore = { id: `prs_${++seq}`, source_service_id: m[2]!, new_service_id: '', target_time: iso(at), status: 'preparing', replayed_until: null, created_at: iso(Date.now()), finished_at: null }
    restores.set(r.id, { r, polls: 0, name: String(body?.name ?? '').trim() })
    v.restores.unshift(r)
    return json(202, r)
  })
  on('GET', '/orgs/:org/services/:s/pitr/restores/:r', (m) => {
    const x = restores.get(m[3]!)
    if (!x || x.r.source_service_id !== m[2]) return err(404, 'not_found', 'restore not found')
    // One step per poll keeps the progress deterministic without timers.
    const i = Math.min(++x.polls, STEPS.length - 1)
    const fail = flag('pitr', 'on') === 'fail' && i >= 3
    if (!['succeeded', 'failed'].includes(x.r.status)) {
      x.r.status = fail ? 'failed' : STEPS[i]!
      if (x.r.status === 'replaying') x.r.replayed_until = iso(Date.parse(x.r.target_time) - 600_000)
      if (fail) x.r.error = 'recovery stopped: WAL segment 000000010000000000000009 is missing from the archive'
      if (x.r.status === 'succeeded') {
        x.r.new_service_id = newService(m[2]!, x.name || 'restore')
        x.r.replayed_until = x.r.target_time
      }
      if (x.r.status === 'succeeded' || x.r.status === 'failed') x.r.finished_at = iso(Date.now())
    }
    return json(200, x.r)
  })
}
