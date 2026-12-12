import { NewStaticSiteDialog } from '@/components/static-site/new-static-dialog'
import { StaticSummary } from '@/components/static-site/workbench'
import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity,
  Clock,
  Code2,
  Copy,
  Database,
  ExternalLink,
  Eye,
  EyeOff,
  FileCode2,
  Globe,
  HardDrive,
  Layers,
  LayoutTemplate,
  Link2,
  Maximize2,
  Minus,
  Pause,
  Play,
  Plus,
  Rocket,
  RotateCcw,
  ScrollText,
  Unlink,
  Zap,
} from 'lucide-react'
import { api } from '@/lib/api'
import { otelAPI } from '@/lib/otel'
import { q, qk } from '@/lib/queries'
import { storageApi, storageKey } from '@/lib/storage'
import {
  DOMAIN_CARD_H,
  DOMAIN_CARD_W,
  SERVICE_CARD_H,
  SERVICE_CARD_W,
  buildProjectTopology,
  canvasArtifacts,
  canvasStorageKey,
  computeCanvasLayout,
  computeEdgeGeometry,
  formatElapsedSince,
  loadCanvasOffsets,
  saveCanvasOffsets,
  type CanvasNodeKind,
  type NodeBox,
  type NodeOffsetMap,
  type ProjectCanvasNode,
} from '@/lib/project-topology'
import { envStatusKey } from '@/lib/release'
import { canUseTerminal } from '@/lib/terminal'
import {
  normalizeRole,
  type AddServiceDependencyInput,
  type DatabaseView,
  type Environment,
  type ServiceWithStatus,
} from '@/lib/types'
import { cn } from '@/lib/utils'
import { useLang, useT } from '@/i18n'
import { useProjectCanvasText } from '@/i18n/project-canvas'
import { useReleaseText } from '@/i18n/release'
import {
  canDeployEnv,
  canQueryDatabase,
  shouldQueryReleasePolicy,
  toastError,
  useEffectiveProjectRole,
  useMe,
  useOrgMembership,
} from './shell'
import { ConfirmDialog } from './confirm'
import { DeployStatusBadge, Dot } from './common'
import { ProjectCanvasDrawer } from './project-canvas-drawer'
import { ReleaseNotice, releaseToast, useReleaseGate } from './release'
import { Button } from './ui/button'
import { toast } from './ui/feedback'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger } from './ui/menu'
import { d2Key } from './d2'

export interface ProjectCanvasProps {
  org: string
  project: string
  env?: Environment
  services: ServiceWithStatus[]
  canWrite: boolean
}

type DragState =
  | { kind: 'pan'; pointerId: number; captured: boolean; startX: number; startY: number; origX: number; origY: number; moved: boolean }
  | { kind: 'node'; pointerId: number; captured: boolean; id: string; startX: number; startY: number; origDx: number; origDy: number; hadOrig: boolean; moved: boolean }
  | { kind: 'wire'; pointerId: number; sourceId: string; side: 'left' | 'right'; fromX: number; fromY: number; curX: number; curY: number; hoverTargetId: string | null }

interface ContextMenuState {
  nodeId: string
  x: number
  y: number
}

const MIN_ZOOM = 0.45
const MAX_ZOOM = 1.6

function clamp(v: number, lo: number, hi: number): number {
  return Math.min(hi, Math.max(lo, v))
}

function NodeIcon({ kind }: { kind: CanvasNodeKind }) {
  switch (kind) {
    case 'database':
    case 'shared_database':
    case 'd2':
      return <Database className="size-4" strokeWidth={1.8} />
    case 'compose':
      return <Layers className="size-4" strokeWidth={1.8} />
    case 'worker':
      return <Zap className="size-4" strokeWidth={1.8} />
    case 'storage':
      return <HardDrive className="size-4" strokeWidth={1.8} />
    case 'valkey':
      return <Activity className="size-4" strokeWidth={1.8} />
    case 'cron':
      return <Clock className="size-4" strokeWidth={1.8} />
    case 'static':
      return <Globe className="size-4" strokeWidth={1.8} />
    default:
      return <Code2 className="size-4" strokeWidth={1.8} />
  }
}

function nodeIconToneCls(kind: CanvasNodeKind): string {
  switch (kind) {
    case 'database':
    case 'shared_database':
    case 'd2':
      return 'border-info-border/70 bg-info-bg/70 text-info-fg'
    case 'compose':
    case 'worker':
      return 'border-warning-border/70 bg-warning-bg/70 text-warning-fg'
    case 'static':
    case 'storage':
    case 'valkey':
    case 'cron':
      return 'border-border-light bg-fill text-subtitle'
    default:
      return 'border-info-border/60 bg-info-bg/50 text-info-fg'
  }
}

