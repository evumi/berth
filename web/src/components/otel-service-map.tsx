import * as React from 'react'
import { Link } from '@tanstack/react-router'
import {
  Activity,
  ArrowRight,
  Box,
  Clock,
  Database,
  Globe,
  HardDrive,
  Layers,
  LayoutGrid,
  Link2,
  Maximize2,
  Minus,
  Network,
  Plus,
  Radio,
  Share2,
} from 'lucide-react'
import { useOTelText } from '@/i18n/otel'
import { servingAfterFailedDeploy } from '@/lib/release-state'
import {
  fmtDurationMs,
  fmtErrorRate,
  otelDestCurrentError,
  type OTelDestination,
  type OTelOverviewItem,
  type OTelServiceMapEdge,
} from '@/lib/otel'
import type { EnvKind, ProjectCapabilities, ServiceEnvStatus, ServiceWithStatus } from '@/lib/types'
import { cn, safeHttpUrl } from '@/lib/utils'
import { Dot, Segmented } from './common'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { DataTable, columnHelper } from './ui/data-table'
import { EmptyState } from './ui/feedback'

type MapViewMode = 'graph' | 'cards'
type MetricLens = 'latency' | 'error_rate' | 'throughput'
type ResourceKind = 'app' | 'database' | 'valkey' | 'storage' | 'cron' | 'd2' | 'otel_collector'
type RuntimeTone = 'ok' | 'warn' | 'danger' | 'neutral'

interface CanvasNode {
  id: string
  serviceId?: string
  name: string
  subtitle: string
  kind: ResourceKind
  isOtelCollector?: boolean
  otelActive?: boolean
  publicUrl?: string
  internalHost?: string
  runtimeTone: RuntimeTone
  runtimeLabel: string
  inDeg: number
  outDeg: number
  callsIn: number
  errorsIn: number
  callsOut: number
  weightedMsIn: number
  errRate: number
  avgMs: number
  throughput: number
  col: number
  capRoute?: 'kv' | 'queues' | 'storage' | 'cron' | 'd2' | 'otel_dest'
}

interface CanvasEdge {
  key: string
  source: string
  target: string
  kind: 'trace' | 'binding'
  label: string
  calls: number
  errors: number
  errorRate: number
  avgMs: number
}

const mapEdgeCol = columnHelper<OTelServiceMapEdge>()

const LENS_RAMP: Record<MetricLens, readonly [string, string, string, string]> = {
  error_rate: ['#c8c8ce', '#f3a6a6', '#eb6868', '#dc2626'],
  latency: ['#c8c8ce', '#93c5fd', '#f59e0b', '#dc2626'],
  throughput: ['#c8c8ce', '#7dd3fc', '#38bdf8', '#0284c7'],
}

function nodeFillColor(node: CanvasNode, lens: MetricLens, maxThroughput: number): string {
  const ramp = LENS_RAMP[lens]
  if (lens === 'error_rate') {
    if (node.errRate >= 0.05) return ramp[3]
    if (node.errRate >= 0.01) return ramp[2]
    if (node.errRate > 0) return ramp[1]
    return ramp[0]
  }
  if (lens === 'latency') {
    if (node.avgMs >= 400) return ramp[3]
    if (node.avgMs >= 150) return ramp[2]
    if (node.avgMs >= 50) return ramp[1]
    return ramp[0]
  }
  const ratio = maxThroughput > 0 ? node.throughput / maxThroughput : 0
  if (ratio > 0.78) return ramp[3]
  if (ratio > 0.45) return ramp[2]
  if (ratio > 0.18) return ramp[1]
  return ramp[0]
}

