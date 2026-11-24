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
  /** Online workers (other than the primary's node) a standby or cluster member may use. `region` is '' for an unlabeled node and absent on panels that do not report it. */
  replica_nodes?: { id: string; name: string; region?: string }[]
  candidates: { service_id: string; name: string; image?: string }[]
  buckets: StorageBucket[]
  bindings: StorageBinding[]
  replicas: StorageReplica[]
  standbys?: StorageStandby[]
  last_failover?: { at: string; from_node: string; to_node: string }
  /** Set when the storage is a Raft cluster of VaultS3 members, or while a migration builds one beside it (`cluster.migration`). */
  cluster?: StorageCluster
  /** The storage the last switch retired, kept for a rollback. */
  archive?: StorageArchive
  /** Online workers a migration into a cluster may use, the current storage's node included. `region` is '' for an unlabeled node. Listed for single-node storage only. */
  migration_nodes?: { id: string; name: string; region: string }[]
  /** Public bucket domains with the edge cache's counters; empty without one. */
  edge_hosts?: StorageEdgeHost[]
}
export type StorageClusterState = 'forming' | 'ready' | 'degraded' | 'no_quorum'
export type StorageClusterMemberStatus = 'provisioning' | 'joining' | 'ready' | 'degraded' | 'offline' | 'leaving' | 'failed'
export type StorageClusterOperationKind = 'form' | 'add' | 'remove' | 'replace' | 'reconfigure' | 'repair' | 'migrate'
export interface StorageClusterMember {
  service_id: string
  node_id: string
  node_name?: string
  region?: string
  status: StorageClusterMemberStatus
  error?: string
  /** Holds the storage domains. */
  head?: boolean
  leader?: boolean
  joined_at?: string
  /** Votes in the Raft configuration. */
  voter?: boolean
  /** What the member's data directories occupy, and its filesystem; absent until measured. */
  used_bytes?: number
  disk_total_bytes?: number
  disk_free_bytes?: number
  /** This member's share of the application gateways' work (cumulative since the agents started). */
  gateway?: StorageMemberGateway
}
export interface StorageMemberGateway {
  picks: number
  dial_failures: number
  /** Lowest /ready latency a gateway measured; 0 before the first probe. */
  probe_ms: number
  /** Every gateway that probes it says it is down. */
  down?: boolean
}
export interface StorageClusterOperation {
  kind: StorageClusterOperationKind
  /** starting, joining, repairing, drain, leave, removing, delete, restarting. */
  step: string
  /** The member service a remove or replace is about. */
  target?: string
  started_at: string
  error?: string
}
export interface StorageClusterRepair {
  scanned: number
  repaired: number
  undecidable: number
  unrecoverable: number
  bytes_copied: number
  last_run?: string
  running: boolean
}
export interface StorageCluster {
  state: StorageClusterState
  replicas: number
  allow_stretch: boolean
  voters: number
  live: number
  quorum: number
  leader?: string
  members: StorageClusterMember[]
  operation?: StorageClusterOperation
  last_error?: string
  repair?: StorageClusterRepair
  /** The last capacity reading (every 30 s or so): objects, bytes held by all members, and their ratio. */
  object_bytes?: number
  stored_bytes?: number
  amplification?: number
  observed_at?: string
  /** Client connections open on the gateways of the nodes that report. */
  gateway?: { connections: number; nodes: number }
  migration?: StorageTransfer
}
export type StorageTransferStep = 'forming' | 'copying' | 'diffing' | 'final'
/** A copy between two storages in progress: a migration into a cluster, or a rollback to the archive. */
export interface StorageTransfer {
  step: StorageTransferStep
  /** Pass 1 copies everything, later passes what changed. */
  pass: number
  /** Totals over every pass. */
  objects_copied: number
  bytes_copied: number
  /** The running pass: what it has copied so far and what it has listed. */
  pass_objects_copied: number
  pass_bytes_copied: number
  objects_scanned: number
  bytes_scanned: number
  /** The pass before it. */
  last_pass_objects: number
  last_pass_bytes: number
  /** Bound applications that restart at the switch. */
  apps: number
  failed: boolean
  error?: string
  started_at: string
}
export type StorageArchiveStatus = 'finishing' | 'ready' | 'rolling_back'
export interface StorageArchive {
  /** What the archive holds: a single source with standbys, or a cluster. */
  kind: 'single' | 'cluster'
  status: StorageArchiveStatus
  since: string
  expires_at: string
  nodes: string[]
  members: number
  standbys: number
  rollback?: StorageTransfer
  error?: string
}
/** A public bucket domain as the ingress edge serves it. */
export interface StorageEdgeHost {
  host: string
  bucket: string
  hits: number
  misses: number
  /** hits / (hits + misses); null before the first request. */
  hit_ratio: number | null
  bytes: number
  entries: number
  /** Ingress nodes that report the host. */
  nodes: number
}
export interface StorageClusterInput { nodes: string[]; replicas?: number; allow_stretch?: boolean }
export type StorageStandbyStatus = 'provisioning' | 'seeding' | 'ready' | 'failed' | 'offline' | 'recovering'
/** Where a read standby stands: pending until it is ready and every binding's read key on it works. */
export type StorageReadStatus = 'pending' | 'ready' | 'failed'
export interface StorageStandby {
  node_id: string
  node_name?: string
  status: StorageStandbyStatus
  error?: string
  last_sync_at?: string
  /** The owner's choice that this standby serves reads for applications near it. */
  read?: boolean
  read_status?: StorageReadStatus
  read_error?: string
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
  /** read_nodes (a subset of nodes) sets the read roles; omitted, every standby keeps its role. */
  setStandbys: (c: StorageContext, nodes: string[], readNodes?: string[]) => request<StorageView>(`${path(c)}/standbys`, { method: 'PUT', body: readNodes ? { nodes, read_nodes: readNodes } : { nodes } }),
  // The cluster belongs to the project, not to an environment: none of these send ?environment.
  setCluster: (c: StorageContext, body: StorageClusterInput) => request<StorageView>(`${path(c)}/cluster`, { method: 'PUT', body }),
  removeClusterMember: (c: StorageContext, member: string) => request<void>(`${path(c)}/cluster/members/${enc(member)}/remove`, { method: 'POST' }),
  replaceClusterMember: (c: StorageContext, member: string, nodeId?: string) => request<void>(`${path(c)}/cluster/members/${enc(member)}/replace`, { method: 'POST', body: nodeId ? { node_id: nodeId } : {} }),
  // Migrating single-node storage into a cluster (owners). Calling migrate on a failed migration retries it.
  migrate: (c: StorageContext, body: StorageClusterInput) => request<StorageView>(`${path(c)}/cluster/migrate`, { method: 'POST', body }),
  retryMigration: (c: StorageContext) => request<StorageView>(`${path(c)}/cluster/migrate`, { method: 'POST' }),
  cancelMigration: (c: StorageContext) => request<StorageView>(`${path(c)}/cluster/migrate/cancel`, { method: 'POST' }),
  rollbackArchive: (c: StorageContext, confirm: string) => request<StorageView>(`${path(c)}/archive/rollback`, { method: 'POST', body: { confirm } }),
  deleteArchive: (c: StorageContext, confirm: string) => request<StorageView>(`${path(c)}/archive`, { method: 'DELETE', body: { confirm } }),
  repairCluster: (c: StorageContext) => request<void>(`${path(c)}/cluster/repair`, { method: 'POST' }),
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
