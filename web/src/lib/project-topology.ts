import { pickLang, type Lang } from '@/i18n'
import type { OTelOverviewItem, OTelServiceMapEdge } from './otel'
import type { StorageView } from './storage'
import {
  sharedVolumeOwnerName,
  type CronJob,
  type D2View,
  type DatabaseView,
  type InferredServiceReference,
  type ProjectCapabilities,
  type Queue,
  type ServiceDependency,
  type ServiceEnvStatus,
  type ServiceWithStatus,
  type SharedDatabase,
} from './types'
import { safeHttpUrl } from './utils'

export type CanvasNodeKind =
  | 'domain'
  | 'app'
  | 'worker'
  | 'compose'
  | 'static'
  | 'database'
  | 'shared_database'
  | 'd2'
  | 'storage'
  | 'valkey'
  | 'cron'

export type CanvasEdgeKind =
  | 'domain'
  | 'db_link'
  | 'service_dep'
  | 'static_proxy'
  | 'static_state'
  | 'env_ref'
  | 'otel_trace'
  | 'storage_binding'
  | 'd2_binding'
  | 'cron_target'
  | 'queue_consumer'

export type CanvasRuntimeState =
  | 'running'
  | 'building'
  | 'awaiting_approval'
  | 'failed'
  | 'degraded'
  | 'paused'
  | 'idle'

export interface ProjectCanvasNode {
  id: string
  kind: CanvasNodeKind
  name: string
  subtitle: string
  /** Underlying Berth service when this node maps to a real project service. */
  service?: ServiceWithStatus
  /** Active environment status for the selected project environment. */
  envStatus?: ServiceEnvStatus
  /** Database metadata when fetched via GET /services/{id}/links. */
  dbView?: DatabaseView
  /** Cross-project shared database metadata when kind === 'shared_database'. */
  sharedDb?: SharedDatabase
  /** Public domain URL (https://...) for domain pills and public services. */
  publicUrl?: string
  /** Bare hostname label without protocol (e.g. "acme.com"). */
  domainHost?: string
  /** Internal service hostname inside the project network. */
  internalHost?: string
  /** For domain pills, the service node id it routes into. */
  targetServiceId?: string
  /** Runtime health summary. */
  runtimeState: CanvasRuntimeState
  /** Ready / configured replicas count. */
  replicas: number
  readyInstances: number
  /** ISO timestamp of the latest deploy/build update (used for live elapsed timer while building). */
  updatedAt?: string
  /** Primary volume summary pill (e.g. "pg-data · 18 GB"). */
  volumeLabel?: string
  /** Scheduled backup summary (e.g. "backup daily 02:00"). */
  backupSummary?: string
  /** Capability route slug for platform capability nodes. */
  capRoute?: 'storage' | 'kv' | 'queues' | 'cron' | 'd2'
  /** Optional extra metadata shown inside capability drawers. */
  capMeta?: {
    buckets?: number
    bindings?: number
    jobs?: number
    queues?: number
    memoryMB?: number
    status?: string
    features?: string[]
  }
  /** Column tier: 0 = domains, 1 = compute/apps, 2 = databases & capabilities. */
  tier: 0 | 1 | 2
  /** Optional OTel 1h traffic stats when available. */
  otel?: {
    active: boolean
    requests1h: number
    errorRate1h: number
    p95Ms1h: number
  }
}

export interface ProjectCanvasEdge {
  id: string
  source: string
  target: string
  kind: CanvasEdgeKind
  label: string
  /** True when the edge should render with animated flow dashes (live OTel traffic or active build). */
  animated: boolean
  /** True when traffic error rate is elevated (>= 2%). */
  errored?: boolean
  /** True when this edge represents an explicit removable database or D2 link. */
  removable?: boolean
  /** Database service ID for removable db_link edges. */
  dbId?: string
  /** Consumer app service ID for removable db_link / d2_binding / service_dep edges. */
  consumerServiceId?: string
  /** Target service ID for removable service_dep edges. */
  targetServiceId?: string
  /** Environment variable keys that reference this target (when auto-discovered). */
  viaKeys?: string[]
  /** How env_ref matched the target service. */
  matchKind?: InferredServiceReference['match_kind']
  /** OTel telemetry metrics when kind === 'otel_trace'. */
  calls?: number
  avgMs?: number
  errorRate?: number
}

export interface ProjectTopologyInput {
  services: ServiceWithStatus[]
  environmentId?: string
  locale?: Lang
  dbLinks?: Record<string, DatabaseView | undefined>
  sharedDatabases?: SharedDatabase[]
  declaredDependencies?: ServiceDependency[]
  inferredReferences?: InferredServiceReference[]
  capabilities?: ProjectCapabilities
  storageView?: StorageView
  d2View?: D2View
  cronJobs?: CronJob[]
  queues?: Queue[]
  alarmConsumerServiceId?: string
  otelEdges?: OTelServiceMapEdge[]
  otelOverview?: OTelOverviewItem[]
}

export interface ProjectTopology {
  nodes: ProjectCanvasNode[]
  nodeMap: Map<string, ProjectCanvasNode>
  edges: ProjectCanvasEdge[]
  serviceCount: number
  linkCount: number
  otelEdgeCount: number
}

export interface NodeBox {
  x: number
  y: number
  w: number
  h: number
}

export interface CanvasLayoutResult {
  stageW: number
  stageH: number
  boxes: Map<string, NodeBox>
}

export const DOMAIN_CARD_W = 168
export const DOMAIN_CARD_H = 42
export const SERVICE_CARD_W = 264
export const SERVICE_CARD_H = 114
export const SERVICE_CARD_TALL_H = 140

const ACTIVE_BUILD_STATUSES = new Set([
  'queued',
  'building',
  'starting',
  'staging',
  'switching',
  'dispatching',
  'waiting_runner',
  'artifact_ready',
])

const DB_KIND_LABELS: Record<string, string> = {
  postgres: 'PostgreSQL',
  postgresql: 'PostgreSQL',
  redis: 'Redis',
  valkey: 'Valkey',
  mysql: 'MySQL',
  mariadb: 'MariaDB',
  mongodb: 'MongoDB',
  mongo: 'MongoDB',
  clickhouse: 'ClickHouse',
  meilisearch: 'Meilisearch',
  qdrant: 'Qdrant',
  libsql: 'libSQL',
}

