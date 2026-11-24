import { describe, expect, it, vi } from 'vitest'
vi.mock('./api', () => ({ API_BASE: '/api/v1', request: vi.fn(async () => ({ items: null, prefixes: null })) }))
import { request } from './api'
import { canPreviewObject, httpUrl, objectUrl, parentPrefix, prefixBreadcrumbs, parseCors, storageApi, storageKey } from './storage'

const ctx = { org: 'org/tenant', project: 'project +中文', environment: 'preview/42' }
describe('storage tenant and key handling', () => {
  it('encodes identifiers and keeps environment explicit on every operation', async () => {
    await storageApi.objects(ctx, 'bucket/id', '中文 /a?b#c', 'opaque+/=')
    expect(request).toHaveBeenLastCalledWith('/orgs/org%2Ftenant/projects/project%20%2B%E4%B8%AD%E6%96%87/storage/buckets/bucket%2Fid/objects', {
      query: { environment: 'preview/42', prefix: '中文 /a?b#c', cursor: 'opaque+/=', limit: 100 },
    })
    const key = 'folder/中文 + #?%/a//b'
    await storageApi.presign(ctx, 'bucket/id', { key, method: 'GET' })
    expect(request).toHaveBeenLastCalledWith(expect.any(String), { method: 'POST', query: { environment: ctx.environment }, body: { key, method: 'GET' } })
    await storageApi.deleteObjects(ctx, 'bucket/id', [key])
    expect(request).toHaveBeenLastCalledWith(expect.any(String), { method: 'POST', query: { environment: ctx.environment }, body: { keys: [key] } })
  })
  it('uploads raw bytes and creates only same-origin authenticated content URLs', async () => {
    const key = '目录/中文 + #?%.svg'
    const file = new Blob(['<svg />'], { type: 'image/svg+xml' })
    await storageApi.upload(ctx, 'bucket/id', key, file)
    expect(request).toHaveBeenLastCalledWith(expect.stringContaining('/objects/content'), { method: 'PUT', rawBody: file, query: { environment: ctx.environment, key, overwrite: false } })
    const url = new URL(storageApi.contentUrl(ctx, 'bucket/id', key, true), 'https://panel.example.test')
    expect(url.origin).toBe('https://panel.example.test')
    expect(url.searchParams.get('key')).toBe(key)
    expect(url.searchParams.get('environment')).toBe(ctx.environment)
    expect(url.searchParams.get('preview')).toBe('true')
  })
  it('normalizes empty list responses without changing a continuation token', async () => {
    vi.mocked(request).mockResolvedValueOnce({ items: null, prefixes: null, next: 'a+/=' })
    expect(await storageApi.objects(ctx, 'b', '')).toEqual({ items: [], prefixes: [], next: 'a+/=' })
  })
  it('sends read roles only when asked, so choosing standbys never changes them', async () => {
    const standbys = { org: ctx.org, project: ctx.project, environment: '' }
    await storageApi.setStandbys(standbys, ['n1', 'n2'])
    expect(request).toHaveBeenLastCalledWith(expect.stringContaining('/storage/standbys'), { method: 'PUT', body: { nodes: ['n1', 'n2'] } })
    await storageApi.setStandbys(standbys, ['n1', 'n2'], ['n2'])
    expect(request).toHaveBeenLastCalledWith(expect.stringContaining('/storage/standbys'), { method: 'PUT', body: { nodes: ['n1', 'n2'], read_nodes: ['n2'] } })
    await storageApi.setStandbys(standbys, ['n1'], [])
    expect(request).toHaveBeenLastCalledWith(expect.any(String), { method: 'PUT', body: { nodes: ['n1'], read_nodes: [] } })
  })
  it('caches independent environments and tenants separately', () => {
    expect(storageKey(ctx)).not.toEqual(storageKey({ ...ctx, environment: 'production' }))
    expect(storageKey(ctx)).not.toEqual(storageKey({ ...ctx, org: 'other' }))
  })
  it('shows only this bucket download domains and the shared authenticated endpoint', async () => {
    const endpoint = { id: 'api', hostname: 's3.example.com', storage_endpoint: true, generated: false }
    const own = { id: 'own', hostname: 'files.example.com', storage_bucket: 'uploads' }
    vi.mocked(request).mockResolvedValueOnce({ items: [endpoint, own, { id: 'other', storage_bucket: 'private-docs' }], next: '' })
    expect((await storageApi.domains(ctx, 'uploads')).items).toEqual([endpoint, own])
    expect(request).toHaveBeenLastCalledWith('/orgs/org%2Ftenant/projects/project%20%2B%E4%B8%AD%E6%96%87/storage/domains', { query: { environment: ctx.environment } })
    await storageApi.addDomain(ctx, 'bucket/id', 'files.example.com')
    expect(request).toHaveBeenLastCalledWith(expect.any(String), { method: 'POST', query: { environment: ctx.environment }, body: { hostname: 'files.example.com', bucket: 'bucket/id' } })
  })
  it('object download URLs preserve key separators while escaping URL metacharacters', () => {
    expect(objectUrl('https://files.example.com/', 'a//中文 + #?%')).toBe('https://files.example.com/a//%E4%B8%AD%E6%96%87%20%2B%20%23%3F%25')
    expect(parentPrefix('a/b/')).toBe('a/')
    expect(parentPrefix('a/')).toBe('')
  })
  it('keeps authenticated API domains separate from public bucket domains', async () => {
    const endpoint = { id: 'api/custom', storage_endpoint: true, storage_custom: true, is_primary: true }
    vi.mocked(request).mockResolvedValueOnce({ items: [endpoint, { id: 'download', storage_bucket: 'uploads' }], next: '' })
    expect((await storageApi.endpointDomains(ctx)).items).toEqual([endpoint])
    await storageApi.addEndpointDomain(ctx, 's3.example.com')
    expect(request).toHaveBeenLastCalledWith(expect.any(String), { method: 'POST', query: { environment: ctx.environment }, body: { hostname: 's3.example.com', kind: 'endpoint' } })
    await storageApi.setEndpointDomain(ctx, endpoint.id)
    expect(request).toHaveBeenLastCalledWith('/orgs/org%2Ftenant/projects/project%20%2B%E4%B8%AD%E6%96%87/storage/endpoint', { method: 'PUT', query: { environment: ctx.environment }, body: { domain_id: endpoint.id } })
    await storageApi.checkDomainDNS(ctx, endpoint.id)
    expect(request).toHaveBeenLastCalledWith('/orgs/org%2Ftenant/projects/project%20%2B%E4%B8%AD%E6%96%87/storage/domains/api%2Fcustom/dns-check', { method: 'POST', query: { environment: ctx.environment } })
  })
  it('does not embed active HTML or SVG in previews', () => {
    const object = { key: 'file.svg', size: 10, last_modified: '' }
    expect(canPreviewObject({ ...object, content_type: 'image/svg+xml' })).toBe(false)
    expect(canPreviewObject({ ...object, key: 'image.PNG' })).toBe(true)
    expect(canPreviewObject({ ...object, key: 'file.html', content_type: 'text/html' })).toBe(false)
  })
  it.each(['javascript:alert(1)', 'data:text/html,hello', 'https://user:example-secret@example.com/a'])('rejects unsafe signed URL %s', (url) => {
    expect(() => httpUrl(url)).toThrow()
  })
})

