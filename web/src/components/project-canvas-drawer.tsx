import * as React from 'react'
import { Link } from '@tanstack/react-router'
import {
  ArrowLeft,
  ArrowRight,
  ArrowUpRight,
  Archive,
  Cable,
  ChartNoAxesCombined,
  CloudOff,
  Database,
  Eraser,
  ExternalLink,
  Globe,
  HardDrive,
  Link2,
  Pause,
  Play,
  RefreshCw,
  Rocket,
  Search,
  Settings,
  SlidersHorizontal,
  Terminal,
  TerminalSquare,
  Unlink,
  X,
} from 'lucide-react'
import { ApiError, streamLogs } from '@/lib/api'
import { validVarKey } from '@/lib/form'
import { SeenLines, batched, capBuffer, logTime, numbered, type ShownLine } from '@/lib/logs'
import {
  classifyLogLevel,
  type ProjectCanvasEdge,
  type ProjectCanvasNode,
  type ProjectTopology,
} from '@/lib/project-topology'
import type { AddServiceDependencyInput, Environment, ServiceWithStatus } from '@/lib/types'
import { cn } from '@/lib/utils'
import { SourceLine } from './source'
import { StaticSummary } from './static-site/workbench'
import { useLang, useT, type Lang } from '@/i18n'
import { useProjectCanvasText } from '@/i18n/project-canvas'
import { CopyButton, Dot } from './common'
import { ReleaseFailureNotice } from './release-failure'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { IconInput, Input, NativeSelect } from './ui/input'

type DrawerTab = 'logs' | 'overview'
type LogLevelFilter = 'all' | 'info' | 'warn' | 'error'

const MAX_DRAWER_LINES = 2000

export interface ProjectCanvasDrawerProps {
  org: string
  project: string
  env?: Environment
  node: ProjectCanvasNode
  topology: ProjectTopology
  allServices: ServiceWithStatus[]
  canWrite: boolean
  canDeploy?: boolean
  canDataBrowser?: boolean
  canTerminal?: boolean
  handleEscape?: boolean
  busyLink?: boolean
  busyDeploy?: boolean
  onClose: () => void
  onSelectNode: (nodeId: string) => void
  onDeployService: (svc: ServiceWithStatus) => void
  onLinkDatabase: (dbId: string, serviceId: string, onSuccess?: () => void) => void
  onUnlinkDatabase: (dbId: string, serviceId: string) => void
  onBindD2?: (serviceId: string, onSuccess?: () => void) => void
  onUnlinkD2?: (serviceId: string) => void
  onAddDependency?: (input: AddServiceDependencyInput, onSuccess?: () => void) => void
  onRemoveDependency?: (sourceServiceId: string, targetServiceId: string) => void
}

