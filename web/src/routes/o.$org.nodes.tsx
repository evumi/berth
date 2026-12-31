import * as React from 'react'
import { createFileRoute, Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Activity, AlertTriangle, Ban, Check, Cloud, Cpu, Globe, Hammer, MoreHorizontal, PenLine, Play, Plus, Server, ShieldCheck, Shuffle, Terminal, Trash2, X } from 'lucide-react'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { NodeIngressDialog } from '@/components/node-ingress'
import { PanelMoveCard } from '@/components/panel-move'
import { MeshCard } from '@/components/mesh-card'
import { useMesh } from '@/components/mesh-parts'
import { MeshSetupDialog } from '@/components/mesh-setup'
import { issueText, joinVia, meshIssues, nodeMeshIssues, runningOperation, validPrivateIP, type JoinVia, type MeshIssue } from '@/lib/mesh'
import { useIngressText } from '@/i18n/ingress'
import { EdgeLogsDialog } from '@/components/edge-logs'
import { useEdgeLogText } from '@/i18n/edge-logs'
import { useEdgeCacheText } from '@/i18n/edge-cache'
import { formatBytes, hitRate } from '@/lib/edge-cache'
import { NodeRegionEditor } from '@/components/geo-settings'
import { useGeoText } from '@/i18n/geo'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { MAX_PANEL_ENDPOINTS, agentEndpointState, isValidPanelEndpoint, meshControlState, sameEndpoints } from '@/lib/panel-endpoints'
import type { BerthNode, DrainItem, DrainResult, JoinTokenResult, NodePatch } from '@/lib/types'
import { useLang, useT, fmtDateTime, relTime } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { cn } from '@/lib/utils'
import { useMe } from '@/components/shell'
import { ErrorState, NodeStatusBadge, PageHeader } from '@/components/common'
import { CodeBlock } from '@/components/code-block'
import { NodeResourcePanel, resourceCPU, resourceMemory } from '@/components/resources'
import { ConfirmDialog } from '@/components/confirm'
import { NodeMemoryBar, NodeMemoryDialog } from '@/components/node-memory'
import { NodeOverview, NodeUsageList } from '@/components/node-charts'
import { NodeConnectivity, OfflineReportDialog, OfflineStatus, PanelBackendsCard, TakeOfflineDialog } from '@/components/node-operations'
import { canBringOnline, canTakeOffline } from '@/lib/node-ops'
import { Badge } from '@/components/ui/badge'
import { tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader, Tile } from '@/components/ui/card'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { EngineBadge } from '@/components/node-engine'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, Switch, Tooltip } from '@/components/ui/menu'
import { Field, Input, Radio } from '@/components/ui/input'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

// The node list is the default: it is what most visits are for.
const NODE_TABS = ['nodes', 'overview', 'mesh', 'panel'] as const
type NodeTab = (typeof NODE_TABS)[number]

export const Route = createFileRoute('/o/$org/nodes')({
  validateSearch: (s: Record<string, unknown>): { tab?: Exclude<NodeTab, 'nodes'> } =>
    s.tab === 'overview' || s.tab === 'mesh' || s.tab === 'panel' ? { tab: s.tab } : {},
  component: NodesPage,
})

const col = columnHelper<BerthNode>()

function RoleBadges({ n }: { n: BerthNode }) {
  const t = useT()
  const ct = useCloudComputeText()
  const showCostTier = (n.cost_tier ?? 0) > 0 || n.builder || n.runner || n.dedicated_ci
  return (
    <>
      {n.ingress && (
        <Tooltip content={t.nodes.roleHints.ingress}>
          <Badge tone="neutral" tabIndex={0}>
            <Globe />
            {t.nodes.roles.ingress}
          </Badge>
        </Tooltip>
      )}
      {n.worker && (
        <Tooltip content={t.nodes.roleHints.worker}>
          <Badge tone="outline" tabIndex={0}>
            {t.nodes.roles.worker}
          </Badge>
        </Tooltip>
      )}
      {n.builder && (
        <Tooltip content={t.nodes.roleHints.builder}>
          <Badge tone="accent" tabIndex={0}>
            <Hammer />
            {t.nodes.roles.builder}
          </Badge>
        </Tooltip>
      )}
      {n.runner && (
        <Tooltip content={ct.nodes.runnerHint}>
          <Badge tone="ok" tabIndex={0}>
            <Play />
            {ct.nodes.runnerBadge}
          </Badge>
        </Tooltip>
      )}
      {n.dedicated_ci && (
        <Tooltip content={ct.nodes.dedicatedCIHint}>
          <Badge tone="progress" tabIndex={0}>
            <Cpu />
            {ct.nodes.dedicatedCIBadge}
          </Badge>
        </Tooltip>
      )}
      {n.ephemeral && (
        <Tooltip content={ct.nodes.ephemeralHint(n.machine_id || n.id)}>
          <Badge tone="neutral" tabIndex={0}>
            <Cloud />
            {ct.nodes.ephemeralBadge}
          </Badge>
        </Tooltip>
      )}
      {showCostTier && (
        <Tooltip content={ct.nodes.costTierHint}>
          <Badge tone={(n.cost_tier ?? 0) === 0 ? 'outline' : 'warn'} className="font-mono" tabIndex={0}>
            {ct.nodes.costTierBadge(n.cost_tier ?? 0)}
          </Badge>
        </Tooltip>
      )}
      {n.cordoned && (
        <Tooltip content={t.nodes.roleHints.cordoned}>
          <Badge tone="warn" tabIndex={0}>
            <Ban />
            {t.nodes.roles.cordoned}
          </Badge>
        </Tooltip>
      )}
    </>
  )
}

function ArchBadge({ n }: { n: BerthNode }) {
  const t = useT()
  if (!n.arch) return null
  return (
    <Tooltip content={t.nodes.archHint}>
      <Badge tone="outline" className="font-mono" tabIndex={0}>
        {n.arch}
      </Badge>
    </Tooltip>
  )
}

