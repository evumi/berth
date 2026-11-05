import { API_BASE, request } from './api'
import type { Domain, List, PanelDnsCheck } from './types'

export type StorageStatus = 'none' | 'provisioning' | 'ready' | 'failed' | 'disabled'
export type StoragePermission = 'read' | 'write'
export interface StorageCorsRule {
  AllowedOrigins: string[]
  AllowedMethods: string[]
  AllowedHeaders?: string[]
  ExposeHeaders?: string[]
  MaxAgeSeconds?: number
}
export interface StorageBucket {
  id: string
  name: string
  environment_id: string
  public: boolean
  cors: StorageCorsRule[]
  created_at: string
}
export interface StorageBinding {
  locked?: boolean
  status?: string
  id: string
  service_id: string
  bucket: string
  permission: StoragePermission
  environment_id: string
}
export interface StorageReplica {
  id: string
  source_bucket: string
  mode: 'node' | 's3'
  node_id?: string
  endpoint?: string
  region?: string
  bucket?: string
  prefix?: string
  interval_seconds: number
  status: string
  last_success_at?: string
  error?: string
  objects_copied: number
  bytes_copied: number
}
export interface StorageView {
  owner_service_id?: string
  enabled: boolean
  status: StorageStatus
  error?: string
  service_id?: string
  node_id?: string
  node_name?: string
  source_environment_id?: string
  ownership: 'managed' | 'attached'
  endpoint: string
  region: string
  default_domain?: string
  primary_domain?: string
  replica_nodes?: { id: string; name: string }[]
  candidates: { service_id: string; name: string; image?: string }[]
  buckets: StorageBucket[]
  bindings: StorageBinding[]
  replicas: StorageReplica[]
  standbys?: StorageStandby[]
  last_failover?: { at: string; from_node: string; to_node: string }
}
export type StorageStandbyStatus = 'provisioning' | 'seeding' | 'ready' | 'failed' | 'offline' | 'recovering'
export interface StorageStandby {
  node_id: string
  node_name?: string
  status: StorageStandbyStatus
  error?: string
  last_sync_at?: string
}
export interface StorageSetup {
  enabled: boolean
  mode?: 'managed' | 'attached'
  service_id?: string
  access_key?: string
  secret_key?: string
  node_id?: string
}
export interface StorageObject {
  key: string
  size: number
  last_modified: string
  etag?: string
  content_type?: string
}
export interface StorageObjects { items: StorageObject[]; prefixes: string[]; next?: string }
export interface StoragePresign { url: string; method: 'GET' | 'PUT'; headers: Record<string, string>; expires_at: string }
export interface StorageReplicaInput {
  source_bucket: string
  mode: 'node' | 's3'
  node_id?: string
  endpoint?: string
  region?: string
  bucket?: string
  prefix?: string
  access_key?: string
  secret_key?: string
  interval_seconds: number
}
export interface StorageContext { org: string; project: string; environment: string }
export interface StorageDomain extends Domain { is_primary?: boolean; is_default?: boolean }
const enc = encodeURIComponent
const path = (c: StorageContext) => `/orgs/${enc(c.org)}/projects/${enc(c.project)}/storage`
const bucketPath = (c: StorageContext, bucket: string) => `${path(c)}/buckets/${enc(bucket)}`
const query = (c: StorageContext) => ({ environment: c.environment })
export const storageKey = (c: StorageContext) => ['org', c.org, 'project', c.project, 'storage', c.environment] as const
export const storageApi = {
  view: (c: StorageContext) => request<StorageView>(path(c), { query: query(c) }).then((v) => ({ ...v, candidates: v.candidates ?? [], buckets: v.buckets ?? [], bindings: v.bindings ?? [], replicas: v.replicas ?? [] })),
  setup: (c: StorageContext, body: StorageSetup) => request<StorageView>(path(c), { method: 'PUT', body, query: query(c) }),
  createBucket: (c: StorageContext, body: { name: string; existing?: boolean }) => request<StorageBucket>(`${path(c)}/buckets`, { method: 'POST', body, query: query(c) }),
  updateBucket: (c: StorageContext, bucket: string, body: { public?: boolean; cors?: StorageCorsRule[] }) => request<StorageBucket>(bucketPath(c, bucket), { method: 'PATCH', body, query: query(c) }),
  objects: (c: StorageContext, bucket: string, prefix: string, cursor?: string) => request<StorageObjects>(`${bucketPath(c, bucket)}/objects`, { query: { ...query(c), prefix, cursor, limit: 100 } }).then((v) => ({ ...v, items: v.items ?? [], prefixes: v.prefixes ?? [] })),
  presign: (c: StorageContext, bucket: string, body: { key: string; method: 'GET' | 'PUT'; content_type?: string; expires_seconds?: number }) => request<StoragePresign>(`${bucketPath(c, bucket)}/presign`, { method: 'POST', body, query: query(c) }),
  upload: (c: StorageContext, bucket: string, key: string, file: Blob, overwrite = false) => request<void>(`${bucketPath(c, bucket)}/objects/content`, { method: 'PUT', rawBody: file, query: { ...query(c), key, overwrite } }),
  contentUrl: (c: StorageContext, bucket: string, key: string, preview = false) => `${API_BASE}${bucketPath(c, bucket)}/objects/content?${new URLSearchParams({ environment: c.environment, key, preview: String(preview) })}`,
  deleteObjects: (c: StorageContext, bucket: string, keys: string[]) => request<void>(`${bucketPath(c, bucket)}/objects/delete`, { method: 'POST', body: { keys }, query: query(c) }),
  bind: (c: StorageContext, body: { service_id: string; bucket: string; permission: StoragePermission }) => request<StorageBinding>(`${path(c)}/bindings`, { method: 'POST', body, query: query(c) }),
  unbind: (c: StorageContext, binding: string) => request<void>(`${path(c)}/bindings/${enc(binding)}`, { method: 'DELETE', query: query(c) }),
  domains: (c: StorageContext, bucketName: string) => request<List<Domain>>(`${path(c)}/domains`, { query: query(c) }).then((v) => ({ ...v, items: (v.items ?? []).filter((d) => d.storage_endpoint || d.storage_bucket === bucketName) })),
  endpointDomains: (c: StorageContext) => request<List<StorageDomain>>(`${path(c)}/domains`, { query: query(c) }).then((v) => ({ ...v, items: (v.items ?? []).filter((d) => d.storage_endpoint) })),
  addEndpointDomain: (c: StorageContext, hostname: string) => request<StorageDomain>(`${path(c)}/domains`, { method: 'POST', body: { hostname, kind: 'endpoint' }, query: query(c) }),
  setEndpointDomain: (c: StorageContext, domain: string) => request<StorageView>(`${path(c)}/endpoint`, { method: 'PUT', body: { domain_id: domain }, query: query(c) }),
  checkDomainDNS: (c: StorageContext, domain: string) => request<PanelDnsCheck>(`${path(c)}/domains/${enc(domain)}/dns-check`, { method: 'POST', query: query(c) }),
  addDomain: (c: StorageContext, bucket: string, hostname: string) => request<Domain>(`${path(c)}/domains`, { method: 'POST', body: { hostname, bucket }, query: query(c) }),
  removeDomain: (c: StorageContext, domain: string) => request<void>(`${path(c)}/domains/${enc(domain)}`, { method: 'DELETE', query: query(c) }),
  setStandbys: (c: StorageContext, nodes: string[]) => request<StorageView>(`${path(c)}/standbys`, { method: 'PUT', body: { nodes } }),
  addReplica: (c: StorageContext, body: StorageReplicaInput) => request<StorageReplica>(`${path(c)}/replicas`, { method: 'POST', body, query: query(c) }),
  sync: (c: StorageContext, replica: string) => request<void>(`${path(c)}/replicas/${enc(replica)}/sync`, { method: 'POST', query: query(c) }),
  removeReplica: (c: StorageContext, replica: string) => request<void>(`${path(c)}/replicas/${enc(replica)}`, { method: 'DELETE', query: query(c) }),
}