export function pickEnvStatus(svc: ServiceWithStatus, environmentId?: string): ServiceEnvStatus | undefined {
  if (environmentId) {
    return svc.environments.find((e) => e.environment_id === environmentId)
  }
  return svc.environments.find((e) => e.kind === 'production') ?? svc.environments[0]
}

export function classifyRuntimeState(svc: ServiceWithStatus, env?: ServiceEnvStatus): CanvasRuntimeState {
  if (svc.paused) return 'paused'
  if (!env?.status) return 'idle'
  if (env.runtime_status === 'unhealthy' || env.status === 'failed') return 'failed'
  if (env.runtime_status === 'degraded') return 'degraded'
  if (env.status === 'queued' && env.awaiting_approval) return 'awaiting_approval'
  if (ACTIVE_BUILD_STATUSES.has(env.status)) return 'building'
  if (env.status === 'live' || env.status === 'healthy') return 'running'
  if (
    env.live_deployment_id &&
    (env.status === 'cancelled' || env.status === 'superseded' || env.status === 'rolled_back')
  ) {
    return 'running'
  }
  return 'idle'
}

export function classifyServiceNodeKind(svc: ServiceWithStatus): CanvasNodeKind {
  // Real Berth D2 services have both source.type === 'database' and d2: true; check d2 first.
  if (svc.d2) return 'd2'
  if (svc.source.type === 'database') return 'database'
  if (svc.source.type === 'compose' || !!svc.source.compose_file) return 'compose'
  if (svc.source.type === 'worker' || svc.kind === 'background') return 'worker'
  if (svc.kind === 'static') return 'static'
  return 'app'
}

const topologyCopy = {
  zh: {
    database: '数据库',
    workerEdge: 'Worker · 边缘函数',
    staticSpa: '静态站点 · SPA',
    workerBg: '后台任务',
    workerBgPrefix: '后台任务',
    app: '应用',
    sharedWith: (owner: string) => `与 ${owner} 共享`,
    backupHourly: '每小时备份',
    backupWeekly: (hh: string, mm: string) => `每周 ${hh}:${mm} 备份`,
    backupDaily: (hh: string, mm: string) => `每日 ${hh}:${mm} 备份`,
    backupScheduled: '定时备份',
    httpsIngress: 'HTTPS 入口',
    sharedSub: (kind: string, project: string) => `共享 ${kind} · ${project}`,
    sharedEdge: (kind: string) => `共享 · ${kind}`,
    objectStorage: '对象存储',
    buckets: (n: number) => `S3 · ${n} 个存储桶`,
    d2Name: 'D2 数据库',
    d2Sub: '数据库 · libSQL',
    cronName: '定时任务',
    cronJobs: (n: number) => `调度器 · ${n} 个任务`,
    cronEmpty: '定时任务',
    internalDep: '内部依赖',
    env: '环境变量',
  },
  en: {
    database: 'Database',
    workerEdge: 'Worker · Edge',
    staticSpa: 'Static · SPA',
    workerBg: 'Worker · Background',
    workerBgPrefix: 'Worker',
    app: 'Application',
    sharedWith: (owner: string) => `shared with ${owner}`,
    backupHourly: 'backup hourly',
    backupWeekly: (hh: string, mm: string) => `backup weekly ${hh}:${mm}`,
    backupDaily: (hh: string, mm: string) => `backup daily ${hh}:${mm}`,
    backupScheduled: 'backup scheduled',
    httpsIngress: 'HTTPS Ingress',
    sharedSub: (kind: string, project: string) => `Shared ${kind} · ${project}`,
    sharedEdge: (kind: string) => `Shared · ${kind}`,
    objectStorage: 'Object Storage',
    buckets: (n: number) => `S3 · ${n} ${n === 1 ? 'bucket' : 'buckets'}`,
    d2Name: 'D2 Database',
    d2Sub: 'Database · libSQL',
    cronName: 'Cron',
    cronJobs: (n: number) => `Scheduler · ${n} ${n === 1 ? 'job' : 'jobs'}`,
    cronEmpty: 'Scheduled Jobs',
    internalDep: 'Internal',
    env: 'Env',
  },
  ja: {
    database: 'データベース',
    workerEdge: 'Worker · エッジ関数',
    staticSpa: '静的サイト · SPA',
    workerBg: 'バックグラウンド Worker',
    workerBgPrefix: 'Worker',
    app: 'アプリ',
    sharedWith: (owner: string) => `${owner} と共有`,
    backupHourly: '毎時バックアップ',
    backupWeekly: (hh: string, mm: string) => `毎週 ${hh}:${mm} バックアップ`,
    backupDaily: (hh: string, mm: string) => `毎日 ${hh}:${mm} バックアップ`,
    backupScheduled: '定期バックアップ',
    httpsIngress: 'HTTPS Ingress',
    sharedSub: (kind: string, project: string) => `共有 ${kind} · ${project}`,
    sharedEdge: (kind: string) => `共有 · ${kind}`,
    objectStorage: 'オブジェクトストレージ',
    buckets: (n: number) => `S3 · ${n} バケット`,
    d2Name: 'D2 データベース',
    d2Sub: 'データベース · libSQL',
    cronName: 'Cron',
    cronJobs: (n: number) => `スケジューラー · ${n} ジョブ`,
    cronEmpty: 'スケジュールジョブ',
    internalDep: '内部依存',
    env: '環境変数',
  },
  es: {
    database: 'Base de datos',
    workerEdge: 'Worker · Edge',
    staticSpa: 'Sitio estático · SPA',
    workerBg: 'Worker · Segundo plano',
    workerBgPrefix: 'Worker',
    app: 'Aplicación',
    sharedWith: (owner: string) => `compartido con ${owner}`,
    backupHourly: 'respaldo cada hora',
    backupWeekly: (hh: string, mm: string) => `respaldo semanal ${hh}:${mm}`,
    backupDaily: (hh: string, mm: string) => `respaldo diario ${hh}:${mm}`,
    backupScheduled: 'respaldo programado',
    httpsIngress: 'Ingress HTTPS',
    sharedSub: (kind: string, project: string) => `Compartida ${kind} · ${project}`,
    sharedEdge: (kind: string) => `Compartida · ${kind}`,
    objectStorage: 'Almacenamiento de objetos',
    buckets: (n: number) => `S3 · ${n} ${n === 1 ? 'bucket' : 'buckets'}`,
    d2Name: 'Base de datos D2',
    d2Sub: 'Base de datos · libSQL',
    cronName: 'Cron',
    cronJobs: (n: number) => `Planificador · ${n} ${n === 1 ? 'tarea' : 'tareas'}`,
    cronEmpty: 'Tareas programadas',
    internalDep: 'Interna',
    env: 'Variables',
  },
}