function NodeAddresses({ n }: { n: BerthNode }) {
  const t = useT(), geo = useGeoText(), cache = useEdgeCacheText()
  const rate = n.edge_cache ? hitRate(n.edge_cache) : null
  return <dl className="grid min-w-0 grid-cols-[max-content_minmax(0,1fr)] gap-x-2 gap-y-1 text-xs leading-5">
    <dt className="whitespace-nowrap font-desc text-description">{t.nodes.backendIp}</dt>
    <dd className="min-w-0 break-all font-mono text-title">{n.backend_ip || '—'}</dd>
    {n.region && <><dt className="text-description">{geo.nodeRegion}</dt><dd>{n.region}</dd></>}
    {/* Regional KV cells, deployment regions and storage placement all key on this label. */}
    {!n.region && n.worker && <>
      <dt className="text-description">{geo.nodeRegion}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`node-no-region-${n.id}`}>
        <Badge tone="neutral" className="h-4 px-1 text-[10px]">{t.regions.nodeNoRegion}</Badge>
        <span className="min-w-0 font-desc text-description">{t.regions.nodeNoRegionHint}</span>
      </dd>
    </>}
    {(n.public_address || n.public_ip) && <>
      <dt className="whitespace-nowrap font-desc text-description">{t.nodes.publicIp}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1">
        <span className="min-w-0 break-all font-mono text-subtitle">{n.public_address || n.public_ip}</span>
        {n.public_address && <Badge tone="outline" className="h-4 px-1 text-[10px]">{t.nodes.publicAddressSet}</Badge>}
      </dd>
    </>}
    {n.control && <>
      <dt className="whitespace-nowrap font-desc text-description">{t.nodes.control.label}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`node-control-${n.id}`}>
        <Tooltip content={n.control.path === 'mesh' ? t.nodes.control.meshHint : t.nodes.control.publicHint}>
          <Badge tone={n.control.path === 'mesh' ? 'ok' : 'neutral'} className="h-4 px-1 text-[10px]" tabIndex={0}>
            {t.nodes.control[n.control.path]}
          </Badge>
        </Tooltip>
        <span className="min-w-0 break-all font-mono text-subtitle">{n.control.remote_addr}</span>
        {n.control.switch_error && (
          <Tooltip content={`${t.nodes.control.switchError} ${n.control.switch_error}`}>
            <Badge tone="warn" className="h-4 px-1 text-[10px]" tabIndex={0} aria-label={`${t.nodes.control.switchError} ${n.control.switch_error}`}>
              <AlertTriangle />
            </Badge>
          </Tooltip>
        )}
      </dd>
    </>}
    {n.s3_gateway && <>
      <dt className="whitespace-nowrap font-desc text-description">{t.storage.gateway.label}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`node-gateway-${n.id}`}>
        <Tooltip content={t.storage.gateway.hint(n.s3_gateway.environments)}>
          <span tabIndex={0} className="min-w-0 font-mono tabular-nums text-subtitle">{t.storage.gateway.line(n.s3_gateway.connections)}</span>
        </Tooltip>
        {n.s3_gateway.members_down > 0 && <Badge tone="warn" className="h-4 px-1 text-[10px]">{t.storage.gateway.down(n.s3_gateway.members_down)}</Badge>}
        {n.s3_gateway.dial_failures > 0 && <span className="font-desc tabular-nums text-description">{t.storage.gateway.failures(n.s3_gateway.dial_failures)}</span>}
      </dd>
    </>}
    {n.ingress && n.edge_cache && <>
      <dt className="whitespace-nowrap font-desc text-description">{cache.nodeLabel}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`node-cache-${n.id}`}>
        {!n.edge_cache.enabled ? (
          <Badge tone="neutral" className="h-4 px-1 text-[10px]">{cache.disabledOnNode}</Badge>
        ) : (
          <Tooltip content={cache.nodeHint(n.edge_cache.hits + n.edge_cache.stale + n.edge_cache.revalidated, n.edge_cache.misses)}>
            <Badge tone={rate === null ? 'neutral' : 'ok'} className="h-4 px-1 text-[10px]" tabIndex={0}>
              {rate === null ? cache.noTraffic : `${cache.hitRate} ${rate}%`}
            </Badge>
          </Tooltip>
        )}
        <span className="min-w-0 font-mono text-subtitle">{formatBytes(n.edge_cache.memory_bytes)} + {formatBytes(n.edge_cache.disk_bytes)}</span>
      </dd>
    </>}
  </dl>
}

function IsolationBadge({ n }: { n: BerthNode }) {
  const t = useT()
  return n.runsc ? (
    <Tooltip content={t.nodes.gvisorHint}>
      <Badge tone="outline" tabIndex={0}>
        <ShieldCheck />
        {t.nodes.gvisor}
      </Badge>
    </Tooltip>
  ) : (
    <Tooltip content={t.nodes.noGvisorHint}>
      <Badge tone="neutral" tabIndex={0}>
        {t.nodes.noGvisor}
      </Badge>
    </Tooltip>
  )
}

function RelayedBadge() {
  const t = useT()
  return (
    <Tooltip content={t.nodes.relayedHint}>
      <Badge tone="warn" tabIndex={0}>
        <Shuffle />
        {t.nodes.relayed}
      </Badge>
    </Tooltip>
  )
}

/**
 * A friendly title and fix for a node warning. The server's sentence is always shown too (it is
 * the source of truth and may carry a reason); known ones only get a translated headline.
 */
function warningInfo(t: ReturnType<typeof useT>, w: string): { title: string; fix: string } {
  const k = t.nodes.warn
  if (w.startsWith('Mesh traffic is relayed')) return k.relayed
  if (w.startsWith('gVisor (runsc) is not installed')) return k.noRunsc
  if (w.startsWith('Container network isolation is not enforced')) return k.noIsolation
  return k.other
}

/** Everything to look at on one node: what its agent reported, and the mesh's issues about it. */
function nodeWarnings(t: ReturnType<typeof useT>, n: BerthNode, mesh: Map<string, MeshIssue[]>): { title: string; fix: string; raw: string }[] {
  return [
    ...(n.warnings ?? []).map((raw) => ({ ...warningInfo(t, raw), raw })),
    ...(mesh.get(n.id) ?? []).map((i) => ({ ...issueText(t.mesh, i), raw: '' })),
  ]
}

