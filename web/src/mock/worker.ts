import * as F from './fixtures'
import { enableD2 } from './d2'
import type { Deployment, Service } from '@/lib/types'
import { functionTemplate, sourceOf, validAppPath, validWorkerPath, type WorkerFile, type WorkerGitSource, type WorkerDocument, type WorkerVersion } from '@/lib/worker'
import { blogAppFiles, compactAppFiles } from './worker-app'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Hooks = {
  on: (method: string, pattern: string, handler: Handler) => void
  json: (status: number, body?: unknown) => Response
  err: (status: number, code: string, message: string) => Response
  role: () => string
  flag: (name: string, fallback: string) => string
}

export function installWorkerMock({ on, json, err, role, flag }: Hooks) {
  const documents = new Map<string, WorkerDocument>()
  const versions = new Map<string, WorkerVersion[]>()
  const conflicts = new Set<string>()
  let sequence = 1
  const revision = () => (++sequence).toString(16).padStart(64, '0')
  const now = () => new Date().toISOString()
  /** `app` copies a template's files in (like the panel): no preview environment, no repository. */
  function create(org: string, project: string, source?: WorkerGitSource, database: WorkerDocument['database'] = 'sqlite', app?: WorkerFile[]): WorkerDocument {
    const existing = documents.get(project)
    if (existing) return existing
    const remote = !!(source || app) && database === 'libsql'
    const service: Service = { ...F.services[0]!, id: `svc_functions_${project}`, org_id: org, project_id: project, name: 'functions', slug: 'functions', source: { type: 'worker', ...source }, port: 3000, replicas: 1, stateful: database !== 'none' && !remote, strategy: 'recreate', volumes: database === 'none' || remote ? [] : [{ name: 'data', mount_path: '/data' }], created_at: now() }
    F.services.push(service)
    if (!app && !F.environments.some((e) => e.project_id === project && e.kind === 'preview' && e.name === 'preview' && e.status === 'active')) F.environments.push({ id: `env_functions_${project}`, org_id: org, project_id: project, kind: 'preview', name: 'preview', status: 'active', created_at: now() })
    const doc: WorkerDocument = { mode: app ? 'app' : source ? 'git' : 'inline', service: { ...service, environments: [] }, revision: revision(), files: app ? app.map((f) => ({ ...f })) : [{ path: 'functions/hello.ts', content: functionTemplate }, { path: 'lib/greeting.ts', content: 'export const greeting = "Hello from Berth"\n' }], dependencies: {}, database }
    if (source) { doc.files = []; doc.revision = '' }
    documents.set(project, doc)
    versions.set(project, source ? [] : [{ ...sourceOf(doc), revision: doc.revision, created_at: now() }])
    return doc
  }
  if (['app', 'app-format'].includes(flag('worker', 'off'))) {
    const doc = create('org_harbor', 'prj_shop', undefined, 'libsql', flag('worker', 'off') === 'app-format' ? compactAppFiles : blogAppFiles)
    const production = F.environments.find((e) => e.project_id === 'prj_shop' && e.kind === 'production')!
    F.deployments.unshift({ id: 'dep_functions_app', org_id: 'org_harbor', project_id: 'prj_shop', service_id: doc.service.id, environment_id: production.id, status: 'live', trigger: 'manual', commit_sha: doc.revision, image: 'berth/functions:mock', created_at: now() })
  } else if (flag('worker', 'off') !== 'off') {
    const doc = create('org_harbor', 'prj_shop', flag('worker', 'off') === 'git' ? { repo_url: 'https://github.com/acme/fullstack.git', branch: 'main', subdir: 'apps/web' } : undefined)
    const preview = F.environments.find((e) => e.project_id === 'prj_shop' && e.kind === 'preview' && e.name === 'preview' && e.status === 'active')!
    const scenario = flag('worker', 'off')
    if (scenario === 'format-restore') {
      doc.files[0] = { path: 'functions/hello.ts', content: 'export const GET=()=>({ok:true})' }
      const current = { ...sourceOf(doc), revision: doc.revision, created_at: now() }
      versions.set('prj_shop', [current, { ...sourceOf(current), revision: 'a'.repeat(64), created_at: '2026-10-27T08:00:00Z', files: [{ path: 'functions/hello.ts', content: 'export const GET = () => ({ ok: true })\n' }, ...current.files.slice(1)] }])
    }
    if (scenario.startsWith('compare')) {
      const old: WorkerVersion = { database: 'sqlite', dependencies: {}, revision: 'a'.repeat(64), created_at: '2026-10-27T08:00:00Z', files: [{ path: 'functions/hello.ts', content: 'export const GET = () => ({ message: "published before" })\n' }, { path: 'lib/legacy.js', content: 'export const legacy = true\n' }, { path: 'lib/settings.json', content: '{"enabled":false}\n' }] }
      const published: WorkerVersion = { database: 'sqlite', dependencies: { zod: '^4.0.0' }, revision: 'b'.repeat(64), created_at: '2026-10-27T09:00:00Z', files: [{ path: 'functions/hello.ts', content: 'export const GET = () => ({ message: "published after" })\n' }, { path: 'lib/new.js', content: 'export const added = "new module"\n' }, { path: 'lib/settings.json', content: '{"enabled":true,"retries":2}\n' }] }
      const latest: WorkerVersion = { ...sourceOf(published), revision: 'c'.repeat(64), created_at: '2026-10-27T11:00:00Z', dependencies: { nanoid: '^5.0.0' }, files: [{ path: 'functions/hello.ts', content: 'export const GET = () => ({ message: "saved draft should not appear in published diff" })\n' }, ...published.files.slice(1)] }
      Object.assign(doc, sourceOf(latest), { revision: latest.revision })
      versions.set('prj_shop', [latest, published, ...(scenario === 'compare-missing' ? [] : [old])])
      const deployment = (id: string, revision: string, status: Deployment['status'], created_at: string, environment_id = preview.id): Deployment => ({ id, org_id: 'org_harbor', project_id: 'prj_shop', service_id: doc.service.id, environment_id, status, trigger: 'manual', commit_sha: revision, image: 'berth/functions:mock', created_at })
      const production = F.environments.find((environment) => environment.project_id === 'prj_shop' && environment.kind === 'production')!
      F.deployments.unshift(deployment('dep_worker_target', published.revision, 'live', '2026-10-27T10:00:00Z'), deployment('dep_worker_failed', latest.revision, 'failed', '2026-10-27T09:45:00Z'), deployment('dep_worker_previous', scenario === 'compare-same' ? published.revision : old.revision, 'superseded', '2026-10-27T09:30:00Z'), deployment('dep_worker_other_environment', latest.revision, 'live', '2026-10-27T10:30:00Z', production.id))
      if (scenario === 'compare-many') for (let index = 0; index < 105; index++) F.deployments.push(deployment(`dep_worker_older_${index}`, old.revision, 'superseded', new Date(Date.parse('2026-10-27T09:00:00Z') - index * 60_000).toISOString()))
    } else F.deployments.unshift({ id: 'dep_functions_preview', org_id: 'org_harbor', project_id: 'prj_shop', service_id: doc.service.id, environment_id: preview.id, status: 'live', trigger: 'manual', commit_sha: doc.mode === 'git' ? 'a'.repeat(40) : doc.revision, image: 'berth/functions:mock', created_at: now() })
  }
  if (flag('worker', 'off') === 'archived') {
    const preview = F.environments.find(e => e.project_id === 'prj_shop' && e.name === 'preview')
    if (preview) preview.status = 'archived'
  }
  const base = '/orgs/:org/projects/:project/worker'
  const register = (method: string, suffix: string, handler: (m: RegExpMatchArray, b: any, doc?: WorkerDocument) => Response) => on(method, base + suffix, (m, b) => {
    if (!F.projects.some((p) => p.id === m[2] && p.org_id === m[1])) return err(404, 'not_found', 'Project not found')
    if (method !== 'GET' && role() === 'viewer') return err(403, 'forbidden', 'Member required')
    const doc = documents.get(m[2]!)
    if (!doc && !(method === 'POST' && !suffix)) return err(404, 'not_found', 'Worker not found')
    return handler(m, b, doc)
  })
  register('POST', '', (m, b, existing) => {
    if (existing) return err(409, 'conflict', 'Worker already exists')
    const doc = create(m[1]!, m[2]!, b.source, b.d2 ? 'libsql' : b.database ?? 'none')
    if (b.d2) enableD2(m[2]!, doc.service.id)
    return flag('workercreate', 'ok') === 'fail' ? err(503, 'unavailable', 'Worker creation is unavailable') : json(201, doc)
  })
  register('GET', '', (_m, _b, doc) => json(200, doc))
  register('PUT', '', (m, b, doc) => {
    if (doc!.mode === 'git') return err(403, 'forbidden', 'Git Worker source is read only')
    if ((flag('worker', 'off') === 'conflict' && !conflicts.has(m[2]!)) || b.revision !== doc!.revision) { conflicts.add(m[2]!); doc!.revision = revision(); return err(409, 'conflict', 'Worker changed') }
    const valid = doc!.mode === 'app' ? validAppPath : validWorkerPath
    if (!Array.isArray(b.files) || !b.files.length || b.files.some((f: { path: string }) => !valid(f.path))) return err(422, 'invalid', 'Invalid files')
    if (doc!.mode === 'app' && Object.keys(b.dependencies ?? {}).length) return err(422, 'invalid', "edit package.json to change an app's dependencies")
    const saved = { ...doc!, ...sourceOf(b), revision: revision() }
    documents.set(m[2]!, saved)
    versions.get(m[2]!)!.unshift({ ...sourceOf(saved), revision: saved.revision, created_at: now() })
    return json(200, saved)
  })
  register('GET', '/versions', (m) => json(200, { items: (versions.get(m[2]!) ?? []).slice(0, 5) }))
  register('GET', '/versions/:revision', (m) => { const version = versions.get(m[2]!)?.find((item) => item.revision === m[3]); return version ? json(200, version) : err(404, 'not_found', 'Version not found') })
  register('POST', '/deploy', (m, b, doc) => {
    if (doc!.mode !== 'git' && b.revision !== doc!.revision) return err(409, 'conflict', 'Save the current revision first')
    if (doc!.mode === 'app' && !b.source_deployment_id && !['berth.json', 'package.json'].every((path) => doc!.files.some((f) => f.path === path))) return err(422, 'invalid', 'an app needs berth.json and package.json to publish')
    const env = F.environments.find((e) => e.id === b.environment_id && e.project_id === m[2])
    if (!env) return err(404, 'not_found', 'Environment not found')
    const source = b.source_deployment_id ? F.deployments.find((d) => d.id === b.source_deployment_id && d.service_id === doc!.service.id) : undefined
    if (b.source_deployment_id && !source) return err(404, 'not_found', 'Deployment not found')
    for (const old of F.deployments) if (old.service_id === doc!.service.id && old.environment_id === env.id && old.status === 'live') old.status = 'superseded'
    const deployment: Deployment = { id: `dep_functions_${++sequence}`, org_id: m[1]!, project_id: m[2]!, service_id: doc!.service.id, environment_id: env.id, status: 'live', trigger: 'manual', commit_sha: doc!.mode === 'git' ? source?.commit_sha ?? b.ref ?? 'b'.repeat(40) : doc!.revision, image: source?.image ?? `berth/functions:${doc!.revision}`, created_at: now() }
    F.deployments.unshift(deployment)
    return json(202, deployment)
  })
  register('POST', '/invoke', (_m, b, doc) => {
    if (!F.deployments.some((d) => d.service_id === doc!.service.id && d.environment_id === b.environment_id && d.status === 'live')) return err(409, 'not_ready', 'Publish the Worker first')
    return json(200, { status: 200, duration_ms: 12, truncated: false, body: JSON.stringify({ message: 'Hello from Berth', method: b.method, path: b.path, body: b.body }) })
  })
  return { create }
}