export function formatServiceSubtitle(svc: ServiceWithStatus, locale: Lang = 'en'): string {
  const c = pickLang(locale, topologyCopy)
  if (svc.d2) return `${c.database} · libSQL (D2)`
  if (svc.source.type === 'database') {
    const rawKind = (svc.source.database_kind || 'database').toLowerCase()
    const label = DB_KIND_LABELS[rawKind] ?? (svc.source.database_kind || c.database)
    const ver = svc.source.database_version?.trim()
    return `${c.database} · ${ver ? `${label} ${ver}` : label}`
  }
  if (svc.source.type === 'compose' || svc.source.compose_file) {
    return svc.source.compose_service ? `Compose · ${svc.source.compose_service}` : 'Compose'
  }
  if (svc.source.type === 'worker') return c.workerEdge
  if (svc.kind === 'static') return c.staticSpa
  if (svc.kind === 'background') {
    if (svc.source.type === 'image' && svc.source.image) {
      return `${c.workerBgPrefix} · ${shortImageName(svc.source.image)}`
    }
    return c.workerBg
  }
  if (svc.source.type === 'git') {
    return `${c.app} · ${svc.source.dockerfile_path ? 'Dockerfile' : 'Railpack'}`
  }
  if (svc.source.type === 'image' && svc.source.image) {
    return `${c.app} · ${shortImageName(svc.source.image)}`
  }
  return c.app
}

export function shortImageName(image: string): string {
  const noDigest = image.split('@')[0] ?? image
  const last = noDigest.split('/').pop() ?? noDigest
  return last.length > 26 ? `${last.slice(0, 23)}…` : last
}

export function formatVolumeSummary(
  svc: ServiceWithStatus,
  locale: Lang = 'en',
  services: readonly { id: string; name: string }[] = [],
): string | undefined {
  const first = svc.volumes?.[0]
  if (!first) return undefined
  const name = first.name || first.mount_path
  const owner = sharedVolumeOwnerName(first, services)
  const size = owner
    ? ` · ${pickLang(locale, topologyCopy).sharedWith(owner)}`
    : first.size_gb && first.size_gb > 0
      ? ` · ${first.size_gb} GB`
      : ''
  const extra = (svc.volumes?.length ?? 0) > 1 ? ` +${(svc.volumes?.length ?? 0) - 1}` : ''
  return `${name}${size}${extra}`
}

export function formatBackupSummary(db?: DatabaseView, locale: Lang = 'en'): string | undefined {
  if (!db) return undefined
  const c = pickLang(locale, topologyCopy)
  const sched = db.backup_schedule
  if (sched?.enabled) {
    if (sched.hour !== undefined && sched.hour >= 0) {
      const hh = String(sched.hour).padStart(2, '0')
      const mm = String(sched.minute ?? 0).padStart(2, '0')
      if (sched.frequency === 'hourly') return c.backupHourly
      if (sched.frequency === 'weekly') return c.backupWeekly(hh, mm)
      return c.backupDaily(hh, mm)
    }
    return c.backupScheduled
  }
  if (typeof db.backup_hour === 'number' && db.backup_hour >= 0 && db.backup_hour <= 23) {
    const hh = String(db.backup_hour).padStart(2, '0')
    return c.backupDaily(hh, '00')
  }
  return undefined
}

export function formatElapsedSince(iso?: string, nowMs = Date.now()): string | undefined {
  if (!iso) return undefined
  const t = Date.parse(iso)
  if (!Number.isFinite(t)) return undefined
  const sec = Math.max(0, Math.floor((nowMs - t) / 1000))
  if (sec < 60) return `${sec}s`
  const m = Math.floor(sec / 60)
  const s = sec % 60
  if (m < 60) return `${m}m ${s}s`
  const h = Math.floor(m / 60)
  return `${h}h ${m % 60}m`
}

export function classifyLogLevel(line: string, stderr?: boolean): 'error' | 'warn' | 'info' {
  const head = line.slice(0, 140)
  if (/\b(FATAL|PANIC|ERROR|ERR|CRITICAL|EXCEPTION)\b/i.test(head)) return 'error'
  if (/\b(WARN|WARNING)\b/i.test(head)) return 'warn'
  if (stderr && /\b(fail|failed|error|traceback|panic)\b/i.test(head)) return 'error'
  return 'info'
}