export function ProjectCanvasDrawer({
  org,
  project,
  env,
  node,
  topology,
  allServices,
  canWrite,
  canDeploy = canWrite,
  canDataBrowser = canWrite,
  canTerminal = canWrite,
  handleEscape = true,
  busyLink,
  busyDeploy,
  onClose,
  onSelectNode,
  onDeployService,
  onLinkDatabase,
  onUnlinkDatabase,
  onBindD2,
  onUnlinkD2,
  onAddDependency,
  onRemoveDependency,
}: ProjectCanvasDrawerProps) {
  const ct = useProjectCanvasText()
  const lang = useLang()
  const svc = node.service
  const svcId = svc?.id
  const envId = env?.id
  const t = useT()
  const isStatic = svc?.kind === 'static'
  const isServiceNode = !!svc && !isStatic
  const isDbService = svc?.source.type === 'database'
  const isD2 = node.kind === 'd2'
  const isPlainDb = node.kind === 'database'
  const isSharedDb = node.kind === 'shared_database'
  const isDbTarget = isPlainDb || isD2 || isSharedDb
  const [tab, setTab] = React.useState<DrawerTab>(isServiceNode ? 'logs' : 'overview')
  const [paused, setPaused] = React.useState(false)
  const [pendingCount, setPendingCount] = React.useState(0)
  const [lines, setLines] = React.useState<ShownLine[]>([])
  const [levelFilter, setLevelFilter] = React.useState<LogLevelFilter>('all')
  const [stderrOnly, setStderrOnly] = React.useState(false)
  const [search, setSearch] = React.useState('')
  const [conn, setConn] = React.useState<'connecting' | 'open' | 'lost'>('connecting')
  const [failure, setFailure] = React.useState<ApiError | null>(null)
  const [attempt, setAttempt] = React.useState(0)
  const [follow, setFollow] = React.useState(true)
  const [linkTarget, setLinkTarget] = React.useState('')
  const [depEnvKey, setDepEnvKey] = React.useState('')

  const pausedRef = React.useRef(paused)
  pausedRef.current = paused
  const isServiceNodeRef = React.useRef(isServiceNode)
  isServiceNodeRef.current = isServiceNode
  const bufferRef = React.useRef<ShownLine[]>([])
  const scrollerRef = React.useRef<HTMLDivElement>(null)

  // Reset per-node drawer state ONLY when switching selected node ID (never on 3-15s poll object refreshes).
  React.useEffect(() => {
    setTab(isServiceNodeRef.current ? 'logs' : 'overview')
    pausedRef.current = false
    setPaused(false)
    setPendingCount(0)
    setLevelFilter('all')
    setStderrOnly(false)
    setSearch('')
    setFollow(true)
    setLinkTarget('')
    setDepEnvKey('')
  }, [node.id])

  // Escape closes the drawer cleanly unless a higher-priority overlay (context menu, modal dialog) is open.
  React.useEffect(() => {
    if (!handleEscape) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape' || e.defaultPrevented) return
      if (
        document.querySelector(
          '[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"], [role="menu"][data-state="open"]',
        )
      ) {
        return
      }
      onClose()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [handleEscape, onClose])

  const hasLiveDeployment = !!node.envStatus?.live_deployment_id && !svc?.paused
  const streamActive = isServiceNode && tab === 'logs' && !!envId && hasLiveDeployment

  React.useEffect(() => {
    if (!streamActive || !svcId || !envId) {
      bufferRef.current = []
      setLines([])
      setPendingCount(0)
      setFailure(null)
      return
    }
    setLines([])
    bufferRef.current = []
    setPendingCount(0)
    setConn('connecting')
    setFailure(null)
    const seen = new SeenLines()
    const flush = () => {
      if (pausedRef.current) {
        capBuffer(bufferRef.current, MAX_DRAWER_LINES)
        setPendingCount(bufferRef.current.length)
        return
      }
      const batch = bufferRef.current
      bufferRef.current = []
      if (batch.length) {
        setLines((prev) =>
          prev.length + batch.length > MAX_DRAWER_LINES
            ? [...prev, ...batch].slice(-MAX_DRAWER_LINES)
            : [...prev, ...batch],
        )
      }
    }

    const batches = batched(flush)
    const s = streamLogs(
      org,
      svcId,
      { environment: envId, tail: 150, since: () => seen.last },
      {
        onOpen: () => setConn('open'),
        onError: () => setConn('lost'),
        onFail: (e) => setFailure(e),
        onLine: (line) => {
          if (!seen.add(line)) return
          bufferRef.current.push(numbered(line))
          if (bufferRef.current.length >= 2 * MAX_DRAWER_LINES) {
            capBuffer(bufferRef.current, MAX_DRAWER_LINES)
          }
          batches.schedule()
        },
      },
    )

    return () => {
      s.close()
      batches.cancel()
    }
  }, [streamActive, org, svcId, envId, attempt])

  const togglePause = () => {
    if (!pausedRef.current) {
      pausedRef.current = true
      setPaused(true)
      return
    }
    pausedRef.current = false
    setPaused(false)
    const batch = bufferRef.current
    bufferRef.current = []
    setPendingCount(0)
    if (batch.length) {
      setLines((prev) => [...prev, ...batch].slice(-MAX_DRAWER_LINES))
    }
  }

  const fmtTime = (iso: string) => logTime(lang, iso, '--:--:--')

  const needle = search.trim().toLowerCase()
  const visibleLines = React.useMemo(() => {
    return lines.filter((l) => {
      if (stderrOnly && !l.stderr) return false
      if (levelFilter !== 'all' && classifyLogLevel(l.line, l.stderr) !== levelFilter) return false
      if (needle && !l.line.toLowerCase().includes(needle)) return false
      return true
    })
  }, [lines, stderrOnly, levelFilter, needle])

  React.useLayoutEffect(() => {
    const el = scrollerRef.current
    if (el && follow && !paused) {
      el.scrollTop = el.scrollHeight
    }
  }, [visibleLines, follow, paused])

  const firstTs = lines[0]?.at ? fmtTime(lines[0].at) : undefined

  const incomingEdges = React.useMemo(
    () => topology.edges.filter((e) => e.target === node.id),
    [topology.edges, node.id],
  )
  const outgoingEdges = React.useMemo(
    () => topology.edges.filter((e) => e.source === node.id),
    [topology.edges, node.id],
  )

  // Candidate targets for one-click connecting right inside the drawer.
  const connectableTargets = React.useMemo(() => {
    if (isD2) {
      const linked = new Set(
        incomingEdges.filter((e) => e.kind === 'd2_binding').map((e) => e.consumerServiceId).filter(Boolean),
      )
      return allServices
        .filter((s) => s.id !== svc?.id && s.source.type !== 'database' && !s.d2 && !linked.has(s.id))
        .map((s) => ({ id: s.id, name: s.name, action: 'bind_d2_app' as const }))
    }
    if (isPlainDb && svc) {
      const linked = new Set(
        incomingEdges.filter((e) => e.kind === 'db_link').map((e) => e.consumerServiceId).filter(Boolean),
      )
      return allServices
        .filter((s) => s.id !== svc.id && s.source.type !== 'database' && !s.d2 && !linked.has(s.id))
        .map((s) => ({ id: s.id, name: s.name, action: 'link_app' as const }))
    }
    if (isSharedDb && node.sharedDb) {
      const linked = new Set(
        incomingEdges.filter((e) => e.kind === 'db_link').map((e) => e.consumerServiceId).filter(Boolean),
      )
      return allServices
        .filter((s) => s.source.type !== 'database' && !s.d2 && !linked.has(s.id))
        .map((s) => ({ id: s.id, name: s.name, action: 'link_app' as const }))
    }
    if (!svc) return []
    const linkedDbIds = new Set(
      outgoingEdges.filter((e) => e.kind === 'db_link').map((e) => e.dbId).filter(Boolean),
    )
    const linkedServiceIds = new Set(
      outgoingEdges.filter((e) => e.kind === 'service_dep').map((e) => e.target),
    )
    const hasD2 = outgoingEdges.some((e) => e.kind === 'd2_binding')
    const out: {
      id: string
      name: string
      action: 'link_db' | 'bind_d2_self' | 'link_service'
      group: 'db' | 'service'
      isStatic?: boolean
    }[] =
      allServices
        .filter((s) => s.id !== svc.id && s.source.type === 'database' && !s.d2 && !linkedDbIds.has(s.id))
        .map((s) => ({ id: s.id, name: s.name, action: 'link_db' as const, group: 'db' as const }))
    if (!hasD2) {
      const d2Node = topology.nodes.find((n) => n.kind === 'd2')
      if (d2Node) out.push({ id: d2Node.id, name: d2Node.name, action: 'bind_d2_self', group: 'db' })
    }
    for (const n of topology.nodes) {
      if (n.kind === 'shared_database' && n.sharedDb && !linkedDbIds.has(n.sharedDb.id)) {
        out.push({ id: n.sharedDb.id, name: n.name, action: 'link_db', group: 'db' })
      }
    }
    for (const s of allServices) {
      if (s.id !== svc.id && s.source.type !== 'database' && !s.d2 && !linkedServiceIds.has(s.id)) {
        out.push({ id: s.id, name: s.name, action: 'link_service', group: 'service', isStatic: s.kind === 'static' })
      }
    }
    return out
  }, [svc, isD2, isPlainDb, isSharedDb, node.sharedDb, allServices, incomingEdges, outgoingEdges, topology.nodes])

  const servingAfterFailure = node.runtimeState === 'running' && !!node.deployFailure

  const statusTone =
    servingAfterFailure
      ? 'warn'
      : node.runtimeState === 'running'
      ? 'ok'
      : node.runtimeState === 'building' ||
          node.runtimeState === 'degraded' ||
          node.runtimeState === 'awaiting_approval'
        ? 'warn'
        : node.runtimeState === 'failed'
          ? 'danger'
          : 'neutral'

  const statusText =
    servingAfterFailure
      ? t.releaseFailure.serving
      : node.runtimeState === 'running'
      ? ct.status.live
      : node.runtimeState === 'building'
        ? ct.status.building
        : node.runtimeState === 'awaiting_approval'
          ? ct.status.awaitingApproval
          : node.runtimeState === 'failed'
            ? ct.status.failed
            : node.runtimeState === 'degraded'
              ? ct.status.degraded
              : node.runtimeState === 'paused'
                ? ct.status.paused
                : ct.status.idle

  const envSearch = env && env.kind !== 'production' ? { env: env.id } : {}

  const capLinkTo = node.capRoute
    ? (`/o/$org/projects/$project/${node.capRoute}` as const)
    : undefined

  return (
    <aside
      data-canvas-ui
      data-testid="canvas-inspector-drawer"
      aria-label={node.name}
      className="absolute inset-y-0 right-0 z-30 flex w-full cursor-default select-text touch-auto flex-col border-l border-border bg-surface shadow-2xl sm:w-[520px] lg:w-[560px]"
    >
      {/* Top Bar: ← NODE_NAME  |  ↗ Open Full Page   × Close */}
      <div className="flex items-center justify-between gap-2 border-b border-border-light px-4 py-3">
        <button
          type="button"
          onClick={onClose}
          className="inline-flex min-w-0 items-center gap-1.5 rounded-md border border-border-light bg-fill-weak px-2.5 py-1 font-mono text-xs font-semibold uppercase tracking-wide text-title transition-colors hover:border-border hover:bg-fill"
          title={ct.drawer.backToCanvas}
        >
          <ArrowLeft className="size-3.5 shrink-0 text-description" />
          <span className="truncate">{node.name}</span>
        </button>

        <div className="flex shrink-0 items-center gap-1.5">
          {svc && (
            <Link
              to="/o/$org/services/$service"
              params={{ org, service: svc.id }}
              search={envSearch}
              title={ct.drawer.openFullPage}
              aria-label={ct.drawer.openFullPage}
              className="inline-flex size-8 items-center justify-center rounded-md border border-border-light text-subtitle transition-colors hover:border-border hover:bg-fill-weak hover:text-title"
            >
              <ArrowUpRight className="size-4" />
            </Link>
          )}
          {capLinkTo && (
            <Link
              to={capLinkTo}
              params={{ org, project }}
              title={ct.drawer.overview.openCapabilityPage}
              aria-label={ct.drawer.overview.openCapabilityPage}
              className="inline-flex size-8 items-center justify-center rounded-md border border-border-light text-subtitle transition-colors hover:border-border hover:bg-fill-weak hover:text-title"
            >
              <ArrowUpRight className="size-4" />
            </Link>
          )}
          <button
            type="button"
            onClick={onClose}
            title={ct.drawer.close}
            aria-label={ct.drawer.close}
            className="inline-flex size-8 items-center justify-center rounded-md border border-border-light text-subtitle transition-colors hover:border-border hover:bg-fill-weak hover:text-title"
          >
            <X className="size-4" />
          </button>
        </div>
      </div>

      {/* Live Status & Metadata Strip */}
      <div className="flex flex-col gap-2.5 border-b border-border-light px-4 py-3.5">
        <div className="flex items-center justify-between gap-2">
          <div className="flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1 text-xs">
            <span className="inline-flex items-center gap-1.5 font-semibold text-title">
              <Dot tone={statusTone} />
              {statusText}
            </span>
            {isStatic && <StaticSummary status={node.envStatus} />}
            {isServiceNode && (
              <span className="font-mono text-description">{ct.status.replicas(node.replicas)}</span>
            )}
            {isServiceNode && tab === 'logs' && (
              <span className="truncate text-subtitle">{ct.drawer.runtimeLogs}</span>
            )}
          </div>

          {isServiceNode && tab === 'logs' && hasLiveDeployment && (
            <Button size="sm" variant="outline" onClick={togglePause} className="shrink-0">
              {paused ? <Play className="size-3.5" /> : <Pause className="size-3.5" />}
              {paused ? (pendingCount > 0 ? ct.drawer.pausedCount(pendingCount) : ct.drawer.resume) : ct.drawer.pause}
            </Button>
          )}
        </div>

        {svc && !svc.paused && (
          <ReleaseFailureNotice org={org} service={svc.id} env={node.envStatus} envSearch={envSearch} isStatic={isStatic} sleeping={node.envStatus?.kind === 'production' && !!svc.sleeping} />
        )}

        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-x-2.5 gap-y-0.5 font-mono text-[11px] text-description">
            {isStatic ? <SourceLine source={svc.source} kind={svc.kind} /> : <span>{node.subtitle}</span>}
            {tab === 'logs' && firstTs && <span>{ct.drawer.since(firstTs)}</span>}
            {tab === 'logs' && hasLiveDeployment && <span className="tabular-nums">{ct.drawer.lines(visibleLines.length)}</span>}
          </div>

          {isServiceNode && (
            <div className="inline-flex rounded-md border border-border-light bg-fill-weak p-0.5 text-xs">
              {(['logs', 'overview'] as const).map((k) => (
                <button
                  key={k}
                  type="button"
                  onClick={() => setTab(k)}
                  className={cn(
                    'rounded px-2.5 py-1 font-medium transition-colors',
                    tab === k ? 'bg-surface text-title shadow-xs' : 'text-description hover:text-title',
                  )}
                >
                  {ct.drawer.tabs[k]}
                </button>
              ))}
            </div>
          )}
        </div>
      </div>

      {/* Body: Live Logs Tab (Screenshot 2) OR Overview & Connections Tab */}
      {isServiceNode && tab === 'logs' ? (
        <div className="flex min-h-0 flex-1 flex-col">
          {/* Level Filter Toolbar: ALL | INFO | WARN | ERROR | STDERR + Search */}
          <div className="flex flex-wrap items-center gap-1.5 border-b border-border-light px-4 py-2.5">
            {(['all', 'info', 'warn', 'error'] as const).map((lvl) => (
              <button
                key={lvl}
                type="button"
                onClick={() => setLevelFilter(lvl)}
                className={cn(
                  'rounded-md border px-2.5 py-1 font-mono text-[11px] font-medium transition-colors',
                  levelFilter === lvl
                    ? 'border-primary bg-primary text-on-primary'
                    : 'border-border-light bg-surface text-subtitle hover:border-border hover:text-title',
                )}
              >
                {ct.drawer.levels[lvl]}
              </button>
            ))}
            <button
              type="button"
              onClick={() => setStderrOnly((v) => !v)}
              className={cn(
                'rounded-md border px-2 py-1 font-mono text-[11px] font-medium transition-colors',
                stderrOnly
                  ? 'border-danger-border bg-danger-bg text-danger-fg'
                  : 'border-border-light bg-surface text-description hover:border-border hover:text-title',
              )}
            >
              {ct.drawer.levels.stderr}
            </button>
            <div className="ml-auto flex items-center gap-1.5">
              <IconInput
                icon={<Search className="size-3.5" />}
                inputSize="sm"
                wrapperClassName="w-36"
                placeholder={ct.drawer.searchLogs}
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                aria-label={ct.drawer.searchLogs}
              />
              {lines.length > 0 && (
                <button
                  type="button"
                  onClick={() => {
                    bufferRef.current = []
                    setPendingCount(0)
                    setLines([])
                  }}
                  title={ct.drawer.clear}
                  aria-label={ct.drawer.clear}
                  className="inline-flex size-7 items-center justify-center rounded-md border border-border-light text-description hover:border-border hover:text-title"
                >
                  <Eraser className="size-3.5" />
                </button>
              )}
            </div>
          </div>

          {/* Live Log Console (Always-dark terminal palette matching Screenshot 2) */}
          {!hasLiveDeployment ? (
            <div className="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
              <span className="flex size-10 items-center justify-center rounded-lg border border-border-light bg-fill-weak text-subtitle">
                <TerminalSquare className="size-5" />
              </span>
              <div className="text-sm font-medium text-title">{ct.drawer.noLiveTitle}</div>
              <p className="max-w-xs text-xs text-description">{ct.drawer.noLiveBody}</p>
              {canDeploy && svc && (
                <Button size="sm" variant="primary" disabled={busyDeploy} onClick={() => onDeployService(svc)}>
                  <Rocket className="size-3.5" />
                  {ct.menu.deployNow}
                </Button>
              )}
            </div>
          ) : failure ? (
            <div className="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
              <CloudOff className="size-6 text-description" />
              <div className="text-sm font-medium text-title">{failure.message}</div>
              <Button size="sm" variant="outline" onClick={() => setAttempt((n) => n + 1)}>
                <RefreshCw className="size-3.5" />
                {ct.drawer.retryStream}
              </Button>
            </div>
          ) : (
            <div
              ref={scrollerRef}
              onScroll={(e) => {
                const el = e.currentTarget
                const nearBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 36
                setFollow(nearBottom)
              }}
              className="min-h-0 flex-1 overflow-y-auto bg-term-bg px-4 py-3 font-mono text-[12px] leading-6 text-term-fg"
              data-testid="canvas-drawer-logs"
            >
              {conn === 'lost' && (
                <div className="mb-2 flex items-center justify-between rounded border border-warning-border/40 bg-warning-bg/10 px-2.5 py-1 text-[11px] text-warning">
                  <span>{ct.drawer.streamLost}</span>
                  <button type="button" onClick={() => setAttempt((n) => n + 1)} className="underline">
                    {ct.drawer.retryStream}
                  </button>
                </div>
              )}
              {visibleLines.length === 0 ? (
                <div className="py-8 text-center text-xs text-term-muted">
                  {lines.length === 0
                    ? conn === 'open'
                      ? ct.drawer.waitingForLogs
                      : ct.drawer.connecting
                    : ct.drawer.noMatchingLogs}
                </div>
              ) : (
                <div className="space-y-0.5">
                  {visibleLines.map((l) => (
                    <DrawerLogRow key={l.id} line={l} lang={lang} />
                  ))}
                  {conn === 'open' && !paused && (
                    <div className="flex items-center gap-3 pt-0.5 text-term-muted">
                      <span className="tabular-nums">{fmtTime(new Date().toISOString())}</span>
                      <span className="inline-block h-3.5 w-1.5 animate-pulse bg-term-fg/80" aria-hidden />
                    </div>
                  )}
                </div>
              )}
            </div>
          )}
        </div>
      ) : (
        /* Overview & Auto-Discovered Connections Tab */
        <div className="min-h-0 flex-1 space-y-5 overflow-y-auto px-4 py-4">
          {/* Core Details */}
          <section className="space-y-2">
            <h3 className="text-xs font-semibold uppercase tracking-wider text-description">
              {svc ? ct.drawer.overview.details : ct.drawer.overview.capabilityStatus}
            </h3>
            <dl className="divide-y divide-border-light rounded-lg border border-border-light bg-bg/50 text-xs">
              {node.internalHost && (
                <div className="flex items-center justify-between gap-2 px-3 py-2">
                  <dt className="text-description">{ct.drawer.overview.internalHost}</dt>
                  <dd className="flex min-w-0 items-center gap-1.5 font-mono text-title">
                    <span className="truncate">{node.internalHost}</span>
                    <CopyButton value={node.internalHost} />
                  </dd>
                </div>
              )}
              {node.publicUrl && (
                <div className="flex items-center justify-between gap-2 px-3 py-2">
                  <dt className="text-description">{ct.drawer.overview.publicUrl}</dt>
                  <dd className="min-w-0">
                    <a
                      href={node.publicUrl}
                      target="_blank"
                      rel="noreferrer"
                      className="inline-flex max-w-full items-center gap-1 truncate font-mono text-title hover:underline"
                    >
                      <Globe className="size-3 shrink-0 text-description" />
                      <span className="truncate">{node.domainHost ?? node.publicUrl}</span>
                      <ExternalLink className="size-3 shrink-0 text-description" />
                    </a>
                  </dd>
                </div>
              )}
              {svc && (
                <div className="flex items-center justify-between gap-2 px-3 py-2">
                  <dt className="text-description">{ct.drawer.overview.resources}</dt>
                  <dd className="font-mono text-title">
                    {(svc.resources.cpu_milli / 1000).toFixed(svc.resources.cpu_milli % 1000 === 0 ? 0 : 1)} vCPU ·{' '}
                    {svc.resources.memory_mb >= 1024
                      ? `${(svc.resources.memory_mb / 1024).toFixed(svc.resources.memory_mb % 1024 === 0 ? 0 : 1)} GB`
                      : `${svc.resources.memory_mb} MB`}
                  </dd>
                </div>
              )}
              {node.volumeLabel && (
                <div className="flex items-center justify-between gap-2 px-3 py-2">
                  <dt className="text-description">{ct.drawer.overview.volumes}</dt>
                  <dd className="inline-flex items-center gap-1.5 font-mono text-title">
                    <HardDrive className="size-3 text-description" />
                    {node.volumeLabel}
                  </dd>
                </div>
              )}
              {node.backup && (
                <div className="flex items-start justify-between gap-2 px-3 py-2">
                  <dt className="shrink-0 text-description">{ct.drawer.overview.backup}</dt>
                  <dd className="min-w-0 text-right text-title [overflow-wrap:anywhere]">
                    <div>{node.backup.schedule}</div>
                    {node.backup.storage !== 'configured' && (
                      <div className={node.backup.storage === 'missing' ? 'text-warning-fg' : 'text-description'}>
                        {t.backups.backupStorage[node.backup.storage]}
                      </div>
                    )}
                  </dd>
                </div>
              )}
              {node.sharedDb && (
                <div className="flex items-center justify-between gap-2 px-3 py-2">
                  <dt className="text-description">{ct.drawer.overview.sourceProject}</dt>
                  <dd className="font-mono text-title">{node.sharedDb.project_name}</dd>
                </div>
              )}
            </dl>
          </section>

          {/* Auto-Discovered Connections */}
          <section className="space-y-2.5">
            <div className="flex items-center justify-between">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-description">
                {ct.drawer.overview.connections}
              </h3>
              <span className="font-mono text-[11px] tabular-nums text-description">
                {incomingEdges.length + outgoingEdges.length}
              </span>
            </div>

            {incomingEdges.length === 0 && outgoingEdges.length === 0 ? (
              <p className="rounded-lg border border-dashed border-border-light bg-bg/40 px-3 py-4 text-xs text-description">
                {ct.drawer.overview.noConnections}
              </p>
            ) : (
              <div className="space-y-2">
                {incomingEdges.map((edge) => (
                  <ConnectionRow
                    key={edge.id}
                    edge={edge}
                    direction="in"
                    peer={topology.nodeMap.get(edge.source)}
                    canWrite={canWrite}
                    busy={busyLink}
                    onJump={onSelectNode}
                    onUnlink={() => {
                      if (edge.kind === 'db_link' && edge.dbId && edge.consumerServiceId) {
                        onUnlinkDatabase(edge.dbId, edge.consumerServiceId)
                      } else if (edge.kind === 'd2_binding' && edge.consumerServiceId && onUnlinkD2) {
                        onUnlinkD2(edge.consumerServiceId)
                      } else if (edge.kind === 'service_dep' && onRemoveDependency) {
                        onRemoveDependency(edge.source, edge.target)
                      }
                    }}
                  />
                ))}
                {outgoingEdges.map((edge) => (
                  <ConnectionRow
                    key={edge.id}
                    edge={edge}
                    direction="out"
                    peer={topology.nodeMap.get(edge.target)}
                    canWrite={canWrite}
                    busy={busyLink}
                    onJump={onSelectNode}
                    onUnlink={() => {
                      if (edge.kind === 'db_link' && edge.dbId && edge.consumerServiceId) {
                        onUnlinkDatabase(edge.dbId, edge.consumerServiceId)
                      } else if (edge.kind === 'd2_binding' && edge.consumerServiceId && onUnlinkD2) {
                        onUnlinkD2(edge.consumerServiceId)
                      } else if (edge.kind === 'service_dep' && onRemoveDependency) {
                        onRemoveDependency(edge.source, edge.target)
                      }
                    }}
                  />
                ))}
              </div>
            )}

            {/* Quick Interactive Link Control */}
            {canWrite && (svc || isD2 || isSharedDb) && connectableTargets.length > 0 && (() => {
              const selectedTarget = connectableTargets.find((t) => t.id === linkTarget)
              const dbGroup = connectableTargets.filter((t) => 'group' in t && t.group === 'db')
              const svcGroup = connectableTargets.filter((t) => 'group' in t && t.group === 'service')
              const showGrouped = !isDbTarget && dbGroup.length > 0 && svcGroup.length > 0
              const canInjectEnvKey =
                selectedTarget?.action === 'link_service' && !('isStatic' in selectedTarget && selectedTarget.isStatic)
              const trimmedEnvKey = depEnvKey.trim()
              const envKeyInvalid = canInjectEnvKey && trimmedEnvKey !== '' && !validVarKey(trimmedEnvKey)
              const clearLinkForm = () => {
                setLinkTarget('')
                setDepEnvKey('')
              }
              return (
                <div className="space-y-1.5 pt-1">
                  <div className="flex items-center gap-2">
                    <NativeSelect
                      inputSize="sm"
                      value={linkTarget}
                      onChange={(e) => {
                        setLinkTarget(e.target.value)
                        setDepEnvKey('')
                      }}
                      className="min-w-0 flex-1"
                      aria-label={ct.drawer.overview.addConnection}
                    >
                      <option value="">
                        {isDbTarget ? ct.drawer.overview.pickService : ct.drawer.overview.pickDatabase}
                      </option>
                      {showGrouped ? (
                        <>
                          <optgroup label={ct.drawer.overview.groupDatabases}>
                            {dbGroup.map((t) => (
                              <option key={t.id} value={t.id}>
                                {t.name}
                              </option>
                            ))}
                          </optgroup>
                          <optgroup label={ct.drawer.overview.groupServices}>
                            {svcGroup.map((t) => (
                              <option key={t.id} value={t.id}>
                                {t.name}
                              </option>
                            ))}
                          </optgroup>
                        </>
                      ) : (
                        connectableTargets.map((t) => (
                          <option key={t.id} value={t.id}>
                            {t.name}
                          </option>
                        ))
                      )}
                    </NativeSelect>
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={!linkTarget || busyLink || envKeyInvalid}
                      onClick={() => {
                        if (!selectedTarget || envKeyInvalid) return
                        if (selectedTarget.action === 'bind_d2_app') {
                          onBindD2?.(selectedTarget.id, clearLinkForm)
                        } else if (selectedTarget.action === 'bind_d2_self' && svc) {
                          onBindD2?.(svc.id, clearLinkForm)
                        } else if (selectedTarget.action === 'link_app') {
                          const dbId = node.sharedDb?.id ?? svc?.id
                          if (dbId) onLinkDatabase(dbId, selectedTarget.id, clearLinkForm)
                        } else if (selectedTarget.action === 'link_db' && svc) {
                          onLinkDatabase(selectedTarget.id, svc.id, clearLinkForm)
                        } else if (selectedTarget.action === 'link_service' && svc) {
                          onAddDependency?.(
                            {
                              source_service_id: svc.id,
                              target_service_id: selectedTarget.id,
                              ...(canInjectEnvKey && trimmedEnvKey ? { env_key: trimmedEnvKey } : {}),
                            },
                            clearLinkForm,
                          )
                        }
                      }}
                    >
                      <Link2 className="size-3.5" />
                      {ct.drawer.overview.connectAction}
                    </Button>
                  </div>
                  {canInjectEnvKey && (
                    <div className="space-y-1">
                      <Input
                        inputSize="sm"
                        value={depEnvKey}
                        onChange={(e) => setDepEnvKey(e.target.value)}
                        placeholder={ct.drawer.overview.envKeyPlaceholder}
                        className={cn('font-mono text-xs', envKeyInvalid && 'border-danger-border')}
                        aria-invalid={envKeyInvalid || undefined}
                        aria-label={ct.drawer.overview.envKeyPlaceholder}
                      />
                      <p className={cn('text-[11px]', envKeyInvalid ? 'text-danger-fg' : 'text-helper')}>
                        {envKeyInvalid ? ct.drawer.overview.envKeyInvalid : ct.drawer.overview.envKeyHint}
                      </p>
                    </div>
                  )}
                </div>
              )
            })()}
          </section>

          {/* Quick Jump Links */}
          {svc && (
            <section className="space-y-2">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-description">
                {ct.drawer.overview.quickLinks}
              </h3>
              <div className="grid grid-cols-2 gap-2">
                <QuickNavLink
                  to="/o/$org/services/$service/deployments"
                  params={{ org, service: svc.id }}
                  search={envSearch}
                  icon={Rocket}
                  label={ct.drawer.overview.deployments}
                />
                {(!isStatic || svc.source.repo_url) && <QuickNavLink
                  to="/o/$org/services/$service/variables"
                  params={{ org, service: svc.id }}
                  search={envSearch}
                  icon={SlidersHorizontal}
                  label={ct.drawer.overview.variables}
                />}
                {isDbService ? (
                  <>
                    {canDataBrowser && (
                      <QuickNavLink
                        to="/o/$org/services/$service/data"
                        params={{ org, service: svc.id }}
                        search={envSearch}
                        icon={Database}
                        label={ct.drawer.overview.dataBrowser}
                      />
                    )}
                    <QuickNavLink
                      to="/o/$org/services/$service/backups"
                      params={{ org, service: svc.id }}
                      search={envSearch}
                      icon={Archive}
                      label={ct.drawer.overview.backups}
                    />
                  </>
                ) : (
                  <>
                    <QuickNavLink
                      to="/o/$org/services/$service/domains"
                      params={{ org, service: svc.id }}
                      search={envSearch}
                      icon={Globe}
                      label={ct.drawer.overview.domains}
                    />
                    {canTerminal && svc.kind !== 'static' && svc.source.type !== 'worker' && (
                      <QuickNavLink
                        to="/o/$org/services/$service/terminal"
                        params={{ org, service: svc.id }}
                        search={envSearch}
                        icon={Terminal}
                        label={ct.drawer.overview.terminal}
                      />
                    )}
                  </>
                )}
                <QuickNavLink
                  to={isStatic ? "/o/$org/services/$service/logs" : "/o/$org/services/$service/metrics"}
                  params={{ org, service: svc.id }}
                  search={envSearch}
                  icon={ChartNoAxesCombined}
                  label={isStatic ? t.staticSite.workbench.logs : ct.drawer.overview.metrics}
                />
                <QuickNavLink
                  to="/o/$org/services/$service/settings"
                  params={{ org, service: svc.id }}
                  search={envSearch}
                  icon={Settings}
                  label={ct.drawer.overview.settings}
                />
              </div>
            </section>
          )}

          {capLinkTo && (
            <Button variant="primary" className="w-full" asChild>
              <Link to={capLinkTo} params={{ org, project }}>
                <Cable className="size-4" />
                {ct.drawer.overview.openCapabilityPage}
              </Link>
            </Button>
          )}
        </div>
      )}
    </aside>
  )
}

// Memoised: a new batch renders its own rows only.
const DrawerLogRow = React.memo(function DrawerLogRow({ line: l, lang }: { line: ShownLine; lang: Lang }) {
  const lvl = classifyLogLevel(l.line, l.stderr)
  const colorCls = lvl === 'error' ? 'text-term-err' : lvl === 'warn' ? 'text-warning' : 'text-term-fg'
  return (
    <div className="flex items-start gap-3 break-all">
      <span className="shrink-0 select-none tabular-nums text-term-muted">{logTime(lang, l.at, '--:--:--')}</span>
      <span className={cn('min-w-0 flex-1 whitespace-pre-wrap', colorCls)}>{l.line}</span>
    </div>
  )
})

function ConnectionRow({
  edge,
  direction,
  peer,
  canWrite,
  busy,
  onJump,
  onUnlink,
}: {
  edge: ProjectCanvasEdge
  direction: 'in' | 'out'
  peer?: ProjectCanvasNode
  canWrite: boolean
  busy?: boolean
  onJump: (id: string) => void
  onUnlink: () => void
}) {
  const ct = useProjectCanvasText()
  if (!peer) return null
  return (
    <div className="flex items-center justify-between gap-2 rounded-lg border border-border-light bg-bg/50 px-3 py-2 text-xs">
      <div className="flex min-w-0 items-center gap-2">
        <span className="font-mono text-[10px] text-description">
          {direction === 'in' ? <ArrowLeft className="size-3" /> : <ArrowRight className="size-3" />}
        </span>
        {peer.kind === 'domain' && peer.publicUrl ? (
          <a
            href={peer.publicUrl}
            target="_blank"
            rel="noreferrer"
            className="truncate font-mono font-medium text-title hover:underline"
          >
            {peer.name}
          </a>
        ) : (
          <button
            type="button"
            onClick={() => onJump(peer.id)}
            className="truncate font-mono font-medium text-title hover:underline"
          >
            {peer.name}
          </button>
        )}
        <Badge tone="outline" className="shrink-0 text-[10px]">
          {ct.drawer.overview.edgeKind[edge.kind]}
        </Badge>
      </div>
      <div className="flex shrink-0 items-center gap-2">
        <span
          className="max-w-32 truncate font-mono text-[11px] text-description"
          title={edge.viaKeys?.length ? edge.viaKeys.join(', ') : edge.label}
        >
          {edge.label}
        </span>
        {canWrite && edge.removable && (
          <button
            type="button"
            disabled={busy}
            onClick={onUnlink}
            title={ct.drawer.overview.unlinkAction}
            aria-label={ct.drawer.overview.unlinkAction}
            className="inline-flex size-6 items-center justify-center rounded text-description transition-colors hover:bg-danger-bg hover:text-danger-fg"
          >
            <Unlink className="size-3.5" />
          </button>
        )}
      </div>
    </div>
  )
}

function QuickNavLink({
  to,
  params,
  search,
  icon: Icon,
  label,
}: {
  to: string
  params: Record<string, string>
  search: { env?: string }
  icon: React.ComponentType<{ className?: string }>
  label: string
}) {
  return (
    <Link
      to={to as never}
      params={params as never}
      search={search as never}
      className="flex items-center gap-2 rounded-lg border border-border-light bg-bg/50 px-3 py-2 text-xs font-medium text-subtitle transition-colors hover:border-border hover:bg-fill-weak hover:text-title"
    >
      <Icon className="size-3.5 shrink-0 text-description" />
      <span className="truncate">{label}</span>
    </Link>
  )
}