export function ProjectCanvas({ org, project, env, services, canWrite }: ProjectCanvasProps) {
  const t = useT()
  const lang = useLang()
  const [staticOpen, setStaticOpen] = React.useState(false)
  const ct = useProjectCanvasText()
  const rr = useReleaseText()
  const me = useMe()
  const membership = useOrgMembership(org)
  const effRole = useEffectiveProjectRole(org, project)
  const qc = useQueryClient()

  const envId = env?.id ?? ''
  const envKind = env?.kind ?? 'production'
  const capEnvId = env?.kind === 'preview' ? 'preview' : envId
  const envSearch = env && env.kind !== 'production' ? { env: env.id } : {}
  const storageKeyName = canvasStorageKey(org, project, envKind)

  const hasNonWorker = React.useMemo(() => services.some((s) => s.source.type !== 'worker'), [services])
  const gate = useReleaseGate(org, project, shouldQueryReleasePolicy(effRole, envKind, !hasNonWorker))
  const canDeploy = canDeployEnv(effRole, envKind, gate.effectivePolicy)
  const orgQ = useQuery({ ...q.org(org), retry: false })
  const orgData = orgQ.data ?? membership?.org
  const canTerminal = canUseTerminal(effRole, orgData, envKind)
  const canDataBrowser = canQueryDatabase(effRole, envKind, false)

  const canDeployService = React.useCallback(
    (svc: ServiceWithStatus): boolean => {
      if (!canDeploy || svc.paused) return false
      if (svc.source.type === 'worker') return false
      if (svc.kind === 'static' && !svc.source.repo_url) return false
      if (env?.status === 'pending_approval') return false
      return true
    },
    [canDeploy, env?.status],
  )

  // --- Auto-discovery queries (all parallel, cached, gracefully tolerating disabled capabilities) ---
  // Exclude D2 services: they are discovered via d2Q and use d2_binding edges exclusively.
  const dbServices = React.useMemo(
    () => services.filter((s) => s.source.type === 'database' && !s.d2),
    [services],
  )

  const dbLinkQueries = useQueries({
    queries: dbServices.map((db) => ({
      ...q.links(org, db.id),
      retry: false,
      staleTime: 15_000,
    })),
  })

  // Stabilize dbLinks reference across renders so pointermove/hover/tick never recompute topology/layout.
  const dbLinksRef = React.useRef<Record<string, DatabaseView | undefined>>({})
  const dbLinks = React.useMemo(() => {
    const prev = dbLinksRef.current
    const next: Record<string, DatabaseView | undefined> = {}
    let same = Object.keys(prev).length === dbServices.length
    for (let i = 0; i < dbServices.length; i++) {
      const id = dbServices[i]!.id
      const data = dbLinkQueries[i]?.data
      next[id] = data
      if (same && (!Object.prototype.hasOwnProperty.call(prev, id) || prev[id] !== data)) {
        same = false
      }
    }
    if (same) return prev
    dbLinksRef.current = next
    return next
  }, [dbServices, dbLinkQueries])

  const capsQ = useQuery({ ...q.capabilities(org, project), retry: false })
  const caps = capsQ.data

  const canQueryOrgWide =
    normalizeRole(membership?.role) === 'owner' || membership?.access_scope !== 'selected_projects'
  const sharedDbQ = useQuery({
    ...q.sharedDatabases(org, project),
    enabled: canQueryOrgWide,
    retry: false,
    staleTime: 30_000,
  })

  const storageCtx = React.useMemo(
    () => ({ org, project, environment: capEnvId }),
    [org, project, capEnvId],
  )
  const storageQ = useQuery({
    queryKey: storageKey(storageCtx),
    queryFn: () => storageApi.view(storageCtx),
    enabled: !!capEnvId && !!caps?.storage?.enabled,
    retry: false,
    staleTime: 30_000,
  })

  const d2Q = useQuery({
    queryKey: d2Key(org, project, capEnvId),
    queryFn: () => api.d2(org, project, capEnvId),
    enabled: !!capEnvId && !!caps?.d2?.enabled,
    retry: false,
    staleTime: 30_000,
  })

  const cronQ = useQuery({
    queryKey: qk.cronJobs(org, project, capEnvId),
    queryFn: () => api.cronJobs(org, project, capEnvId),
    enabled: !!capEnvId && !!caps?.cron?.enabled,
    retry: false,
    staleTime: 30_000,
  })

  const queuesQ = useQuery({
    ...q.queues(org, project, capEnvId, ''),
    enabled: !!capEnvId && !!caps?.queues?.enabled,
    retry: false,
    staleTime: 30_000,
  })

  const alarmsQ = useQuery({
    queryKey: [...qk.alarms(org, project, capEnvId), 'summary'] as const,
    queryFn: () => api.alarms(org, project, capEnvId, { limit: 1 }),
    enabled: !!capEnvId && !!caps?.alarms?.enabled,
    retry: false,
    staleTime: 30_000,
  })

  const depsQ = useQuery({
    ...q.projectDependencies(org, project, envId),
    enabled: !!envId,
    retry: false,
    staleTime: 15_000,
  })

  const otelEnabled = !!me.otel_plugin_enabled && !!caps?.otel?.enabled && !!envId
  const otelMapQ = useQuery({
    queryKey: ['org', org, 'project', project, 'otel', 'service-map', envId, '1h'] as const,
    queryFn: () => {
      const to = new Date()
      const from = new Date(to.getTime() - 60 * 60 * 1000)
      return otelAPI.projectServiceMap(org, project, {
        environment_id: envId,
        from: from.toISOString(),
        to: to.toISOString(),
      })
    },
    enabled: otelEnabled,
    retry: false,
    staleTime: 60_000,
  })
  const otelOverviewQ = useQuery({
    queryKey: qk.otelOverview(org, project, envId),
    queryFn: () => otelAPI.projectOverview(org, project, envId),
    enabled: otelEnabled,
    retry: false,
    staleTime: 60_000,
  })

  const [showArtifacts, setShowArtifacts] = React.useState(false)
  const discovered = React.useMemo(
    () =>
      buildProjectTopology({
        services,
        environmentId: envId,
        locale: lang,
        dbLinks,
        sharedDatabases: sharedDbQ.data,
        declaredDependencies: depsQ.data?.declared,
        inferredReferences: depsQ.data?.inferred,
        capabilities: caps,
        storageView: storageQ.data,
        d2View: d2Q.data,
        cronJobs: cronQ.data?.items,
        queues: queuesQ.data?.items,
        alarmConsumerServiceId: alarmsQ.data?.target?.consumer_service_id,
        otelEdges: otelMapQ.data?.edges,
        otelOverview: otelOverviewQ.data?.items,
      }),
    [
      services,
      envId,
      lang,
      dbLinks,
      sharedDbQ.data,
      depsQ.data,
      caps,
      storageQ.data,
      d2Q.data,
      cronQ.data,
      queuesQ.data,
      alarmsQ.data,
      otelMapQ.data,
      otelOverviewQ.data,
    ],
  )

  const { topology, count: isolated } = React.useMemo(
    () => canvasArtifacts(discovered, showArtifacts), [discovered, showArtifacts],
  )
  const layout = React.useMemo(() => computeCanvasLayout(topology), [topology])

  // --- Live ticker for building elapsed timers (only runs while at least one node is building) ---
  const hasBuilding = React.useMemo(
    () => topology.nodes.some((n) => n.runtimeState === 'building'),
    [topology.nodes],
  )
  const [nowMs, setNowMs] = React.useState(() => Date.now())
  React.useEffect(() => {
    if (!hasBuilding) return
    const id = window.setInterval(() => setNowMs(Date.now()), 1000)
    return () => window.clearInterval(id)
  }, [hasBuilding])

  // --- Viewport, pan, zoom, node drag offsets, selection, hover, context menu ---
  const viewportRef = React.useRef<HTMLDivElement | null>(null)
  const [viewportSize, setViewportSize] = React.useState({ w: 0, h: 0 })
  const [zoom, setZoom] = React.useState(1)
  const [pan, setPan] = React.useState({ x: 0, y: 0 })
  const [offsets, setOffsets] = React.useState<NodeOffsetMap>(() => loadCanvasOffsets(storageKeyName))
  const [selectedNodeId, setSelectedNodeId] = React.useState<string | null>(null)
  const [hoveredNodeId, setHoveredNodeId] = React.useState<string | null>(null)
  const [wirePreview, setWirePreview] = React.useState<{
    sourceId: string
    side: 'left' | 'right'
    fromX: number
    fromY: number
    curX: number
    curY: number
    hoverTargetId: string | null
  } | null>(null)
  const [ctxMenu, setCtxMenu] = React.useState<ContextMenuState | null>(null)
  const [deployOverrideSvc, setDeployOverrideSvc] = React.useState<ServiceWithStatus | null>(null)

  const zoomRef = React.useRef(zoom)
  zoomRef.current = zoom
  const dragRef = React.useRef<DragState | null>(null)
  const suppressClickRef = React.useRef(false)
  const suppressResetRafRef = React.useRef(0)
  const userNavigatedRef = React.useRef(false)
  const autoFittedKeyRef = React.useRef('')

  const suppressNextClick = React.useCallback(() => {
    suppressClickRef.current = true
    if (suppressResetRafRef.current) cancelAnimationFrame(suppressResetRafRef.current)
    suppressResetRafRef.current = requestAnimationFrame(() => {
      suppressResetRafRef.current = 0
      suppressClickRef.current = false
    })
  }, [])

  React.useEffect(
    () => () => {
      if (suppressResetRafRef.current) cancelAnimationFrame(suppressResetRafRef.current)
    },
    [],
  )

  const closeDrawer = React.useCallback(() => setSelectedNodeId(null), [])
  const selectNode = React.useCallback((id: string) => setSelectedNodeId(id), [])

  // Reload saved offsets when switching project or environment kind.
  React.useEffect(() => {
    setOffsets(loadCanvasOffsets(storageKeyName))
    setShowArtifacts(false)
    setSelectedNodeId(null)
    setCtxMenu(null)
    userNavigatedRef.current = false
    autoFittedKeyRef.current = ''
  }, [storageKeyName])

  // Measure viewport dimensions so auto-fit works cleanly across desktop & 390px mobile.
  React.useEffect(() => {
    const el = viewportRef.current
    if (!el) return
    const update = () => {
      const r = el.getBoundingClientRect()
      setViewportSize({ w: r.width, h: r.height })
    }
    update()
    const ro = new ResizeObserver(update)
    ro.observe(el)
    return () => ro.disconnect()
  }, [])

  const getBox = React.useCallback(
    (id: string): NodeBox => {
      const base = layout.boxes.get(id) ?? { x: 56, y: 52, w: SERVICE_CARD_W, h: SERVICE_CARD_H }
      const node = topology.nodeMap.get(id)
      const off =
        offsets[id] ??
        (node?.kind === 'domain' && node.targetServiceId ? offsets[node.targetServiceId] : undefined)
      if (!off) return base
      return { x: base.x + off.dx, y: base.y + off.dy, w: base.w, h: base.h }
    },
    [layout.boxes, offsets, topology.nodeMap],
  )

  const fitView = React.useCallback(
    (useBase = false) => {
      const vw = viewportSize.w || viewportRef.current?.clientWidth || 960
      const vh = viewportSize.h || viewportRef.current?.clientHeight || 560
      if (topology.nodes.length === 0) {
        setZoom(1)
        setPan({ x: 0, y: 0 })
        return
      }
      let minX = Infinity
      let minY = Infinity
      let maxX = -Infinity
      let maxY = -Infinity
      for (const n of topology.nodes) {
        const b = useBase ? (layout.boxes.get(n.id) ?? { x: 56, y: 52, w: SERVICE_CARD_W, h: SERVICE_CARD_H }) : getBox(n.id)
        minX = Math.min(minX, b.x)
        minY = Math.min(minY, b.y)
        maxX = Math.max(maxX, b.x + b.w)
        maxY = Math.max(maxY, b.y + b.h)
      }
      const contentW = Math.max(1, maxX - minX)
      const contentH = Math.max(1, maxY - minY)
      const padX = vw < 640 ? 18 : 48
      const padTop = vw < 640 ? 48 : 54
      const padBottom = vw < 640 ? 58 : 70
      const availW = Math.max(120, vw - padX * 2)
      const availH = Math.max(160, vh - padTop - padBottom)
      const scale = clamp(Math.min(availW / contentW, availH / contentH, 1), MIN_ZOOM, 1.0)
      const cx = (minX + maxX) / 2
      const cy = (minY + maxY) / 2
      setZoom(Number(scale.toFixed(2)))
      setPan({
        x: Math.round(vw / 2 / scale - cx),
        y: Math.round((padTop + availH / 2) / scale - cy),
      })
    },
    [viewportSize.w, viewportSize.h, topology.nodes, layout.boxes, getBox],
  )

  // Auto-fit whenever discovered topology changes until the user manually pans/zooms.
  const topologySig = React.useMemo(
    () => topology.nodes.map((n) => n.id).join(','),
    [topology.nodes],
  )
  React.useEffect(() => {
    if (viewportSize.w <= 0 || topology.nodes.length === 0 || userNavigatedRef.current) return
    const key = `${storageKeyName}:${viewportSize.w}x${viewportSize.h}:${topologySig}`
    if (autoFittedKeyRef.current === key) return
    autoFittedKeyRef.current = key
    fitView()
  }, [viewportSize.w, viewportSize.h, topology.nodes.length, topologySig, storageKeyName, fitView])

  // Cmd/Ctrl + Wheel zooms cleanly around pointer; normal scroll passes through to page.
  React.useEffect(() => {
    const el = viewportRef.current
    if (!el) return
    const onWheel = (e: WheelEvent) => {
      if (!e.metaKey && !e.ctrlKey) return
      e.preventDefault()
      const rect = el.getBoundingClientRect()
      const mx = e.clientX - rect.left
      const my = e.clientY - rect.top
      const factor = e.deltaY < 0 ? 1.1 : 0.91
      const prevZoom = zoomRef.current
      const nextZoom = Number(clamp(prevZoom * factor, MIN_ZOOM, MAX_ZOOM).toFixed(2))
      if (nextZoom === prevZoom) return
      userNavigatedRef.current = true
      zoomRef.current = nextZoom
      setZoom(nextZoom)
      setPan((prevPan) => ({
        x: prevPan.x + mx / nextZoom - mx / prevZoom,
        y: prevPan.y + my / nextZoom - my / prevZoom,
      }))
    }
    el.addEventListener('wheel', onWheel, { passive: false })
    return () => el.removeEventListener('wheel', onWheel)
  }, [])

  // Close context menu on outside click or Escape (taking priority over drawer Escape).
  React.useEffect(() => {
    if (!ctxMenu) return
    const close = () => setCtxMenu(null)
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape' || e.defaultPrevented) return
      if (
        document.querySelector(
          '[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"], [role="menu"][data-state="open"]',
        )
      ) {
        return
      }
      e.preventDefault()
      setCtxMenu(null)
    }
    window.addEventListener('pointerdown', close)
    window.addEventListener('keydown', onKey)
    return () => {
      window.removeEventListener('pointerdown', close)
      window.removeEventListener('keydown', onKey)
    }
  }, [ctxMenu])

  const invalidateOrgEnvVars = React.useCallback(
    () =>
      qc.invalidateQueries({
        predicate: (x) =>
          x.queryKey[0] === 'org' &&
          x.queryKey[1] === org &&
          x.queryKey[2] === 'env' &&
          x.queryKey[4] === 'variables',
      }),
    [qc, org],
  )

  const invalidateProjectDeps = React.useCallback(
    () => qc.invalidateQueries({ queryKey: ['org', org, 'project', project, 'dependencies'] }),
    [qc, org, project],
  )

  const resolveDbName = React.useCallback(
    (dbId: string) =>
      topology.nodeMap.get(dbId)?.name ?? topology.nodeMap.get(`shared-db:${dbId}`)?.name ?? dbId,
    [topology.nodeMap],
  )

  // --- Real Berth Mutations ---
  const linkDbMut = useMutation({
    mutationFn: ({ dbId, serviceId }: { dbId: string; serviceId: string }) => api.addLink(org, dbId, serviceId),
    onSuccess: (view, { dbId, serviceId }) => {
      qc.setQueryData(qk.links(org, dbId), view)
      void qc.invalidateQueries({ queryKey: qk.sharedDatabases(org, project) })
      void invalidateProjectDeps()
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void invalidateOrgEnvVars()
      const srcName = topology.nodeMap.get(serviceId)?.name ?? serviceId
      const dstName = resolveDbName(dbId)
      toast(ct.connect.linked(srcName, dstName))
    },
    onError: (e) => toastError(t, e),
  })

  const unlinkDbMut = useMutation({
    mutationFn: ({ dbId, serviceId }: { dbId: string; serviceId: string }) => api.deleteLink(org, dbId, serviceId),
    onSuccess: (_, { dbId, serviceId }) => {
      void qc.invalidateQueries({ queryKey: qk.links(org, dbId) })
      void qc.invalidateQueries({ queryKey: qk.sharedDatabases(org, project) })
      void invalidateProjectDeps()
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void invalidateOrgEnvVars()
      const srcName = topology.nodeMap.get(serviceId)?.name ?? serviceId
      const dstName = resolveDbName(dbId)
      toast(ct.connect.unlinked(srcName, dstName))
    },
    onError: (e) => toastError(t, e),
  })

  const addDepMut = useMutation({
    mutationFn: (input: AddServiceDependencyInput) => api.addProjectDependency(org, project, input),
    onSuccess: (_, input) => {
      void invalidateProjectDeps()
      if (input.env_key) void invalidateOrgEnvVars()
      const srcName = topology.nodeMap.get(input.source_service_id)?.name ?? input.source_service_id
      const dstName = topology.nodeMap.get(input.target_service_id)?.name ?? input.target_service_id
      toast(ct.connect.linked(srcName, dstName))
    },
    onError: (e) => toastError(t, e),
  })

  const removeDepMut = useMutation({
    mutationFn: ({ sourceId, targetId }: { sourceId: string; targetId: string }) =>
      api.deleteProjectDependency(org, project, sourceId, targetId),
    onSuccess: (_, { sourceId, targetId }) => {
      void invalidateProjectDeps()
      const srcName = topology.nodeMap.get(sourceId)?.name ?? sourceId
      const dstName = topology.nodeMap.get(targetId)?.name ?? targetId
      toast(ct.connect.unlinked(srcName, dstName))
    },
    onError: (e) => toastError(t, e),
  })

  const bindD2Mut = useMutation({
    mutationFn: (serviceId: string) => api.bindD2Service(org, project, serviceId),
    onSuccess: (_, serviceId) => {
      // Do not write the prod-only bindD2Service response into a preview cache key; invalidate all D2 env keys.
      void qc.invalidateQueries({ queryKey: d2Key(org, project) })
      void invalidateProjectDeps()
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void invalidateOrgEnvVars()
      const srcName = topology.nodeMap.get(serviceId)?.name ?? serviceId
      toast(ct.connect.linked(srcName, 'D2'))
    },
    onError: (e) => toastError(t, e),
  })

  const unbindD2Mut = useMutation({
    mutationFn: (serviceId: string) => api.unbindD2Service(org, project, serviceId),
    onSuccess: (_, serviceId) => {
      void qc.invalidateQueries({ queryKey: d2Key(org, project) })
      void invalidateProjectDeps()
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void invalidateOrgEnvVars()
      const srcName = topology.nodeMap.get(serviceId)?.name ?? serviceId
      toast(ct.connect.unlinked(srcName, 'D2'))
    },
    onError: (e) => toastError(t, e),
  })

  const deployMut = useMutation({
    mutationFn: ({ svc, override }: { svc: ServiceWithStatus; override?: string }) =>
      api.deploy(org, svc.id, { environment_id: envId, ...(override ? { override_reason: override } : {}) }),
    onSuccess: (d, { svc }) => {
      setDeployOverrideSvc(null)
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void qc.invalidateQueries({ queryKey: qk.pendingApprovals(org) })
      void qc.invalidateQueries({ queryKey: qk.production(org, svc.id) })
      if (envId) void qc.invalidateQueries({ queryKey: qk.deployments(org, svc.id, envId) })
      toast(d.awaiting_approval ? t.status.awaiting_approval : ct.menu.deployQueued(svc.name))
    },
    onError: (e, { svc }) => {
      if (gate.owner && gate.refuse(e)) {
        setDeployOverrideSvc(svc)
        return
      }
      releaseToast(t, e)
    },
  })

  const triggerDeploy = React.useCallback(
    (svc: ServiceWithStatus) => {
      if (!canDeployService(svc)) return
      if (gate.owner && gate.frozen) {
        setDeployOverrideSvc(svc)
        return
      }
      deployMut.mutate({ svc })
    },
    [canDeployService, gate.owner, gate.frozen, deployMut],
  )

  const pauseMut = useMutation({
    mutationFn: (svc: ServiceWithStatus) => api.pauseService(org, svc.id),
    onSuccess: (r, svc) => {
      qc.setQueryData(qk.service(org, svc.id), r.service)
      void qc.invalidateQueries({ queryKey: qk.service(org, svc.id) })
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      toast(ct.menu.pausedToast(svc.name))
    },
    onError: (e) => toastError(t, e),
  })

  const resumeMut = useMutation({
    mutationFn: (svc: ServiceWithStatus) => api.resumeService(org, svc.id),
    onSuccess: (r, svc) => {
      qc.setQueryData(qk.service(org, svc.id), r.service)
      void qc.invalidateQueries({ queryKey: qk.service(org, svc.id) })
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      if (r.not_started?.length) {
        toast(t.settings.resumePartial(r.not_started.map((e) => e.name).join(', ')), 'warn')
      } else {
        toast(ct.menu.resumedToast(svc.name))
      }
    },
    onError: (e) => toastError(t, e),
  })

  const busyLink =
    linkDbMut.isPending ||
    unlinkDbMut.isPending ||
    bindD2Mut.isPending ||
    unbindD2Mut.isPending ||
    addDepMut.isPending ||
    removeDepMut.isPending

  // Can a wire dragged from sourceId connect to targetNode?
  const canWireConnect = React.useCallback(
    (sourceId: string, targetNode: ProjectCanvasNode): boolean => {
      if (sourceId === targetNode.id) return false
      const src = topology.nodeMap.get(sourceId)
      if (!src) return false
      const srcIsApp = src.tier === 1 && !!src.service
      const dstIsDb = targetNode.kind === 'database' || targetNode.kind === 'shared_database' || targetNode.kind === 'd2'
      const srcIsDb = src.kind === 'database' || src.kind === 'shared_database' || src.kind === 'd2'
      const dstIsApp = targetNode.tier === 1 && !!targetNode.service
      return (srcIsApp && dstIsDb) || (srcIsDb && dstIsApp) || (srcIsApp && dstIsApp)
    },
    [topology.nodeMap],
  )

  const commitWireConnection = React.useCallback(
    (aId: string, bId: string, side: 'left' | 'right') => {
      const a = topology.nodeMap.get(aId)
      const b = topology.nodeMap.get(bId)
      if (!a || !b) return
      if (a.tier === 1 && b.tier === 1 && a.service && b.service) {
        const caller = side === 'left' ? b : a
        const target = side === 'left' ? a : b
        if (topology.edges.some((e) => e.kind === 'service_dep' && e.source === caller.id && e.target === target.id)) {
          toast(ct.connect.alreadyLinked(caller.name, target.name))
          return
        }
        addDepMut.mutate({ source_service_id: caller.service!.id, target_service_id: target.service!.id })
        return
      }
      const appNode = a.tier === 1 ? a : b
      const dbNode = a.tier === 1 ? b : a
      if (!appNode.service) return
      if (dbNode.kind === 'd2') {
        if (topology.edges.some((e) => e.kind === 'd2_binding' && e.source === appNode.id)) {
          toast(ct.connect.alreadyLinked(appNode.name, dbNode.name))
          return
        }
        bindD2Mut.mutate(appNode.service.id)
        return
      }
      const dbId = dbNode.sharedDb?.id ?? dbNode.service?.id
      if (!dbId) return
      if (topology.edges.some((e) => e.kind === 'db_link' && e.consumerServiceId === appNode.id && e.dbId === dbId)) {
        toast(ct.connect.alreadyLinked(appNode.name, dbNode.name))
        return
      }
      linkDbMut.mutate({ dbId, serviceId: appNode.service.id })
    },
    [topology, addDepMut, bindD2Mut, linkDbMut, ct.connect],
  )

  // Convert viewport client coordinates to stage coordinates.
  const clientToStage = React.useCallback(
    (clientX: number, clientY: number) => {
      const rect = viewportRef.current?.getBoundingClientRect()
      if (!rect) return { x: 0, y: 0 }
      return {
        x: (clientX - rect.left) / zoom - pan.x,
        y: (clientY - rect.top) / zoom - pan.y,
      }
    },
    [zoom, pan.x, pan.y],
  )

  const findWireDropTarget = React.useCallback(
    (sourceId: string, stageX: number, stageY: number): string | null => {
      for (const n of topology.nodes) {
        if (!canWireConnect(sourceId, n)) continue
        const b = getBox(n.id)
        if (stageX >= b.x - 16 && stageX <= b.x + b.w + 16 && stageY >= b.y - 16 && stageY <= b.y + b.h + 16) {
          return n.id
        }
      }
      return null
    },
    [topology.nodes, canWireConnect, getBox],
  )

  const onPointerMove = (e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current
    if (!drag || e.pointerId !== drag.pointerId) return
    if (drag.kind === 'pan') {
      const dist = Math.hypot(e.clientX - drag.startX, e.clientY - drag.startY)
      if (!drag.moved && dist <= 3) return
      if (!drag.captured) {
        drag.captured = true
        userNavigatedRef.current = true
        try { viewportRef.current?.setPointerCapture(drag.pointerId) } catch { /* ignore */ }
      }
      drag.moved = true
      const dx = (e.clientX - drag.startX) / zoom
      const dy = (e.clientY - drag.startY) / zoom
      setPan({ x: drag.origX + dx, y: drag.origY + dy })
      return
    }
    if (drag.kind === 'node') {
      const dist = Math.hypot(e.clientX - drag.startX, e.clientY - drag.startY)
      if (!drag.moved && dist <= 4) return
      if (!drag.captured) {
        drag.captured = true
        userNavigatedRef.current = true
        try { viewportRef.current?.setPointerCapture(drag.pointerId) } catch { /* ignore */ }
      }
      drag.moved = true
      const dx = (e.clientX - drag.startX) / zoom
      const dy = (e.clientY - drag.startY) / zoom
      setOffsets((prev) => ({
        ...prev,
        [drag.id]: { dx: drag.origDx + dx, dy: drag.origDy + dy },
      }))
      return
    }
    if (drag.kind === 'wire') {
      const pt = clientToStage(e.clientX, e.clientY)
      const hoverTargetId = findWireDropTarget(drag.sourceId, pt.x, pt.y)
      drag.curX = pt.x
      drag.curY = pt.y
      drag.hoverTargetId = hoverTargetId
      setWirePreview({ ...drag })
    }
  }

  const onPointerUp = (e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current
    if (!drag || e.pointerId !== drag.pointerId) return
    if (drag.kind === 'wire' || drag.captured) {
      try { viewportRef.current?.releasePointerCapture(drag.pointerId) } catch { /* ignore */ }
    }
    if (drag.kind === 'pan') {
      if (drag.moved) suppressNextClick()
    } else if (drag.kind === 'node') {
      if (drag.moved) {
        suppressNextClick()
        setOffsets((cur) => {
          saveCanvasOffsets(storageKeyName, cur)
          return cur
        })
      }
    } else if (drag.kind === 'wire') {
      suppressNextClick()
      if (drag.hoverTargetId) {
        commitWireConnection(drag.sourceId, drag.hoverTargetId, drag.side)
      }
      setWirePreview(null)
    }
    dragRef.current = null
  }

  const onPointerCancel = (e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current
    if (!drag || e.pointerId !== drag.pointerId) return
    if (drag.kind === 'wire' || drag.captured) {
      try { viewportRef.current?.releasePointerCapture(drag.pointerId) } catch { /* ignore */ }
    }
    if (drag.kind === 'pan') {
      if (drag.moved) {
        suppressNextClick()
        setPan({ x: drag.origX, y: drag.origY })
      }
    } else if (drag.kind === 'node') {
      if (drag.moved) {
        suppressNextClick()
        setOffsets((prev) => {
          if (drag.hadOrig) {
            return { ...prev, [drag.id]: { dx: drag.origDx, dy: drag.origDy } }
          }
          const next = { ...prev }
          delete next[drag.id]
          return next
        })
      }
    } else if (drag.kind === 'wire') {
      suppressNextClick()
      setWirePreview(null)
    }
    dragRef.current = null
  }

  const resetLayout = () => {
    setOffsets({})
    saveCanvasOffsets(storageKeyName, {})
    setSelectedNodeId(null)
    userNavigatedRef.current = false
    fitView(true)
  }

  const hasConnectableDb = React.useMemo(
    () => topology.nodes.some((n) => n.kind === 'database' || n.kind === 'shared_database' || n.kind === 'd2'),
    [topology.nodes],
  )
  const appServiceCount = React.useMemo(
    () => topology.nodes.filter((n) => n.tier === 1 && !!n.service).length,
    [topology.nodes],
  )

  const focusNodeId = wirePreview ? wirePreview.sourceId : hoveredNodeId ?? selectedNodeId
  const selectedNode = selectedNodeId ? topology.nodeMap.get(selectedNodeId) : undefined
  const ctxNode = ctxMenu ? topology.nodeMap.get(ctxMenu.nodeId) : undefined
  const hasCustomOffsets = Object.keys(offsets).length > 0

  // Precompute geometry once per edge (shared by SVG paths and midpoint labels), separating
  // side-port fan-out from adjacent vertical links and offsetting bidirectional pairs.
  const edgeGeometries = React.useMemo(() => {
    const edgePairs = new Set(topology.edges.filter((e) => e.kind !== 'domain').map((e) => `${e.source}->${e.target}`))
    const meta = new Map<string, { srcBox: NodeBox; dstBox: NodeBox; skipSameCol: boolean; usesSidePort: boolean }>()
    const bySourceSide = new Map<string, string[]>()

    for (const e of topology.edges) {
      const srcBox = getBox(e.source)
      const dstBox = getBox(e.target)
      const sameCol = e.kind !== 'domain' && Math.abs(srcBox.x - dstBox.x) < srcBox.w * 0.45
      let skipSameCol = false
      if (sameCol) {
        const topY = Math.min(srcBox.y + srcBox.h, dstBox.y + dstBox.h)
        const botY = Math.max(srcBox.y, dstBox.y)
        skipSameCol = topology.nodes.some((other) => {
          if (other.id === e.source || other.id === e.target || other.kind === 'domain') return false
          const ob = getBox(other.id)
          return Math.abs(ob.x - srcBox.x) < srcBox.w * 0.45 && ob.y + ob.h > topY && ob.y < botY
        })
      }
      const usesSidePort = e.kind !== 'domain' && (!sameCol || skipSameCol)
      meta.set(e.id, { srcBox, dstBox, skipSameCol, usesSidePort })
      if (usesSidePort) {
        const arr = bySourceSide.get(e.source) ?? []
        arr.push(e.id)
        bySourceSide.set(e.source, arr)
      }
    }

    const sideOffsets = new Map<string, number>()
    for (const ids of bySourceSide.values()) {
      const mid = (ids.length - 1) / 2
      ids.forEach((id, i) => sideOffsets.set(id, (i - mid) * 10))
    }

    const out = new Map<string, ReturnType<typeof computeEdgeGeometry>>()
    for (const e of topology.edges) {
      const m = meta.get(e.id)!
      const bidirectional = e.kind !== 'domain' && edgePairs.has(`${e.target}->${e.source}`)
      out.set(
        e.id,
        computeEdgeGeometry(m.srcBox, m.dstBox, e.kind, sideOffsets.get(e.id) ?? 0, m.skipSameCol, bidirectional),
      )
    }
    return out
  }, [topology.edges, topology.nodes, getBox])

  const dotStep = Math.max(12, Math.round(20 * zoom))

  return (
    <div
      ref={viewportRef}
      data-testid="project-canvas"
      className="relative h-[calc(100dvh-230px)] min-h-[520px] max-h-[820px] w-full cursor-grab touch-none overflow-hidden rounded-xl border border-border-light bg-bg select-none active:cursor-grabbing"
      style={{
        backgroundImage: 'radial-gradient(circle, var(--border) 1px, transparent 1px)',
        backgroundSize: `${dotStep}px ${dotStep}px`,
        backgroundPosition: `${Math.round(pan.x * zoom)}px ${Math.round(pan.y * zoom)}px`,
      }}
      onPointerDown={(e) => {
        if (e.button !== 0) return
        if ((e.target as HTMLElement).closest('[data-canvas-node],[data-canvas-ui]')) return
        setCtxMenu(null)
        dragRef.current = {
          kind: 'pan',
          pointerId: e.pointerId,
          captured: false,
          startX: e.clientX,
          startY: e.clientY,
          origX: pan.x,
          origY: pan.y,
          moved: false,
        }
      }}
      onClick={(e) => {
        if (suppressClickRef.current) {
          suppressClickRef.current = false
          return
        }
        if ((e.target as HTMLElement).closest('[data-canvas-node],[data-canvas-ui]')) return
        setCtxMenu(null)
        if (selectedNodeId) setSelectedNodeId(null)
      }}
      onPointerMove={onPointerMove}
      onPointerUp={onPointerUp}
      onPointerCancel={onPointerCancel}
    >
      {/* Top-Left Auto-Discovery Summary Pill */}
      <div data-canvas-ui className="pointer-events-none absolute left-3.5 top-3.5 z-10 flex cursor-default flex-wrap items-center gap-2">
        <span className="pointer-events-auto inline-flex items-center gap-2 rounded-md border border-border-light bg-surface/90 px-2.5 py-1 font-mono text-[11px] tabular-nums text-description backdrop-blur-xs">
          <span>{ct.toolbar.summary(topology.nodes.filter((n) => n.kind !== 'domain').length, topology.linkCount)}</span>
          {topology.otelEdgeCount > 0 && (
            <span className="inline-flex items-center gap-1 border-l border-border-light pl-2 text-success-fg">
              <Dot tone="ok" />
              {ct.toolbar.otelLive}
            </span>
          )}
        </span>
        {wirePreview && (() => {
          const src = topology.nodeMap.get(wirePreview.sourceId)
          const hov = wirePreview.hoverTargetId ? topology.nodeMap.get(wirePreview.hoverTargetId) : undefined
          let label = ct.connect.dragHint
          if (src && hov) {
            if (src.tier === 1 && hov.tier === 1) {
              const caller = wirePreview.side === 'left' ? hov : src
              const target = wirePreview.side === 'left' ? src : hov
              label = ct.connect.dropToConnect(caller.name, target.name)
            } else {
              const caller = src.tier === 1 ? src : hov
              const target = src.tier === 1 ? hov : src
              label = ct.connect.dropToConnect(caller.name, target.name)
            }
          }
          return (
            <span className="pointer-events-auto rounded-md border border-primary/40 bg-surface/95 px-2.5 py-1 font-mono text-[11px] text-title shadow-xs">
              {label}
            </span>
          )
        })()}
      </div>

      {/* Top-Right Floating + Create Menu (Screenshot 1) */}
      {canWrite && (
        <div data-canvas-ui className="absolute right-3.5 top-3.5 z-20 cursor-default">
          <Menu>
            <MenuTrigger asChild>
              <Button variant="outline" size="sm" className="bg-surface/95 shadow-xs backdrop-blur-xs" data-testid="canvas-create-button">
                <Plus className="size-3.5" />
                {ct.toolbar.create}
              </Button>
            </MenuTrigger>
            <MenuContent align="end" className="w-56">
              <MenuItem asChild>
                <Link to="/o/$org/projects/$project/new" params={{ org, project }}>
                  <Plus />
                  {t.project.newService}
                </Link>
              </MenuItem>
              <MenuItem onSelect={() => setStaticOpen(true)}><Globe />{t.staticSite.wizardCardTitle}</MenuItem>
              <MenuItem asChild>
                <Link to="/o/$org/projects/$project/database" params={{ org, project }}>
                  <Database />
                  {t.project.addDatabase}
                </Link>
              </MenuItem>
              <MenuSeparator />
              <MenuItem asChild>
                <Link to="/o/$org/projects/$project/templates" params={{ org, project }}>
                  <LayoutTemplate />
                  {t.wizard.fromTemplate}
                </Link>
              </MenuItem>
              <MenuItem asChild>
                <Link to="/o/$org/projects/$project/compose" params={{ org, project }}>
                  <FileCode2 />
                  {t.wizard.fromCompose}
                </Link>
              </MenuItem>
            </MenuContent>
          </Menu>
        </div>
      )}

      <NewStaticSiteDialog org={org} project={project} open={staticOpen} onOpenChange={setStaticOpen} />
      {/* Pannable & Zoomable Stage */}
      <div
        className="absolute left-0 top-0"
        style={{
          width: layout.stageW,
          height: layout.stageH,
          transform: `scale(${zoom}) translate(${pan.x}px, ${pan.y}px)`,
          transformOrigin: '0 0',
        }}
      >
        {/* SVG Edges Layer (Smooth Bezier & Vertical Connections) */}
        <svg
          width={layout.stageW}
          height={layout.stageH}
          className="pointer-events-none absolute inset-0 overflow-visible"
        >
          {topology.edges.map((e) => {
            const geom = edgeGeometries.get(e.id)
            if (!geom) return null
            const related = !focusNodeId || focusNodeId === e.source || focusNodeId === e.target
            const isHighlighted = !!focusNodeId && related
            const stroke = e.errored
              ? 'var(--danger)'
              : isHighlighted
                ? 'var(--text-subtitle)'
                : 'var(--text-helper)'
            return (
              <g key={e.id} opacity={related ? (isHighlighted ? 0.95 : 0.62) : 0.16}>
                <path
                  d={geom.d}
                  fill="none"
                  stroke={stroke}
                  strokeWidth={isHighlighted ? 1.9 : 1.35}
                  strokeDasharray={e.kind === 'env_ref' && !e.animated ? '4 4' : undefined}
                  className={e.animated ? 'canvas-edge-flow' : undefined}
                />
                {e.kind !== 'domain' && (
                  <>
                    <circle cx={geom.x1} cy={geom.y1} r={2.5} fill={stroke} />
                    <circle cx={geom.x2} cy={geom.y2} r={2.5} fill={stroke} />
                  </>
                )}
              </g>
            )
          })}

          {/* Live Drag-to-Connect Wire */}
          {wirePreview && (() => {
            const dx = Math.max(48, Math.abs(wirePreview.curX - wirePreview.fromX) * 0.45)
            const dir = wirePreview.curX >= wirePreview.fromX ? 1 : -1
            const d = `M ${wirePreview.fromX} ${wirePreview.fromY} C ${wirePreview.fromX + dir * dx} ${wirePreview.fromY}, ${wirePreview.curX - dir * dx} ${wirePreview.curY}, ${wirePreview.curX} ${wirePreview.curY}`
            return (
              <g>
                <path
                  d={d}
                  fill="none"
                  stroke={wirePreview.hoverTargetId ? 'var(--success)' : 'var(--primary)'}
                  strokeWidth={2}
                  className="canvas-edge-flow"
                />
                <circle cx={wirePreview.fromX} cy={wirePreview.fromY} r={3.5} fill="var(--primary)" />
                <circle
                  cx={wirePreview.curX}
                  cy={wirePreview.curY}
                  r={4}
                  fill={wirePreview.hoverTargetId ? 'var(--success)' : 'var(--primary)'}
                />
              </g>
            )
          })()}
        </svg>

        {/* Midpoint Edge Labels (shown cleanly when hovering/selecting an incident node or OTel live edge) */}
        {topology.edges.map((e) => {
          if (e.kind === 'domain') return null
          const related = !!focusNodeId && (focusNodeId === e.source || focusNodeId === e.target)
          if (!related && e.kind !== 'otel_trace') return null
          const geom = edgeGeometries.get(e.id)
          if (!geom) return null
          return (
            <span
              key={`lbl:${e.id}`}
              style={{ left: geom.mx, top: geom.my }}
              className={cn(
                'pointer-events-none absolute z-[2] -translate-x-1/2 -translate-y-1/2 max-w-48 truncate rounded-full border px-2 py-0.5 font-mono text-[10px] tabular-nums shadow-xs',
                e.errored
                  ? 'border-danger-border bg-danger-bg text-danger-fg'
                  : 'border-border-light bg-surface/95 text-subtitle',
              )}
            >
              {e.label}
            </span>
          )
        })}

        {/* Nodes Layer */}
        {topology.nodes.map((node) => {
          const box = getBox(node.id)
          const isSelected = selectedNodeId === node.id
          const isConnected =
            !focusNodeId ||
            focusNodeId === node.id ||
            topology.edges.some(
              (e) => (e.source === focusNodeId && e.target === node.id) || (e.target === focusNodeId && e.source === node.id),
            )
          const isWireDropHover = wirePreview?.hoverTargetId === node.id
          const isWireEligible = wirePreview ? canWireConnect(wirePreview.sourceId, node) : false

          // Tier 0: Compact External Domain Pill Node (e.g. "🌐 acme.com")
          if (node.kind === 'domain' && node.publicUrl) {
            return (
              <div
                key={node.id}
                data-canvas-node={node.id}
                style={{ left: box.x, top: box.y, width: DOMAIN_CARD_W, height: DOMAIN_CARD_H }}
                onMouseEnter={() => setHoveredNodeId(node.id)}
                onMouseLeave={() => setHoveredNodeId(null)}
                className={cn(
                  'absolute z-[3] flex items-center rounded-md border border-border bg-surface px-3 shadow-xs transition-[border-color,opacity]',
                  !isConnected && 'opacity-30',
                )}
              >
                <a
                  href={node.publicUrl}
                  target="_blank"
                  rel="noreferrer"
                  onClick={(ev) => ev.stopPropagation()}
                  className="inline-flex min-w-0 flex-1 items-center gap-2 font-mono text-xs text-title hover:underline"
                  title={node.publicUrl}
                >
                  <Globe className="size-3.5 shrink-0 text-description" />
                  <span className="truncate">{node.name}</span>
                </a>
              </div>
            )
          }

          const svc = node.service
          const status = envStatusKey(node.envStatus)
          const buildingElapsed =
            node.runtimeState === 'building' ? formatElapsedSince(node.updatedAt, nowMs) : undefined
          const showPortRight = canWrite && node.tier === 1 && !!svc && (hasConnectableDb || appServiceCount > 1)
          const showPortLeft =
            canWrite &&
            (((node.kind === 'database' || node.kind === 'shared_database' || node.kind === 'd2') && appServiceCount > 0) ||
              (node.tier === 1 && !!svc && appServiceCount > 1))

          const startNodeDrag = (e: React.PointerEvent<HTMLDivElement>) => {
            if (e.button !== 0) return
            if ((e.target as HTMLElement).closest('a,button,[data-port-handle]')) return
            e.stopPropagation()
            setCtxMenu(null)
            const existing = offsets[node.id]
            const cur = existing ?? { dx: 0, dy: 0 }
            dragRef.current = {
              kind: 'node',
              pointerId: e.pointerId,
              captured: false,
              id: node.id,
              startX: e.clientX,
              startY: e.clientY,
              origDx: cur.dx,
              origDy: cur.dy,
              hadOrig: !!existing,
              moved: false,
            }
          }

          const startWireDrag = (side: 'left' | 'right') => (e: React.PointerEvent<HTMLButtonElement>) => {
            if (e.button !== 0) return
            e.stopPropagation()
            setCtxMenu(null)
            try { viewportRef.current?.setPointerCapture(e.pointerId) } catch { /* ignore */ }
            const fromX = side === 'right' ? box.x + box.w : box.x
            const fromY = box.y + box.h / 2
            const state: Extract<DragState, { kind: 'wire' }> = {
              kind: 'wire',
              pointerId: e.pointerId,
              sourceId: node.id,
              side,
              fromX,
              fromY,
              curX: fromX,
              curY: fromY,
              hoverTargetId: null,
            }
            dragRef.current = state
            setWirePreview({ ...state })
          }

          const onContextMenu = (e: React.MouseEvent<HTMLDivElement>) => {
            e.preventDefault()
            e.stopPropagation()
            const rect = viewportRef.current?.getBoundingClientRect()
            if (!rect) return
            const x = clamp(e.clientX - rect.left, 12, Math.max(12, rect.width - 236))
            const y = clamp(e.clientY - rect.top, 12, Math.max(12, rect.height - 260))
            setCtxMenu({ nodeId: node.id, x, y })
          }

          return (
            <article
              key={node.id}
              data-canvas-node={node.id}
              data-testid={svc ? 'service-card' : `canvas-node-${node.kind}`}
              style={{ left: box.x, top: box.y, width: box.w, minHeight: box.h }}
              onMouseEnter={() => setHoveredNodeId(node.id)}
              onMouseLeave={() => setHoveredNodeId(null)}
              onPointerDown={startNodeDrag}
              onContextMenu={onContextMenu}
              onClick={(e) => {
                if ((e.target as HTMLElement).closest('a,button,[data-port-handle]')) return
                e.stopPropagation()
                if (suppressClickRef.current) {
                  suppressClickRef.current = false
                  return
                }
                setCtxMenu(null)
                setSelectedNodeId(node.id)
              }}
              className={cn(
                'group absolute z-[3] flex cursor-grab flex-col justify-between rounded-lg border bg-surface px-3.5 py-3 shadow-xs transition-[border-color,box-shadow,opacity] active:cursor-grabbing',
                isWireDropHover
                  ? 'border-success ring-2 ring-success/30'
                  : isWireEligible
                    ? 'border-primary/60 ring-1 ring-primary/20'
                    : isSelected
                      ? 'border-primary ring-2 ring-primary/15'
                      : node.runtimeState === 'failed'
                        ? 'border-danger-border hover:border-danger'
                        : 'border-border hover:border-subtitle',
                !isConnected && !isWireEligible && 'opacity-30',
              )}
            >
              {/* Connection Port Handles (drag to auto-connect DB / D2) */}
              {showPortRight && (
                <button
                  type="button"
                  data-port-handle="out"
                  onPointerDown={startWireDrag('right')}
                  title={ct.connect.dragHint}
                  aria-label={ct.connect.dragHint}
                  className="absolute -right-2 top-1/2 z-10 flex size-4 -translate-y-1/2 cursor-crosshair items-center justify-center rounded-full border border-border bg-surface text-description opacity-0 shadow-xs transition-opacity hover:border-primary hover:text-primary group-hover:opacity-100 focus-visible:opacity-100"
                >
                  <span className="size-1.5 rounded-full bg-current" />
                </button>
              )}
              {showPortLeft && (
                <button
                  type="button"
                  data-port-handle="in"
                  onPointerDown={startWireDrag('left')}
                  title={ct.connect.dragHint}
                  aria-label={ct.connect.dragHint}
                  className={cn(
                    'absolute -left-2 top-1/2 z-10 flex size-4 -translate-y-1/2 cursor-crosshair items-center justify-center rounded-full border border-border bg-surface text-description shadow-xs transition-opacity hover:border-primary hover:text-primary',
                    isWireEligible ? 'border-primary text-primary opacity-100' : 'opacity-0 group-hover:opacity-100 focus-visible:opacity-100',
                  )}
                >
                  <span className="size-1.5 rounded-full bg-current" />
                </button>
              )}

              {/* Card Header: Icon Square + Service Name Link + Type/Runtime Subtitle */}
              <div className="flex items-start gap-2.5">
                <span
                  className={cn(
                    'flex size-8 shrink-0 items-center justify-center rounded-md border',
                    nodeIconToneCls(node.kind),
                  )}
                >
                  <NodeIcon kind={node.kind} />
                </span>
                <div className="min-w-0 flex-1">
                  {svc ? (
                    <Link
                      to="/o/$org/services/$service"
                      params={{ org, service: svc.id }}
                      search={envSearch}
                      onClick={(ev) => ev.stopPropagation()}
                      className="block truncate font-mono text-sm font-semibold text-title hover:underline"
                      title={node.name}
                    >
                      {node.name}
                    </Link>
                  ) : (
                    <div className="truncate font-mono text-sm font-semibold text-title" title={node.name}>
                      {node.name}
                    </div>
                  )}
                  <div className="truncate font-desc text-xs text-description" title={node.kind === 'static' ? undefined : node.subtitle}>
                    {node.kind === 'static' ? <StaticSummary status={node.envStatus} /> : node.subtitle}
                  </div>
                </div>
              </div>

              {/* Runtime Status Line (Screenshot 1: ● Running · 2 replicas / ● Building · 1m 12s / ● Running · backup daily 02:00) */}
              <div className="mt-2.5 flex items-center justify-between gap-2 text-xs">
                {svc?.paused ? (
                  <DeployStatusBadge paused runtimeStatus={node.envStatus?.runtime_status} status={status} />
                ) : (
                  <span className="inline-flex min-w-0 items-center gap-1.5 font-desc text-subtitle">
                    <Dot
                      tone={
                        node.runtimeState === 'running'
                          ? 'ok'
                          : node.runtimeState === 'building' ||
                              node.runtimeState === 'degraded' ||
                              node.runtimeState === 'awaiting_approval'
                            ? 'warn'
                            : node.runtimeState === 'failed'
                              ? 'danger'
                              : 'neutral'
                      }
                    />
                    <span className="truncate">
                      {node.runtimeState === 'running'
                        ? node.backupSummary
                          ? `${ct.status.running} · ${node.backupSummary}`
                          : node.kind !== 'static' && (node.kind === 'compose' || node.replicas > 1)
                            ? `${ct.status.running} · ${ct.status.replicas(node.replicas)}`
                            : ct.status.running
                        : node.runtimeState === 'building'
                          ? buildingElapsed
                            ? `${ct.status.building} · ${buildingElapsed}`
                            : ct.status.building
                          : node.runtimeState === 'awaiting_approval'
                            ? ct.status.awaitingApproval
                            : node.runtimeState === 'failed'
                              ? ct.status.failed
                              : node.runtimeState === 'degraded'
                                ? ct.status.degraded
                                : ct.status.idle}
                    </span>
                  </span>
                )}
                {node.otel && node.otel.requests1h > 0 && (
                  <span className="shrink-0 font-mono text-[10.5px] tabular-nums text-description">
                    {Math.round(node.otel.p95Ms1h)}ms
                  </span>
                )}
              </div>

              {/* Footer Metadata: Volume (pg-data · 18 GB) and/or Public Domain External Link */}
              {(node.volumeLabel || (node.publicUrl && node.domainHost)) && (
                <div className="mt-2.5 flex flex-wrap items-center justify-between gap-2 border-t border-border-light pt-2 text-[11px] text-description">
                  {node.volumeLabel && (
                    <span className="inline-flex min-w-0 items-center gap-1.5 truncate font-mono" title={node.volumeLabel}>
                      <HardDrive className="size-3 shrink-0 text-helper" />
                      <span className="truncate">{node.volumeLabel}</span>
                    </span>
                  )}
                  {node.publicUrl && node.domainHost && (
                    <a
                      href={node.publicUrl}
                      target="_blank"
                      rel="noreferrer"
                      onClick={(ev) => ev.stopPropagation()}
                      className="inline-flex min-w-0 items-center gap-1.5 truncate font-mono text-description transition-colors hover:text-title"
                      title={node.publicUrl}
                    >
                      <ExternalLink className="size-3 shrink-0 text-helper" />
                      <span className="truncate">{node.domainHost}</span>
                    </a>
                  )}
                </div>
              )}
            </article>
          )
        })}
      </div>

      {/* Bottom-Left Floating Zoom & Fit Toolbar (Screenshot 1: - | 100% | + | [fit] | [reset]) */}
      <div
        data-canvas-ui
        className="absolute bottom-3.5 left-3.5 z-10 flex cursor-default items-center gap-0.5 rounded-md border border-border-light bg-surface p-1 font-mono text-xs shadow-xs max-sm:[&_button]:size-10"
      >
        <button
          type="button"
          onClick={() => {
            userNavigatedRef.current = true
            setZoom((z) => Number(clamp(z - 0.12, MIN_ZOOM, MAX_ZOOM).toFixed(2)))
          }}
          title={ct.toolbar.zoomOut}
          aria-label={ct.toolbar.zoomOut}
          className="inline-flex size-7 items-center justify-center rounded text-subtitle transition-colors hover:bg-fill hover:text-title"
        >
          <Minus className="size-3.5" />
        </button>
        <span className="min-w-12 text-center text-[11px] tabular-nums text-subtitle max-sm:min-w-8">
          {Math.round(zoom * 100)}%
        </span>
        <button
          type="button"
          onClick={() => {
            userNavigatedRef.current = true
            setZoom((z) => Number(clamp(z + 0.12, MIN_ZOOM, MAX_ZOOM).toFixed(2)))
          }}
          title={ct.toolbar.zoomIn}
          aria-label={ct.toolbar.zoomIn}
          className="inline-flex size-7 items-center justify-center rounded text-subtitle transition-colors hover:bg-fill hover:text-title"
        >
          <Plus className="size-3.5" />
        </button>
        <span className="mx-0.5 h-4 w-px bg-border-light" aria-hidden />
        <button
          type="button"
          onClick={() => fitView()}
          title={ct.toolbar.fitView}
          aria-label={ct.toolbar.fitView}
          className="inline-flex size-7 items-center justify-center rounded text-subtitle transition-colors hover:bg-fill hover:text-title"
        >
          <Maximize2 className="size-3.5" />
        </button>
        {hasCustomOffsets && (
          <button
            type="button"
            onClick={resetLayout}
            title={ct.toolbar.resetLayout}
            aria-label={ct.toolbar.resetLayout}
            className="inline-flex size-7 items-center justify-center rounded text-subtitle transition-colors hover:bg-fill hover:text-title"
          >
            <RotateCcw className="size-3.5" />
          </button>
        )}
      </div>

      {isolated > 0 && (
        <div data-canvas-ui className="absolute bottom-3.5 right-3.5 z-10 cursor-default">
          <Button
            type="button"
            data-testid="canvas-artifacts"
            className="h-10 rounded-md bg-surface px-2 text-sm tabular-nums shadow-xs"
            variant="outline"
            aria-pressed={showArtifacts}
            aria-label={ct.toolbar.artifacts(isolated)}
            title={ct.toolbar.artifacts(isolated)}
            onClick={() => {
              userNavigatedRef.current = false
              autoFittedKeyRef.current = ''
              setSelectedNodeId(null)
              setCtxMenu(null)
              setShowArtifacts((current) => !current)
            }}
          >
            {showArtifacts ? <Eye /> : <EyeOff />}
            <span className="hidden sm:inline">{ct.toolbar.artifacts(isolated)}</span>
            <span className="sm:hidden">{isolated}</span>
          </Button>
        </div>
      )}
      {topology.nodes.length === 0 && isolated > 0 && (
        <div data-canvas-ui className="absolute inset-x-4 top-1/2 flex -translate-y-1/2 justify-center">
          <Link
            className="flex min-h-10 items-center text-sm text-subtitle underline underline-offset-4 hover:text-title"
            to="/o/$org/projects/$project/artifacts" params={{ org, project }}
          >
            {ct.toolbar.browse(isolated)}
          </Link>
        </div>
      )}

      {/* Bottom-Center Subtle Interaction Hint Bar (Screenshot 1) */}
      {!isolated && <div
        data-canvas-ui
        className="pointer-events-none absolute bottom-3.5 left-1/2 z-10 hidden -translate-x-1/2 cursor-default whitespace-nowrap rounded-md border border-border-light bg-surface/90 px-3 py-1.5 font-mono text-[10.5px] tracking-wide text-description backdrop-blur-xs lg:block"
      >
        {ct.toolbar.hint}
      </div>}

      {/* Right-Click Context Menu */}
      {ctxMenu && ctxNode && (
        <CanvasContextMenu
          org={org}
          project={project}
          node={ctxNode}
          x={ctxMenu.x}
          y={ctxMenu.y}
          envSearch={envSearch}
          topology={topology}
          allServices={services}
          canWrite={canWrite}
          canDeploy={ctxNode.service ? canDeployService(ctxNode.service) : false}
          busy={busyLink || deployMut.isPending || pauseMut.isPending || resumeMut.isPending}
          onClose={() => setCtxMenu(null)}
          onInspect={() => {
            setSelectedNodeId(ctxNode.id)
            setCtxMenu(null)
          }}
          onDeploy={(svc) => {
            triggerDeploy(svc)
            setCtxMenu(null)
          }}
          onLink={(dbId, svcId) => {
            linkDbMut.mutate({ dbId, serviceId: svcId })
            setCtxMenu(null)
          }}
          onUnlink={(dbId, svcId) => {
            unlinkDbMut.mutate({ dbId, serviceId: svcId })
            setCtxMenu(null)
          }}
          onBindD2={(svcId) => {
            bindD2Mut.mutate(svcId)
            setCtxMenu(null)
          }}
          onUnbindD2={(svcId) => {
            unbindD2Mut.mutate(svcId)
            setCtxMenu(null)
          }}
          onAddDependency={(sourceId, targetId) => {
            addDepMut.mutate({ source_service_id: sourceId, target_service_id: targetId })
            setCtxMenu(null)
          }}
          onRemoveDependency={(sourceId, targetId) => {
            removeDepMut.mutate({ sourceId, targetId })
            setCtxMenu(null)
          }}
          onPause={(svc) => {
            pauseMut.mutate(svc)
            setCtxMenu(null)
          }}
          onResume={(svc) => {
            resumeMut.mutate(svc)
            setCtxMenu(null)
          }}
        />
      )}

      {/* Right-Hand Slide-Over Inspector & Live Logs Drawer (Screenshot 2) */}
      {selectedNode && (
        <ProjectCanvasDrawer
          org={org}
          project={project}
          env={env}
          node={selectedNode}
          topology={topology}
          allServices={services}
          canWrite={canWrite}
          canDeploy={selectedNode.service ? canDeployService(selectedNode.service) : false}
          canDataBrowser={canDataBrowser}
          canTerminal={canTerminal}
          handleEscape={!ctxMenu}
          busyLink={busyLink}
          busyDeploy={deployMut.isPending}
          onClose={closeDrawer}
          onSelectNode={selectNode}
          onDeployService={triggerDeploy}
          onLinkDatabase={(dbId, serviceId, onSuccess) => linkDbMut.mutate({ dbId, serviceId }, { onSuccess })}
          onUnlinkDatabase={(dbId, serviceId) => unlinkDbMut.mutate({ dbId, serviceId })}
          onBindD2={(serviceId, onSuccess) => bindD2Mut.mutate(serviceId, { onSuccess })}
          onUnlinkD2={(serviceId) => unbindD2Mut.mutate(serviceId)}
          onAddDependency={(input, onSuccess) => addDepMut.mutate(input, { onSuccess })}
          onRemoveDependency={(sourceId, targetId) => removeDepMut.mutate({ sourceId, targetId })}
        />
      )}

      <ConfirmDialog
        open={!!deployOverrideSvc}
        onOpenChange={(open) => {
          if (!open) setDeployOverrideSvc(null)
        }}
        title={rr.gate.overrideTitle}
        confirmLabel={rr.gate.overrideConfirm}
        confirmDisabled={!gate.ready}
        loading={deployMut.isPending}
        onConfirm={() => {
          if (deployOverrideSvc) deployMut.mutate({ svc: deployOverrideSvc, override: gate.override || undefined })
        }}
      >
        <ReleaseNotice gate={gate} />
      </ConfirmDialog>
    </div>
  )
}