function shortRepoLabel(repoUrl?: string): string {
  if (!repoUrl) return ''
  try {
    const u = new URL(repoUrl)
    return u.pathname.replace(/^\/+|\.git$/g, '')
  } catch {
    return repoUrl.replace(/^https?:\/\//, '').replace(/\.git$/, '')
  }
}

function safeHostLabel(raw?: string): string {
  if (!raw) return ''
  try {
    return new URL(raw).host
  } catch {
    return raw
  }
}

function pickEnvStatus(svc: ServiceWithStatus, environmentId?: string): ServiceEnvStatus | undefined {
  if (environmentId) {
    const exact = svc.environments.find((e) => e.environment_id === environmentId)
    if (exact) return exact
  }
  return svc.environments.find((e) => e.kind === 'production') ?? svc.environments[0]
}

function formatServiceRuntime(
  svc: ServiceWithStatus,
  env: ServiceEnvStatus | undefined,
  t: ReturnType<typeof useOTelText>['project'],
): { tone: RuntimeTone; label: string } {
  if (svc.paused) return { tone: 'neutral', label: t.mapPaused }
  if (!env?.status) return { tone: 'neutral', label: t.mapNotDeployed }
  if (env.runtime_status === 'unhealthy') {
    return { tone: 'danger', label: t.mapFailed }
  }
  if (env.runtime_status === 'degraded') {
    return { tone: 'warn', label: t.mapDegraded }
  }
  if (env.status === 'failed') {
    return servingAfterFailedDeploy(env, svc.kind === 'static')
      ? { tone: 'warn', label: t.mapServingDeployFailed }
      : { tone: 'danger', label: t.mapFailed }
  }
  if (env.status === 'live' || env.status === 'healthy') {
    const target = Math.max(1, svc.replicas || 1)
    const ready = env.instances > 0 ? env.instances : target
    return { tone: 'ok', label: t.mapRunningReady(ready, target) }
  }
  if (
    env.status === 'building' ||
    env.status === 'starting' ||
    env.status === 'switching' ||
    env.status === 'queued' ||
    env.status === 'dispatching' ||
    env.status === 'waiting_runner' ||
    env.status === 'artifact_ready'
  ) {
    return { tone: 'warn', label: t.mapBuilding }
  }
  return { tone: 'neutral', label: env.status }
}

function destinationAppliesToProject(dest: OTelDestination, projectId: string, envKind?: EnvKind): boolean {
  if (!dest.enabled) return false
  if (dest.project_ids.length > 0 && (!projectId || !dest.project_ids.includes(projectId))) return false
  if (envKind === 'preview' && !dest.include_previews) return false
  return true
}

function buildTopologyModel({
  edges,
  services = [],
  overviewItems = [],
  capabilities,
  destinations = [],
  projectId = '',
  environmentId,
  envKind,
  showBindings,
  t,
}: {
  edges: OTelServiceMapEdge[]
  services?: ServiceWithStatus[]
  overviewItems?: OTelOverviewItem[]
  capabilities?: ProjectCapabilities
  destinations?: OTelDestination[]
  projectId?: string
  environmentId?: string
  envKind?: EnvKind
  showBindings: boolean
  t: ReturnType<typeof useOTelText>['project']
}) {
  const nodeMap = new Map<string, CanvasNode>()
  const overviewBySvc = new Map(overviewItems.map((it) => [it.service_id, it]))

  // 1. Auto-mount all project services (apps, managed databases, D2) with live runtime & URL metadata.
  for (const svc of services) {
    const env = pickEnvStatus(svc, environmentId)
    const ov = overviewBySvc.get(svc.id)
    const isDb = svc.source.type === 'database'
    const kind: ResourceKind = isDb ? 'database' : svc.d2 ? 'd2' : 'app'
    const subtitle = isDb
      ? `${svc.source.database_kind || 'database'}${svc.source.database_version ? ` · ${svc.source.database_version}` : ''}`
      : svc.d2
        ? 'D2 · libSQL'
        : svc.source.image || shortRepoLabel(svc.source.repo_url) || svc.kind || 'service'
    const rt = formatServiceRuntime(svc, env, t)
    const reqs1h = ov?.requests_1h ?? 0
    nodeMap.set(svc.id, {
      id: svc.id,
      serviceId: svc.id,
      name: svc.name,
      subtitle,
      kind,
      otelActive: ov?.active ?? false,
      publicUrl: safeHttpUrl(env?.url) ?? undefined,
      internalHost: env?.internal_hostname,
      runtimeTone: rt.tone,
      runtimeLabel: rt.label,
      inDeg: 0,
      outDeg: 0,
      callsIn: 0,
      errorsIn: 0,
      callsOut: 0,
      weightedMsIn: 0,
      errRate: ov && reqs1h > 0 ? ov.error_rate_1h : 0,
      avgMs: ov && reqs1h > 0 ? ov.p95_ms_1h : 0,
      throughput: reqs1h,
      col: 0,
    })
  }

  const canvasEdges: CanvasEdge[] = []
  const edgeKeys = new Set<string>()
  const pushEdge = (edge: CanvasEdge) => {
    if (edge.source === edge.target || edgeKeys.has(edge.key)) return
    edgeKeys.add(edge.key)
    canvasEdges.push(edge)
  }

  // 2. Mount real cross-service OTel trace span edges (synthesizing nodes only if absent from services).
  for (const e of edges) {
    for (const [id, name] of [
      [e.source_service_id, e.source_service_name],
      [e.target_service_id, e.target_service_name],
    ] as const) {
      if (!nodeMap.has(id)) {
        nodeMap.set(id, {
          id,
          serviceId: id,
          name,
          subtitle: 'service',
          kind: 'app',
          runtimeTone: 'ok',
          runtimeLabel: t.mapRunning,
          inDeg: 0,
          outDeg: 0,
          callsIn: 0,
          errorsIn: 0,
          callsOut: 0,
          weightedMsIn: 0,
          errRate: 0,
          avgMs: 0,
          throughput: 0,
          col: 0,
        })
      }
    }
    const src = nodeMap.get(e.source_service_id)!
    const dst = nodeMap.get(e.target_service_id)!
    src.outDeg++
    src.callsOut += e.calls
    dst.inDeg++
    dst.callsIn += e.calls
    dst.errorsIn += e.errors
    dst.weightedMsIn += e.avg_ms * e.calls

    pushEdge({
      key: `trace:${e.source_service_id}->${e.target_service_id}`,
      source: e.source_service_id,
      target: e.target_service_id,
      kind: 'trace',
      label: `${e.calls.toLocaleString()} · ${fmtDurationMs(e.avg_ms)}`,
      calls: e.calls,
      errors: e.errors,
      errorRate: e.error_rate,
      avgMs: e.avg_ms,
    })
  }

  // 3. Auto-mount database ownership bindings.
  for (const svc of services) {
    if (showBindings && svc.owner_service_id && nodeMap.has(svc.owner_service_id) && nodeMap.has(svc.id)) {
      pushEdge({
        key: `bind:${svc.owner_service_id}->${svc.id}`,
        source: svc.owner_service_id,
        target: svc.id,
        kind: 'binding',
        label: svc.source.database_kind || 'DB',
        calls: 0,
        errors: 0,
        errorRate: 0,
        avgMs: 0,
      })
    }
  }

  // 4. Auto-mount enabled project platform capabilities (Valkey, S3 Storage, Cron, D2).
  if (capabilities) {
    const valkeyFeatures: string[] = []
    if (capabilities.kv?.enabled) valkeyFeatures.push('KV')
    if (capabilities.queues?.enabled) valkeyFeatures.push('Queues')
    if (capabilities.alarms?.enabled) valkeyFeatures.push('Alarms')
    if (valkeyFeatures.length > 0 && capabilities.valkey && capabilities.valkey.status !== 'none') {
      const vk = capabilities.valkey
      nodeMap.set('__cap_valkey', {
        id: '__cap_valkey',
        name: t.mapCapValkey,
        subtitle: `${valkeyFeatures.join(' · ')} · ${vk.memory_limit_mb} MB`,
        kind: 'valkey',
        runtimeTone: vk.status === 'ready' ? 'ok' : vk.status === 'failed' ? 'danger' : 'warn',
        runtimeLabel: vk.status === 'ready' ? t.mapRunningReady(vk.members || 1, vk.members || 1) : vk.status,
        inDeg: 0,
        outDeg: 0,
        callsIn: 0,
        errorsIn: 0,
        callsOut: 0,
        weightedMsIn: 0,
        errRate: 0,
        avgMs: 0,
        throughput: 0,
        col: 2,
        capRoute: capabilities.kv?.enabled ? 'kv' : 'queues',
      })
    }
    if (capabilities.storage?.enabled) {
      nodeMap.set('__cap_storage', {
        id: '__cap_storage',
        name: t.mapCapStorage,
        subtitle: 'S3 · Object Storage',
        kind: 'storage',
        runtimeTone: 'ok',
        runtimeLabel: t.mapRunning,
        inDeg: 0,
        outDeg: 0,
        callsIn: 0,
        errorsIn: 0,
        callsOut: 0,
        weightedMsIn: 0,
        errRate: 0,
        avgMs: 0,
        throughput: 0,
        col: 2,
        capRoute: 'storage',
      })
    }
    if (capabilities.cron?.enabled) {
      nodeMap.set('__cap_cron', {
        id: '__cap_cron',
        name: t.mapCapCron,
        subtitle: 'Scheduled Jobs',
        kind: 'cron',
        runtimeTone: 'ok',
        runtimeLabel: t.mapRunning,
        inDeg: 0,
        outDeg: 0,
        callsIn: 0,
        errorsIn: 0,
        callsOut: 0,
        weightedMsIn: 0,
        errRate: 0,
        avgMs: 0,
        throughput: 0,
        col: 2,
        capRoute: 'cron',
      })
    }
    const hasD2Svc = services.some((s) => s.d2)
    if (capabilities.d2?.enabled && !hasD2Svc) {
      nodeMap.set('__cap_d2', {
        id: '__cap_d2',
        name: t.mapCapD2,
        subtitle: 'libSQL · Embedded',
        kind: 'd2',
        runtimeTone: 'ok',
        runtimeLabel: t.mapRunning,
        inDeg: 0,
        outDeg: 0,
        callsIn: 0,
        errorsIn: 0,
        callsOut: 0,
        weightedMsIn: 0,
        errRate: 0,
        avgMs: 0,
        throughput: 0,
        col: 2,
        capRoute: 'd2',
      })
    }
  }

  // 5. Auto-mount enabled org OTel export destinations scoped to this project & environment.
  const activeOtelApps = Array.from(nodeMap.values()).filter((n) => n.kind === 'app' && n.otelActive)
  for (const dest of destinations) {
    if (!destinationAppliesToProject(dest, projectId, envKind)) continue
    const protoLabel = `OTLP/${dest.protocol.toUpperCase()}${dest.target_port ? ` :${dest.target_port}` : ''}`
    if (dest.target_type === 'service' && dest.target_service_id) {
      const existing = nodeMap.get(dest.target_service_id)
      if (existing) {
        existing.isOtelCollector = true
      } else {
        nodeMap.set(dest.target_service_id, {
          id: dest.target_service_id,
          serviceId: dest.target_service_id,
          name: dest.name,
          subtitle: protoLabel,
          kind: 'otel_collector',
          isOtelCollector: true,
          runtimeTone: otelDestCurrentError(dest) ? 'warn' : 'ok',
          runtimeLabel: otelDestCurrentError(dest) ? t.mapDegraded : t.mapOtelBackend,
          inDeg: 0,
          outDeg: 0,
          callsIn: 0,
          errorsIn: 0,
          callsOut: 0,
          weightedMsIn: 0,
          errRate: 0,
          avgMs: 0,
          throughput: 0,
          col: 2,
        })
      }
      if (showBindings) {
        for (const app of activeOtelApps) {
          if (app.id === dest.target_service_id) continue
          pushEdge({
            key: `otel:${app.id}->${dest.target_service_id}`,
            source: app.id,
            target: dest.target_service_id,
            kind: 'binding',
            label: protoLabel,
            calls: 0,
            errors: 0,
            errorRate: 0,
            avgMs: 0,
          })
        }
      }
    } else if (dest.target_type === 'external' && activeOtelApps.length > 0) {
      const extId = `__otel_ext_${dest.id}`
      nodeMap.set(extId, {
        id: extId,
        name: dest.name,
        subtitle: safeHostLabel(dest.endpoint) || protoLabel,
        kind: 'otel_collector',
        isOtelCollector: true,
        runtimeTone: otelDestCurrentError(dest) ? 'warn' : 'ok',
        runtimeLabel: otelDestCurrentError(dest) ? t.mapDegraded : t.mapOtelBackend,
        inDeg: 0,
        outDeg: 0,
        callsIn: 0,
        errorsIn: 0,
        callsOut: 0,
        weightedMsIn: 0,
        errRate: 0,
        avgMs: 0,
        throughput: 0,
        col: 2,
        capRoute: 'otel_dest',
      })
      if (showBindings) {
        for (const app of activeOtelApps) {
          pushEdge({
            key: `otel:${app.id}->${extId}`,
            source: app.id,
            target: extId,
            kind: 'binding',
            label: protoLabel,
            calls: 0,
            errors: 0,
            errorRate: 0,
            avgMs: 0,
          })
        }
      }
    }
  }

  // Finalize per-node RED metrics and topological layers.
  const nodes = Array.from(nodeMap.values())
  for (const n of nodes) {
    if (n.callsIn > 0) {
      n.errRate = n.errorsIn / n.callsIn
      n.avgMs = n.weightedMsIn / n.callsIn
    }
    n.throughput = Math.max(n.throughput, n.callsIn, n.callsOut)
    const isInfra = n.kind !== 'app' || n.isOtelCollector
    if (isInfra) {
      n.col = 2
    } else {
      n.col = n.inDeg === 0 ? 0 : 1
    }
  }

  for (let pass = 0; pass < 5; pass++) {
    for (const e of canvasEdges) {
      const src = nodeMap.get(e.source)
      const dst = nodeMap.get(e.target)
      if (!src || !dst) continue
      if (dst.col <= src.col) {
        dst.col = Math.min(4, src.col + 1)
      }
    }
  }

  const colGroups = new Map<number, CanvasNode[]>()
  for (const n of nodes) {
    const arr = colGroups.get(n.col) ?? []
    arr.push(n)
    colGroups.set(n.col, arr)
  }
  const columns = Array.from(colGroups.keys())
    .sort((a, b) => a - b)
    .map((k) =>
      colGroups
        .get(k)!
        .sort((a, b) => Number(a.kind !== 'app') - Number(b.kind !== 'app') || b.throughput - a.throughput || a.name.localeCompare(b.name)),
    )

  const maxThroughput = Math.max(1, ...nodes.map((n) => n.throughput))
  return { nodes, nodeMap, edges: canvasEdges, columns, maxThroughput }
}

function ResourceGlyph({ kind, className = 'size-4' }: { kind: ResourceKind; className?: string }) {
  switch (kind) {
    case 'database':
    case 'd2':
      return <Database className={className} aria-hidden />
    case 'valkey':
      return <Layers className={className} aria-hidden />
    case 'storage':
      return <HardDrive className={className} aria-hidden />
    case 'cron':
      return <Clock className={className} aria-hidden />
    case 'otel_collector':
      return <Radio className={className} aria-hidden />
    default:
      return <Box className={className} aria-hidden />
  }
}

function NodeActionLink({
  org,
  project,
  node,
  envSearchKey,
  label,
  compact,
}: {
  org: string
  project: string
  node: CanvasNode
  envSearchKey: string
  label: string
  compact?: boolean
}) {
  const search = envSearchKey ? { env: envSearchKey } : {}
  const cls = compact
    ? 'inline-flex items-center gap-1 font-medium text-subtitle transition-colors hover:text-title'
    : undefined

  if (node.serviceId) {
    if (node.kind === 'app' && node.otelActive && !node.isOtelCollector) {
      return compact ? (
        <Link to="/o/$org/services/$service/otel" params={{ org, service: node.serviceId }} search={search} onClick={(e) => e.stopPropagation()} className={cls}>
          {label}
          <ArrowRight className="size-3" />
        </Link>
      ) : (
        <Button size="xs" variant="outline" asChild>
          <Link to="/o/$org/services/$service/otel" params={{ org, service: node.serviceId }} search={search}>
            {label}
            <ArrowRight />
          </Link>
        </Button>
      )
    }
    return compact ? (
      <Link to="/o/$org/services/$service" params={{ org, service: node.serviceId }} search={search} onClick={(e) => e.stopPropagation()} className={cls}>
        {label}
        <ArrowRight className="size-3" />
      </Link>
    ) : (
      <Button size="xs" variant="outline" asChild>
        <Link to="/o/$org/services/$service" params={{ org, service: node.serviceId }} search={search}>
          {label}
          <ArrowRight />
        </Link>
      </Button>
    )
  }

  if (!project) return null
  if (node.capRoute === 'otel_dest') {
    return compact ? (
      <Link to="/o/$org/settings/log-drains" params={{ org }} onClick={(e) => e.stopPropagation()} className={cls}>
        {label}
        <ArrowRight className="size-3" />
      </Link>
    ) : (
      <Button size="xs" variant="outline" asChild>
        <Link to="/o/$org/settings/log-drains" params={{ org }}>
          {label}
          <ArrowRight />
        </Link>
      </Button>
    )
  }
  const routeMap = {
    kv: '/o/$org/projects/$project/kv',
    queues: '/o/$org/projects/$project/queues',
    storage: '/o/$org/projects/$project/storage',
    cron: '/o/$org/projects/$project/cron',
    d2: '/o/$org/projects/$project/d2',
  } as const
  const to = node.capRoute ? routeMap[node.capRoute] : undefined
  if (!to) return null
  return compact ? (
    <Link to={to} params={{ org, project }} onClick={(e) => e.stopPropagation()} className={cls}>
      {label}
      <ArrowRight className="size-3" />
    </Link>
  ) : (
    <Button size="xs" variant="outline" asChild>
      <Link to={to} params={{ org, project }}>
        {label}
        <ArrowRight />
      </Link>
    </Button>
  )
}

/**
 * Interactive Auto-Mounted Project Resource & Service Dependency Map:
 * - Automatically mounts project services, managed databases, enabled capabilities (Valkey/S3/Cron/D2),
 *   and OTel export destinations alongside live cross-service Trace Span call edges.
 * - Supports both Observability Graph mode (Screenshot 1) and Dot-Grid Service Cards canvas mode (Screenshot 2),
 *   both with full pan, zoom, and draggable nodes/cards.
 */
export function OTelServiceMapView({
  org,
  project = '',
  projectId,
  environmentId,
  envKind,
  edges,
  services,
  overviewItems,
  capabilities,
  destinations,
  envSearch = {},
}: {
  org: string
  project?: string
  projectId?: string
  environmentId?: string
  envKind?: EnvKind
  edges: OTelServiceMapEdge[]
  services?: ServiceWithStatus[]
  overviewItems?: OTelOverviewItem[]
  capabilities?: ProjectCapabilities
  destinations?: OTelDestination[]
  envSearch?: { env?: string }
}) {
  const t = useOTelText().project
  const [viewMode, setViewMode] = React.useState<MapViewMode>('cards')
  const [lens, setLens] = React.useState<MetricLens>('error_rate')
  const [showBindings, setShowBindings] = React.useState(true)
  const [activeNode, setActiveNode] = React.useState<string | null>(null)
  const [hoveredNode, setHoveredNode] = React.useState<string | null>(null)
  const effectiveProjectId = projectId ?? project

  const model = React.useMemo(
    () =>
      buildTopologyModel({
        edges,
        services,
        overviewItems,
        capabilities,
        destinations,
        projectId: effectiveProjectId,
        environmentId,
        envKind,
        showBindings,
        t,
      }),
    [edges, services, overviewItems, capabilities, destinations, effectiveProjectId, environmentId, envKind, showBindings, t],
  )

  const safeActive = activeNode && model.nodeMap.has(activeNode) ? activeNode : null
  const safeHovered = hoveredNode && model.nodeMap.has(hoveredNode) ? hoveredNode : null
  const focusNode = safeHovered ?? safeActive
  const envSearchKey = envSearch.env ?? ''
  const hasBindingOptions = React.useMemo(
    () =>
      (services?.some((s) => s.owner_service_id) ?? false) ||
      (destinations?.some((d) => destinationAppliesToProject(d, effectiveProjectId, envKind)) ?? false),
    [services, destinations, effectiveProjectId, envKind],
  )

  const edgeColumns = React.useMemo(
    () => [
      mapEdgeCol.display({
        id: 'dependency',
        header: () => t.mapColEdge,
        cell: (c) => {
          const e = c.row.original
          return (
            <span className="inline-flex items-center gap-2 font-mono text-sm font-medium text-title">
              <span className="truncate">{e.source_service_name}</span>
              <ArrowRight className="size-3.5 shrink-0 text-helper" aria-hidden />
              <span className="truncate">{e.target_service_name}</span>
            </span>
          )
        },
      }),
      mapEdgeCol.accessor('calls', {
        id: 'calls',
        header: () => t.mapColCalls,
        cell: (c) => <span className="font-mono text-sm tabular-nums text-body">{c.getValue().toLocaleString()}</span>,
      }),
      mapEdgeCol.accessor('error_rate', {
        id: 'error_rate',
        header: () => t.mapColErr,
        cell: (c) => {
          const r = c.getValue()
          return (
            <span
              className={cn(
                'font-mono text-sm tabular-nums',
                r >= 0.02 ? 'font-semibold text-danger-fg' : r > 0 ? 'text-warning-fg' : 'text-description',
              )}
            >
              {fmtErrorRate(r)}
            </span>
          )
        },
      }),
      mapEdgeCol.accessor('avg_ms', {
        id: 'avg_ms',
        header: () => t.mapColAvg,
        cell: (c) => <span className="font-mono text-sm tabular-nums text-body">{fmtDurationMs(c.getValue())}</span>,
      }),
      mapEdgeCol.display({
        id: 'actions',
        header: () => <span className="sr-only">{t.colActions}</span>,
        cell: (c) => {
          const e = c.row.original
          const rowSearch = envSearchKey ? { env: envSearchKey } : {}
          return (
            <div className="inline-flex justify-end" onClick={(ev) => ev.stopPropagation()}>
              <Button size="xs" variant="outline" asChild>
                <Link to="/o/$org/services/$service/otel" params={{ org, service: e.source_service_id }} search={rowSearch}>
                  {t.openOtel}
                  <ArrowRight />
                </Link>
              </Button>
            </div>
          )
        },
      }),
    ],
    [t, org, envSearchKey],
  )

  if (model.nodes.length === 0) {
    return (
      <Card>
        <EmptyState icon={Network} title={t.mapTitle} body={t.mapEmpty} />
      </Card>
    )
  }

  return (
    <div className="flex flex-col gap-5" data-testid="otel-service-map">
      <Card>
        <CardHeader
          icon={<Network />}
          title={t.mapTitle}
          description={edges.length > 0 ? t.mapHint : t.mapNoTraceEdgesHint}
          actions={
            <div className="flex flex-wrap items-center gap-2">
              {safeActive && (
                <Button size="xs" variant="ghost" onClick={() => setActiveNode(null)}>
                  {t.mapReset}
                </Button>
              )}
              {hasBindingOptions && (
                <Button
                  size="xs"
                  variant={showBindings ? 'outline' : 'ghost'}
                  aria-pressed={showBindings}
                  onClick={() => setShowBindings((v) => !v)}
                >
                  <Link2 className="size-3.5" aria-hidden />
                  {t.mapShowBindings}
                </Button>
              )}
              <Segmented<MapViewMode>
                size="sm"
                aria-label={t.mapTitle}
                value={viewMode}
                onChange={setViewMode}
                options={[
                  {
                    value: 'cards',
                    label: (
                      <span className="inline-flex items-center gap-1.5">
                        <LayoutGrid className="size-3.5" aria-hidden />
                        {t.mapModeCards}
                      </span>
                    ),
                  },
                  {
                    value: 'graph',
                    label: (
                      <span className="inline-flex items-center gap-1.5">
                        <Share2 className="size-3.5" aria-hidden />
                        {t.mapModeGraph}
                      </span>
                    ),
                  },
                ]}
              />
            </div>
          }
        />
        <CardBody className="flex flex-col gap-5">
          {viewMode === 'graph' ? (
            <ServiceGraphCanvas
              org={org}
              project={project}
              model={model}
              lens={lens}
              onLensChange={setLens}
              activeNode={safeActive}
              focusNode={focusNode}
              onSelectNode={(id) => setActiveNode((cur) => (cur === id ? null : id))}
              onHoverNode={setHoveredNode}
              envSearchKey={envSearchKey}
            />
          ) : (
            <ServiceCardsCanvas
              org={org}
              project={project}
              model={model}
              activeNode={safeActive}
              focusNode={focusNode}
              onSelectNode={(id) => setActiveNode((cur) => (cur === id ? null : id))}
              onHoverNode={setHoveredNode}
              envSearchKey={envSearchKey}
            />
          )}

          {edges.length > 0 && (
            <DataTable
              columns={edgeColumns}
              data={edges}
              getRowId={(e) => `${e.source_service_id}->${e.target_service_id}`}
              onRowClick={(e) =>
                setActiveNode((cur) => (cur === e.source_service_id ? null : e.source_service_id))
              }
              meta={{
                dependency: { className: 'w-full max-w-0' },
                calls: { className: 'text-right whitespace-nowrap' },
                error_rate: { className: 'text-right whitespace-nowrap' },
                avg_ms: { className: 'text-right whitespace-nowrap' },
                actions: { className: 'w-0 text-right whitespace-nowrap' },
              }}
            />
          )}
        </CardBody>
      </Card>
    </div>
  )
}

// ---------- Mode 1: Observability Graph Canvas (Metric Lens + Curved Dashed Edges) ----------

function ServiceGraphCanvas({
  org,
  project,
  model,
  lens,
  onLensChange,
  activeNode,
  focusNode,
  onSelectNode,
  onHoverNode,
  envSearchKey,
}: {
  org: string
  project: string
  model: ReturnType<typeof buildTopologyModel>
  lens: MetricLens
  onLensChange: (lens: MetricLens) => void
  activeNode: string | null
  focusNode: string | null
  onSelectNode: (id: string | null) => void
  onHoverNode: (id: string | null) => void
  envSearchKey: string
}) {
  const t = useOTelText().project
  const svgRef = React.useRef<SVGSVGElement | null>(null)
  const [zoom, setZoom] = React.useState(1)
  const [pan, setPan] = React.useState({ x: 0, y: 0 })
  const [dragOffsets, setDragOffsets] = React.useState<Record<string, { dx: number; dy: number }>>({})
  const dragRef = React.useRef<
    | { kind: 'pan'; startX: number; startY: number; origX: number; origY: number }
    | { kind: 'node'; id: string; startX: number; startY: number; origDx: number; origDy: number; moved: boolean }
    | null
  >(null)
  const suppressClickRef = React.useRef(false)

  const W = 940
  const maxColRows = Math.max(1, ...model.columns.map((c) => c.length))
  const H = Math.max(430, maxColRows * 96 + 96)

  const basePositions = React.useMemo(() => {
    const pos = new Map<string, { x: number; y: number; r: number }>()
    const colCount = model.columns.length
    const usableLeft = colCount <= 2 ? 210 : 115
    const usableRight = colCount <= 2 ? 540 : 665
    const stepX = colCount > 1 ? (usableRight - usableLeft) / (colCount - 1) : 0

    model.columns.forEach((col, ci) => {
      const cx = colCount === 1 ? W / 2 - 80 : usableLeft + ci * stepX
      const spanY = Math.min(H - 120, Math.max(110, (col.length - 1) * 90))
      const startY = H / 2 - spanY / 2
      col.forEach((n, ri) => {
        const cy = col.length === 1 ? H / 2 : startY + (ri * spanY) / (col.length - 1)
        const ratio = Math.sqrt(n.throughput / model.maxThroughput)
        const r = n.kind === 'app' ? Math.round(17 + ratio * 13) : 18
        pos.set(n.id, { x: cx, y: cy, r })
      })
    })
    return pos
  }, [model, H])

  const getPos = (id: string) => {
    const base = basePositions.get(id) ?? { x: W / 2, y: H / 2, r: 20 }
    const off = dragOffsets[id]
    return { x: base.x + (off?.dx ?? 0), y: base.y + (off?.dy ?? 0), r: base.r }
  }

  const clientToSvgDelta = (dx: number, dy: number) => {
    const rect = svgRef.current?.getBoundingClientRect()
    if (!rect || rect.width === 0 || rect.height === 0) return { dx, dy }
    return {
      dx: (dx * (W / rect.width)) / zoom,
      dy: (dy * (H / rect.height)) / zoom,
    }
  }

  const onPointerMove = (e: React.PointerEvent<SVGSVGElement>) => {
    const drag = dragRef.current
    if (!drag) return
    const delta = clientToSvgDelta(e.clientX - drag.startX, e.clientY - drag.startY)
    if (drag.kind === 'pan') {
      setPan({ x: drag.origX + delta.dx, y: drag.origY + delta.dy })
    } else {
      if (Math.hypot(e.clientX - drag.startX, e.clientY - drag.startY) > 4) drag.moved = true
      setDragOffsets((prev) => ({
        ...prev,
        [drag.id]: { dx: drag.origDx + delta.dx, dy: drag.origDy + delta.dy },
      }))
    }
  }

  const onPointerUp = () => {
    suppressClickRef.current = dragRef.current?.kind === 'node' && dragRef.current.moved
    dragRef.current = null
  }

  const resetView = () => {
    setZoom(1)
    setPan({ x: 0, y: 0 })
    setDragOffsets({})
    onSelectNode(null)
  }

  const inspectedNode = focusNode ? model.nodeMap.get(focusNode) ?? null : null
  const ramp = LENS_RAMP[lens]
  const legendTicks =
    lens === 'error_rate'
      ? [t.mapLegendNone, '1%', '≥5%']
      : lens === 'latency'
        ? ['<50ms', '200ms', '≥400ms']
        : [t.mapLegendLow, t.mapLegendMid, t.mapLegendHigh]
  const legendHeading =
    lens === 'error_rate' ? t.mapLensErrorRate : lens === 'latency' ? t.mapLensLatency : t.mapLensThroughput

  return (
    <div
      className="relative overflow-hidden rounded-xl border border-border-light bg-bg"
      style={{
        backgroundImage: 'radial-gradient(circle, var(--border-light) 1.2px, transparent 1.2px)',
        backgroundSize: '20px 20px',
      }}
      data-testid="otel-service-map-graph"
    >
      {/* Top-right floating metric lens & color legend */}
      <div className="absolute right-3.5 top-3.5 z-10 w-60 rounded-lg border border-border bg-surface/95 p-2.5 shadow-xs backdrop-blur-xs">
        <div
          className="grid grid-cols-3 rounded-md bg-fill-weak p-0.5 text-[11px] font-medium"
          role="radiogroup"
          aria-label={legendHeading}
        >
          {(
            [
              ['latency', t.mapLensLatency],
              ['error_rate', t.mapLensErrorRate],
              ['throughput', t.mapLensThroughput],
            ] as const
          ).map(([id, label]) => (
            <button
              key={id}
              type="button"
              role="radio"
              aria-checked={lens === id}
              onClick={() => onLensChange(id)}
              className={cn(
                'rounded-xs px-1.5 py-1 text-center transition-colors',
                lens === id ? 'bg-surface text-title shadow-xs' : 'text-description hover:text-body',
              )}
            >
              {label}
            </button>
          ))}
        </div>

        <div className="mt-2.5 flex flex-col gap-1.5 px-0.5">
          <div className="text-[11px] font-medium text-subtitle">{legendHeading}</div>
          <div className="grid h-2 grid-cols-4 overflow-hidden rounded-xs">
            {ramp.map((c) => (
              <span key={c} style={{ backgroundColor: c }} />
            ))}
          </div>
          <div className="flex items-center justify-between font-mono text-[10px] text-description">
            <span>{legendTicks[0]}</span>
            <span>{legendTicks[1]}</span>
            <span className="font-medium text-subtitle">{legendTicks[2]}</span>
          </div>
          <div className="mt-1 space-y-0.5 border-t border-border-light pt-1.5 font-desc text-[10.5px] leading-snug text-description">
            <div>{t.mapLegendHollow}</div>
            <div>{t.mapLegendSize}</div>
          </div>
        </div>
      </div>

      {/* Interactive SVG Topology Stage */}
      <svg
        ref={svgRef}
        viewBox={`0 0 ${W} ${H}`}
        className="block h-[440px] w-full cursor-grab select-none active:cursor-grabbing"
        onPointerDown={(e) => {
          if (e.target !== svgRef.current) return
          e.currentTarget.setPointerCapture(e.pointerId)
          dragRef.current = { kind: 'pan', startX: e.clientX, startY: e.clientY, origX: pan.x, origY: pan.y }
        }}
        onPointerMove={onPointerMove}
        onPointerUp={onPointerUp}
        onPointerCancel={onPointerUp}
      >
        <g transform={`translate(${W / 2 + pan.x * zoom}, ${H / 2 + pan.y * zoom}) scale(${zoom}) translate(${-W / 2}, ${-H / 2})`}>
          {/* Curved dashed Bezier edges (trace calls + resource bindings) */}
          {model.edges.map((e, idx) => {
            const p1 = getPos(e.source)
            const p2 = getPos(e.target)
            const n1 = model.nodeMap.get(e.source)
            const n2 = model.nodeMap.get(e.target)
            const skipCol = n1 && n2 ? Math.abs(n2.col - n1.col) >= 2 : false
            const dx = p2.x - p1.x
            const dy = p2.y - p1.y
            const dist = Math.hypot(dx, dy) || 1
            const sx = p1.x + (dx / dist) * (p1.r + 4)
            const sy = p1.y + (dy / dist) * (p1.r + 4)
            const tx = p2.x - (dx / dist) * (p2.r + 4)
            const ty = p2.y - (dy / dist) * (p2.r + 4)
            const bend = Math.max(48, Math.abs(tx - sx) * 0.45)
            const arcOffset = skipCol ? (idx % 2 === 0 ? -92 : 92) : 0
            const d = skipCol
              ? `M ${sx} ${sy} Q ${(sx + tx) / 2} ${(sy + ty) / 2 + arcOffset}, ${tx} ${ty}`
              : `M ${sx} ${sy} C ${sx + bend} ${sy}, ${tx - bend} ${ty}, ${tx} ${ty}`
            const mx = (sx + tx) / 2
            const my = skipCol ? (sy + ty) / 2 + arcOffset * 0.5 : (sy + ty) / 2

            const related = !focusNode || focusNode === e.source || focusNode === e.target
            const isTrace = e.kind === 'trace'
            const errEdge = isTrace && lens === 'error_rate' && e.errorRate >= 0.05
            const strokeColor = errEdge
              ? 'var(--danger)'
              : isTrace
                ? related && focusNode
                  ? 'var(--text-subtitle)'
                  : 'var(--text-helper)'
                : 'var(--border)'

            return (
              <g key={e.key} opacity={related ? 1 : 0.14}>
                <path
                  d={d}
                  fill="none"
                  stroke={strokeColor}
                  strokeWidth={isTrace ? (related && focusNode ? 1.8 : 1.35) : 1.15}
                  strokeDasharray={isTrace ? '4 4' : '2 5'}
                  strokeOpacity={errEdge ? 0.7 : isTrace ? 0.6 : 0.85}
                />
                {isTrace && (
                  <circle r={related && focusNode ? 3 : 2.3} fill={errEdge ? 'var(--danger)' : 'var(--text-description)'} opacity={0.85}>
                    <animateMotion
                      dur={`${Math.max(1.8, 3.6 - Math.min(1.6, Math.log10(e.calls + 1)))}s`}
                      repeatCount="indefinite"
                      path={d}
                    />
                  </circle>
                )}
                {(focusNode || model.edges.length <= 5) && related && (
                  <g transform={`translate(${mx}, ${my - (isTrace ? 12 : 10)})`}>
                    <rect
                      x={isTrace ? -48 : -54}
                      y="-10"
                      width={isTrace ? 96 : 108}
                      height="19"
                      rx="9.5"
                      fill="var(--surface)"
                      stroke={errEdge ? 'var(--danger-border)' : 'var(--border-light)'}
                      strokeWidth="1"
                    />
                    <text
                      x="0"
                      y="3"
                      textAnchor="middle"
                      fontSize="9.5"
                      fontFamily="var(--font-mono)"
                      fill={errEdge ? 'var(--danger-fg)' : isTrace ? 'var(--text-description)' : 'var(--text-helper)'}
                    >
                      {e.label}
                    </text>
                  </g>
                )}
              </g>
            )
          })}

          {/* Throughput-scaled circular nodes + mounted resource nodes */}
          {model.nodes.map((n) => {
            const { x, y, r } = getPos(n.id)
            const isResource = n.kind !== 'app' || n.isOtelCollector
            const isHollow = !isResource && n.callsIn === 0
            const fill = isHollow
              ? 'transparent'
              : isResource
                ? 'var(--surface)'
                : nodeFillColor(n, lens, model.maxThroughput)
            const isSelected = activeNode === n.id
            const isHovered = focusNode === n.id && !isSelected
            const connected =
              !focusNode ||
              focusNode === n.id ||
              model.edges.some(
                (e) => (e.source === focusNode && e.target === n.id) || (e.target === focusNode && e.source === n.id),
              )

            return (
              <g
                key={n.id}
                transform={`translate(${x}, ${y})`}
                opacity={connected ? 1 : 0.2}
                className="cursor-pointer"
                onMouseEnter={() => onHoverNode(n.id)}
                onMouseLeave={() => onHoverNode(null)}
                onPointerDown={(e) => {
                  e.stopPropagation()
                  const svg = svgRef.current
                  if (svg) svg.setPointerCapture(e.pointerId)
                  const cur = dragOffsets[n.id] ?? { dx: 0, dy: 0 }
                  dragRef.current = {
                    kind: 'node',
                    id: n.id,
                    startX: e.clientX,
                    startY: e.clientY,
                    origDx: cur.dx,
                    origDy: cur.dy,
                    moved: false,
                  }
                }}
                onClick={(e) => {
                  e.stopPropagation()
                  if (suppressClickRef.current) {
                    suppressClickRef.current = false
                    return
                  }
                  onSelectNode(n.id)
                }}
              >
                {(isSelected || isHovered) && (
                  <circle
                    r={r + 6}
                    fill="none"
                    stroke={isHollow || isResource ? 'var(--text-subtitle)' : fill}
                    strokeWidth="1.5"
                    strokeOpacity="0.45"
                  />
                )}
                {isResource ? (
                  <>
                    <rect
                      x={-r}
                      y={-r}
                      width={r * 2}
                      height={r * 2}
                      rx="9"
                      fill="var(--surface)"
                      stroke={n.runtimeTone === 'danger' ? 'var(--danger)' : 'var(--border)'}
                      strokeWidth="1.4"
                    />
                    <text
                      y="4"
                      textAnchor="middle"
                      fontSize="9"
                      fontWeight="700"
                      fill="var(--text-subtitle)"
                      fontFamily="var(--font-mono)"
                    >
                      {n.kind === 'database'
                        ? 'DB'
                        : n.kind === 'valkey'
                          ? 'KV'
                          : n.kind === 'storage'
                            ? 'S3'
                            : n.kind === 'cron'
                              ? 'CRON'
                              : n.kind === 'd2'
                                ? 'D2'
                                : 'OTLP'}
                    </text>
                  </>
                ) : (
                  <circle
                    r={r}
                    fill={fill}
                    stroke={isHollow ? 'var(--text-description)' : 'var(--surface)'}
                    strokeWidth="1.5"
                    strokeDasharray={isHollow ? '3 3' : undefined}
                  />
                )}
                <text
                  y={r + 17}
                  textAnchor="middle"
                  fontSize="12"
                  fontWeight={isSelected || isHovered ? 600 : 500}
                  fill={isSelected || isHovered ? 'var(--text-title)' : 'var(--text-subtitle)'}
                  fontFamily="var(--font-mono)"
                >
                  {n.name}
                </text>
                {isResource && (
                  <text
                    y={r + 31}
                    textAnchor="middle"
                    fontSize="9.5"
                    fill="var(--text-helper)"
                    fontFamily="var(--font-sans)"
                  >
                    {n.isOtelCollector ? t.mapOtelBackend : n.subtitle.slice(0, 22)}
                  </text>
                )}
              </g>
            )
          })}
        </g>
      </svg>

      {/* Bottom-left zoom & mounted-count toolbar */}
      <div className="absolute bottom-3.5 left-3.5 z-10 flex items-center gap-2">
        <div className="flex items-center gap-1 rounded-lg border border-border-light bg-surface/95 p-1 shadow-xs backdrop-blur-xs">
          <button
            type="button"
            onClick={() => setZoom((z) => Math.min(1.8, +(z + 0.15).toFixed(2)))}
            title={t.mapZoomIn}
            aria-label={t.mapZoomIn}
            className="inline-flex size-6 items-center justify-center rounded-sm text-subtitle hover:bg-fill hover:text-title"
          >
            <Plus className="size-3.5" />
          </button>
          <button
            type="button"
            onClick={() => setZoom((z) => Math.max(0.6, +(z - 0.15).toFixed(2)))}
            title={t.mapZoomOut}
            aria-label={t.mapZoomOut}
            className="inline-flex size-6 items-center justify-center rounded-sm text-subtitle hover:bg-fill hover:text-title"
          >
            <Minus className="size-3.5" />
          </button>
          <button
            type="button"
            onClick={resetView}
            title={t.mapFitView}
            aria-label={t.mapFitView}
            className="inline-flex size-6 items-center justify-center rounded-sm text-subtitle hover:bg-fill hover:text-title"
          >
            <Maximize2 className="size-3" />
          </button>
        </div>
        <span className="rounded-lg border border-border-light bg-surface/90 px-2.5 py-1 font-desc text-[11px] text-description backdrop-blur-xs">
          {t.mapMountedCount(model.nodes.length)}
        </span>
      </div>

      {/* Bottom-right inspected node summary chip */}
      {inspectedNode && (
        <div className="absolute bottom-3.5 right-3.5 z-10 flex items-center gap-3 rounded-lg border border-border bg-surface/95 px-3 py-2 text-xs shadow-xs backdrop-blur-xs">
          <div className="flex flex-col gap-0.5">
            <span className="inline-flex items-center gap-1.5 font-mono font-semibold text-title">
              <Dot tone={inspectedNode.errRate >= 0.02 ? 'danger' : inspectedNode.runtimeTone} />
              {inspectedNode.name}
            </span>
            <span className="font-desc text-[11px] tabular-nums text-description">
              {inspectedNode.callsIn > 0
                ? `${t.mapCalls(inspectedNode.callsIn)} · ${fmtDurationMs(inspectedNode.avgMs)} · ${fmtErrorRate(inspectedNode.errRate)}`
                : `${inspectedNode.runtimeLabel} · ${inspectedNode.subtitle}`}
            </span>
          </div>
          <NodeActionLink
            org={org}
            project={project}
            node={inspectedNode}
            envSearchKey={envSearchKey}
            label={inspectedNode.otelActive && !inspectedNode.isOtelCollector ? t.openOtel : t.mapOpenService}
          />
        </div>
      )}
    </div>
  )
}

// ---------- Mode 2: Interactive Dot-Grid Draggable Service Cards Canvas (Screenshot 2 Style) ----------

function ServiceCardsCanvas({
  org,
  project,
  model,
  activeNode,
  focusNode,
  onSelectNode,
  onHoverNode,
  envSearchKey,
}: {
  org: string
  project: string
  model: ReturnType<typeof buildTopologyModel>
  activeNode: string | null
  focusNode: string | null
  onSelectNode: (id: string | null) => void
  onHoverNode: (id: string | null) => void
  envSearchKey: string
}) {
  const t = useOTelText().project
  const viewportRef = React.useRef<HTMLDivElement | null>(null)
  const [zoom, setZoom] = React.useState(1)
  const [pan, setPan] = React.useState({ x: 0, y: 0 })
  const [dragOffsets, setDragOffsets] = React.useState<Record<string, { dx: number; dy: number }>>({})
  const dragRef = React.useRef<
    | { kind: 'pan'; startX: number; startY: number; origX: number; origY: number }
    | { kind: 'card'; id: string; startX: number; startY: number; origDx: number; origDy: number; moved: boolean }
    | null
  >(null)
  const suppressClickRef = React.useRef(false)

  const CARD_W = 280
  const CARD_H = 136
  const GAP_X = 44
  const GAP_Y = 62
  const PAD_X = 48
  const PAD_Y = 32

  const layout = React.useMemo(() => {
    const maxRowCount = Math.max(1, ...model.columns.map((r) => r.length))
    const stageW = Math.max(820, maxRowCount * CARD_W + (maxRowCount - 1) * GAP_X + PAD_X * 2)
    const stageH = Math.max(440, model.columns.length * CARD_H + (model.columns.length - 1) * GAP_Y + PAD_Y * 2 + 48)

    const base = new Map<string, { x: number; y: number }>()
    model.columns.forEach((row, ri) => {
      const rowW = row.length * CARD_W + (row.length - 1) * GAP_X
      const startX = (stageW - rowW) / 2
      const y = PAD_Y + ri * (CARD_H + GAP_Y)
      row.forEach((n, ci) => {
        base.set(n.id, { x: startX + ci * (CARD_W + GAP_X), y })
      })
    })
    return { stageW, stageH, base }
  }, [model.columns])

  const getCardPos = (id: string) => {
    const b = layout.base.get(id) ?? { x: PAD_X, y: PAD_Y }
    const off = dragOffsets[id]
    return { x: b.x + (off?.dx ?? 0), y: b.y + (off?.dy ?? 0) }
  }

  const onPointerMove = (e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current
    if (!drag) return
    const dx = (e.clientX - drag.startX) / zoom
    const dy = (e.clientY - drag.startY) / zoom
    if (drag.kind === 'pan') {
      setPan({ x: drag.origX + dx, y: drag.origY + dy })
    } else {
      if (Math.hypot(e.clientX - drag.startX, e.clientY - drag.startY) > 4) drag.moved = true
      setDragOffsets((prev) => ({
        ...prev,
        [drag.id]: { dx: drag.origDx + dx, dy: drag.origDy + dy },
      }))
    }
  }

  const onPointerUp = () => {
    suppressClickRef.current = dragRef.current?.kind === 'card' && dragRef.current.moved
    dragRef.current = null
  }

  const resetView = () => {
    setZoom(1)
    setPan({ x: 0, y: 0 })
    setDragOffsets({})
    onSelectNode(null)
  }

  const canvasHeight = Math.min(720, Math.max(460, layout.stageH + 16))

  return (
    <div
      ref={viewportRef}
      className="relative cursor-grab overflow-hidden rounded-xl border border-border-light bg-bg select-none active:cursor-grabbing"
      style={{
        height: canvasHeight,
        backgroundImage: 'radial-gradient(circle, var(--border) 1px, transparent 1px)',
        backgroundSize: '18px 18px',
        backgroundPosition: `${pan.x * zoom}px ${pan.y * zoom}px`,
      }}
      onPointerDown={(e) => {
        if ((e.target as HTMLElement).closest('[data-card-node],[data-canvas-ui]')) return
        e.currentTarget.setPointerCapture(e.pointerId)
        dragRef.current = { kind: 'pan', startX: e.clientX, startY: e.clientY, origX: pan.x, origY: pan.y }
      }}
      onPointerMove={onPointerMove}
      onPointerUp={onPointerUp}
      onPointerCancel={onPointerUp}
      data-testid="otel-service-map-cards"
    >
      {/* Centered pannable & zoomable coordinate stage */}
      <div
        className="absolute left-1/2 top-0"
        style={{
          width: layout.stageW,
          height: layout.stageH,
          transform: `translate(calc(-50% + ${pan.x * zoom}px), ${pan.y * zoom}px) scale(${zoom})`,
          transformOrigin: 'top center',
        }}
      >
        {/* Orthogonal dashed SVG connector layer */}
        <svg
          width={layout.stageW}
          height={layout.stageH}
          className="pointer-events-none absolute inset-0 overflow-visible"
        >
          {model.edges.map((e, idx) => {
            const p1 = getCardPos(e.source)
            const p2 = getCardPos(e.target)
            const n1 = model.nodeMap.get(e.source)
            const n2 = model.nodeMap.get(e.target)
            const skipRow = n1 && n2 ? n2.col - n1.col >= 2 : false
            const x1 = p1.x + CARD_W / 2
            const y1 = p1.y + CARD_H
            const x2 = p2.x + CARD_W / 2
            const y2 = p2.y
            const goingDown = y2 >= y1 - 8
            const gutterX = Math.max(p1.x, p2.x) + CARD_W + 44 + (idx % 3) * 14
            const d = skipRow
              ? `M ${p1.x + CARD_W} ${p1.y + CARD_H / 2} H ${gutterX} V ${p2.y + CARD_H / 2} H ${p2.x + CARD_W}`
              : goingDown
                ? `M ${x1} ${y1} V ${(y1 + y2) / 2} H ${x2} V ${y2}`
                : `M ${p1.x + CARD_W} ${p1.y + CARD_H / 2} H ${(p1.x + CARD_W + p2.x) / 2} V ${p2.y + CARD_H / 2} H ${p2.x}`

            const related = !focusNode || focusNode === e.source || focusNode === e.target
            const isTrace = e.kind === 'trace'
            const isErr = isTrace && e.errorRate >= 0.02

            return (
              <path
                key={e.key}
                d={d}
                fill="none"
                stroke={isErr ? 'var(--danger)' : isTrace ? 'var(--text-description)' : 'var(--border)'}
                strokeWidth={related && focusNode ? 1.8 : 1.35}
                strokeDasharray={isTrace ? '4 4' : '3 4'}
                opacity={related ? (isErr ? 0.78 : isTrace ? 0.75 : 0.85) : 0.14}
              />
            )
          })}
        </svg>

        {/* Midpoint edge metric/binding pills */}
        {model.edges.map((e, idx) => {
          const p1 = getCardPos(e.source)
          const p2 = getCardPos(e.target)
          const n1 = model.nodeMap.get(e.source)
          const n2 = model.nodeMap.get(e.target)
          const skipRow = n1 && n2 ? n2.col - n1.col >= 2 : false
          const x1 = p1.x + CARD_W / 2
          const y1 = p1.y + CARD_H
          const x2 = p2.x + CARD_W / 2
          const y2 = p2.y
          const gutterX = Math.max(p1.x, p2.x) + CARD_W + 44 + (idx % 3) * 14
          const mx = skipRow ? gutterX : (x1 + x2) / 2
          const my = skipRow
            ? (p1.y + p2.y + CARD_H) / 2
            : (y1 + y2) / 2 + (e.kind === 'binding' ? ((idx % 2) * 18 - 9) : 0)
          const related = !focusNode || focusNode === e.source || focusNode === e.target
          const isTrace = e.kind === 'trace'
          const isErr = isTrace && e.errorRate >= 0.02

          return (
            <span
              key={e.key}
              style={{ left: mx, top: my }}
              className={cn(
                'pointer-events-none absolute z-[2] -translate-x-1/2 -translate-y-1/2 whitespace-nowrap rounded-full border px-2 py-0.5 font-mono text-[10.5px] tabular-nums transition-opacity',
                isErr
                  ? 'border-danger-border bg-danger-bg text-danger-fg'
                  : isTrace
                    ? 'border-border bg-surface text-subtitle shadow-xs'
                    : 'border-border-light bg-surface/90 text-helper',
                !related && 'opacity-15',
              )}
            >
              {e.label}
            </span>
          )
        })}

        {/* Draggable mounted resource cards */}
        {model.nodes.map((n) => {
          const { x, y } = getCardPos(n.id)
          const selected = activeNode === n.id
          const connected =
            !focusNode ||
            focusNode === n.id ||
            model.edges.some(
              (e) => (e.source === focusNode && e.target === n.id) || (e.target === focusNode && e.source === n.id),
            )
          const hasErr = n.errRate >= 0.02
          const isPublicEntry = n.kind === 'app' && !n.isOtelCollector && (!!n.publicUrl || n.callsIn === 0)
          const initial = (n.name.replace(/^[^a-zA-Z0-9]+/, '')[0] ?? 'S').toUpperCase()
          const displayUrl = n.publicUrl ? n.publicUrl.replace(/^https?:\/\//, '') : undefined

          return (
            <div
              key={n.id}
              data-card-node={n.id}
              style={{ left: x, top: y, width: CARD_W, minHeight: CARD_H }}
              onMouseEnter={() => onHoverNode(n.id)}
              onMouseLeave={() => onHoverNode(null)}
              onPointerDown={(e) => {
                if ((e.target as HTMLElement).closest('a,button')) return
                e.stopPropagation()
                viewportRef.current?.setPointerCapture(e.pointerId)
                const cur = dragOffsets[n.id] ?? { dx: 0, dy: 0 }
                dragRef.current = {
                  kind: 'card',
                  id: n.id,
                  startX: e.clientX,
                  startY: e.clientY,
                  origDx: cur.dx,
                  origDy: cur.dy,
                  moved: false,
                }
              }}
              onClick={(e) => {
                e.stopPropagation()
                if (suppressClickRef.current) {
                  suppressClickRef.current = false
                  return
                }
                onSelectNode(n.id)
              }}
              className={cn(
                'absolute z-[3] flex cursor-grab flex-col justify-between overflow-hidden rounded-xl border bg-surface shadow-xs transition-[border-color,box-shadow,opacity] active:cursor-grabbing',
                selected
                  ? 'border-primary ring-2 ring-primary/15'
                  : hasErr
                    ? 'border-danger-border hover:border-danger'
                    : 'border-border hover:border-subtitle',
                !connected && 'opacity-30',
              )}
            >
              {/* Header: Avatar/Resource Icon + Name + Image/Engine Subtitle */}
              <div className="flex items-start gap-3 px-4 pt-3.5 pb-2.5">
                {isPublicEntry ? (
                  <span className="flex size-8 shrink-0 items-center justify-center rounded-full bg-fill font-mono text-xs font-semibold text-title">
                    {initial}
                  </span>
                ) : (
                  <span className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-fill-weak text-subtitle">
                    <ResourceGlyph kind={n.isOtelCollector ? 'otel_collector' : n.kind} />
                  </span>
                )}
                <div className="min-w-0 flex-1">
                  <div className="truncate font-mono text-sm font-semibold text-title" title={n.name}>
                    {n.name}
                  </div>
                  <div className="truncate font-desc text-xs text-description" title={n.subtitle}>
                    {n.subtitle}
                  </div>
                </div>
              </div>

              {/* Status Row: Live Runtime + OTel Error/Throughput Summary */}
              <div className="flex items-center justify-between gap-2 px-4 pb-2.5 font-desc text-xs">
                <span className="inline-flex min-w-0 items-center gap-1.5">
                  <Dot tone={hasErr ? 'danger' : n.runtimeTone} />
                  <span className="truncate text-subtitle">{n.runtimeLabel}</span>
                </span>
                <span className="flex shrink-0 items-center gap-1.5 font-mono text-[11px] tabular-nums">
                  {hasErr && (
                    <span className="font-semibold text-danger-fg">{fmtErrorRate(n.errRate)}</span>
                  )}
                  {n.callsIn > 0 ? (
                    <span className="text-description">{fmtDurationMs(n.avgMs)}</span>
                  ) : n.callsOut > 0 ? (
                    <span className="text-description">{t.mapCalls(n.callsOut)}</span>
                  ) : null}
                </span>
              </div>

              {/* Divider Footer: Real Public Domain URL (Screenshot 2) or Internal Host + Action Link */}
              <div className="flex items-center justify-between gap-2 border-t border-border-light bg-bg/40 px-4 py-2 text-xs">
                {n.publicUrl && displayUrl ? (
                  <a
                    href={n.publicUrl}
                    target="_blank"
                    rel="noreferrer"
                    onClick={(ev) => ev.stopPropagation()}
                    className="inline-flex min-w-0 flex-1 items-center gap-1.5 truncate font-desc text-[11.5px] text-description transition-colors hover:text-title"
                    title={n.publicUrl}
                  >
                    <Globe className="size-3.5 shrink-0 text-helper" aria-hidden />
                    <span className="truncate">{displayUrl}</span>
                  </a>
                ) : (
                  <span className="inline-flex min-w-0 flex-1 items-center gap-1.5 truncate font-mono text-[11px] text-description">
                    <Activity className="size-3 shrink-0 text-helper" aria-hidden />
                    <span className="truncate">{n.internalHost || (n.isOtelCollector ? t.mapOtelBackend : n.subtitle)}</span>
                  </span>
                )}
                <NodeActionLink
                  org={org}
                  project={project}
                  node={n}
                  envSearchKey={envSearchKey}
                  label={n.otelActive && !n.isOtelCollector ? t.openOtel : t.mapOpenService}
                  compact
                />
              </div>
            </div>
          )
        })}
      </div>

      {/* Bottom-left floating toolbar: + Add Service (Screenshot 2) + Zoom + Mounted Count */}
      <div data-canvas-ui className="absolute bottom-3.5 left-3.5 z-10 flex flex-wrap items-center gap-2">
        {project && (
          <Link
            to="/o/$org/projects/$project/new"
            params={{ org, project }}
            className="inline-flex h-8 items-center gap-1.5 rounded-full border border-border bg-surface/95 px-3.5 text-xs font-medium text-title shadow-xs backdrop-blur-xs transition-colors hover:bg-fill"
          >
            <Plus className="size-3.5" aria-hidden />
            {t.mapAddService}
          </Link>
        )}
        <div className="flex items-center gap-1 rounded-full border border-border-light bg-surface/95 p-1 shadow-xs backdrop-blur-xs">
          <button
            type="button"
            onClick={() => setZoom((z) => Math.min(1.5, +(z + 0.12).toFixed(2)))}
            title={t.mapZoomIn}
            aria-label={t.mapZoomIn}
            className="inline-flex size-6 items-center justify-center rounded-full text-subtitle hover:bg-fill hover:text-title"
          >
            <Plus className="size-3.5" />
          </button>
          <button
            type="button"
            onClick={() => setZoom((z) => Math.max(0.55, +(z - 0.12).toFixed(2)))}
            title={t.mapZoomOut}
            aria-label={t.mapZoomOut}
            className="inline-flex size-6 items-center justify-center rounded-full text-subtitle hover:bg-fill hover:text-title"
          >
            <Minus className="size-3.5" />
          </button>
          <button
            type="button"
            onClick={resetView}
            title={t.mapFitView}
            aria-label={t.mapFitView}
            className="inline-flex size-6 items-center justify-center rounded-full text-subtitle hover:bg-fill hover:text-title"
          >
            <Maximize2 className="size-3" />
          </button>
        </div>
        <span className="rounded-full border border-border-light bg-surface/90 px-2.5 py-1 font-desc text-[11px] text-description backdrop-blur-xs">
          {t.mapMountedCount(model.nodes.length)}
        </span>
      </div>
    </div>
  )
}
