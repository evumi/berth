import { request } from './api'

// Export and import (docs/API.md "Export and import"). The passphrase lives only in component
// state for the request; exported documents never contain plaintext values.

export type ConflictPolicy = 'skip' | 'overwrite' | 'rename'
export type SourceFormat = 'berth' | 'auto' | 'coolify' | 'dokploy' | 'caprover' | 'vercel' | 'railway' | 'render' | 'fly' | 'heroku' | 'compose'
export type PlanStatus = 'create' | 'update' | 'unchanged' | 'conflict'
export type PlanAction = 'create' | 'update' | 'rename' | 'skip' | 'none'
export type PlanKind = 'project' | 'environment' | 'service' | 'variable' | 'config_file' | 'domain'

export type PlanItem = {
  kind: PlanKind
  project: string
  environment?: string
  service?: string
  name: string
  status: PlanStatus
  action: PlanAction
  target?: string
  id?: string
  changes?: string[]
  /** What a create, rename or overwrite writes: source, image, command, build; copy keys, protection. */
  details?: Record<string, unknown>
  reason?: string
}

export type ImportPlan = {
  dry_run: boolean
  source_format?: string
  conflict: ConflictPolicy
  values: 'none' | 'excluded' | 'encrypted' | 'imported'
  items: PlanItem[]
  summary: { create: number; update: number; unchanged: number; conflict: number; skipped: number }
  warnings: { project?: string; service?: string; message: string }[]
}

export type ExportBody = {
  project_ids?: string[]
  service_ids?: string[]
  include_values?: boolean
  passphrase?: string
}

export type ImportBody = {
  document_text: string
  source_format?: SourceFormat
  project_name?: string
  passphrase?: string
  conflict: ConflictPolicy
}

const o = (org: string) => `/orgs/${encodeURIComponent(org)}`

export const transferApi = {
  // The raw text is saved as is, byte for byte what the panel produced.
  exportOrg: (org: string, body: ExportBody) => request<string>(`${o(org)}/export`, { method: 'POST', body, text: true }),
  importOrg: (org: string, body: ImportBody, dryRun: boolean) =>
    request<ImportPlan>(`${o(org)}/import`, { method: 'POST', body, query: { dry_run: dryRun ? 1 : undefined } }),
}

/** The minimum the panel accepts; the server checks it again. */
export const MIN_PASSPHRASE = 12
export const MAX_DOCUMENT_BYTES = 4 * 1024 * 1024

export function exportFileName(slug: string | undefined): string {
  return `berth-export${slug ? `-${slug}` : ''}.json`
}

/** Saves a document as a file. The document holds names and, at most, sealed values. */
export function saveDocument(text: string, name: string) {
  const blob = new Blob([text], { type: 'application/json' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = name
  document.body.appendChild(a)
  a.click()
  a.remove()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}

/** Whether the document text holds an encrypted secrets block, so the passphrase is asked for. */
export function hasSecrets(text: string): boolean {
  const s = text.trim()
  if (s.startsWith('{')) {
    try {
      const d = JSON.parse(s) as { secrets?: unknown }
      return d.secrets != null
    } catch {
      return false
    }
  }
  return /^secrets:\s*$/m.test(s) || /^secrets:\s*\{/m.test(s)
}

export type PlanGroup = { project: string; items: PlanItem[] }

const kindOrder: Record<PlanKind, number> = { project: 0, environment: 1, service: 2, variable: 3, config_file: 4, domain: 5 }

/** Groups a plan by project, keeping the project row first and the server's order otherwise. */
export function groupPlan(items: PlanItem[]): PlanGroup[] {
  const groups = new Map<string, PlanItem[]>()
  for (const it of items) groups.set(it.project, [...(groups.get(it.project) ?? []), it])
  return [...groups.entries()].map(([project, list]) => ({
    project,
    items: list.map((it, i) => [it, i] as const).sort((a, b) => kindOrder[a[0].kind] - kindOrder[b[0].kind] || a[1] - b[1]).map(([it]) => it),
  }))
}

/** True when applying would write something. */
export function planWrites(plan: ImportPlan): boolean {
  return plan.items.some((it) => it.action === 'create' || it.action === 'update' || it.action === 'rename')
}

/** One line per detail, e.g. `source: {"type":"image","image":"nginx:1"}`; empty values left out. */
export function detailLines(details: Record<string, unknown> | undefined): string[] {
  if (!details) return []
  return Object.entries(details)
    .filter(([, v]) => v !== undefined && v !== null && v !== '' && !(Array.isArray(v) && v.length === 0))
    .map(([k, v]) => `${k}: ${typeof v === 'string' ? v : JSON.stringify(v)}`)
}

export function itemLabel(it: PlanItem): string {
  if (it.kind === 'variable' && it.service) return `${it.service} · ${it.name}`
  if (it.kind === 'config_file' && it.service) return `${it.service} · ${it.name}`
  if (it.kind === 'domain' && it.service) return `${it.name} → ${it.service}`
  return it.name
}
