import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Box,
  Camera,
  Layers,
  LayoutGrid,
  LayoutList,
  Pencil,
  Plus,
  RefreshCw,
  SearchX,
  Server,
  Square,
  SquareTerminal,
  Trash2,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { CustomSandboxTemplate, Sandbox, SandboxSnapshot, SandboxStatus } from '@/lib/types'
import { cn, fmtBytes, shortId } from '@/lib/utils'
import { relTime, useLang, useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError } from '@/components/toast-error'
import {
  canAccessSandboxes,
  canOperateSandboxes,
  useOrgMembership,
} from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ErrorState, Mono, PageHeader, Segmented } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import {
  SandboxCountdown,
  SandboxNetworkBadge,
  SandboxRestrictedNotice,
  SandboxRuntimeBadge,
  SandboxStatusBadge,
  sandboxResourceLine,
  sandboxTitle,
  useNodeNameMap,
} from '@/components/sandbox-common'
import { SandboxCreateDialog } from '@/components/sandbox-create-dialog'
import { SandboxTemplateIcon } from '@/components/sandbox-icons'
import { SandboxUsageBars } from '@/components/sandbox-metrics'
import { SandboxTemplateDialog } from '@/components/sandbox-template-dialog'
import { SandboxUsagePanel } from '@/components/sandbox-usage-panel'
import { Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { TableSkeleton } from '@/components/ui/data-table'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'
import { NativeSelect } from '@/components/ui/input'
import { TabCount, tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'

type SandboxTab = 'sandboxes' | 'templates' | 'snapshots' | 'usage'
type StatusFilter = 'all' | 'running' | 'paused' | 'stopped' | 'expired' | 'failed'
type ViewMode = 'list' | 'grid'

const STATUS_FILTERS: readonly StatusFilter[] = ['all', 'running', 'paused', 'stopped', 'expired', 'failed']

function parseStatusFilter(v: unknown): StatusFilter {
  return typeof v === 'string' && STATUS_FILTERS.includes(v as StatusFilter) ? (v as StatusFilter) : 'all'
}

export const Route = createFileRoute('/o/$org/sandboxes/')({
  validateSearch: (s: Record<string, unknown>): { tab?: SandboxTab; status?: StatusFilter } => ({
    ...(s.tab === 'snapshots'
      ? { tab: 'snapshots' as const }
      : s.tab === 'templates'
        ? { tab: 'templates' as const }
        : s.tab === 'usage'
          ? { tab: 'usage' as const }
          : {}),
    ...(s.status && s.status !== 'all' ? { status: parseStatusFilter(s.status) } : {}),
  }),
  ...pageDefaults,
  component: SandboxesListPage,
})

function SandboxesListPage() {
  const t = useT()
  const st = useSandboxText()
  const lang = useLang()
  const { org } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const qc = useQueryClient()

  const membership = useOrgMembership(org)
  const allowed = canAccessSandboxes(membership)
  const canOperate = canOperateSandboxes(membership)

  const activeTab: SandboxTab =
    search.tab === 'snapshots'
      ? 'snapshots'
      : search.tab === 'templates'
        ? 'templates'
        : search.tab === 'usage'
          ? 'usage'
          : 'sandboxes'
  const statusFilter: StatusFilter = search.status ?? 'all'
  const navRef = useActiveTabScroll(activeTab)

  const [viewMode, setViewMode] = React.useState<ViewMode>('list')
  const [nodeFilter, setNodeFilter] = React.useState('')
  const [creating, setCreating] = React.useState(false)
  const [fromSnapshot, setFromSnapshot] = React.useState<SandboxSnapshot | null>(null)
  const [fromCustomTpl, setFromCustomTpl] = React.useState<CustomSandboxTemplate | null>(null)
  const [tplDialogOpen, setTplDialogOpen] = React.useState(false)
  const [editingTpl, setEditingTpl] = React.useState<CustomSandboxTemplate | null>(null)
  const [deleteTplTarget, setDeleteTplTarget] = React.useState<CustomSandboxTemplate | null>(null)
  const [killTarget, setKillTarget] = React.useState<Sandbox | null>(null)
  const [deleteTarget, setDeleteTarget] = React.useState<Sandbox | null>(null)
  const [deleteSnapTarget, setDeleteSnapTarget] = React.useState<SandboxSnapshot | null>(null)

  React.useEffect(() => {
    setNodeFilter('')
  }, [org])

  const queryStatus: SandboxStatus | '' = statusFilter === 'all' ? '' : statusFilter
  const listQ = useQuery({ ...q.sandboxes(org, queryStatus), enabled: allowed })
  const templatesQ = useQuery({ ...q.sandboxTemplates(org), enabled: allowed })
  const snapshotsQ = useQuery({ ...q.sandboxSnapshots(org), enabled: allowed })
  const nodeNames = useNodeNameMap()

  const allSandboxesForEffect = listQ.data?.items
  React.useEffect(() => {
    if (!listQ.isSuccess || !nodeFilter) return
    const present = (allSandboxesForEffect ?? []).some((s) => s.node_id === nodeFilter)
    if (!present) setNodeFilter('')
  }, [listQ.isSuccess, nodeFilter, allSandboxesForEffect])

  const kill = useMutation({
    mutationFn: (sbx: Sandbox) => api.killSandbox(org, sbx.id),
    onSuccess: (updated) => {
      setKillTarget(null)
      qc.setQueryData(qk.sandbox(org, updated.id), updated)
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.killed)
    },
    onError: (e) => {
      setKillTarget(null)
      toastError(t, e)
    },
  })

  const del = useMutation({
    mutationFn: (sbx: Sandbox) => api.deleteSandbox(org, sbx.id),
    onSuccess: (_, sbx) => {
      setDeleteTarget(null)
      qc.removeQueries({ queryKey: qk.sandbox(org, sbx.id) })
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.deleted)
    },
    onError: (e) => {
      setDeleteTarget(null)
      toastError(t, e)
    },
  })

  const delSnap = useMutation({
    mutationFn: (snap: SandboxSnapshot) => api.deleteSandboxSnapshot(org, snap.id),
    onSuccess: () => {
      setDeleteSnapTarget(null)
      void qc.invalidateQueries({ queryKey: qk.sandboxSnapshots(org) })
      toast(st.snapshots.deleted)
    },
    onError: (e) => {
      setDeleteSnapTarget(null)
      toastError(t, e)
    },
  })

  const delTpl = useMutation({
    mutationFn: (tpl: CustomSandboxTemplate) => api.deleteSandboxTemplate(org, tpl.id),
    onSuccess: () => {
      setDeleteTplTarget(null)
      void qc.invalidateQueries({ queryKey: qk.sandboxTemplates(org) })
      toast(st.customTemplates.deleted)
    },
    onError: (e) => {
      setDeleteTplTarget(null)
      toastError(t, e)
    },
  })

  if (!allowed) {
    return (
      <>
        <PageHeader title={st.title} description={st.description} />
        <SandboxRestrictedNotice />
      </>
    )
  }

  const allSandboxes = listQ.data?.items ?? []
  const availableNodes = Array.from(new Set(allSandboxes.map((s) => s.node_id).filter(Boolean) as string[]))
  const sandboxes = nodeFilter ? allSandboxes.filter((s) => s.node_id === nodeFilter) : allSandboxes
  const runningCount = sandboxes.filter((s) => s.status === 'running' || s.status === 'creating').length
  const customTemplates = templatesQ.data?.custom_templates ?? []
  const snapshots = snapshotsQ.data?.items ?? []

  const openCreate = (snap: SandboxSnapshot | null = null, ctpl: CustomSandboxTemplate | null = null) => {
    setFromSnapshot(snap)
    setFromCustomTpl(ctpl)
    setCreating(true)
  }

  const openTemplateDialog = (tpl: CustomSandboxTemplate | null = null) => {
    setEditingTpl(tpl)
    setTplDialogOpen(true)
  }

  return (
    <>
      <PageHeader
        title={
          <span className="inline-flex flex-wrap items-center gap-2.5">
            <span>{st.title}</span>
            {listQ.data && (
              <Chip mono>{st.list.instanceCount(runningCount, sandboxes.length)}</Chip>
            )}
          </span>
        }
        description={st.description}
        actions={
          canOperate && (
            <div className="flex flex-wrap items-center gap-2">
              {activeTab === 'templates' && (
                <Button variant="secondary" onClick={() => openTemplateDialog(null)}>
                  <Plus />
                  {st.customTemplates.create}
                </Button>
              )}
              <Button variant="primary" onClick={() => openCreate(null, null)}>
                <Plus />
                {st.create}
              </Button>
            </div>
          )
        }
      />

      {!canOperate && <Callout tone="info">{st.viewerHint}</Callout>}

      <nav ref={navRef} aria-label={st.title} className={tabListCls}>
        <Link
          to="/o/$org/sandboxes"
          params={{ org }}
          search={statusFilter !== 'all' ? { status: statusFilter } : {}}
          activeOptions={{ includeSearch: true }}
          aria-current={activeTab === 'sandboxes' ? 'page' : undefined}
          className={tabCls(activeTab === 'sandboxes')}
        >
          {st.tabs.sandboxes}
          {listQ.data && <TabCount>{allSandboxes.length}</TabCount>}
        </Link>
        <Link
          to="/o/$org/sandboxes"
          params={{ org }}
          search={{ tab: 'templates' }}
          activeOptions={{ includeSearch: true }}
          aria-current={activeTab === 'templates' ? 'page' : undefined}
          className={tabCls(activeTab === 'templates')}
        >
          {st.tabs.templates}
          {templatesQ.data && <TabCount>{customTemplates.length}</TabCount>}
        </Link>
        <Link
          to="/o/$org/sandboxes"
          params={{ org }}
          search={{ tab: 'snapshots' }}
          activeOptions={{ includeSearch: true }}
          aria-current={activeTab === 'snapshots' ? 'page' : undefined}
          className={tabCls(activeTab === 'snapshots')}
        >
          {st.tabs.snapshots}
          {snapshotsQ.data && <TabCount>{snapshots.length}</TabCount>}
        </Link>
        <Link
          to="/o/$org/sandboxes"
          params={{ org }}
          search={{ tab: 'usage' }}
          activeOptions={{ includeSearch: true }}
          aria-current={activeTab === 'usage' ? 'page' : undefined}
          className={tabCls(activeTab === 'usage')}
        >
          {st.tabs.usage}
        </Link>
      </nav>

      {activeTab === 'usage' ? (
        <SandboxUsagePanel org={org} />
      ) : activeTab === 'sandboxes' ? (
        <div className="flex flex-col gap-4">
          {/* Toolbar: status segmented filter + node filter + list/grid toggle + refresh */}
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-2">
              <Segmented
                size="sm"
                aria-label={st.tabs.sandboxes}
                value={statusFilter}
                onChange={(v) =>
                  void navigate({
                    search: (prev) => ({ ...prev, status: v === 'all' ? undefined : v }),
                    replace: true,
                  })
                }
                options={STATUS_FILTERS.map((f) => ({ value: f, label: st.filters[f] }))}
              />
              {(availableNodes.length > 1 || nodeFilter !== '') && (
                <NativeSelect
                  inputSize="sm"
                  aria-label={st.detail.node}
                  value={nodeFilter}
                  onChange={(e) => setNodeFilter(e.target.value)}
                  className="w-36"
                >
                  <option value="">{st.list.allNodes}</option>
                  {nodeFilter && !availableNodes.includes(nodeFilter) && (
                    <option value={nodeFilter}>{nodeNames.get(nodeFilter) || shortId(nodeFilter)}</option>
                  )}
                  {availableNodes.map((nid) => (
                    <option key={nid} value={nid}>
                      {nodeNames.get(nid) || shortId(nid)}
                    </option>
                  ))}
                </NativeSelect>
              )}
            </div>

            <div className="flex items-center gap-1.5">
              <div className="inline-flex items-center rounded-lg border border-border-light bg-fill-weak/60 p-0.5">
                <button
                  type="button"
                  aria-label={st.list.viewList}
                  title={st.list.viewList}
                  onClick={() => setViewMode('list')}
                  className={cn(
                    'grid size-7 place-items-center rounded-md transition-colors',
                    viewMode === 'list' ? 'bg-surface text-title shadow-xs' : 'text-description hover:text-title',
                  )}
                >
                  <LayoutList className="size-3.5" />
                </button>
                <button
                  type="button"
                  aria-label={st.list.viewGrid}
                  title={st.list.viewGrid}
                  onClick={() => setViewMode('grid')}
                  className={cn(
                    'grid size-7 place-items-center rounded-md transition-colors',
                    viewMode === 'grid' ? 'bg-surface text-title shadow-xs' : 'text-description hover:text-title',
                  )}
                >
                  <LayoutGrid className="size-3.5" />
                </button>
              </div>
              <Button
                type="button"
                size="sm"
                variant="ghost"
                loading={listQ.isFetching && !listQ.isPending}
                onClick={() => void listQ.refetch()}
              >
                <RefreshCw />
                {st.refresh}
              </Button>
            </div>
          </div>

          {listQ.isPending ? (
            <Card>
              <TableSkeleton rows={5} />
            </Card>
          ) : listQ.isError ? (
            <Card>
              <ErrorState error={listQ.error} onRetry={() => void listQ.refetch()} className="my-4" />
            </Card>
          ) : sandboxes.length === 0 ? (
            <div className="overflow-hidden rounded-xl border border-border-light bg-surface/60">
              {statusFilter !== 'all' || nodeFilter ? (
                <EmptyState
                  icon={SearchX}
                  title={st.noMatchTitle}
                  body={st.noMatchBody}
                  action={
                    <Button
                      size="sm"
                      variant="secondary"
                      onClick={() => {
                        setNodeFilter('')
                        void navigate({ search: {}, replace: true })
                      }}
                    >
                      {st.clearFilter}
                    </Button>
                  }
                />
              ) : (
                <EmptyState
                  icon={Box}
                  title={st.emptyTitle}
                  body={st.emptyBody}
                  action={
                    canOperate ? (
                      <Button variant="primary" onClick={() => openCreate(null)}>
                        <Plus />
                        {st.create}
                      </Button>
                    ) : undefined
                  }
                />
              )}
            </div>
          ) : viewMode === 'list' ? (
            <div className="overflow-hidden rounded-xl border border-border-light bg-surface/60">
              {/* Desktop column header bar */}
              <div className="hidden grid-cols-[minmax(0,1.45fr)_110px_minmax(175px,1.05fr)_minmax(0,1.3fr)_116px] items-center gap-4 border-b border-border-light bg-fill-weak/50 px-4 py-2.5 font-mono text-[11px] font-medium uppercase tracking-wider text-description md:grid">
                <span>{st.list.colSandbox}</span>
                <span>{st.list.colStatus}</span>
                <span>{st.list.colResources}</span>
                <span>{st.list.colRuntime}</span>
                <span className="sr-only">{st.list.colActions}</span>
              </div>

              <ul className="divide-y divide-border-light">
                {sandboxes.map((sbx) => {
                  const title = sandboxTitle(sbx, st.unnamed)
                  const active = sbx.status === 'creating' || sbx.status === 'running'
                  const nodeLabel = sbx.node_id ? nodeNames.get(sbx.node_id) || shortId(sbx.node_id) : ''
                  return (
                    <li
                      key={sbx.id}
                      className="group relative flex flex-col gap-3 px-4 py-3.5 transition-colors hover:bg-fill-weak/45 md:grid md:grid-cols-[minmax(0,1.45fr)_110px_minmax(175px,1.05fr)_minmax(0,1.3fr)_116px] md:items-center md:gap-4"
                    >
                      {/* Left live accent stripe */}
                      <span
                        aria-hidden
                        className={cn(
                          'absolute inset-y-2.5 left-0 w-0.5 rounded-r-full transition-colors',
                          sbx.status === 'running'
                            ? 'bg-success'
                            : sbx.status === 'creating'
                              ? 'bg-info'
                              : sbx.status === 'failed'
                                ? 'bg-danger/70'
                                : 'bg-transparent',
                        )}
                      />

                      {/* Col 1: Icon + name + id/template */}
                      <div className="flex min-w-0 items-center gap-3">
                        <SandboxTemplateIcon template={sbx.template} image={sbx.image} size="md" />
                        <div className="min-w-0">
                          <Link
                            to="/o/$org/sandboxes/$sandbox"
                            params={{ org, sandbox: sbx.id }}
                            className="block truncate text-sm font-semibold text-title hover:underline"
                          >
                            {title}
                          </Link>
                          <div className="mt-0.5 flex flex-wrap items-center gap-1.5 font-mono text-[11px] text-description">
                            <span>{shortId(sbx.id)}</span>
                            {sbx.template && (
                              <>
                                <span aria-hidden>·</span>
                                <span className="truncate">{sbx.template}</span>
                              </>
                            )}
                          </div>
                          {sbx.error && (
                            <p className="mt-1 font-desc text-xs text-danger-fg [overflow-wrap:anywhere]">{sbx.error}</p>
                          )}
                        </div>
                      </div>

                      {/* Col 2: Status */}
                      <div className="flex items-center">
                        <SandboxStatusBadge status={sbx.status} />
                      </div>

                      {/* Col 3: Live CPU & RAM bars */}
                      <div className="min-w-0">
                        <SandboxUsageBars sandbox={sbx} />
                      </div>

                      {/* Col 4: Image + runtime/network + TTL / age */}
                      <div className="min-w-0 space-y-1">
                        <Mono className="block truncate text-xs text-subtitle">{sbx.image}</Mono>
                        <div className="flex flex-wrap items-center gap-1.5 font-desc text-xs text-description">
                          <SandboxNetworkBadge mode={sbx.network_mode} allowlist={sbx.egress_allowlist} />
                          <SandboxRuntimeBadge mode={sbx.runtime_mode} />
                          {nodeLabel && (
                            <span className="inline-flex items-center gap-1 font-mono text-[11px]">
                              <Server className="size-3" />
                              {nodeLabel}
                            </span>
                          )}
                          <span aria-hidden>·</span>
                          {active ? (
                            <SandboxCountdown sandbox={sbx} />
                          ) : (
                            <span className="font-mono text-[11px]">{relTime(lang, sbx.stopped_at || sbx.created_at)}</span>
                          )}
                        </div>
                      </div>

                      {/* Col 5: Quick icon actions */}
                      <div className="flex shrink-0 items-center justify-end gap-1">
                        <Button
                          asChild
                          size="icon-sm"
                          variant="outline"
                          className="bg-surface"
                          title={st.list.openTerminal}
                          aria-label={st.list.openTerminal}
                        >
                          <Link to="/o/$org/sandboxes/$sandbox" params={{ org, sandbox: sbx.id }}>
                            <SquareTerminal className="size-3.5" />
                          </Link>
                        </Button>
                        {canOperate && active && (
                          <Button
                            type="button"
                            size="icon-sm"
                            variant="outline"
                            className="bg-surface hover:border-danger-border hover:text-danger-fg"
                            title={st.kill}
                            aria-label={st.kill}
                            onClick={() => setKillTarget(sbx)}
                          >
                            <Square className="size-3 fill-current" />
                          </Button>
                        )}
                        {canOperate && (
                          <Button
                            type="button"
                            size="icon-sm"
                            variant="ghost"
                            aria-label={st.delete}
                            title={st.delete}
                            onClick={() => setDeleteTarget(sbx)}
                          >
                            <Trash2 className="size-3.5" />
                          </Button>
                        )}
                      </div>
                    </li>
                  )
                })}
              </ul>

              {/* Inline quick-create footer row */}
              {canOperate && (
                <button
                  type="button"
                  onClick={() => openCreate(null, null)}
                  className="flex w-full items-center gap-2 border-t border-dashed border-border-light px-4 py-3 text-left text-sm text-description transition-colors hover:bg-fill-weak/60 hover:text-title"
                >
                  <Plus className="size-4" />
                  <span>{st.list.quickCreate}</span>
                </button>
              )}
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
              {sandboxes.map((sbx) => {
                const title = sandboxTitle(sbx, st.unnamed)
                const active = sbx.status === 'creating' || sbx.status === 'running'
                const nodeLabel = sbx.node_id ? nodeNames.get(sbx.node_id) || shortId(sbx.node_id) : ''
                return (
                  <div
                    key={sbx.id}
                    className="flex flex-col justify-between gap-4 rounded-xl border border-border-light bg-surface/60 p-4 transition-colors hover:border-border"
                  >
                    <div className="space-y-3">
                      <div className="flex items-start justify-between gap-3">
                        <div className="flex min-w-0 items-center gap-3">
                          <SandboxTemplateIcon template={sbx.template} image={sbx.image} size="md" />
                          <div className="min-w-0">
                            <Link
                              to="/o/$org/sandboxes/$sandbox"
                              params={{ org, sandbox: sbx.id }}
                              className="block truncate text-sm font-semibold text-title hover:underline"
                            >
                              {title}
                            </Link>
                            <Mono className="block truncate text-xs text-description">{sbx.image}</Mono>
                          </div>
                        </div>
                        <SandboxStatusBadge status={sbx.status} />
                      </div>

                      <SandboxUsageBars sandbox={sbx} />

                      <div className="flex flex-wrap items-center gap-1.5 text-xs text-description">
                        <SandboxNetworkBadge mode={sbx.network_mode} allowlist={sbx.egress_allowlist} />
                        <SandboxRuntimeBadge mode={sbx.runtime_mode} />
                        {nodeLabel && (
                          <Chip mono>
                            <Server className="size-3" />
                            {nodeLabel}
                          </Chip>
                        )}
                      </div>
                    </div>

                    <div className="flex items-center justify-between gap-2 border-t border-border-light pt-3">
                      <div className="text-xs text-description">
                        {active ? (
                          <SandboxCountdown sandbox={sbx} />
                        ) : (
                          <span className="font-mono">{relTime(lang, sbx.stopped_at || sbx.created_at)}</span>
                        )}
                      </div>
                      <div className="flex items-center gap-1">
                        <Button asChild size="sm" variant="secondary">
                          <Link to="/o/$org/sandboxes/$sandbox" params={{ org, sandbox: sbx.id }}>
                            <SquareTerminal />
                            {st.openConsole}
                          </Link>
                        </Button>
                        {canOperate && active && (
                          <Button
                            type="button"
                            size="icon-sm"
                            variant="outline"
                            aria-label={st.kill}
                            title={st.kill}
                            onClick={() => setKillTarget(sbx)}
                          >
                            <Square className="size-3 fill-current" />
                          </Button>
                        )}
                        {canOperate && (
                          <Button
                            type="button"
                            size="icon-sm"
                            variant="ghost"
                            aria-label={st.delete}
                            title={st.delete}
                            onClick={() => setDeleteTarget(sbx)}
                          >
                            <Trash2 className="size-3.5" />
                          </Button>
                        )}
                      </div>
                    </div>
                  </div>
                )
              })}
            </div>
          )}
        </div>
      ) : activeTab === 'templates' ? (
        <div className="overflow-hidden rounded-xl border border-border-light bg-surface/60">
          {templatesQ.isPending ? (
            <div className="p-4">
              <TableSkeleton rows={4} />
            </div>
          ) : templatesQ.isError ? (
            <ErrorState error={templatesQ.error} onRetry={() => void templatesQ.refetch()} className="my-4" />
          ) : customTemplates.length === 0 ? (
            <EmptyState
              icon={Layers}
              title={st.customTemplates.emptyTitle}
              body={st.customTemplates.emptyBody}
              action={
                canOperate ? (
                  <Button variant="primary" onClick={() => openTemplateDialog(null)}>
                    <Plus />
                    {st.customTemplates.create}
                  </Button>
                ) : undefined
              }
            />
          ) : (
            <>
              <ul className="divide-y divide-border-light">
                {customTemplates.map((tpl) => (
                  <li
                    key={tpl.id}
                    className="flex flex-col gap-3 px-4 py-3.5 transition-colors hover:bg-fill-weak/45 sm:flex-row sm:items-center sm:justify-between"
                  >
                    <div className="flex min-w-0 flex-1 items-start gap-3">
                      <SandboxTemplateIcon image={tpl.image} isCustomTemplate size="md" className="mt-0.5" />
                      <div className="min-w-0 flex-1 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="truncate text-sm font-semibold text-title">{tpl.name}</span>
                          <Chip mono>{shortId(tpl.id)}</Chip>
                          <SandboxNetworkBadge mode={tpl.network_mode} allowlist={tpl.egress_allowlist} />
                          <SandboxRuntimeBadge mode={tpl.runtime_mode} />
                          {tpl.env.length > 0 && <Chip>{st.customTemplates.envCount(tpl.env.length)}</Chip>}
                        </div>
                        {tpl.description && (
                          <p className="font-desc text-xs text-subtitle">{tpl.description}</p>
                        )}
                        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-desc text-xs text-description">
                          <Mono className="text-subtitle">{tpl.image}</Mono>
                          <span aria-hidden>·</span>
                          <span className="tabular-nums">{sandboxResourceLine(tpl)}</span>
                          <span aria-hidden>·</span>
                          <span>{Math.round(tpl.idle_timeout_seconds / 60)}m</span>
                          <span aria-hidden>·</span>
                          <span>{relTime(lang, tpl.updated_at || tpl.created_at)}</span>
                        </div>
                      </div>
                    </div>
                    {canOperate && (
                      <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                        <Button size="sm" variant="secondary" onClick={() => openCreate(null, tpl)}>
                          <Plus />
                          {st.customTemplates.launch}
                        </Button>
                        <Button
                          type="button"
                          size="icon-sm"
                          variant="ghost"
                          aria-label={st.customTemplates.edit}
                          title={st.customTemplates.edit}
                          onClick={() => openTemplateDialog(tpl)}
                        >
                          <Pencil className="size-4" />
                        </Button>
                        <Button
                          type="button"
                          size="icon-sm"
                          variant="ghost"
                          aria-label={t.common.delete}
                          title={t.common.delete}
                          onClick={() => setDeleteTplTarget(tpl)}
                        >
                          <Trash2 className="size-4" />
                        </Button>
                      </div>
                    )}
                  </li>
                ))}
              </ul>
              {canOperate && (
                <button
                  type="button"
                  onClick={() => openTemplateDialog(null)}
                  className="flex w-full items-center gap-2 border-t border-dashed border-border-light px-4 py-3 text-left text-sm text-description transition-colors hover:bg-fill-weak/60 hover:text-title"
                >
                  <Plus className="size-4" />
                  <span>{st.list.quickCreateTemplate}</span>
                </button>
              )}
            </>
          )}
        </div>
      ) : (
        <div className="overflow-hidden rounded-xl border border-border-light bg-surface/60">
          {snapshotsQ.isPending ? (
            <div className="p-4">
              <TableSkeleton rows={4} />
            </div>
          ) : snapshotsQ.isError ? (
            <ErrorState error={snapshotsQ.error} onRetry={() => void snapshotsQ.refetch()} className="my-4" />
          ) : snapshots.length === 0 ? (
            <EmptyState icon={Camera} title={st.snapshots.emptyTitle} body={st.snapshots.emptyBody} />
          ) : (
            <ul className="divide-y divide-border-light">
              {snapshots.map((snap) => (
                <li
                  key={snap.id}
                  className="flex flex-col gap-3 px-4 py-3.5 transition-colors hover:bg-fill-weak/45 sm:flex-row sm:items-center sm:justify-between"
                >
                  <div className="flex min-w-0 flex-1 items-center gap-3">
                    <SandboxTemplateIcon template={snap.template} image={snap.image} size="md" />
                    <div className="min-w-0 flex-1 space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="truncate text-sm font-semibold text-title">{snap.name}</span>
                        <Chip mono>{shortId(snap.id)}</Chip>
                        {snap.template && <Chip>{snap.template}</Chip>}
                      </div>
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-desc text-xs text-description">
                        <Mono className="text-subtitle">{snap.image}</Mono>
                        <span aria-hidden>·</span>
                        <span className="tabular-nums">{fmtBytes(snap.size_bytes)}</span>
                        {snap.sha256 && (
                          <>
                            <span aria-hidden>·</span>
                            <Mono>{snap.sha256.slice(0, 12)}</Mono>
                          </>
                        )}
                        <span aria-hidden>·</span>
                        <span>{relTime(lang, snap.created_at)}</span>
                      </div>
                    </div>
                  </div>
                  {canOperate && (
                    <div className="flex shrink-0 items-center gap-1.5">
                      <Button size="sm" variant="secondary" onClick={() => openCreate(snap)}>
                        <Plus />
                        {st.snapshots.createFrom}
                      </Button>
                      <Button
                        type="button"
                        size="icon-sm"
                        variant="ghost"
                        aria-label={t.common.delete}
                        onClick={() => setDeleteSnapTarget(snap)}
                      >
                        <Trash2 className="size-4" />
                      </Button>
                    </div>
                  )}
                </li>
              ))}
            </ul>
          )}
        </div>
      )}

      <SandboxCreateDialog
        org={org}
        open={creating}
        onOpenChange={setCreating}
        initialSnapshot={fromSnapshot}
        initialCustomTemplate={fromCustomTpl}
        snapshots={snapshots}
        onCreateCustomTemplate={canOperate ? () => openTemplateDialog(null) : undefined}
        onCreated={(sbx) => void navigate({ to: '/o/$org/sandboxes/$sandbox', params: { org, sandbox: sbx.id } })}
      />

      <SandboxTemplateDialog
        org={org}
        open={tplDialogOpen}
        onOpenChange={setTplDialogOpen}
        editing={editingTpl}
        allowStandardRuntime={templatesQ.data?.defaults?.allow_standard_runtime}
      />

      <ConfirmDialog
        open={!!deleteTplTarget}
        onOpenChange={(v) => { if (!v) setDeleteTplTarget(null) }}
        title={deleteTplTarget ? st.customTemplates.deleteTitle(deleteTplTarget.name) : ''}
        body={st.customTemplates.deleteBody}
        confirmLabel={t.common.delete}
        danger
        loading={delTpl.isPending}
        onConfirm={() => { if (deleteTplTarget) delTpl.mutate(deleteTplTarget) }}
      />

      <ConfirmDialog
        open={!!killTarget}
        onOpenChange={(v) => { if (!v) setKillTarget(null) }}
        title={killTarget ? st.killConfirmTitle(sandboxTitle(killTarget, st.unnamed)) : ''}
        body={killTarget?.storage_mode === 'volume' ? st.volumeLossBody : st.killConfirmBody}
        confirmLabel={st.kill}
        danger
        loading={kill.isPending}
        onConfirm={() => { if (killTarget) kill.mutate(killTarget) }}
      />

      <ConfirmDialog
        open={!!deleteTarget}
        onOpenChange={(v) => { if (!v) setDeleteTarget(null) }}
        title={deleteTarget ? st.deleteConfirmTitle(sandboxTitle(deleteTarget, st.unnamed)) : ''}
        body={deleteTarget?.storage_mode === 'volume' ? st.volumeLossBody : st.deleteConfirmBody}
        confirmLabel={st.delete}
        danger
        loading={del.isPending}
        onConfirm={() => { if (deleteTarget) del.mutate(deleteTarget) }}
      />

      <ConfirmDialog
        open={!!deleteSnapTarget}
        onOpenChange={(v) => { if (!v) setDeleteSnapTarget(null) }}
        title={deleteSnapTarget ? st.snapshots.deleteTitle(deleteSnapTarget.name) : ''}
        body={st.snapshots.deleteBody}
        confirmLabel={t.common.delete}
        danger
        loading={delSnap.isPending}
        onConfirm={() => { if (deleteSnapTarget) delSnap.mutate(deleteSnapTarget) }}
      />
    </>
  )
}
