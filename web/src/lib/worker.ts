import { request } from './api'
import type { Deployment, ServiceWithStatus } from './types'
import type { EngineLang } from './highlight/types'

export interface WorkerFile { path: string; content: string }
export interface WorkerSource {
  files: WorkerFile[]
  dependencies: Record<string, string>
  database: 'none' | 'libsql'
}
export interface WorkerGitSource { repo_url: string; branch?: string; subdir?: string; github_repo_id?: number; git_connection_id?: string; git_repo_id?: number }
/** inline: functions/ and lib/ files; git: built from a repository (read only); app: a whole
 * framework project (copied from a template) edited here and built from its berth.json. */
export interface WorkerDocument extends WorkerSource { mode?: 'inline' | 'git' | 'app'; service: ServiceWithStatus; revision: string }
export interface WorkerVersion extends WorkerSource { revision: string; created_at: string }
export type WorkerVersionSummary = Omit<WorkerVersion, 'files'>
export interface WorkerInvocation {
  environment_id: string
  method: string
  path: string
  headers: Record<string, string>
  body: string
}
export interface WorkerResponse { status: number; duration_ms: number; body: string; headers?: Record<string, string>; error?: string; truncated: boolean }

const root = (org: string, project: string) => `/orgs/${encodeURIComponent(org)}/projects/${encodeURIComponent(project)}/worker`
export const workerKeys = {
  document: (org: string, project: string) => ['org', org, 'project', project, 'worker'] as const,
  versions: (org: string, project: string) => ['org', org, 'project', project, 'worker-versions'] as const,
  published: (org: string, project: string, service: string, environment: string) => ['org', org, 'project', project, 'worker-published', service, environment] as const,
}
export const workerApi = {
  get: (org: string, project: string) => request<WorkerDocument>(root(org, project)),
  create: (org: string, project: string, database: WorkerSource['database'] = 'none', source?: WorkerGitSource, d2 = false) => request<WorkerDocument>(root(org, project), { method: 'POST', body: { database, ...(source ? { source } : {}), ...(d2 ? { d2: true } : {}) } }),
  save: (org: string, project: string, body: WorkerSource & { revision: string }) =>
    request<WorkerDocument>(root(org, project), { method: 'PUT', body }),
  deploy: (org: string, project: string, body: { environment_id: string; revision?: string; ref?: string; source_deployment_id?: string; override_reason?: string }) =>
    request<Deployment>(`${root(org, project)}/deploy`, { method: 'POST', body }),
  invoke: (org: string, project: string, body: WorkerInvocation) =>
    request<WorkerResponse>(`${root(org, project)}/invoke`, { method: 'POST', body }),
  versions: (org: string, project: string) => request<{ items: WorkerVersionSummary[] }>(`${root(org, project)}/versions`),
  version: (org: string, project: string, revision: string) => request<WorkerVersion>(`${root(org, project)}/versions/${encodeURIComponent(revision)}`),
}