describe('CORS editor validation', () => {
  it('preserves explicit headers including ETag and clears through an empty array', () => {
    const policy = [{ AllowedOrigins: ['https://app.example.com', 'http://localhost:3000'], AllowedMethods: ['PUT', 'GET'], AllowedHeaders: ['Content-Type'], ExposeHeaders: ['ETag'], MaxAgeSeconds: 3600 }]
    expect(parseCors(JSON.stringify(policy))).toEqual(policy)
    expect(parseCors('[]')).toEqual([])
  })
  it.each([
    '{}', 'null', '[null]', '[{"AllowedOrigins":["https://app.example.com/path"],"AllowedMethods":["PUT"]}]',
    '[{"AllowedOrigins":["*"],"AllowedMethods":["TRACE"]}]',
    '[{"AllowedOrigins":["*"],"AllowedMethods":["GET"],"ExposeHeaders":"ETag"}]',
    '[{"AllowedOrigins":["*"],"AllowedMethods":["GET"],"MaxAgeSeconds":-1}]',
    '[{"AllowedOrigins":["*"],"AllowedMethods":["GET"],"MaxAgeSeconds":86401}]',
  ])('rejects malformed policy %s', (policy) => expect(parseCors(policy)).toBeUndefined())
})

 it('breadcrumbs preserve leading and repeated separators and partial prefixes', () => {
   expect(prefixBreadcrumbs('a//b/')).toEqual([{ label: 'a', prefix: 'a/' }, { label: 'b', prefix: 'a//b/' }])
   expect(prefixBreadcrumbs('/a/b')).toEqual([{ label: 'a', prefix: '/a/' }, { label: 'b', prefix: '/a/b' }])
   expect(prefixBreadcrumbs('')).toEqual([])
 })
