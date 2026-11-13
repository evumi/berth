// Database dump imports for the mock API (docs/API.md "Database imports"): uploads and
// downloads finish over a few polls, detection follows the file name, and an import runs for a
// few seconds with streaming output.
import type { DatabaseImport } from '@/lib/db-import'
import * as F from './fixtures'

type On = (method: string, pattern: string, h: (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>) => void
type Json = (status: number, body: unknown) => Response
type Err = (status: number, code: string, message: string, field?: string) => Response

const FORMATS: Record<string, DatabaseImport['formats']> = {
  postgres: ['pg_plain', 'pg_custom', 'pg_tar'],
  mysql: ['mysql_sql'],
  mongodb: ['mongo_archive'],
}

function detect(name: string, kind: string): Pick<DatabaseImport, 'format' | 'preflight'> {
  const lower = name.toLowerCase()
  const compression = lower.endsWith('.gz') ? 'gzip' : lower.endsWith('.zst') ? 'zstd' : lower.endsWith('.zip') ? 'zip' : 'none'
  const base = lower.replace(/\.(gz|zst|zip)$/, '')
  const format = base.endsWith('.dump') ? 'pg_custom' : base.endsWith('.tar') ? 'pg_tar' : base.endsWith('.archive') ? 'mongo_archive'
    : base.endsWith('.sql') ? (kind === 'mysql' ? 'mysql_sql' : 'pg_plain') : ''
  const server = kind === 'mysql' ? '8.4' : kind === 'mongodb' ? '8.0' : '17'
  const source = kind === 'mysql' ? '8.0.36' : kind === 'mongodb' ? '7.0.4' : base.includes('18') ? '18.1' : '16.4'
  const warnings = [...(format ? [] : ['unknown_format']), ...(source.startsWith('18') ? ['newer_major'] : [])]
  return {
    format: FORMATS[kind]?.includes(format as never) ? format : '',
    preflight: { detected_format: format, compression, source_version: format ? source : undefined, server_version: server,
      database: kind === 'mongodb' ? undefined : 'app', warnings: warnings.length ? warnings : undefined },
  }
}

export function installDbImportMock(on: On, json: Json, err: Err) {
  const imports: DatabaseImport[] = []
  const progress = new Map<string, number>()
  const svc = (id: string) => F.services.find((s) => s.id === id)
  const view = (i: DatabaseImport): DatabaseImport => {
    const p = progress.get(i.id)
    if (i.status === 'downloading') {
      const n = Math.min(i.size_bytes, (p ?? 0) + i.size_bytes / 3)
      progress.set(i.id, n)
      if (n >= i.size_bytes) i.status = 'ready'
    }
    const phase = i.status === 'uploading' ? 'upload' : i.status === 'downloading' ? 'download' : i.status === 'running' ? 'import' : ''
    return { ...i, progress: phase ? { phase, received_bytes: progress.get(i.id) ?? 0, delivered_bytes: progress.get(i.id + ':sent') ?? 0, total_bytes: i.size_bytes } : undefined }
  }
  const find = (m: RegExpMatchArray) => imports.find((i) => i.id === m[3] && i.service_id === m[2])

  on('GET', '/orgs/:org/services/:s/imports', (m) => json(200, { items: imports.filter((i) => i.service_id === m[2]).map(view), next: '' }))
  on('GET', '/orgs/:org/services/:s/imports/:i', (m) => { const i = find(m); return i ? json(200, view(i)) : err(404, 'not_found', 'database import not found') })
  on('POST', '/orgs/:org/services/:s/imports', (m, b) => {
    const s = svc(m[2]!)
    const kind = s?.source.database_kind ?? ''
    if (!s || !FORMATS[kind]) return err(422, 'kind_unsupported', 'imports support PostgreSQL, MySQL and MongoDB databases')
    if (imports.some((i) => i.service_id === s.id && !['succeeded', 'failed', 'canceled'].includes(i.status))) return err(409, 'conflict', 'finish or discard the pending import first')
    let name = String(b?.filename ?? 'dump')
    if (b?.source === 'url') {
      let u: URL
      try { u = new URL(String(b.url)) } catch { return err(422, 'invalid', 'url must be an http(s) URL', 'url') }
      if (/^(localhost|127\.|10\.|192\.168\.|169\.254\.)/.test(u.hostname)) return err(422, 'url_not_allowed', 'the URL resolves to a private, local or reserved address', 'url')
      name = u.pathname.split('/').pop() || 'download'
    }
    const i: DatabaseImport = {
      id: `imp_${Math.random().toString(36).slice(2, 12)}`, service_id: s.id, environment_id: b?.environment_id ?? '', status: b?.source === 'url' ? 'downloading' : 'uploading',
      source: b?.source === 'url' ? 'url' : 'upload', filename: name, size_bytes: b?.source === 'url' ? 48_000_000 : Number(b?.size_bytes ?? 0),
      source_url: b?.source === 'url' ? String(b.url).split(/[?#]/)[0] : undefined, preflight: {}, options: {}, created_by: F.users[0]!.id,
      created_at: new Date().toISOString(), formats: FORMATS[kind]!,
    }
    imports.unshift(i)
    return json(201, view(i))
  })
  on('PUT', '/orgs/:org/services/:s/imports/:i/content', (m, b, url) => {
    const i = find(m)
    if (!i || i.status !== 'uploading') return err(409, 'conflict', 'the import is not waiting for an upload')
    const offset = Number(url.searchParams.get('offset'))
    const have = progress.get(i.id) ?? 0
    if (offset !== have) return err(409, 'upload_offset', `upload offset mismatch: resume at byte ${have}`)
    progress.set(i.id, have + Number(b?.size ?? 0))
    if (have + Number(b?.size ?? 0) >= i.size_bytes) {
      Object.assign(i, { status: 'ready' }, detect(i.filename, svc(i.service_id)?.source.database_kind ?? ''))
    }
    return json(200, view(i))
  })
  on('POST', '/orgs/:org/services/:s/imports/:i/start', (m, b) => {
    const i = find(m)
    if (!i || i.status !== 'ready') return err(409, 'conflict', 'the import is not ready to start')
    const format = b?.format || i.format
    if (!format) return err(422, 'invalid', 'choose the dump format: it was not recognized as one this database imports', 'format')
    Object.assign(i, { status: 'running', format, options: b?.options ?? {}, started_by: F.users[0]!.id, started_at: new Date().toISOString(), log: '',
      backup_id: b?.options?.backup_first ? 'bak_mockimport' : undefined })
    let step = 0
    const tick = setInterval(() => {
      if (i.status !== 'running') return clearInterval(tick)
      step++
      progress.set(i.id + ':sent', Math.min(i.size_bytes, (i.size_bytes / 5) * step))
      i.log += format === 'pg_plain' ? `CREATE TABLE\nCOPY ${step * 1200}\n` : `processing item ${step}\n`
      if (step >= 5) {
        clearInterval(tick)
        Object.assign(i, { status: i.filename.includes('fail') ? 'failed' : 'succeeded', finished_at: new Date().toISOString(), applied_bytes: i.size_bytes,
          error: i.filename.includes('fail') ? 'psql exited with code 3: ERROR:  relation "orders" already exists' : undefined })
      }
    }, 1000)
    return json(202, view(i))
  })
  on('POST', '/orgs/:org/services/:s/imports/:i/cancel', (m) => {
    const i = find(m)
    if (!i || ['succeeded', 'failed', 'canceled'].includes(i.status)) return err(409, 'conflict', 'the import already ended')
    Object.assign(i, { status: 'canceled', finished_at: new Date().toISOString() })
    return json(200, view(i))
  })
}
