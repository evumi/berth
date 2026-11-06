// Form and status helpers for org log drains (docs/API.md "Log drains").
import type { LogDrain, LogDrainInput, LogDrainProtocol } from './types'

export const MAX_DRAIN_HEADERS = 16

export type DrainHealth = 'disabled' | 'never' | 'ok' | 'failing'

const ms = (iso?: string) => {
  const t = iso ? Date.parse(iso) : NaN
  return Number.isNaN(t) || t <= 0 ? 0 : t
}

/** The error class is kept after a later success, so only the newer of the two times counts. */
export function drainHealth(d: Pick<LogDrain, 'enabled' | 'status'>): DrainHealth {
  if (!d.enabled) return 'disabled'
  const ok = ms(d.status.last_success_at), bad = ms(d.status.last_error_at)
  if (!ok && !bad) return 'never'
  return bad > ok ? 'failing' : 'ok'
}

/** The latest error, only when it is newer than the latest success. */
export function currentError(d: Pick<LogDrain, 'status'>): string | undefined {
  const ok = ms(d.status.last_success_at), bad = ms(d.status.last_error_at)
  return bad > ok ? d.status.last_error_class || undefined : undefined
}

/** One header row in the form. A saved row keeps its value unless the user replaces it. */
export interface HeaderRow {
  key: string
  name: string
  value: string
  /** Set for a header loaded from the server; its value is never shown, only `last4`. */
  saved?: { last4: string }
  replacing: boolean
}

export interface DrainForm {
  name: string
  protocol: LogDrainProtocol
  endpoint: string
  headers: HeaderRow[]
  allProjects: boolean
  projectIds: string[]
  includeBuildLogs: boolean
  enabled: boolean
}

let rowSeq = 0
export const newRowKey = () => `h${++rowSeq}`

export function formFromDrain(d?: LogDrain): DrainForm {
  return {
    name: d?.name ?? '',
    protocol: d?.protocol ?? 'http',
    endpoint: d?.endpoint ?? '',
    headers: (d?.headers ?? []).map((h) => ({ key: newRowKey(), name: h.name, value: '', saved: { last4: h.last4 }, replacing: false })),
    allProjects: !d || d.project_ids.length === 0,
    projectIds: d?.project_ids ?? [],
    includeBuildLogs: d?.include_build_logs ?? false,
    enabled: d?.enabled ?? true,
  }
}

/** host[:port] of an endpoint, lower-cased; '' when it is not a URL. */
export function endpointOrigin(endpoint: string): string {
  try {
    return new URL(endpoint.trim()).host.toLowerCase()
  } catch {
    return ''
  }
}

/** Saved header values are bound to where they were sent; a new host or protocol needs them again. */
export function originChanged(d: Pick<LogDrain, 'endpoint' | 'protocol'> | undefined, f: Pick<DrainForm, 'endpoint' | 'protocol'>): boolean {
  if (!d) return false
  return d.protocol !== f.protocol || endpointOrigin(d.endpoint) !== endpointOrigin(f.endpoint)
}

/** Rows that keep a saved value although the origin changed (the server would answer 422). */
export function rowsNeedingValue(d: LogDrain | undefined, f: DrainForm): number[] {
  if (!originChanged(d, f)) return []
  return f.headers.flatMap((h, i) => (h.saved && (!h.replacing || !h.value) ? [i] : []))
}

/** The PUT/POST body. A kept saved header goes without `value`, so the server keeps it. */
export function drainBody(f: DrainForm): LogDrainInput {
  return {
    name: f.name.trim(),
    protocol: f.protocol,
    endpoint: f.endpoint.trim(),
    headers: f.headers.map((h) => (h.saved && !h.replacing ? { name: h.name } : { name: h.name.trim(), value: h.value })),
    project_ids: f.allProjects ? [] : f.projectIds,
    include_build_logs: f.includeBuildLogs,
    enabled: f.enabled,
  }
}

export type DrainField =
  | { kind: 'name' | 'protocol' | 'endpoint' | 'headers' | 'project_ids' }
  | { kind: 'header'; index: number; part: 'name' | 'value' }
  | { kind: 'other' }

/** Maps a 422 `field` ("endpoint", "headers[2].value", …) to the form control it belongs to. */
export function drainField(field: string | undefined): DrainField {
  if (!field) return { kind: 'other' }
  const m = /^headers\[(\d+)\]\.(name|value)$/.exec(field)
  if (m) return { kind: 'header', index: Number(m[1]), part: m[2] as 'name' | 'value' }
  if (field === 'name' || field === 'protocol' || field === 'endpoint' || field === 'headers' || field === 'project_ids') return { kind: field }
  return { kind: 'other' }
}
