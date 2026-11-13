// Database dump imports (docs/API.md "Database imports").
import { ApiError, request } from './api'
import type { List } from './types'

export type ImportStatus = 'uploading' | 'downloading' | 'ready' | 'running' | 'succeeded' | 'failed' | 'canceled'
export type ImportFormat = 'pg_plain' | 'pg_custom' | 'pg_tar' | 'mysql_sql' | 'mongo_archive'

export interface ImportOptions {
  clean?: boolean
  no_owner?: boolean
  no_privileges?: boolean
  schema?: string
  database?: string
  disable_foreign_keys?: boolean
  backup_first?: boolean
}

export interface ImportPreflight {
  detected_format?: string
  compression?: string
  inner_name?: string
  source_version?: string
  server_version?: string
  flavor?: string
  database?: string
  notes?: string[]
  warnings?: string[]
}

export interface DatabaseImport {
  id: string
  service_id: string
  environment_id: string
  status: ImportStatus
  source: 'upload' | 'url'
  filename: string
  source_url?: string
  size_bytes: number
  format?: string
  preflight: ImportPreflight
  options: ImportOptions
  backup_id?: string
  applied_bytes?: number
  error?: string
  log?: string
  created_by?: string
  started_by?: string
  created_at: string
  started_at?: string
  finished_at?: string
  formats: ImportFormat[]
  progress?: { phase: string; received_bytes: number; delivered_bytes: number; total_bytes: number }
}

export interface CreateImport {
  environment_id: string
  source: 'upload' | 'url'
  filename?: string
  size_bytes?: number
  url?: string
  header_name?: string
  /** A secret: sent once, never stored or shown again. */
  header_value?: string
}

const base = (org: string, service: string) => `/orgs/${encodeURIComponent(org)}/services/${encodeURIComponent(service)}/imports`

export const importApi = {
  list: (org: string, service: string) => request<List<DatabaseImport>>(base(org, service), { query: { limit: 20 } }),
  get: (org: string, service: string, imp: string) => request<DatabaseImport>(`${base(org, service)}/${encodeURIComponent(imp)}`),
  create: (org: string, service: string, body: CreateImport) => request<DatabaseImport>(base(org, service), { method: 'POST', body }),
  chunk: (org: string, service: string, imp: string, offset: number, body: Blob, signal?: AbortSignal) =>
    request<DatabaseImport>(`${base(org, service)}/${encodeURIComponent(imp)}/content`, { method: 'PUT', rawBody: body, query: { offset }, signal }),
  start: (org: string, service: string, imp: string, body: { format?: string; options: ImportOptions }) =>
    request<DatabaseImport>(`${base(org, service)}/${encodeURIComponent(imp)}/start`, { method: 'POST', body }),
  cancel: (org: string, service: string, imp: string) =>
    request<DatabaseImport>(`${base(org, service)}/${encodeURIComponent(imp)}/cancel`, { method: 'POST' }),
}

/** Bytes per upload request (the panel accepts up to 16 MiB). */
export const CHUNK_SIZE = 8 << 20

/** The extensions the picker offers; anything else can still be chosen. */
export const ACCEPT = '.sql,.dump,.backup,.tar,.archive,.gz,.zst,.zstd,.zip,.pgsql,.psql'

export function isFinished(s: ImportStatus): boolean {
  return s === 'succeeded' || s === 'failed' || s === 'canceled'
}

/** The byte range of the next chunk, or null when the upload is complete. */
export function nextChunk(offset: number, size: number, chunk = CHUNK_SIZE): [number, number] | null {
  if (offset >= size) return null
  return [offset, Math.min(offset + chunk, size)]
}

/** A resumable import of the same file: still uploading, same name and size. */
export function resumable(list: DatabaseImport[], file: { name: string; size: number }, env: string): DatabaseImport | undefined {
  return list.find((i) => i.status === 'uploading' && i.environment_id === env && i.size_bytes === file.size && i.filename === baseName(file.name))
}

function baseName(name: string): string {
  return name.split(/[\\/]/).pop() ?? name
}

/** 0..1 for a progress bar, or null when there is nothing to measure. */
export function progressRatio(i: DatabaseImport): number | null {
  const p = i.progress
  if (!p || p.total_bytes <= 0) return null
  const done = i.status === 'running' ? p.delivered_bytes : p.received_bytes
  return Math.max(0, Math.min(1, done / p.total_bytes))
}

/**
 * Uploads file from the offset the panel holds. A failed chunk is retried a few times; an
 * offset conflict (another tab, a retried request that did arrive) resumes from the panel's copy.
 */
export async function uploadFile(org: string, service: string, imp: DatabaseImport, file: Blob, onProgress: (sent: number) => void, signal?: AbortSignal): Promise<DatabaseImport> {
  let offset = imp.progress?.received_bytes ?? 0
  let current = imp
  let failures = 0
  for (;;) {
    const range = nextChunk(offset, file.size)
    if (!range) return current
    if (signal?.aborted) throw new DOMException('aborted', 'AbortError')
    try {
      current = await importApi.chunk(org, service, imp.id, range[0], file.slice(range[0], range[1]), signal)
      offset = range[1]
      failures = 0
      onProgress(offset)
    } catch (error) {
      if (signal?.aborted) throw error
      // 409 upload_offset (or the import left the uploading state): read where the panel is.
      const conflict = error instanceof ApiError && error.status === 409
      const transient = !(error instanceof ApiError) || error.status === 0 || error.status >= 500
      if (!conflict && !transient) throw error
      if (++failures > 5) throw error
      if (!conflict) await new Promise((r) => setTimeout(r, Math.min(8000, 500 * 2 ** failures)))
      current = await importApi.get(org, service, imp.id)
      if (current.status !== 'uploading') return current
      offset = current.progress?.received_bytes ?? offset
      onProgress(offset)
    }
  }
}
