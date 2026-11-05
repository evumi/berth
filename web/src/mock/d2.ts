import { capabilityScope } from './capability-scope'
import type { D2View, Service } from '@/lib/types'
import * as F from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Hooks = {
  on: (method: string, pattern: string, handler: Handler) => void
  json: (status: number, body?: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  role: () => string | undefined
  flag: (name: string, fallback: string) => string
}

const ENV_KEYS = ['LIBSQL_URL', 'LIBSQL_AUTH_TOKEN']
const state = new Map<string, { enabled: boolean; bindings: string[] }>()

function d2State(project: string) {
  if (!state.has(project)) state.set(project, { enabled: false, bindings: [] })
  return state.get(project)!
}

/** Like the panel: enabling D2 creates the project's visible "D2" database service once. */
function ensureD2Service(projectId: string) {
  const project = F.projects.find((p) => p.id === projectId)
  if (!project || F.services.some((x) => x.project_id === projectId && x.d2)) return
  const svc: Service = {
    ...F.services[0]!, id: `svc_d2_${projectId}`, org_id: project.org_id, project_id: projectId, name: 'D2', slug: `berth-d2-${projectId.slice(-8)}`, d2: true,
    source: { type: 'database', database_kind: 'libsql', database_version: '0.24', image: 'ghcr.io/tursodatabase/libsql-server:v0.24.33' },
    port: 8080, public: false, replicas: 1, strategy: 'recreate', stateful: true, volumes: [{ name: 'data', mount_path: '/var/lib/sqld' }], command: undefined, created_at: new Date().toISOString(),
  }
  delete svc.volume_overlap
  delete svc.duckdb
  F.services.push(svc)
}

/** Turns D2 on for a project, optionally connecting one of its services. */
export function enableD2(projectId: string, bindServiceId?: string) {
  const s = d2State(projectId)
  s.enabled = true
  ensureD2Service(projectId)
  if (bindServiceId && !s.bindings.includes(bindServiceId)) s.bindings.push(bindServiceId)
}

export function d2Enabled(project: string): boolean {
  return d2State(project).enabled
}

export function installD2Mock({ on, json, err, role, flag }: Hooks) {
  const base = '/orgs/:org/projects/:project/d2'
  const project = (m: RegExpMatchArray) => F.projects.find((p) => p.id === m[2] && p.org_id === m[1])
  const environment = (m: RegExpMatchArray, url: URL) => {
    const p = project(m)
    if (!p) return undefined
    return capabilityScope(p.id, url.searchParams.get('environment'))
  }
  const view = (m: RegExpMatchArray, env: string): D2View => {
    const s = d2State(m[2]!)
    const status = !s.enabled ? 'disabled' : flag('d2', 'ready') === 'provisioning' ? 'provisioning' : flag('d2', 'ready') === 'failed' ? 'failed' : 'ready'
    const bindings = s.bindings.map((id) => ({ service_id: id, service_name: F.services.find((x) => x.id === id)?.name ?? id }))
    return { enabled: s.enabled, status, environment: env, bindings, env_keys: ENV_KEYS }
  }
  const scoped = (m: RegExpMatchArray, url: URL) => {
    const p = project(m)
    if (!p) return err(404, 'not_found', 'project not found')
    const env = environment(m, url)
    if (!env) return err(404, 'not_found', 'environment not found')
    return env
  }

  on('GET', base, (m, _b, url) => {
    const env = scoped(m, url)
    if (env instanceof Response) return env
    return json(200, view(m, env.id))
  })
  on('PUT', base, (m, b, url) => {
    const env = scoped(m, url)
    if (env instanceof Response) return env
    if (role() === 'viewer') return err(403, 'forbidden', 'members only')
    if (typeof b?.enabled !== 'boolean') return err(422, 'invalid', 'enabled is required', 'enabled')
    const s = d2State(m[2]!)
    s.enabled = b.enabled
    if (!b.enabled) s.bindings = []
    else ensureD2Service(m[2]!)
    return json(200, view(m, env.id))
  })
  on('POST', `${base}/bindings`, (m, b, url) => {
    const env = scoped(m, url)
    if (env instanceof Response) return env
    if (role() === 'viewer') return err(403, 'forbidden', 'members only')
    if (!d2State(m[2]!).enabled) return err(404, 'capability_disabled', 'd2 is not enabled for this project')
    const svc = F.services.find((x) => x.id === b?.service_id && x.project_id === m[2] && x.org_id === m[1])
    if (!svc) return err(404, 'not_found', 'service not found')
    if (svc.source.type === 'database') return err(422, 'invalid', 'a database service cannot be connected to D2', 'service_id')
    const s = d2State(m[2]!)
    if (!s.bindings.includes(svc.id)) s.bindings.push(svc.id)
    return json(200, view(m, env.id))
  })
  on('DELETE', `${base}/bindings/:service`, (m, _b, url) => {
    const env = scoped(m, url)
    if (env instanceof Response) return env
    if (role() === 'viewer') return err(403, 'forbidden', 'members only')
    const s = d2State(m[2]!)
    s.bindings = s.bindings.filter((id) => id !== m[3])
    return new Response(null, { status: 204 })
  })
  on('POST', `${base}/data`, (m, b, url) => {
    const env = scoped(m, url)
    if (env instanceof Response) return env
    if (role() === 'viewer') return err(403, 'forbidden', 'Member required')
    if (!d2State(m[2]!).enabled) return err(404, 'capability_disabled', 'd2 is not enabled for this project')
    return json(200, b?.collection
      ? { columns: ['id', 'title'], rows: [['1', 'Example record']], more: false, objects: false }
      : { columns: ['schema', 'name'], rows: [['main', 'posts']], more: false, objects: true })
  })
  on('POST', `${base}/query`, (m, b, url) => {
    const env = scoped(m, url)
    if (env instanceof Response) return env
    if (role() === 'viewer') return err(403, 'forbidden', 'Member required')
    if (!d2State(m[2]!).enabled) return err(404, 'capability_disabled', 'd2 is not enabled for this project')
    const mode = b?.mode ?? 'read'
    if (mode === 'write' && role() !== 'owner') return err(403, 'forbidden', 'Owner required for writes')
    if (mode === 'write' && b?.confirm_write !== true) return err(422, 'confirm_required', 'Write confirmation required', 'confirm_write')
    if (typeof b?.sql !== 'string' || !b.sql.trim()) return err(422, 'invalid', 'SQL must contain 1–32768 bytes', 'sql')
    const sql = b.sql.trim()
    const mutation = /^(insert|update|delete)\b/i.test(sql)
    if (mutation && mode !== 'write') return err(422, 'invalid', 'Writes require confirmed write mode', 'sql')
    const response = json(200, {
      columns: mutation ? [] : ['id', 'title'],
      rows: mutation ? [] : [['1', 'Example record']],
      affected_rows: mutation ? 1 : 0, truncated: false, duration_ms: 4, mode,
    })
    response.headers.set('Cache-Control', 'no-store')
    return response
  })
}