function NodeWarnings({ nodes, mesh }: { nodes: BerthNode[]; mesh: Map<string, MeshIssue[]> }) {
  const t = useT()
  const withWarnings = nodes.map((n) => ({ id: n.id, name: n.name, items: nodeWarnings(t, n, mesh) })).filter((n) => n.items.length)
  const total = withWarnings.reduce((s, n) => s + n.items.length, 0)
  if (!total) return null
  return (
    <div className="overflow-hidden rounded-lg border border-warning-border bg-warning-bg" data-testid="node-warnings">
      <div className="flex items-center gap-2 px-4 pb-1 pt-3 text-base font-medium text-warning-fg">
        <AlertTriangle className="size-4" />
        {t.nodes.warn.heading(total)}
      </div>
      <ul className="flex flex-col gap-2 p-2">
        {withWarnings.map((n) => (
          <li
            key={n.id}
            className="flex flex-col gap-3 rounded-md bg-surface-medium p-3 sm:flex-row sm:gap-4"
          >
            <span className="flex shrink-0 items-center gap-2 self-start sm:w-40">
              <Tile sm>
                <Server />
              </Tile>
              <span className="truncate font-mono text-sm font-medium text-title">{n.name}</span>
            </span>
            <ul className="flex min-w-0 flex-1 flex-col divide-y divide-border-light">
              {n.items.map((w) => (
                <li key={w.raw || w.title} className="py-2.5 first:pt-0 last:pb-0 sm:first:pt-1">
                  <div className="text-base font-medium text-title">{w.title}</div>
                  {w.fix && <p className="mt-0.5 font-desc text-base text-subtitle">{w.fix}</p>}
                  {w.raw && (
                    <p className="mt-1.5 rounded-sm bg-fill-weak px-2 py-1 font-mono text-xs text-description [overflow-wrap:anywhere]">
                      {w.raw}
                    </p>
                  )}
                </li>
              ))}
            </ul>
          </li>
        ))}
      </ul>
    </div>
  )
}

/** Critical issues of the whole mesh; the details and the actions are on the mesh card. */
function MeshAlerts({ org, issues }: { org: string; issues: MeshIssue[] }) {
  const t = useT()
  return issues.map((i, n) => {
    const { title, fix } = issueText(t.mesh, i)
    return (
      <div key={`${i.code}:${n}`} data-testid="mesh-alert">
        <Callout
          tone="danger"
          title={title}
          action={
            <Button asChild size="sm">
              <Link to="/o/$org/nodes" params={{ org }} search={{ tab: 'mesh' }}>{t.mesh.viewCard}</Link>
            </Button>
          }
        >
          {fix}
        </Callout>
      </div>
    )
  })
}