function CanvasContextMenu({
  org,
  project,
  node,
  x,
  y,
  envSearch,
  topology,
  allServices,
  canWrite,
  canDeploy,
  busy,
  onClose,
  onInspect,
  onDeploy,
  onLink,
  onUnlink,
  onBindD2,
  onUnbindD2,
  onAddDependency,
  onRemoveDependency,
  onPause,
  onResume,
}: {
  org: string
  project: string
  node: ProjectCanvasNode
  x: number
  y: number
  envSearch: { env?: string }
  topology: ReturnType<typeof buildProjectTopology>
  allServices: ServiceWithStatus[]
  canWrite: boolean
  canDeploy: boolean
  busy: boolean
  onClose: () => void
  onInspect: () => void
  onDeploy: (svc: ServiceWithStatus) => void
  onLink: (dbId: string, serviceId: string) => void
  onUnlink: (dbId: string, serviceId: string) => void
  onBindD2: (serviceId: string) => void
  onUnbindD2: (serviceId: string) => void
  onAddDependency: (sourceId: string, targetId: string) => void
  onRemoveDependency: (sourceId: string, targetId: string) => void
  onPause: (svc: ServiceWithStatus) => void
  onResume: (svc: ServiceWithStatus) => void
}) {
  const ct = useProjectCanvasText()
  const svc = node.service
  const isD2 = node.kind === 'd2'
  const isPlainDb = node.kind === 'database'
  const isSharedDb = node.kind === 'shared_database'
  const isDbLike = isPlainDb || isD2 || isSharedDb
  const dbIdForNode = node.sharedDb?.id ?? (isPlainDb ? svc?.id : undefined)

  // Compute linked IDs from ALL db_link, d2_binding, and service_dep edges so already-connected
  // targets are never offered again.
  const allDbEdges = topology.edges.filter(
    (e) => e.kind === 'db_link' && (e.source === node.id || e.target === node.id),
  )
  const allD2Edges = topology.edges.filter(
    (e) => e.kind === 'd2_binding' && (e.source === node.id || e.target === node.id),
  )
  const allServiceDepEdges = topology.edges.filter(
    (e) => e.kind === 'service_dep' && (e.source === node.id || e.target === node.id),
  )
  const linkedDbIds = new Set(allDbEdges.map((e) => e.dbId).filter(Boolean))
  const linkedSvcIds = new Set(allDbEdges.map((e) => e.consumerServiceId).filter(Boolean))
  const linkedD2SvcIds = new Set(allD2Edges.map((e) => e.consumerServiceId).filter(Boolean))
  const linkedUpstreamIds = new Set(
    allServiceDepEdges.filter((e) => e.source === node.id).map((e) => e.target),
  )
  const removableEdges = [...allDbEdges, ...allD2Edges, ...allServiceDepEdges].filter((e) => e.removable)

  const connectTargets: { id: string; name: string; run: () => void }[] = []
  const upstreamTargets: { id: string; name: string; run: () => void }[] = []
  if (canWrite) {
    if (isD2) {
      for (const s of allServices) {
        if (s.id !== svc?.id && s.source.type !== 'database' && !s.d2 && !linkedD2SvcIds.has(s.id)) {
          connectTargets.push({ id: s.id, name: s.name, run: () => onBindD2(s.id) })
        }
      }
    } else if ((isPlainDb || isSharedDb) && dbIdForNode) {
      for (const s of allServices) {
        if (s.id !== svc?.id && s.source.type !== 'database' && !s.d2 && !linkedSvcIds.has(s.id)) {
          connectTargets.push({ id: s.id, name: s.name, run: () => onLink(dbIdForNode, s.id) })
        }
      }
    } else if (svc && !isDbLike) {
      for (const s of allServices) {
        if (s.source.type === 'database' && !s.d2 && !linkedDbIds.has(s.id)) {
          connectTargets.push({ id: s.id, name: s.name, run: () => onLink(s.id, svc.id) })
        }
      }
      if (!linkedD2SvcIds.has(svc.id)) {
        const d2Node = topology.nodes.find((n) => n.kind === 'd2')
        if (d2Node) {
          connectTargets.push({ id: d2Node.id, name: d2Node.name, run: () => onBindD2(svc.id) })
        }
      }
      for (const n of topology.nodes) {
        if (n.kind === 'shared_database' && n.sharedDb && !linkedDbIds.has(n.sharedDb.id)) {
          const sdbId = n.sharedDb.id
          connectTargets.push({ id: n.id, name: n.name, run: () => onLink(sdbId, svc.id) })
        }
      }
      for (const s of allServices) {
        if (s.id !== svc.id && s.source.type !== 'database' && !s.d2 && !linkedUpstreamIds.has(s.id)) {
          upstreamTargets.push({ id: s.id, name: s.name, run: () => onAddDependency(svc.id, s.id) })
        }
      }
    }
  }

  const itemCls =
    'flex w-full items-center gap-2 rounded-md px-2.5 py-1.5 text-left text-xs text-subtitle transition-colors hover:bg-fill-weak hover:text-title disabled:opacity-50'

  return (
    <div
      data-canvas-ui
      data-testid="canvas-context-menu"
      style={{ left: x, top: y }}
      onPointerDown={(e) => e.stopPropagation()}
      onClick={(e) => e.stopPropagation()}
      className="absolute z-40 w-56 cursor-default rounded-lg border border-border bg-surface p-1.5 shadow-xl"
      role="menu"
    >
      <div className="truncate px-2.5 py-1 font-mono text-[11px] font-semibold text-description">
        {node.name}
      </div>
      <div className="my-1 h-px bg-border-light" />

      <button type="button" role="menuitem" className={itemCls} onClick={onInspect}>
        <ScrollText className="size-3.5 text-description" />
        {ct.menu.inspectLogs}
      </button>

      {svc && (
        <Link
          to="/o/$org/services/$service"
          params={{ org, service: svc.id }}
          search={envSearch}
          role="menuitem"
          className={itemCls}
          onClick={onClose}
        >
          <ExternalLink className="size-3.5 text-description" />
          {ct.menu.openService}
        </Link>
      )}

      {node.capRoute && (
        <Link
          to={`/o/$org/projects/$project/${node.capRoute}` as const}
          params={{ org, project }}
          role="menuitem"
          className={itemCls}
          onClick={onClose}
        >
          <ExternalLink className="size-3.5 text-description" />
          {ct.menu.openCapability}
        </Link>
      )}

      {canDeploy && svc && (
        <button type="button" role="menuitem" disabled={busy} className={itemCls} onClick={() => onDeploy(svc)}>
          <Rocket className="size-3.5 text-description" />
          {ct.menu.deployNow}
        </button>
      )}

      {node.internalHost && (
        <button
          type="button"
          role="menuitem"
          className={itemCls}
          onClick={() => {
            void navigator.clipboard?.writeText(node.internalHost!)
            toast(ct.menu.copiedHost(node.internalHost!))
            onClose()
          }}
        >
          <Copy className="size-3.5 text-description" />
          {ct.menu.copyInternalHost}
        </button>
      )}

      {/* Quick Connect / Disconnect Actions */}
      {canWrite && connectTargets.length > 0 && (
        <>
          <div className="my-1 h-px bg-border-light" />
          <div className="px-2.5 py-0.5 text-[10px] font-semibold uppercase tracking-wider text-helper">
            {isDbLike ? ct.menu.connectService : ct.menu.connectDatabase}
          </div>
          {connectTargets.slice(0, 5).map((target) => (
            <button
              key={target.id}
              type="button"
              role="menuitem"
              disabled={busy}
              className={itemCls}
              onClick={target.run}
            >
              <Link2 className="size-3.5 text-description" />
              <span className="truncate">{target.name}</span>
            </button>
          ))}
        </>
      )}

      {canWrite && upstreamTargets.length > 0 && (
        <>
          <div className="my-1 h-px bg-border-light" />
          <div className="px-2.5 py-0.5 text-[10px] font-semibold uppercase tracking-wider text-helper">
            {ct.menu.connectUpstream}
          </div>
          {upstreamTargets.slice(0, 5).map((target) => (
            <button
              key={target.id}
              type="button"
              role="menuitem"
              disabled={busy}
              className={itemCls}
              onClick={target.run}
            >
              <Link2 className="size-3.5 text-description" />
              <span className="truncate">{target.name}</span>
            </button>
          ))}
        </>
      )}

      {canWrite && removableEdges.length > 0 && (
        <>
          <div className="my-1 h-px bg-border-light" />
          <div className="px-2.5 py-0.5 text-[10px] font-semibold uppercase tracking-wider text-helper">
            {isDbLike ? ct.menu.unlinkService : ct.menu.unlinkDependency}
          </div>
          {removableEdges.slice(0, 5).map((edge) => {
            const peerId = edge.source === node.id ? edge.target : edge.source
            const peerName = topology.nodeMap.get(peerId)?.name ?? peerId
            return (
              <button
                key={edge.id}
                type="button"
                role="menuitem"
                disabled={busy}
                className={cn(itemCls, 'hover:bg-danger-bg hover:text-danger-fg')}
                onClick={() => {
                  if (edge.kind === 'd2_binding' && edge.consumerServiceId) {
                    onUnbindD2(edge.consumerServiceId)
                  } else if (edge.kind === 'service_dep') {
                    onRemoveDependency(edge.source, edge.target)
                  } else if (edge.dbId && edge.consumerServiceId) {
                    onUnlink(edge.dbId, edge.consumerServiceId)
                  }
                }}
              >
                <Unlink className="size-3.5" />
                <span className="truncate">{peerName}</span>
              </button>
            )
          })}
        </>
      )}

      {canWrite && svc && !svc.d2 && (
        <>
          <div className="my-1 h-px bg-border-light" />
          {svc.paused ? (
            <button type="button" role="menuitem" disabled={busy} className={itemCls} onClick={() => onResume(svc)}>
              <Play className="size-3.5 text-description" />
              {ct.menu.resumeService}
            </button>
          ) : (
            <button
              type="button"
              role="menuitem"
              disabled={busy}
              className={cn(itemCls, 'hover:bg-warning-bg hover:text-warning-fg')}
              onClick={() => onPause(svc)}
            >
              <Pause className="size-3.5" />
              {ct.menu.pauseService}
            </button>
          )}
        </>
      )}
    </div>
  )
}