/** Keys are opaque S3 names: never normalize slashes, Unicode, spaces, or URL characters. */
export function objectUrl(origin: string, key: string): string {
  return `${origin.replace(/\/$/, '')}/${key.split('/').map(enc).join('/')}`
}
/** Slice the original key: repeated and leading slashes are significant in S3. */
export function prefixBreadcrumbs(prefix: string): { label: string; prefix: string }[] {
  return Array.from(prefix.matchAll(/[^/]+\/?/g), (match) => ({
    label: match[0].replace(/\/$/, ''),
    prefix: prefix.slice(0, match.index + match[0].length),
  }))
}

export function parentPrefix(prefix: string): string {
  const parts = prefix.replace(/\/$/, '').split('/')
  parts.pop()
  return parts.length ? `${parts.join('/')}/` : ''
}
export function canPreviewObject(obj: StorageObject): boolean {
  return /^image\/(png|jpeg|gif|webp|avif)$/i.test(obj.content_type ?? '') || /\.(png|jpe?g|gif|webp|avif)$/i.test(obj.key)
}
export function httpUrl(value: string): string {
  const url = new URL(value)
  if (!['https:', 'http:'].includes(url.protocol) || url.username || url.password) throw new Error('Invalid storage URL')
  return url.href
}
export function parseCors(value: string): StorageCorsRule[] | undefined {
  try {
    const rules: unknown = JSON.parse(value)
    if (!Array.isArray(rules) || rules.length > 100) return undefined
    const strings = (v: unknown, required = false): v is string[] => Array.isArray(v) && (!required || v.length > 0) && v.every((x) => typeof x === 'string' && x.length > 0)
    for (const r of rules) {
      if (!r || typeof r !== 'object' || !strings(r.AllowedOrigins, true) || !strings(r.AllowedMethods, true)) return undefined
      if (r.AllowedOrigins.some((s: string) => s !== '*' && !/^https?:\/\/[^/\s?#]+$/.test(s))) return undefined
      if (r.AllowedMethods.some((s: string) => !['GET', 'HEAD', 'PUT', 'POST', 'DELETE'].includes(s))) return undefined
      if (r.AllowedHeaders !== undefined && !strings(r.AllowedHeaders)) return undefined
      if (r.ExposeHeaders !== undefined && !strings(r.ExposeHeaders)) return undefined
      if (r.MaxAgeSeconds !== undefined && (!Number.isInteger(r.MaxAgeSeconds) || r.MaxAgeSeconds < 0 || r.MaxAgeSeconds > 86400)) return undefined
      if (Object.keys(r).some((k) => !['AllowedOrigins', 'AllowedMethods', 'AllowedHeaders', 'ExposeHeaders', 'MaxAgeSeconds', 'ID'].includes(k))) return undefined
    }
    return rules
  } catch { return undefined }
}