function NodesPage() {
  const t = useT()
  const { org } = Route.useParams()
  const tab: NodeTab = Route.useSearch().tab ?? 'nodes'
  const navRef = useActiveTabScroll(tab)
  const lang = useLang()
  const qc = useQueryClient()
  const me = useMe()
  // GET /nodes is platform-admin only; nobody else should poll it every 15 s for a 403.
  const nodes = useQuery({ ...q.nodes(), retry: false, enabled: me.platform_admin })
  const mesh = useMesh(me.platform_admin)
  const [adding, setAdding] = React.useState(false)
  const [settingUp, setSettingUp] = React.useState(false)
  const meshByNode = React.useMemo(() => nodeMeshIssues(mesh.status), [mesh.status])
  const [offlineOf, setOfflineOf] = React.useState<BerthNode | null>(null)
  const [reportOf, setReportOf] = React.useState<string | null>(null)
  const [removing, setRemoving] = React.useState<BerthNode | null>(null)
  const [editing, setEditing] = React.useState<BerthNode | null>(null)
  const [memoryOf, setMemoryOf] = React.useState<BerthNode | null>(null)
  const [draining, setDraining] = React.useState<BerthNode | null>(null)
  const [drained, setDrained] = React.useState<{ node: BerthNode; result: DrainResult } | null>(null)
  const del = useMutation({
    mutationFn: (n: BerthNode) => api.deleteNode(n.id),
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.nodes }),
    onError: (e) => toastError(t, e),
    onSettled: () => setRemoving(null),
  })
  const drain = useMutation({
    mutationFn: (n: BerthNode) => api.drainNode(n.id),
    onSuccess: (result, n) => {
      void qc.invalidateQueries({ queryKey: qk.nodes })
      setDraining(null)
      setDrained({ node: n, result })
    },
    onError: (e) => toastError(t, e),
  })

  const columns = React.useMemo(
    () => [
      col.accessor('name', {
        header: t.nodes.columns.name,
        cell: (c) => {
          const n = c.row.original
          const warnings = nodeWarnings(t, n, meshByNode)
          return (
            <div className="flex min-w-0 items-start gap-3">
              <Tile sm>
                <Server />
              </Tile>
              <div className="min-w-0">
                <div className="flex min-h-8 flex-wrap items-center gap-x-2 gap-y-1">
                  <span className="truncate font-mono text-sm font-medium text-title">{n.name}</span>
                  {n.mesh_relayed && <RelayedBadge />}
                  <OfflineStatus node={n} onReport={() => setReportOf(n.id)} />
                  {warnings.length > 0 && (
                    <Tooltip content={warnings.map((w) => w.title).join(' · ')}>
                      <Badge tone="warn" tabIndex={0} aria-label={t.nodes.warn.count(warnings.length)}>
                        <AlertTriangle />
                        {warnings.length}
                      </Badge>
                    </Tooltip>
                  )}
                </div>
                <div className="node-compact-facts mt-2 flex-col gap-2">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <NodeStatusBadge status={n.status} />
                    <RoleBadges n={n} />
                    <IsolationBadge n={n} />
                    <EngineBadge n={n} />
                    <ArchBadge n={n} />
                  </div>
                  <NodeAddresses n={n} />
                  <div>
                    <p className="font-desc text-xs text-description">
                      {n.cpu_milli > 0 ? resourceCPU(n.cpu_milli) : t.resources.unknown} · {n.memory_mb > 0 ? resourceMemory(n.memory_mb) : t.resources.unknown} · v{n.version}
                      {n.tailscale_version && ` · Tailscale ${n.tailscale_version}`}
                    </p>
                    <NodeMemoryBar node={n} onOpen={() => setMemoryOf(n)} />
                  </div>
                  <p className="font-desc text-xs text-description">{n.last_seen && !n.last_seen.startsWith('0001-') ? t.nodes.lastSeen(relTime(lang, n.last_seen)) : t.nodes.neverSeen}</p>
                  <NodeConnectivity node={n} />
                </div>
              </div>
            </div>
          )
        },
      }),
      col.accessor('status', {
        header: t.nodes.columns.status,
        cell: (c) => {
          const n = c.row.original
          return (
            <div className="flex flex-col items-start gap-1">
              <NodeStatusBadge status={n.status} />
              <span className="whitespace-nowrap font-desc text-xs text-description" title={n.last_seen && !n.last_seen.startsWith('0001-') ? fmtDateTime(lang, n.last_seen) : undefined}>
                {n.last_seen && !n.last_seen.startsWith('0001-') ? t.nodes.lastSeen(relTime(lang, n.last_seen)) : t.nodes.neverSeen}
              </span>
              <NodeConnectivity node={n} />
            </div>
          )
        },
      }),
      col.display({
        id: 'roles',
        header: t.nodes.columns.roles,
        cell: (c) => (
          <div className="flex flex-col items-start gap-1.5">
            <RoleBadges n={c.row.original} />
          </div>
        ),
      }),
      col.display({
        id: 'isolation',
        header: t.nodes.columns.isolation,
        cell: (c) => (
          <div className="flex flex-col items-start gap-1.5">
            <IsolationBadge n={c.row.original} />
            <EngineBadge n={c.row.original} />
            <ArchBadge n={c.row.original} />
          </div>
        ),
      }),
      col.display({
        id: 'address',
        header: t.nodes.columns.address,
        cell: (c) => <NodeAddresses n={c.row.original} />,
      }),
      col.display({
        id: 'resources',
        header: t.nodes.columns.resources,
        cell: (c) => (
          <div className="whitespace-nowrap font-desc text-xs text-subtitle tabular-nums">
            {c.row.original.cpu_milli > 0 ? resourceCPU(c.row.original.cpu_milli) : t.resources.unknown} · {c.row.original.memory_mb > 0 ? resourceMemory(c.row.original.memory_mb) : t.resources.unknown}
            <div className="mt-0.5 font-mono text-description">v{c.row.original.version}</div>
            {c.row.original.tailscale_version && <div className="mt-0.5 text-description">Tailscale {c.row.original.tailscale_version}</div>}
            <NodeMemoryBar node={c.row.original} onOpen={() => setMemoryOf(c.row.original)} />
          </div>
        ),
      }),
      col.display({
        id: 'actions',
        header: '',
        cell: (c) => (
          <div className="flex items-center gap-0.5">
            <Tooltip content={t.nodes.editPublicAddress(c.row.original.name)}>
              <Button size="icon-sm" variant="ghost" aria-label={t.nodes.editPublicAddress(c.row.original.name)} onClick={() => setEditing(c.row.original)}>
                <PenLine />
              </Button>
            </Tooltip>
            <NodeActionsMenu node={c.row.original} onDrain={() => setDraining(c.row.original)} onOffline={() => setOfflineOf(c.row.original)} onReport={() => setReportOf(c.row.original.id)} />
            <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.common.remove} ${c.row.original.name}`} onClick={() => setRemoving(c.row.original)}>
              <Trash2 />
            </Button>
          </div>
        ),
      }),
    ],
    [t, lang, meshByNode],
  )

  const forbidden = !me.platform_admin || (nodes.error instanceof ApiError && (nodes.error.status === 403 || nodes.error.status === 404))
  const items = nodes.data?.items ?? []
  const critical = meshIssues(mesh.status).filter((i) => i.severity === 'critical')
  const add = () => {
    if (runningOperation(mesh.status)?.kind === 'setup') setSettingUp(true)
    else setAdding(true)
  }

  return (
    <>
      <PageHeader
        title={t.nodes.title}
        description={t.nodes.subtitle}
        actions={
          !forbidden && (
            // How a machine joins depends on the mesh, so its status comes first.
            <Button variant="primary" disabled={mesh.pending} onClick={add}>
              <Plus />
              {t.nodes.add}
            </Button>
          )
        }
      />
      {forbidden ? (
        <EmptyState icon={Server} title={t.nodes.forbidden} />
      ) : nodes.isError && !(mesh.restarting && nodes.data) ? (
        <ErrorState error={nodes.error} onRetry={() => nodes.refetch()} />
      ) : (
        <div className="flex flex-col gap-5">
          <nav ref={navRef} aria-label={t.nodes.tabs.label} className={tabListCls} data-testid="nodes-tabs">
            {NODE_TABS.map((value) => (
              <Link
                key={value}
                to="/o/$org/nodes"
                params={{ org }}
                search={value === 'nodes' ? {} : { tab: value }}
                // Exact, or the bare nodes link also counts as current on the other tabs.
                activeOptions={{ exact: true, includeSearch: true }}
                replace
                aria-current={tab === value ? 'page' : undefined}
                className={tabCls(tab === value)}
              >
                {t.nodes.tabs[value]}
              </Link>
            ))}
          </nav>
          {/* The mesh card shows them itself. */}
          {tab !== 'mesh' && <MeshAlerts org={org} issues={critical} />}
          {tab === 'overview' && (
            <div className="flex flex-col gap-6">
              {items.length > 0 && <NodeOverview nodes={items} />}
              {items.length > 0 && <NodeUsageList nodes={items} onOpenMemory={setMemoryOf} />}
              <NodeResourcePanel />
            </div>
          )}
          {tab === 'mesh' && (
            mesh.status ? (
              <MeshCard org={org} status={mesh.status} stale={mesh.stale} restarting={mesh.restarting} onSetup={() => setSettingUp(true)} />
            ) : mesh.error ? (
              <ErrorState error={mesh.error} onRetry={() => mesh.refetch()} />
            ) : (
              <TableSkeleton rows={2} cols={4} />
            )
          )}
          {tab === 'panel' && (
            <div className="flex flex-col gap-8">
              <div className="grid items-start gap-8 xl:grid-cols-2">
                <PanelEndpointsCard nodes={items} />
                <PanelBackendsCard />
              </div>
              <div className="border-t border-border-light pt-8 empty:hidden">
                <PanelMoveCard nodes={items} />
              </div>
            </div>
          )}
          {tab === 'nodes' && (
            <>
              {items.length > 0 && <NodeWarnings nodes={items} mesh={meshByNode} />}
              {items.length === 1 && <Callout title={t.nodes.singleTitle}>{t.nodes.singleBody}</Callout>}
          <Card className="min-w-0" data-testid="nodes-list">
            {nodes.isPending ? (
              <TableSkeleton rows={3} cols={5} />
            ) : items.length === 0 ? (
              <div>
                <EmptyState
                  icon={Server}
                  title={t.nodes.emptyTitle}
                  body={t.nodes.emptyBody}
                  action={
                    <Button variant="primary" disabled={mesh.pending} onClick={add}>
                      <Plus />
                      {t.nodes.add}
                    </Button>
                  }
                />
              </div>
            ) : (
              <DataTable
                className="nodes-table"
                columns={columns}
                data={items}
                getRowId={(n) => n.id}
                meta={{
                  name: { className: 'node-name-cell' },
                  status: { className: 'node-detail-cell w-32' },
                  roles: { className: 'node-detail-cell w-24' },
                  isolation: { className: 'node-detail-cell w-28' },
                  address: { className: 'node-detail-cell w-56' },
                  resources: { className: 'node-detail-cell w-36' },
                  actions: { className: 'w-28 whitespace-nowrap' },
                }}
              />
            )}
          </Card>
            </>
          )}
        </div>
      )}
      <AddNodeDialog
        open={adding}
        onOpenChange={setAdding}
        via={joinVia(mesh.status, items.length)}
        controlOnLoopback={!!items[0]?.backend_ip.startsWith('127.')}
        onSetup={() => {
          setAdding(false)
          setSettingUp(true)
        }}
      />
      {mesh.status && <MeshSetupDialog open={settingUp} onOpenChange={setSettingUp} status={mesh.status} restarting={mesh.restarting} onAddNode={() => setAdding(true)} />}
      {offlineOf && <TakeOfflineDialog key={offlineOf.id} node={offlineOf} onClose={() => setOfflineOf(null)} />}
      <OfflineReportDialog node={items.find((n) => n.id === reportOf)} onClose={() => setReportOf(null)} />
      <PublicAddressDialog node={editing} onClose={() => setEditing(null)} />
      <NodeMemoryDialog node={memoryOf} onClose={() => setMemoryOf(null)} />
      <ConfirmDialog
        open={!!draining}
        onOpenChange={(o) => !o && setDraining(null)}
        title={draining ? t.nodes.drain.title(draining.name) : ''}
        body={t.nodes.drain.body}
        confirmLabel={t.nodes.drain.confirm}
        loading={drain.isPending}
        onConfirm={() => draining && drain.mutate(draining)}
      />
      <DrainResultDialog drained={drained} onClose={() => setDrained(null)} />
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t.common.remove}
        body={removing ? t.nodes.removeConfirm(removing.name) : ''}
        danger
        confirmLabel={t.common.remove}
        loading={del.isPending}
        onConfirm={() => removing && del.mutate(removing)}
      />
    </>
  )
}

function NodeActionsMenu({ node: n, onDrain, onOffline, onReport }: { node: BerthNode; onDrain: () => void; onOffline: () => void; onReport: () => void }) {
  const ingressText = useIngressText(), [ingressOpen, setIngressOpen] = React.useState(false)
  const t = useT(), geo = useGeoText(), edgeText = useEdgeLogText(), ct = useCloudComputeText(), [regionOpen, setRegionOpen] = React.useState(false), [edgeLogsOpen, setEdgeLogsOpen] = React.useState(false), [computeOpen, setComputeOpen] = React.useState(false)
  const qc = useQueryClient()
  const online = useMutation({
    mutationFn: () => api.onlineNode(n.id),
    onSuccess: () => { void qc.invalidateQueries({ queryKey: qk.nodes }); toast(t.nodes.offline.onlineSaved) },
    onError: (e) => toastError(t, e),
  })
  const patch = useMutation({
    mutationFn: (body: NodePatch) => api.patchNode(n.id, body),
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.nodes }),
    onError: (e) => toastError(t, e),
  })
  return (
    <><Menu>
      <MenuTrigger asChild>
        <Button size="icon-sm" variant="ghost" aria-label={t.nodes.actions.label(n.name)}>
          <MoreHorizontal />
        </Button>
      </MenuTrigger>
      <MenuContent align="end" className="w-64">
        {(!n.ingress || n.ingress_phase) && <MenuItem onSelect={() => setIngressOpen(true)}><Globe />{n.ingress_phase && n.ingress_phase !== 'failed' ? ingressText.manage : ingressText.title}</MenuItem>}
        <MenuItem onSelect={()=>setRegionOpen(true)}><Globe />{geo.editRegion}</MenuItem>
        {n.ingress && <MenuItem onSelect={() => setEdgeLogsOpen(true)}><Terminal />{edgeText.title}</MenuItem>}
        <MenuItem disabled={patch.isPending || !!n.offline_state} onSelect={() => patch.mutate({ worker: !n.worker })}>
          <Server />
          {t.nodes.actions.worker}
          {n.worker && <Check className="ml-auto" />}
        </MenuItem>
        <MenuItem disabled={patch.isPending || !!n.offline_state} onSelect={() => patch.mutate({ builder: !n.builder })}>
          <Hammer />
          {t.nodes.actions.builder}
          {n.builder && <Check className="ml-auto" />}
        </MenuItem>
        <MenuItem disabled={patch.isPending || !!n.offline_state} onSelect={() => setComputeOpen(true)}>
          <Cpu />
          {ct.nodes.menuConfigureCompute}
        </MenuItem>
        <MenuItem disabled={patch.isPending || !!n.offline_state} onSelect={() => patch.mutate({ cordoned: !n.cordoned })}>
          <Ban />
          {n.cordoned ? t.nodes.actions.uncordon : t.nodes.actions.cordon}
        </MenuItem>
        <MenuSeparator />
        <MenuItem disabled={!!n.offline_state} onSelect={onDrain}>
          <Shuffle />
          {t.nodes.actions.drain}
        </MenuItem>
        <MenuSeparator />
        <MenuItem disabled={!canTakeOffline(n.offline_state) || online.isPending} onSelect={onOffline}><Ban />{t.nodes.offline.take}</MenuItem>
        {canBringOnline(n.offline_state) && <MenuItem disabled={online.isPending} onSelect={() => online.mutate()}><Check />{t.nodes.offline.online}</MenuItem>}
        {!!n.offline_state && <MenuItem onSelect={onReport}><Activity />{t.nodes.offline.report}</MenuItem>}
      </MenuContent>
    </Menu><Dialog open={regionOpen} onOpenChange={setRegionOpen}><DialogContent title={`${n.name} · ${geo.nodeRegion}`}><NodeRegionEditor node={n} /></DialogContent></Dialog>{ingressOpen && <NodeIngressDialog node={n} onClose={() => setIngressOpen(false)} />}{edgeLogsOpen && <EdgeLogsDialog node={n} onClose={() => setEdgeLogsOpen(false)} />}{computeOpen && <NodeComputeDialog node={n} onClose={() => setComputeOpen(false)} />}</>
  )
}

function DrainList({ title, empty, items }: { title: string; empty: string; items: DrainItem[] }) {
  const t = useT()
  return (
    <section>
      <h3 className="text-sm font-medium text-title">
        {title} <span className="tabular-nums text-description">{items.length}</span>
      </h3>
      {items.length === 0 ? (
        <p className="mt-1 font-desc text-sm text-description">{empty}</p>
      ) : (
        <ul className="mt-2 flex flex-col divide-y divide-border-light rounded-lg bg-fill-weak">
          {items.map((d) => (
            <li key={`${d.service_id}/${d.environment_id}`} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm">
              <span className="min-w-0 break-all font-mono text-title">{d.service_name}</span>
              {d.reason && <span className="font-desc text-xs text-description">{t.nodes.drain.reasons[d.reason]}</span>}
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

function DrainResultDialog({ drained, onClose }: { drained: { node: BerthNode; result: DrainResult } | null; onClose: () => void }) {
  const t = useT()
  return (
    <Dialog open={!!drained} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={drained ? t.nodes.drain.resultTitle(drained.node.name) : ''}
        description={t.nodes.drain.resultBody}
        className="sm:max-w-lg"
        footer={
          <Button variant="primary" onClick={onClose}>
            {t.common.done}
          </Button>
        }
      >
        {drained && (
          <div className="flex flex-col gap-4">
            <DrainList title={t.nodes.drain.moved} empty={t.nodes.drain.movedNone} items={drained.result.moved} />
            <DrainList title={t.nodes.drain.blocked} empty={t.nodes.drain.blockedNone} items={drained.result.blocked} />
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

/** An editable list of host:port rows with remove buttons and an add button. */
function EndpointRows({ rows, label, addLabel, disabled, onChange }: { rows: string[]; label: string; addLabel: string; disabled: boolean; onChange: (rows: string[]) => void }) {
  const t = useT()
  return (
    <>
      <div className="flex flex-col gap-2">
        {rows.map((r, i) => {
          const bad = !!r.trim() && !isValidPanelEndpoint(r.trim())
          return (
            <div key={i} className="flex flex-col gap-1">
              <div className="flex items-center gap-1">
                <Input
                  inputSize="sm"
                  className="font-mono text-sm"
                  value={r}
                  placeholder={t.nodes.panel.placeholder}
                  disabled={disabled}
                  aria-label={`${label} ${i + 1}`}
                  aria-invalid={bad || undefined}
                  autoComplete="off"
                  spellCheck={false}
                  onChange={(e) => onChange(rows.map((x, j) => (j === i ? e.target.value : x)))}
                />
                <Button size="icon-sm" variant="danger-ghost" aria-label={t.nodes.panel.remove} disabled={disabled} onClick={() => onChange(rows.filter((_, j) => j !== i))}>
                  <X />
                </Button>
              </div>
              {bad && (
                <p className="font-desc text-xs text-danger-fg" role="alert">
                  {t.nodes.panel.invalid}
                </p>
              )}
            </div>
          )
        })}
      </div>
      <div className="flex flex-wrap items-center justify-between gap-2">
        {rows.length < MAX_PANEL_ENDPOINTS ? (
          <Button size="sm" variant="ghost" className="-ml-2" disabled={disabled} onClick={() => onChange([...rows, ''])}>
            <Plus />
            {addLabel}
          </Button>
        ) : (
          <span />
        )}
        <span className="font-desc text-xs text-description">{t.nodes.panel.max(MAX_PANEL_ENDPOINTS)}</span>
      </div>
    </>
  )
}

/** The panel's gRPC addresses: agents try them, in order, before the --panel address they were installed with. */
function PanelEndpointsCard({ nodes }: { nodes: BerthNode[] }) {
  const t = useT()
  const qc = useQueryClient()
  const panel = useQuery({ ...q.panelEndpoints(), retry: false })
  // null: the draft is the saved list; set once the admin edits a row.
  const [rows, setRows] = React.useState<string[] | null>(null)
  const [retiredRows, setRetiredRows] = React.useState<string[] | null>(null)
  const [rejected, setRejected] = React.useState(false)
  const saved = panel.data?.endpoints ?? []
  const draft = rows ?? saved
  const cleaned = draft.map((r) => r.trim()).filter(Boolean)
  const invalid = draft.some((r) => r.trim() && !isValidPanelEndpoint(r.trim()))
  const dirty = !sameEndpoints(cleaned, saved)
  const savedRetired = panel.data?.retired ?? []
  const retiredDraft = retiredRows ?? savedRetired
  const retiredCleaned = retiredDraft.map((r) => r.trim()).filter(Boolean)
  const retiredInvalid = retiredDraft.some((r) => r.trim() && !isValidPanelEndpoint(r.trim()))
  const retiredDirty = !sameEndpoints(retiredCleaned, savedRetired)
  const names = new Map(nodes.map((n) => [n.id, n.name]))
  const save = useMutation({
    mutationFn: () => api.putPanelEndpoints(cleaned, retiredDirty ? retiredCleaned : undefined),
    onSuccess: (r) => {
      qc.setQueryData(qk.panelEndpoints, r)
      setRows(null)
      setRetiredRows(null)
      setRejected(false)
      toast(t.nodes.panel.saved)
    },
    onError: (e) => {
      if (e instanceof ApiError && e.status === 422) setRejected(true)
      else toastError(t, e)
    },
  })
  return (
    <Card className="min-w-0" data-testid="panel-endpoints">
      <CardHeader className={SEC_HEAD} icon={<Globe />} title={t.nodes.panel.title} description={t.nodes.panel.body} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      {panel.isError ? (
        <ErrorState error={panel.error} onRetry={() => panel.refetch()} />
      ) : (
        <>
          <EndpointRows
            rows={draft}
            label={t.nodes.panel.endpoint}
            addLabel={t.nodes.panel.add}
            disabled={panel.isPending || save.isPending}
            onChange={(next) => {
              setRows(next)
              setRejected(false)
            }}
          />
          <p className="font-desc text-xs text-description">{t.nodes.panel.ingressHint}</p>
          <div className="flex flex-col gap-2 border-t border-border-light pt-4" data-testid="panel-retired">
            <h3 className="text-sm font-medium text-title">{t.nodes.panel.retiredTitle}</h3>
            <p className="font-desc text-xs text-description">{t.nodes.panel.retiredBody}</p>
            <EndpointRows
              rows={retiredDraft}
              label={t.nodes.panel.retiredEndpoint}
              addLabel={t.nodes.panel.retiredAdd}
              disabled={panel.isPending || save.isPending}
              onChange={(next) => {
                setRetiredRows(next)
                setRejected(false)
              }}
            />
          </div>
          {rejected && (
            <Callout tone="danger" title={t.nodes.panel.rejectedTitle}>
              {t.nodes.panel.rejected}
            </Callout>
          )}
          <div className="flex justify-end">
            <Button variant="primary" loading={save.isPending} disabled={invalid || retiredInvalid || (!dirty && !retiredDirty) || panel.isPending} onClick={() => save.mutate()}>
              {t.common.save}
            </Button>
          </div>
          {panel.data && (() => {
            const state = meshControlState(panel.data.mesh_control)
            return (
              <div className="flex flex-col gap-1 border-t border-border-light pt-4" data-testid="mesh-control">
                <h3 className="text-sm font-medium text-title">{t.nodes.panel.meshTitle}</h3>
                <p className="font-desc text-xs text-description">
                  {state === 'known' ? t.nodes.panel.meshKnown(panel.data.mesh_control!.address) : state === 'unknown' ? t.nodes.panel.meshUnknown : saved.length > 0 ? t.nodes.panel.meshNoneEndpoints : t.nodes.panel.meshNone}
                </p>
              </div>
            )
          })()}
          <div className="flex flex-col gap-2 border-t border-border-light pt-4">
            <h3 className="text-sm font-medium text-title">{t.nodes.panel.statusTitle}</h3>
            {panel.data && (panel.data.nodes ?? []).length === 0 ? (
              <p className="font-desc text-sm text-description">{t.nodes.panel.statusEmpty}</p>
            ) : (
              <ul className="flex flex-col divide-y divide-border-light">
                {(panel.data?.nodes ?? []).map((s) => {
                  const state = agentEndpointState(saved, s)
                  return (
                    <li key={s.node_id} className="flex flex-wrap items-center justify-between gap-2 py-2 text-sm first:pt-0 last:pb-0">
                      <span className="min-w-0 break-all font-mono text-title">{names.get(s.node_id) ?? s.node_id}</span>
                      <Badge tone={state === 'current' ? 'ok' : state === 'outdated' ? 'warn' : 'neutral'}>{t.nodes.panel.state[state]}</Badge>
                    </li>
                  )
                })}
              </ul>
            )}
            <p className="font-desc text-xs text-description">{t.nodes.panel.statusHint}</p>
          </div>
        </>
      )}
      </CardBody>
    </Card>
  )
}

function AddNodeDialog({ open, onOpenChange, via, controlOnLoopback, onSetup }: {
  open: boolean
  onOpenChange: (v: boolean) => void
  via: JoinVia
  controlOnLoopback: boolean
  onSetup: () => void
}) {
  const t = useT()
  const a = t.mesh.add
  const [reach, setReach] = React.useState<'private' | 'mesh'>('private')
  const [stage, setStage] = React.useState<'question' | 'command'>('command')
  const [privateIP, setPrivateIP] = React.useState('')
  // Decided on opening: the node this dialog adds must not turn the question off half-way.
  const [byPrivateIP, setByPrivateIP] = React.useState(false)
  const [wasOpen, setWasOpen] = React.useState(false)
  if (open !== wasOpen) {
    setWasOpen(open)
    if (open) {
      setByPrivateIP(via !== 'mesh')
      setStage(via === 'ask' ? 'question' : 'command')
      setReach('private')
      setPrivateIP('')
    }
  }
  const lang = useLang()
  const qc = useQueryClient()
  const [ingress, setIngress] = React.useState(false)
  const [result, setResult] = React.useState<JoinTokenResult | null>(null)
  const gen = useMutation({
    mutationFn: (withIngress: boolean) => api.createJoinToken(withIngress),
    // The result is the one-time join command with its token.
    gcTime: 0,
    onSuccess: (r) => {
      setResult(r)
      // The new node shows up as soon as its agent enrolls.
      void qc.invalidateQueries({ queryKey: qk.nodes })
    },
    onError: (e) => {
      if (!(e instanceof ApiError && e.code === 'unavailable')) toastError(t, e)
    },
  })
  const unavailable = gen.error instanceof ApiError && gen.error.code === 'unavailable'
  React.useEffect(() => {
    // The command is shown once: forget it as soon as the dialog closes.
    if (!open) {
      setResult(null)
      setIngress(false)
      gen.reset()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])
  if (stage === 'question') {
    const options = [
      { value: 'private', label: a.yes, hint: a.yesHint },
      { value: 'mesh', label: a.no, hint: a.noHint },
    ] as const
    return (
      <Dialog open={open} onOpenChange={onOpenChange}>
        <DialogContent
          title={t.nodes.addTitle}
          description={a.question}
          className="sm:max-w-xl"
          footer={
            <>
              <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
              <Button variant="primary" onClick={() => (reach === 'mesh' ? onSetup() : setStage('command'))}>{a.next}</Button>
            </>
          }
        >
          <div role="radiogroup" aria-label={a.question} className="flex flex-col gap-2" data-testid="add-node-question">
            {options.map((o) => (
              <label key={o.value} className={cn('flex cursor-pointer items-start gap-2.5 rounded-lg p-3 transition-colors duration-100 hover:bg-fill-weak', reach === o.value && 'bg-fill-weak')}>
                <Radio name="add-node-reach" className="mt-0.5" checked={reach === o.value} onChange={() => setReach(o.value)} />
                <span className="min-w-0">
                  <span className="block text-base font-medium text-title">{o.label}</span>
                  <span className="block font-desc text-sm text-description">{o.hint}</span>
                </span>
              </label>
            ))}
          </div>
        </DialogContent>
      </Dialog>
    )
  }
  const ip = privateIP.trim()
  const badIP = byPrivateIP && !validPrivateIP(ip)
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.nodes.addTitle}
        description={t.nodes.addBody}
        className="sm:max-w-xl"
        footer={
          result ? (
            <Button variant="primary" onClick={() => onOpenChange(false)}>
              {t.common.done}
            </Button>
          ) : (
            <>
              <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
              <Button variant="primary" loading={gen.isPending} disabled={unavailable || badIP} onClick={() => gen.mutate(ingress)}>
                {t.nodes.generate}
              </Button>
            </>
          )
        }
      >
        <div className="flex flex-col gap-4">
          {byPrivateIP && (
            <>
              <Field label={a.privateIp} htmlFor="add-node-private-ip" error={ip && badIP ? a.privateIpInvalid : undefined}>
                <Input
                  id="add-node-private-ip"
                  className="font-mono text-sm"
                  value={privateIP}
                  placeholder="10.10.0.11"
                  aria-invalid={(!!ip && badIP) || undefined}
                  autoComplete="off"
                  spellCheck={false}
                  // Part of the command shown below.
                  readOnly={!!result || gen.isPending}
                  onChange={(e) => setPrivateIP(e.target.value)}
                />
              </Field>
              {controlOnLoopback && <Callout>{a.controlIp}</Callout>}
            </>
          )}
          <label className="flex cursor-pointer items-start justify-between gap-4 rounded-lg bg-fill-weak p-4 transition-colors hover:bg-fill">
            <span>
              <span className="block text-base font-medium text-title">{t.nodes.ingress}</span>
              <span className="mt-0.5 block font-desc text-sm text-description">{t.nodes.ingressHint}</span>
            </span>
            <Switch
              checked={ingress}
              onCheckedChange={(v) => {
                setIngress(v)
                // The role is baked into the token: a changed choice needs a new command.
                if (result) gen.mutate(v)
              }}
              disabled={gen.isPending}
              aria-label={t.nodes.ingress}
            />
          </label>
          {unavailable && (
            <Callout tone="warn" title={t.nodes.enrollUnavailableTitle}>
              {t.nodes.enrollUnavailableBody}
            </Callout>
          )}
          {result ? (
            <div className="flex flex-col gap-3 animate-fade-in">
              <CodeBlock
                code={byPrivateIP ? `${result.command} --backend-ip ${ip}` : result.command}
                language="bash"
                tone="terminal"
                wrap
                copyLabel={t.common.copy}
                testId="node-install-command"
                label={
                  <>
                    <Terminal />
                    root@new-node:~#
                  </>
                }
              />
              <Callout tone="warn" title={t.nodes.shownOnce}>
                {t.nodes.expires(fmtDateTime(lang, result.expires_at))}
              </Callout>
            </div>
          ) : (
            !unavailable && (
              <ul className="flex flex-col gap-2 font-desc text-sm text-subtitle">
                {t.nodes.requirements.map((r) => (
                  <li key={r} className="flex gap-2.5">
                    <span className="mt-2 size-1 shrink-0 rounded-full bg-description" />
                    {r}
                  </li>
                ))}
              </ul>
            )
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

/** A platform admin's public address for a node (IP or DNS name); empty uses the detected IP. */
function PublicAddressDialog({ node, onClose }: { node: BerthNode | null; onClose: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const [value, setValue] = React.useState('')
  const [error, setError] = React.useState<string | undefined>()
  React.useEffect(() => {
    if (node) {
      setValue(node.public_address ?? '')
      setError(undefined)
    }
  }, [node])
  const save = useMutation({
    mutationFn: () => api.setNodePublicAddress(node!.id, value.trim()),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.nodes })
      toast(t.nodes.publicAddressSaved)
      onClose()
    },
    onError: (e) => {
      if (e instanceof ApiError && e.field === 'public_address') setError(t.nodes.publicAddressInvalid)
      else toastError(t, e)
    },
  })
  return (
    <Dialog open={!!node} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={node ? t.nodes.publicAddressTitle(node.name) : ''}
        description={t.nodes.publicAddressBody}
        footer={
          <>
            <Button onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" loading={save.isPending} onClick={() => save.mutate()}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <form
          onSubmit={(e) => {
            e.preventDefault()
            save.mutate()
          }}
        >
          <Field label={t.nodes.publicAddressLabel} htmlFor="node-public-address" error={error} hint={t.nodes.publicAddressDetected(node?.public_ip ?? '')}>
            <Input
              id="node-public-address"
              className="font-mono text-sm"
              value={value}
              placeholder={t.nodes.publicAddressPlaceholder}
              aria-invalid={!!error || undefined}
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => {
                setValue(e.target.value)
                setError(undefined)
              }}
            />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function NodeComputeDialog({ node, onClose }: { node: BerthNode; onClose: () => void }) {
  const t = useT()
  const ct = useCloudComputeText()
  const qc = useQueryClient()
  const [runner, setRunner] = React.useState(!!node.runner)
  const [dedicatedCI, setDedicatedCI] = React.useState(!!node.dedicated_ci)
  const [costTier, setCostTier] = React.useState(String(node.cost_tier ?? 0))

  const save = useMutation({
    mutationFn: () => {
      const tier = Math.max(0, Math.min(1000, Math.floor(Number(costTier) || 0)))
      const patch: NodePatch = {
        runner: dedicatedCI ? true : runner,
        dedicated_ci: dedicatedCI,
        cost_tier: tier,
        // Hard isolation: Dedicated CI nodes must never run production worker workloads.
        ...(dedicatedCI && node.worker ? { worker: false } : {}),
      }
      return api.patchNode(node.id, patch)
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.nodes })
      toast(ct.nodes.saved)
      onClose()
    },
    onError: (e) => toastError(t, e),
  })

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={ct.nodes.dialogTitle(node.name)}
        description={ct.nodes.dialogDesc}
        className="sm:max-w-lg"
        footer={
          <>
            <Button onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" loading={save.isPending} onClick={() => save.mutate()}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <label className="flex cursor-pointer items-start justify-between gap-4 rounded-lg bg-fill-weak p-3.5">
            <span className="min-w-0">
              <span className="block text-sm font-medium text-title">{ct.nodes.runnerToggle}</span>
              <span className="mt-0.5 block font-desc text-xs text-description">{ct.nodes.runnerToggleHint}</span>
            </span>
            <Switch
              checked={dedicatedCI ? true : runner}
              disabled={dedicatedCI}
              onCheckedChange={setRunner}
              aria-label={ct.nodes.runnerToggle}
              className="mt-0.5 shrink-0"
            />
          </label>

          <label className="flex cursor-pointer items-start justify-between gap-4 rounded-lg bg-fill-weak p-3.5">
            <span className="min-w-0">
              <span className="block text-sm font-medium text-title">{ct.nodes.dedicatedCIToggle}</span>
              <span className="mt-0.5 block font-desc text-xs text-description">{ct.nodes.dedicatedCIToggleHint}</span>
            </span>
            <Switch
              checked={dedicatedCI}
              disabled={node.ingress}
              onCheckedChange={(v) => {
                setDedicatedCI(v)
                if (v) setRunner(true)
              }}
              aria-label={ct.nodes.dedicatedCIToggle}
              className="mt-0.5 shrink-0"
            />
          </label>

          {node.ingress && <Callout tone="warn">{ct.nodes.dedicatedCIIngressBlocked}</Callout>}
          {dedicatedCI && node.worker && <Callout tone="info">{ct.nodes.dedicatedCIAutoDisableWorker}</Callout>}

          <Field label={ct.nodes.costTierLabel} htmlFor="node-cost-tier" hint={ct.nodes.costTierInputHint}>
            <Input
              id="node-cost-tier"
              type="number"
              min={0}
              max={1000}
              value={costTier}
              onChange={(e) => setCostTier(e.target.value)}
            />
          </Field>
        </div>
      </DialogContent>
    </Dialog>
  )
}