function bareHost(url?: string): string | undefined {
  if (!url) return undefined
  try {
    return new URL(url).host
  } catch {
    return url.replace(/^https?:\/\//, '').replace(/\/.*$/, '')
  }
}

/**
 * Auto-discovers all project resources and connections from real Berth state:
 * ingress domains, database links, shared databases, storage/D2 bindings,
 * cron targets, queue/alarm consumers, and live OTel runtime traffic.
 */
export function buildProjectTopology(input: ProjectTopologyInput): ProjectTopology {
  const {
    services,
    environmentId,
    locale = 'en',
    dbLinks = {},
    sharedDatabases = [],
    declaredDependencies = [],
    inferredReferences = [],
    capabilities,
    storageView,
    d2View,
    cronJobs = [],
    queues = [],
    alarmConsumerServiceId,
    otelEdges = [],
    otelOverview = [],
  } = input
  const c = pickLang(locale, topologyCopy)

  const nodeMap = new Map<string, ProjectCanvasNode>()
  const edges: ProjectCanvasEdge[] = []
  const edgeIds = new Set<string>()
  const overviewBySvc = new Map(otelOverview.map((o) => [o.service_id, o]))
  const serviceIds = new Set(services.map((s) => s.id))

  const pushEdge = (edge: ProjectCanvasEdge) => {
    if (edge.source === edge.target || edgeIds.has(edge.id)) return
    if (!nodeMap.has(edge.source) || !nodeMap.has(edge.target)) return
    edgeIds.add(edge.id)
    edges.push(edge)
  }

  // 1. Mount every real service in the project (compute/app/worker/compose in tier 1, databases/D2 in tier 2).
  for (const svc of services) {
    const env = pickEnvStatus(svc, environmentId)
    const kind = classifyServiceNodeKind(svc)
    const tier: 1 | 2 = kind === 'database' || kind === 'd2' ? 2 : 1
    const dbView = kind === 'database' ? dbLinks[svc.id] : undefined
    const safeUrl = safeHttpUrl(env?.url) ?? undefined
    const host = bareHost(safeUrl)
    const runtimeState = classifyRuntimeState(svc, env)
    const ov = overviewBySvc.get(svc.id)
    const replicas = svc.kind === 'static' ? 0 : Math.max(1, svc.replicas || 1)
    const readyInstances = env?.instances ?? (runtimeState === 'running' ? replicas : 0)

    nodeMap.set(svc.id, {
      id: svc.id,
      kind,
      name: svc.name,
      subtitle: formatServiceSubtitle(svc, locale),
      service: svc,
      envStatus: env,
      dbView,
      publicUrl: safeUrl,
      domainHost: host,
      internalHost: svc.kind === 'static' ? undefined : env?.internal_hostname,
      runtimeState,
      replicas,
      readyInstances,
      updatedAt: env?.updated_at,
      volumeLabel: formatVolumeSummary(svc, locale, services),
      backupSummary: formatBackupSummary(dbView, locale),
      tier,
      otel: ov
        ? {
            active: ov.active,
            requests1h: ov.requests_1h,
            errorRate1h: ov.error_rate_1h,
            p95Ms1h: ov.p95_ms_1h,
          }
        : undefined,
    })

    // Auto-mount external domain ingress pill on the left for every public service with a URL.
    if (tier === 1 && svc.public && safeUrl && host) {
      const domainNodeId = `domain:${svc.id}`
      nodeMap.set(domainNodeId, {
        id: domainNodeId,
        kind: 'domain',
        name: host,
        subtitle: c.httpsIngress,
        publicUrl: safeUrl,
        domainHost: host,
        targetServiceId: svc.id,
        runtimeState: runtimeState === 'running' ? 'running' : runtimeState === 'building' ? 'building' : 'idle',
        replicas: 1,
        readyInstances: runtimeState === 'running' ? 1 : 0,
        tier: 0,
      })
      pushEdge({
        id: `domain:${svc.id}`,
        source: domainNodeId,
        target: svc.id,
        kind: 'domain',
        label: 'HTTPS',
        animated: runtimeState === 'building',
      })
    }
  }

  // 2. Auto-discover database -> app links (from service_links + owner_service_id).
  // D2 services use d2_binding edges exclusively (step 4b) so Worker locks are respected and edges never duplicate.
  for (const svc of services) {
    if (svc.source.type !== 'database' || svc.d2) continue
    const dbView = dbLinks[svc.id]
    const label = dbView?.url_variable || (svc.source.database_kind ? `${svc.source.database_kind.toUpperCase()}_URL` : 'DB')
    const consumers = new Set<string>(dbView?.link_to ?? [])
    if (svc.owner_service_id && serviceIds.has(svc.owner_service_id)) {
      consumers.add(svc.owner_service_id)
    }
    for (const consumerId of consumers) {
      const consumerNode = nodeMap.get(consumerId)
      if (!consumerNode) continue
      pushEdge({
        id: `db:${consumerId}->${svc.id}`,
        source: consumerId,
        target: svc.id,
        kind: 'db_link',
        label,
        animated: consumerNode.runtimeState === 'building',
        removable: svc.owner_service_id !== consumerId,
        dbId: svc.id,
        consumerServiceId: consumerId,
      })
    }
  }

  // 3. Auto-discover org-shared databases from OTHER projects linked or env-referenced by services in THIS project.
  const inferredSharedTargetIds = new Set(
    inferredReferences.filter((r) => serviceIds.has(r.source_service_id)).map((r) => r.target_service_id),
  )
  for (const sdb of sharedDatabases) {
    const localConsumers = (sdb.linked_services ?? []).filter((sid) => serviceIds.has(sid))
    if (localConsumers.length === 0 && !inferredSharedTargetIds.has(sdb.id)) continue
    const nodeId = `shared-db:${sdb.id}`
    const kindLabel = DB_KIND_LABELS[sdb.kind.toLowerCase()] ?? sdb.kind
    nodeMap.set(nodeId, {
      id: nodeId,
      kind: 'shared_database',
      name: sdb.name,
      subtitle: c.sharedSub(kindLabel, sdb.project_name),
      sharedDb: sdb,
      runtimeState: 'running',
      replicas: 1,
      readyInstances: 1,
      tier: 2,
    })
    for (const consumerId of localConsumers) {
      const consumerNode = nodeMap.get(consumerId)
      pushEdge({
        id: `shared-db:${consumerId}->${nodeId}`,
        source: consumerId,
        target: nodeId,
        kind: 'db_link',
        label: c.sharedEdge(kindLabel),
        animated: consumerNode?.runtimeState === 'building',
        removable: true,
        dbId: sdb.id,
        consumerServiceId: consumerId,
      })
    }
  }

  // 4. Auto-discover enabled platform capabilities & their real service bindings.
  // 4a. Object Storage (VaultS3)
  const storageBindings = storageView?.bindings ?? []
  const staticS3Services = services.filter((s) => s.kind === 'static' && s.static?.storage_backend === 'internal_s3')
  if (capabilities?.storage?.enabled || storageView?.enabled) {
    const sNodeId = '__cap:storage'
    const buckets = storageView?.buckets?.length ?? 0
    const status = storageView?.status ?? 'ready'
    nodeMap.set(sNodeId, {
      id: sNodeId,
      kind: 'storage',
      name: c.objectStorage,
      subtitle: buckets > 0 ? c.buckets(buckets) : 'S3 · VaultS3',
      runtimeState:
        status === 'ready' || status === 'none'
          ? 'running'
          : status === 'failed'
            ? 'failed'
            : status === 'disabled'
              ? 'idle'
              : 'building',
      replicas: storageView?.cluster?.replicas ?? 1,
      readyInstances: storageView?.cluster?.live ?? 1,
      capRoute: 'storage',
      capMeta: { buckets, bindings: storageBindings.length, status },
      tier: 2,
    })
    for (const b of storageBindings) {
      if (!serviceIds.has(b.service_id)) continue
      pushEdge({
        id: `storage:${b.service_id}->${b.bucket}`,
        source: b.service_id,
        target: sNodeId,
        kind: 'storage_binding',
        label: `S3 · ${b.bucket}`,
        animated: nodeMap.get(b.service_id)?.runtimeState === 'building',
      })
    }
    for (const s of staticS3Services) {
      const bucket = s.static?.storage_bucket || 'static-sites'
      pushEdge({
        id: `storage:${s.id}->${bucket}`,
        source: s.id,
        target: sNodeId,
        kind: 'storage_binding',
        label: `S3 · ${bucket}`,
        animated: nodeMap.get(s.id)?.runtimeState === 'building',
      })
    }
  }

  // 4b. D2 (libSQL) bindings — attach to existing D2 service node if present, else capability node.
  const d2Svc = services.find((s) => s.d2)
  const d2TargetId = d2Svc?.id ?? (capabilities?.d2?.enabled || d2View?.enabled ? '__cap:d2' : '')
  if (d2TargetId === '__cap:d2') {
    const st = d2View?.status ?? 'ready'
    nodeMap.set(d2TargetId, {
      id: d2TargetId,
      kind: 'd2',
      name: c.d2Name,
      subtitle: c.d2Sub,
      runtimeState: st === 'ready' ? 'running' : st === 'failed' ? 'failed' : st === 'disabled' ? 'idle' : 'building',
      replicas: 1,
      readyInstances: st === 'ready' ? 1 : 0,
      capRoute: 'd2',
      capMeta: { bindings: d2View?.bindings?.length ?? 0, status: st },
      tier: 2,
    })
  }
  if (d2TargetId && d2View?.bindings) {
    for (const b of d2View.bindings) {
      if (!serviceIds.has(b.service_id)) continue
      pushEdge({
        id: `d2:${b.service_id}->${d2TargetId}`,
        source: b.service_id,
        target: d2TargetId,
        kind: 'd2_binding',
        label: 'D2 · LIBSQL_URL',
        animated: nodeMap.get(b.service_id)?.runtimeState === 'building',
        removable: !b.locked,
        consumerServiceId: b.service_id,
      })
    }
  }

  // 4c. Valkey (KV / Queues / Alarms)
  const valkeyFeatures: string[] = []
  if (capabilities?.kv?.enabled) valkeyFeatures.push('KV')
  if (capabilities?.queues?.enabled) valkeyFeatures.push('Queues')
  if (capabilities?.alarms?.enabled) valkeyFeatures.push('Alarms')
  const vk = capabilities?.valkey
  if (valkeyFeatures.length > 0 && vk && vk.status !== 'none') {
    const vkId = '__cap:valkey'
    nodeMap.set(vkId, {
      id: vkId,
      kind: 'valkey',
      name: 'Valkey',
      subtitle: `${valkeyFeatures.join(' · ')} · ${vk.memory_limit_mb} MB`,
      runtimeState: vk.status === 'ready' ? 'running' : vk.status === 'failed' ? 'failed' : 'building',
      replicas: vk.members || 1,
      readyInstances: vk.status === 'ready' ? vk.members || 1 : 0,
      capRoute: capabilities?.queues?.enabled ? 'queues' : 'kv',
      capMeta: {
        features: valkeyFeatures,
        memoryMB: vk.memory_limit_mb,
        queues: queues.length,
        status: vk.status,
      },
      tier: 2,
    })
    for (const svc of services) {
      if (svc.kind === 'static' && svc.static?.state_enabled && capabilities?.kv?.enabled) {
        pushEdge({
          id: `kv:${svc.id}->${vkId}`, source: svc.id, target: vkId,
          kind: 'static_state', label: 'KV', animated: false,
        })
      }
    }
    for (const q of queues) {
      if (q.consumer_service_id && serviceIds.has(q.consumer_service_id)) {
        pushEdge({
          id: `queue:${q.name}->${q.consumer_service_id}`,
          source: q.consumer_service_id,
          target: vkId,
          kind: 'queue_consumer',
          label: `Queue · ${q.name}`,
          animated: nodeMap.get(q.consumer_service_id)?.runtimeState === 'building',
        })
      }
    }
    if (alarmConsumerServiceId && serviceIds.has(alarmConsumerServiceId)) {
      pushEdge({
        id: `alarm:${alarmConsumerServiceId}->${vkId}`,
        source: alarmConsumerServiceId,
        target: vkId,
        kind: 'queue_consumer',
        label: 'Alarms',
        animated: false,
      })
    }
  }

  // 4d. Cron Jobs
  if (capabilities?.cron?.enabled || cronJobs.length > 0) {
    const cronId = '__cap:cron'
    nodeMap.set(cronId, {
      id: cronId,
      kind: 'cron',
      name: c.cronName,
      subtitle: cronJobs.length > 0 ? c.cronJobs(cronJobs.length) : c.cronEmpty,
      runtimeState: 'running',
      replicas: 1,
      readyInstances: 1,
      capRoute: 'cron',
      capMeta: { jobs: cronJobs.length },
      tier: 2,
    })
    for (const job of cronJobs) {
      if (!job.service_id || !serviceIds.has(job.service_id)) continue
      pushEdge({
        id: `cron:${job.id}->${job.service_id}`,
        source: job.service_id,
        target: cronId,
        kind: 'cron_target',
        label: job.schedule ? `Cron · ${job.schedule}` : `Cron · ${job.name}`,
        animated: false,
      })
    }
  }

  // 5. Declared app-to-app service dependencies (from service_dependencies).
  for (const dep of declaredDependencies) {
    if (dep.source_service_id === dep.target_service_id) continue
    const srcNode = nodeMap.get(dep.source_service_id)
    const dstNode = nodeMap.get(dep.target_service_id)
    if (!srcNode || !dstNode) continue
    if (
      edges.some(
        (x) =>
          x.source === dep.source_service_id &&
          x.target === dep.target_service_id &&
          (x.kind === 'db_link' || x.kind === 'd2_binding'),
      )
    ) {
      continue
    }
    const defaultLabel = dstNode.service?.port ? `:${dstNode.service.port}` : c.internalDep
    pushEdge({
      id: `dep:${dep.source_service_id}->${dep.target_service_id}`,
      source: dep.source_service_id,
      target: dep.target_service_id,
      kind: 'service_dep',
      label: dep.env_key || defaultLabel,
      animated: srcNode.runtimeState === 'building',
      removable: true,
      consumerServiceId: dep.source_service_id,
      targetServiceId: dep.target_service_id,
    })
  }

  // 6. Auto-discover dependencies inferred from effective environment variable hostname references
  // (e.g. SLUICE_DB -> postgres, SLUICE_UPSTREAM_BASE_URL -> magpie-us).
  const formatViaKeys = (keys: string[]): string => {
    if (keys.length === 0) return c.env
    return keys.length === 1 ? keys[0]! : `${keys[0]!} +${keys.length - 1}`
  }
  for (const ref of inferredReferences) {
    const srcNode = nodeMap.get(ref.source_service_id)
    if (!srcNode) continue
    const targetNodeId = nodeMap.has(ref.target_service_id)
      ? ref.target_service_id
      : nodeMap.has(`shared-db:${ref.target_service_id}`)
        ? `shared-db:${ref.target_service_id}`
        : ''
    if (!targetNodeId || ref.source_service_id === targetNodeId) continue

    const existing = edges.find(
      (x) =>
        x.source === ref.source_service_id &&
        x.target === targetNodeId &&
        (x.kind === 'db_link' || x.kind === 'd2_binding' || x.kind === 'service_dep'),
    )
    if (existing) {
      existing.viaKeys = ref.via_keys
      existing.matchKind = ref.match_kind
      if (
        existing.kind === 'service_dep' &&
        ref.via_keys.length > 0 &&
        (existing.label.startsWith(':') || existing.label === 'Internal' || existing.label === '内部依赖')
      ) {
        existing.label = formatViaKeys(ref.via_keys)
      }
      continue
    }
    pushEdge({
      id: `ref:${ref.source_service_id}->${targetNodeId}`,
      source: ref.source_service_id,
      target: targetNodeId,
      kind: 'env_ref',
      label: formatViaKeys(ref.via_keys),
      animated: srcNode.runtimeState === 'building',
      viaKeys: ref.via_keys,
      matchKind: ref.match_kind,
      consumerServiceId: ref.source_service_id,
      targetServiceId: ref.target_service_id,
    })
  }

  // Prefixes sharing a backend represent one dependency, not overlapping wires.
  for (const svc of services) {
    if (svc.kind !== 'static') continue
    const proxies = new Map<string, string[]>()
    for (const route of svc.static?.proxy_routes ?? []) {
      const target = nodeMap.get(route.service_id)?.service
      if (!target || target.org_id !== svc.org_id || target.project_id !== svc.project_id) continue
      proxies.set(target.id, [...(proxies.get(target.id) ?? []), route.prefix])
    }
    for (const [target, prefixes] of proxies) {
      pushEdge({
        id: `proxy:${svc.id}->${target}`,
        source: svc.id,
        target,
        kind: 'static_proxy',
        label: prefixes.join(', '),
        animated: false,
      })
    }
  }

  // 7. Auto-discover live service-to-service calls from OTel service map (e.g. web -> api).
  let otelEdgeCount = 0
  for (const e of otelEdges) {
    if (!nodeMap.has(e.source_service_id) || !nodeMap.has(e.target_service_id)) continue
    const existing =
      edges.find((x) => x.id === `db:${e.source_service_id}->${e.target_service_id}`) ??
      edges.find((x) => x.id === `d2:${e.source_service_id}->${e.target_service_id}`) ??
      edges.find((x) => x.id === `dep:${e.source_service_id}->${e.target_service_id}`) ??
      edges.find((x) => x.id === `ref:${e.source_service_id}->${e.target_service_id}`) ??
      edges.find((x) => x.id === `proxy:${e.source_service_id}->${e.target_service_id}`)
    if (existing) {
      // Enrich the existing DB / D2 / service / env-ref edge with live OTel metrics instead of duplicating it.
      existing.animated = true
      existing.calls = e.calls
      existing.avgMs = e.avg_ms
      existing.errorRate = e.error_rate
      existing.errored = e.error_rate >= 0.02
      otelEdgeCount++
      continue
    }
    const ms = e.avg_ms >= 1000 ? `${(e.avg_ms / 1000).toFixed(1)}s` : `${Math.round(e.avg_ms)}ms`
    pushEdge({
      id: `otel:${e.source_service_id}->${e.target_service_id}`,
      source: e.source_service_id,
      target: e.target_service_id,
      kind: 'otel_trace',
      label: `${e.calls.toLocaleString()} · ${ms}`,
      animated: true,
      errored: e.error_rate >= 0.02,
      calls: e.calls,
      avgMs: e.avg_ms,
      errorRate: e.error_rate,
    })
    otelEdgeCount++
  }

  // Topologically order tier 1 (apps) using intra-tier edges (e.g. web -> api -> worker)
  // so upstream callers sit above downstream callees and vertical edges never cross middle cards.
  const appOrderScore = (n: ProjectCanvasNode): number => {
    if (n.publicUrl && (n.kind === 'app' || n.kind === 'static')) {
      const lower = n.name.toLowerCase()
      if (/^(web|www|app|frontend|client|site|portal|gateway|edge)/.test(lower)) return 0
      return 1
    }
    if (n.kind === 'app' || n.kind === 'static') return 2
    if (n.kind === 'compose') return 3
    return 4 // workers / background
  }
  const tier1Raw = [...nodeMap.values()].filter((n) => n.tier === 1)
  const tier1Ids = new Set(tier1Raw.map((n) => n.id))
  const inDeg = new Map<string, number>(tier1Raw.map((n) => [n.id, 0]))
  const outAdj = new Map<string, string[]>(tier1Raw.map((n) => [n.id, []]))
  for (const e of edges) {
    if (tier1Ids.has(e.source) && tier1Ids.has(e.target) && e.source !== e.target) {
      outAdj.get(e.source)!.push(e.target)
      inDeg.set(e.target, (inDeg.get(e.target) ?? 0) + 1)
    }
  }
  const cmpTier1 = (a: ProjectCanvasNode, b: ProjectCanvasNode) =>
    appOrderScore(a) - appOrderScore(b) || a.name.localeCompare(b.name)
  const ready = tier1Raw.filter((n) => (inDeg.get(n.id) ?? 0) === 0).sort(cmpTier1)
  const tier1: ProjectCanvasNode[] = []
  const placed = new Set<string>()
  while (ready.length > 0) {
    const cur = ready.shift()!
    if (placed.has(cur.id)) continue
    placed.add(cur.id)
    tier1.push(cur)
    for (const nextId of outAdj.get(cur.id) ?? []) {
      const rem = (inDeg.get(nextId) ?? 1) - 1
      inDeg.set(nextId, rem)
      if (rem === 0 && !placed.has(nextId)) {
        const nextNode = nodeMap.get(nextId)
        if (nextNode) {
          ready.push(nextNode)
          ready.sort(cmpTier1)
        }
      }
    }
  }
  // Append any remaining nodes involved in a cycle deterministically.
  for (const n of tier1Raw.sort(cmpTier1)) {
    if (!placed.has(n.id)) tier1.push(n)
  }

  const tier2 = [...nodeMap.values()]
    .filter((n) => n.tier === 2)
    .sort((a, b) => {
      const rank = (k: CanvasNodeKind) => (k === 'database' ? 0 : k === 'd2' ? 1 : k === 'shared_database' ? 2 : 3)
      return rank(a.kind) - rank(b.kind) || a.name.localeCompare(b.name)
    })
  const tier0 = [...nodeMap.values()].filter((n) => n.tier === 0)

  const orderedNodes = [...tier0, ...tier1, ...tier2]
  const linkCount = edges.filter((e) => e.kind !== 'domain').length

  return {
    nodes: orderedNodes,
    nodeMap,
    edges,
    serviceCount: services.length,
    linkCount,
    otelEdgeCount,
  }
}

// Generated ingress pills belong to the site. All other edges count in both
// directions, including inferred links discovered after the first render.
export function canvasArtifacts(full: ProjectTopology, show: boolean) {
  const isolated = new Set(full.nodes.filter((n) => n.kind === 'static').map((n) => n.id))
  for (const edge of full.edges) {
    if (edge.kind === 'domain') continue
    isolated.delete(edge.source)
    isolated.delete(edge.target)
  }
  const count = isolated.size
  if (show || !count) return { topology: full, count }
  const nodes = full.nodes.filter((n) => !isolated.has(n.targetServiceId ?? n.id))
  const nodeMap = new Map(nodes.map((n) => [n.id, n]))
  const edges = full.edges.filter((e) => nodeMap.has(e.source) && nodeMap.has(e.target))
  return { count, topology: { ...full, nodes, nodeMap, edges, serviceCount: full.serviceCount - count } }
}

function cardHeightFor(n: ProjectCanvasNode): number {
  if (n.kind === 'domain') return DOMAIN_CARD_H
  if (n.volumeLabel || n.publicUrl || n.backupSummary) return SERVICE_CARD_TALL_H
  return SERVICE_CARD_H
}

/**
 * Computes clean left-to-right architectural coordinates:
 * Domain pills (col 0) -> Compute/Apps vertical stack (col 1) -> Databases & Capabilities (col 2).
 */
export function computeCanvasLayout(topology: ProjectTopology): CanvasLayoutResult {
  const boxes = new Map<string, NodeBox>()
  const padX = 52
  const padY = 48
  const gapDomainToApp = 52
  const gapAppToData = 184
  const gapAppY = 58
  const gapDataY = 54

  const tier0 = topology.nodes.filter((n) => n.tier === 0)
  const tier1 = topology.nodes.filter((n) => n.tier === 1)
  const tier2 = topology.nodes.filter((n) => n.tier === 2)

  const hasDomains = tier0.length > 0
  const hasApps = tier1.length > 0
  const hasData = tier2.length > 0

  const col0X = padX
  const col1X = hasDomains ? col0X + DOMAIN_CARD_W + gapDomainToApp : padX
  const col2X = hasApps ? col1X + SERVICE_CARD_W + gapAppToData : col1X

  // Lay out tier 1 (apps) vertically.
  let y1 = padY
  for (const n of tier1) {
    const h = cardHeightFor(n)
    boxes.set(n.id, { x: col1X, y: y1, w: SERVICE_CARD_W, h })
    y1 += h + gapAppY
  }
  const col1TotalH = tier1.length > 0 ? y1 - gapAppY - padY : 0

  // Align each domain pill directly left of its target service card (vertically centered on upper half).
  for (const d of tier0) {
    const targetBox = d.targetServiceId ? boxes.get(d.targetServiceId) : undefined
    const dy = targetBox ? Math.round(targetBox.y + 18) : padY
    boxes.set(d.id, { x: col0X, y: dy, w: DOMAIN_CARD_W, h: DOMAIN_CARD_H })
  }

  // Lay out tier 2 (databases & capabilities) vertically, nicely centered relative to tier 1.
  const col2TotalH =
    tier2.reduce((acc, n) => acc + cardHeightFor(n), 0) + Math.max(0, tier2.length - 1) * gapDataY
  const col2StartY = hasApps && col1TotalH > col2TotalH ? Math.round(padY + (col1TotalH - col2TotalH) / 2) : padY
  let y2 = Math.max(padY, col2StartY)
  for (const n of tier2) {
    const h = cardHeightFor(n)
    boxes.set(n.id, { x: col2X, y: y2, w: SERVICE_CARD_W, h })
    y2 += h + gapDataY
  }

  let maxRight = padX + SERVICE_CARD_W
  let maxBottom = padY + SERVICE_CARD_H
  for (const b of boxes.values()) {
    if (b.x + b.w > maxRight) maxRight = b.x + b.w
    if (b.y + b.h > maxBottom) maxBottom = b.y + b.h
  }

  return {
    stageW: Math.max(hasData && hasApps ? 880 : 620, maxRight + padX + 40),
    stageH: Math.max(480, maxBottom + padY + 56),
    boxes,
  }
}

export interface EdgePathGeometry {
  d: string
  mx: number
  my: number
  x1: number
  y1: number
  x2: number
  y2: number
}

/**
 * Computes smooth cubic Bezier (cross-tier) or crisp vertical/curved (same-tier) SVG path
 * matching the architectural canvas style.
 */
export function computeEdgeGeometry(
  src: NodeBox,
  dst: NodeBox,
  edgeKind: CanvasEdgeKind,
  indexOffset = 0,
  skipSameCol = false,
  bidirectional = false,
): EdgePathGeometry {
  if (edgeKind === 'domain') {
    const x1 = src.x + src.w
    const y1 = src.y + src.h / 2
    const x2 = dst.x
    const y2 = Math.min(dst.y + dst.h - 12, Math.max(dst.y + 12, dst.y + 39))
    if (Math.abs(y1 - y2) < 2) {
      return { d: `M ${x1} ${y1} L ${x2} ${y1}`, mx: (x1 + x2) / 2, my: y1, x1, y1, x2, y2: y1 }
    }
    const dx = Math.max(24, Math.abs(x2 - x1) * 0.5)
    const d = `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`
    return { d, mx: (x1 + x2) / 2, my: (y1 + y2) / 2, x1, y1, x2, y2 }
  }

  const maxYOff = Math.max(0, src.h / 2 - 14)
  const clampedOffset = Math.max(-maxYOff, Math.min(maxYOff, indexOffset))

  // Same column (e.g. web -> api vertical link). When an intermediate card sits between src and dst,
  // route cleanly around the right gutter so the edge and its pill never intersect another card.
  const sameColumn = Math.abs(src.x - dst.x) < src.w * 0.45
  if (sameColumn) {
    const goingDown = dst.y >= src.y
    if (skipSameCol) {
      const biSign = bidirectional ? (goingDown ? 1 : -1) : 0
      const x1 = src.x + src.w
      const y1 = src.y + src.h / 2 + Math.max(-maxYOff, Math.min(maxYOff, clampedOffset + biSign * 8))
      const x2 = dst.x + dst.w
      const dstMaxOff = Math.max(0, dst.h / 2 - 14)
      const y2 = dst.y + dst.h / 2 + Math.max(-dstMaxOff, Math.min(dstMaxOff, biSign * 8))
      const gutterX = Math.max(x1, x2) + 56 + Math.abs(clampedOffset) * 2 + (bidirectional && !goingDown ? 22 : 0)
      const d = `M ${x1} ${y1} C ${gutterX} ${y1}, ${gutterX} ${y2}, ${x2} ${y2}`
      const mx = 0.125 * x1 + 0.375 * gutterX + 0.375 * gutterX + 0.125 * x2
      const my = (y1 + y2) / 2
      return { d, mx, my, x1, y1, x2, y2 }
    }
    const biX = bidirectional ? (goingDown ? -18 : 18) : 0
    const x1 = src.x + src.w / 2 + biX
    const y1 = goingDown ? src.y + src.h : src.y
    const x2 = dst.x + dst.w / 2 + biX
    const y2 = goingDown ? dst.y : dst.y + dst.h
    const midY = (y1 + y2) / 2
    const d = Math.abs(x1 - x2) < 4 ? `M ${x1} ${y1} L ${x2} ${y2}` : `M ${x1} ${y1} C ${x1} ${midY}, ${x2} ${midY}, ${x2} ${y2}`
    return { d, mx: (x1 + x2) / 2, my: midY, x1, y1, x2, y2 }
  }

  // Cross-column smooth cubic Bezier (e.g. api -> postgres, workers -> redis)
  const leftToRight = src.x <= dst.x
  const x1 = leftToRight ? src.x + src.w : src.x
  const y1 = src.y + src.h / 2 + clampedOffset
  const x2 = leftToRight ? dst.x : dst.x + dst.w
  const y2 = dst.y + dst.h / 2
  const dx = Math.max(56, Math.abs(x2 - x1) * 0.48)
  const cx1 = leftToRight ? x1 + dx : x1 - dx
  const cx2 = leftToRight ? x2 - dx : x2 + dx
  const d = `M ${x1} ${y1} C ${cx1} ${y1}, ${cx2} ${y2}, ${x2} ${y2}`
  // Evaluate cubic Bezier midpoint at t = 0.5
  const mx = 0.125 * x1 + 0.375 * cx1 + 0.375 * cx2 + 0.125 * x2
  const my = 0.125 * y1 + 0.375 * y1 + 0.375 * y2 + 0.125 * y2
  return { d, mx, my, x1, y1, x2, y2 }
}

const STORAGE_PREFIX = 'berth_project_canvas_v1:'

export type NodeOffsetMap = Record<string, { dx: number; dy: number }>

export function canvasStorageKey(org: string, project: string, envKind: string): string {
  return `${STORAGE_PREFIX}${org}:${project}:${envKind}`
}

export function loadCanvasOffsets(key: string): NodeOffsetMap {
  try {
    const raw = localStorage.getItem(key)
    if (!raw) return {}
    const parsed: unknown = JSON.parse(raw)
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {}
    const out: NodeOffsetMap = {}
    for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
      if (v && typeof v === 'object' && typeof (v as { dx?: unknown }).dx === 'number' && typeof (v as { dy?: unknown }).dy === 'number') {
        const dx = (v as { dx: number }).dx
        const dy = (v as { dy: number }).dy
        if (Number.isFinite(dx) && Number.isFinite(dy)) out[k] = { dx, dy }
      }
    }
    return out
  } catch {
    return {}
  }
}

export function saveCanvasOffsets(key: string, offsets: NodeOffsetMap): void {
  try {
    if (Object.keys(offsets).length === 0) {
      localStorage.removeItem(key)
    } else {
      localStorage.setItem(key, JSON.stringify(offsets))
    }
  } catch {
    // Storage full or restricted; keep layout in memory.
  }
}
