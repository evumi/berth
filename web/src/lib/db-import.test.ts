import { afterEach, expect, it, vi } from 'vitest'
import { CHUNK_SIZE, nextChunk, progressRatio, resumable, uploadFile, type DatabaseImport } from './db-import'

afterEach(() => vi.unstubAllGlobals())

const imp = (over: Partial<DatabaseImport> = {}): DatabaseImport => ({
  id: 'imp_1', service_id: 'svc', environment_id: 'env', status: 'uploading', source: 'upload', filename: 'db.sql.gz', size_bytes: 10,
  preflight: {}, options: {}, created_at: '2026-11-13T00:00:00Z', formats: [], ...over,
})

it('cuts the file into chunks', () => {
  expect(nextChunk(0, 10, 4)).toEqual([0, 4])
  expect(nextChunk(8, 10, 4)).toEqual([8, 10])
  expect(nextChunk(10, 10, 4)).toBeNull()
  expect(nextChunk(0, 3 * CHUNK_SIZE)).toEqual([0, CHUNK_SIZE])
})

it('finds an upload to resume only for the same file and environment', () => {
  const list = [imp(), imp({ id: 'imp_2', status: 'ready' })]
  expect(resumable(list, { name: 'C:\\dumps\\db.sql.gz', size: 10 }, 'env')?.id).toBe('imp_1')
  expect(resumable(list, { name: 'db.sql.gz', size: 11 }, 'env')).toBeUndefined()
  expect(resumable(list, { name: 'db.sql.gz', size: 10 }, 'other')).toBeUndefined()
})

it('measures upload and import progress', () => {
  expect(progressRatio(imp({ progress: { phase: 'upload', received_bytes: 5, delivered_bytes: 0, total_bytes: 10 } }))).toBe(0.5)
  expect(progressRatio(imp({ status: 'running', progress: { phase: 'import', received_bytes: 10, delivered_bytes: 10, total_bytes: 10 } }))).toBe(1)
  expect(progressRatio(imp())).toBeNull()
})

it('resumes from the panel copy after an offset conflict', async () => {
  vi.stubGlobal('document', { cookie: '' })
  const calls: string[] = []
  const fetch = vi.fn(async (target: string, init: RequestInit) => {
    const u = new URL(target, 'https://panel.test')
    calls.push(`${init.method} ${u.pathname.split('/').pop()} ${u.searchParams.get('offset') ?? ''}`)
    if (init.method === 'PUT' && u.searchParams.get('offset') === '0') {
      return new Response(JSON.stringify({ error: { code: 'upload_offset', message: 'resume at byte 4' } }), { status: 409 })
    }
    if (init.method === 'GET') return Response.json(imp({ progress: { phase: 'upload', received_bytes: 4, delivered_bytes: 0, total_bytes: 10 } }))
    return Response.json(imp({ status: u.searchParams.get('offset') === '4' ? 'ready' : 'uploading' }))
  })
  vi.stubGlobal('fetch', fetch)
  const sent: number[] = []
  const done = await uploadFile('org', 'svc', imp(), new Blob([new Uint8Array(10)]), (n) => sent.push(n))
  expect(done.status).toBe('ready')
  expect(calls).toEqual(['PUT content 0', 'GET imp_1 ', 'PUT content 4'])
  expect(sent).toEqual([4, 10])
})