export function sourceOf(document: WorkerSource): WorkerSource {
  return { files: document.files.map((f) => ({ ...f })), dependencies: { ...document.dependencies }, database: document.database }
}
export function sourceFingerprint(source: WorkerSource): string {
  return JSON.stringify({ files: [...source.files].sort((a, b) => a.path.localeCompare(b.path)), dependencies: Object.entries(source.dependencies).sort(([a], [b]) => a.localeCompare(b)), database: source.database })
}
export function validWorkerPath(path: string): boolean {
  if (path.length > 240 || path.includes('\\')) return false
  if (['__interceptor__.ts', 'events.ts', 'events.js'].includes(path)) return true
  if (!/^(functions|lib)\//.test(path)) return false
  const extension = path.match(/\.(ts|js|json)$/)?.[1]
  if (!extension || (extension === 'json' && !path.startsWith('lib/'))) return false
  const parts = path.replace(/\.(ts|js|json)$/, '').split('/').slice(1)
  const params = new Set<string>()
  for (const [i, part] of parts.entries()) {
    const param = path.startsWith('functions/') ? part.match(/^\[(\.\.\.)?([A-Za-z_][A-Za-z0-9_]*)\]$/) : null
    if (param) {
      // A [...name] catch-all takes the rest of the path, so only the file name can be one.
      if (param[1] && i !== parts.length - 1) return false
      const name = param[2] ?? ''
      if (params.has(name)) return false
      params.add(name)
    } else if (!/^[A-Za-z0-9_-]+$/.test(part)) return false
  }
  return !path.startsWith('functions/__berth/') && !/^functions\/__berth\.[jt]s$/.test(path)
}
/** Mirrors workerbundle.ValidateApp's path rules (internal/workerbundle/app_files.go). */
export function validAppPath(path: string): boolean {
  if (!path || path.length > 240 || path.startsWith('/') || path.startsWith('-') || path.endsWith('/') || /[\\\u0000-\u001f\u007f]/.test(path)) return false
  return path.split('/').every((part) => part !== '' && part !== '.' && part !== '..' && part !== '.berth' && part !== '.git' && part !== 'node_modules')
}
/** The file an app opens with: its build config, else its home route, else anything. */
export function appEntryFile(files: WorkerFile[]): string {
  for (const path of ['berth.json', 'src/routes/index.tsx', 'README.md']) if (files.some((f) => f.path === path)) return path
  return files[0]?.path ?? ''
}
export function fileLanguage(path: string): EngineLang | 'text' {
  path = path.toLowerCase()
  if (/\.(ts|tsx|mts|cts)$/.test(path)) return 'typescript'
  if (/\.(js|jsx|mjs|cjs)$/.test(path)) return 'javascript'
  const other: Record<string, EngineLang> = { json: 'json', jsonc: 'json', css: 'css', sql: 'sql', html: 'html', htm: 'html', svg: 'xml', xml: 'xml', md: 'markdown', markdown: 'markdown', yaml: 'yaml', yml: 'yaml', toml: 'toml', sh: 'bash' }
  return other[path.match(/\.([a-z]+)$/)?.[1] ?? ''] ?? 'text'
}
export function validDependency(name: string, version: string): boolean {
  return name !== '@evumi/berth' && name.length <= 214 && /^(?:@[a-z0-9][a-z0-9._-]*\/)?[a-z0-9][a-z0-9._-]*$/.test(name) && version.length > 0 && version.length <= 128 && version.trim() === version && /^[~^<>=*\dA-Za-z.+| -]+$/.test(version)
}
export interface RequestPair { id: number; key: string; value: string }
export function invocationPath(path: string, query: RequestPair[]): string {
  if (!path.startsWith('/') || path.startsWith('//') || path.includes('\\') || /[\r\n#]/.test(path)) throw new Error('invalid_path')
  const params = new URLSearchParams()
  for (const pair of query) if (pair.key.trim()) params.append(pair.key.trim(), pair.value)
  const suffix = params.toString()
  return path + (suffix ? (path.includes('?') ? '&' : '?') + suffix : '')
}
export function invocationHeaders(headers: RequestPair[]): Record<string, string> {
  const out: Record<string, string> = Object.create(null)
  for (const pair of headers) {
    const key = pair.key.trim()
    if (!key) continue
    if (!/^[!#$%&'*+.^_`|~\dA-Za-z-]+$/.test(key) || /[\r\n]/.test(pair.value)) throw new Error('invalid_header')
    out[key] = pair.value
  }
  return out
}

export const functionTemplate = `import type { FunctionContext } from '@evumi/berth/worker'

export function GET(ctx: FunctionContext) {
  return { message: "Hello from Berth" }
}
`

export function functionPath(file: string): string {
  return '/' + file.replace(/^functions\//, '').replace(/\.[jt]s$/, '').replace(/(^|\/)index$/, '').replace(/\/$/, '').replace(/\[\.\.\.[^\]]+\]$/, '*').replace(/\[([^\]]+)\]/g, ':$1')
}

export const interceptorTemplate = `import type { FunctionContext, Next } from '@evumi/berth/worker'

export default async function interceptor(ctx: FunctionContext, next: Next) {
  const response = await next()
  return response
}
`

/** A hint only: the runtime remains authoritative for exported handlers. */
export function functionMethods(source: string): string[] {
  return [...new Set([...source.matchAll(/export\s+(?:async\s+)?(?:function|const|let)\s+(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\b/g)].map((match) => match[1]!))]
}

/** These states prove the deployment reached live traffic. Preserve the API's deployment order. */
export function workerPublishedDeployments(deployments: Deployment[], service: string, environment: string): Deployment[] {
  const seen = new Set<string>()
  return deployments.filter((deployment) => {
    if (deployment.service_id !== service || deployment.environment_id !== environment || !['live', 'superseded'].includes(deployment.status) || seen.has(deployment.id)) return false
    seen.add(deployment.id)
    return true
  })
}

export function previousWorkerDeployment(deployments: Deployment[], target: string): Deployment | undefined {
  const index = deployments.findIndex((deployment) => deployment.id === target)
  return index < 0 ? undefined : deployments[index + 1]
}

export interface WorkerSourceChange {
  key: string
  path: string
  category: 'file' | 'configuration'
  kind: 'added' | 'deleted' | 'modified'
  before: string
  after: string
  language: EngineLang | 'text'
}

function workerConfiguration(source: WorkerSource): string {
  return JSON.stringify({ database: source.database, dependencies: Object.fromEntries(Object.entries(source.dependencies).sort(([a], [b]) => a.localeCompare(b))) }, null, 2) + '\n'
}

/** `null` is an explicitly chosen empty baseline, never a missing snapshot. */
export function workerSourceChanges(before: WorkerSource | null, after: WorkerSource): WorkerSourceChange[] {
  const oldFiles = new Map(before?.files.map((file) => [file.path, file.content]) ?? [])
  const newFiles = new Map(after.files.map((file) => [file.path, file.content]))
  const changes: WorkerSourceChange[] = []
  for (const path of [...new Set([...oldFiles.keys(), ...newFiles.keys()])].sort((a, b) => a.localeCompare(b))) {
    const oldValue = oldFiles.get(path)
    const newValue = newFiles.get(path)
    if (oldValue === newValue) continue
    changes.push({ key: `file:${path}`, path, category: 'file', kind: oldValue === undefined ? 'added' : newValue === undefined ? 'deleted' : 'modified', before: oldValue ?? '', after: newValue ?? '', language: fileLanguage(path) })
  }
  const oldConfiguration = before ? workerConfiguration(before) : ''
  const newConfiguration = workerConfiguration(after)
  if (oldConfiguration !== newConfiguration) changes.push({ key: 'configuration', path: 'worker.config.json', category: 'configuration', kind: before ? 'modified' : 'added', before: oldConfiguration, after: newConfiguration, language: 'json' })
  return changes
}
