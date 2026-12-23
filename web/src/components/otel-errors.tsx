import * as React from 'react'
import { Dialog as D } from 'radix-ui'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity,
  AlertOctagon,
  Bug,
  Check,
  EyeOff,
  GitCommitHorizontal,
  RotateCcw,
  Search,
  Trash2,
  UserRound,
  X,
} from 'lucide-react'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useOTelText } from '@/i18n/otel'
import { useOTelSentryText } from '@/i18n/otel-sentry'
import {
  OTEL_ERROR_RANGES,
  OTEL_ERROR_SORTS,
  buildErrorTrendBars,
  otelAPI,
  shortCommitSha,
  unresolvedErrorCount,
  type OTelErrorBucket,
  type OTelErrorIssue,
  type OTelErrorIssueDetail,
  type OTelErrorQuery,
  type OTelErrorRange,
  type OTelErrorSort,
  type OTelErrorStatus,
  type OTelErrorStatusFilter,
  type OTelErrorUpdateInput,
} from '@/lib/otel'
import { q, qk } from '@/lib/queries'
import { normalizeRole } from '@/lib/types'
import { cn } from '@/lib/utils'
import { CopyButton, ErrorState, Mono, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { OTelWaterfallDrawer } from './otel-waterfall'
import { toastError } from './toast-error'
import {
  canEditArchitecture,
  canTriageErrors,
  useEffectiveProjectRole,
  useMe,
  useOrgMembership,
} from './shell'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { EmptyState, Skeleton, toast } from './ui/feedback'
import { IconInput, NativeSelect } from './ui/input'

function ErrorStatusBadge({ status }: { status: OTelErrorStatus }) {
  const te = useOTelText().errors
  switch (status) {
    case 'regressed':
      return (
        <Badge tone="danger">
          <RotateCcw />
          {te.statuses.regressed}
        </Badge>
      )
    case 'open':
      return (
        <Badge tone="warn">
          <AlertOctagon />
          {te.statuses.open}
        </Badge>
      )
    case 'resolved':
      return (
        <Badge tone="ok">
          <Check />
          {te.statuses.resolved}
        </Badge>
      )
    case 'ignored':
      return (
        <Badge tone="outline">
          <EyeOff />
          {te.statuses.ignored}
        </Badge>
      )
  }
}

function ErrorSparkline24h({ buckets, status }: { buckets: readonly OTelErrorBucket[]; status: OTelErrorStatus }) {
  const lang = useLang()
  const te = useOTelText().errors
  const bars = React.useMemo(() => buildErrorTrendBars(buckets, 24, 1), [buckets])
  const max = Math.max(1, ...bars.map((b) => b.count))
  const barTone =
    status === 'regressed'
      ? 'fill-danger-fg'
      : status === 'open'
        ? 'fill-warning-fg'
        : status === 'resolved'
          ? 'fill-success-fg'
          : 'fill-description'

  return (
    <svg
      viewBox={`0 0 ${bars.length * 4} 22`}
      className="h-6 w-24 shrink-0"
      role="img"
      aria-label={te.trend24hAria}
    >
      {bars.map((b, i) => {
        const h = b.count > 0 ? Math.max(3, Math.round((b.count / max) * 20)) : 2
        const y = 21 - h
        return (
          <rect
            key={b.ts}
            x={i * 4}
            y={y}
            width={2.6}
            height={h}
            rx={0.8}
            className={b.count > 0 ? barTone : 'fill-border-light'}
          >
            <title>{te.trendBarTitle(fmtDateTime(lang, b.iso), b.count)}</title>
          </rect>
        )
      })}
    </svg>
  )
}

function matchesErrorStatusFilter(filter: OTelErrorStatusFilter, status: OTelErrorStatus): boolean {
  if (filter === 'all') return true
  if (filter === 'unresolved') return status === 'open' || status === 'regressed'
  return filter === status
}

function ErrorTrendChart14d({ buckets, status }: { buckets: readonly OTelErrorBucket[]; status: OTelErrorStatus }) {
  const lang = useLang()
  const te = useOTelText().errors
  // 14 days grouped into 56 six-hour bars for crisp density in the detail drawer.
  const bars = React.useMemo(() => buildErrorTrendBars(buckets, 14 * 24, 6), [buckets])
  const peak = Math.max(0, ...bars.map((b) => b.count))
  const scaleMax = Math.max(1, peak)
  const barTone =
    status === 'regressed'
      ? 'fill-danger-fg'
      : status === 'open'
        ? 'fill-warning-fg'
        : status === 'resolved'
          ? 'fill-success-fg'
          : 'fill-description'

  const w = bars.length * 8
  const h = 72
  return (
    <div>
      <div className="mb-2.5 flex items-center justify-between gap-2 text-xs text-description">
        <h3 className="font-desc text-xs font-medium text-description">{te.trend14dTitle}</h3>
        <span className="font-mono text-[11px] tabular-nums text-helper">{te.trend14dPeak(peak)}</span>
      </div>
      <svg
        viewBox={`0 0 ${w} ${h}`}
        className="h-20 w-full select-none"
        preserveAspectRatio="none"
        role="img"
        aria-label={te.trend14dAria}
      >
        <line x1={0} y1={h - 2} x2={w} y2={h - 2} className="stroke-border-light" strokeWidth={1} />
        {bars.map((b, i) => {
          const bh = b.count > 0 ? Math.max(4, Math.round((b.count / scaleMax) * (h - 6))) : 2
          return (
            <rect
              key={b.ts}
              x={i * 8 + 1}
              y={h - 2 - bh}
              width={6}
              height={bh}
              rx={1.5}
              className={b.count > 0 ? barTone : 'fill-border-light'}
            >
              <title>{te.trendBarTitle(fmtDateTime(lang, b.iso), b.count)}</title>
            </rect>
          )
        })}
      </svg>
    </div>
  )
}

export function OTelErrorTrackingView({
  org,
  scope,
  projectId,
  serviceId,
  environmentId,
  services = [],
  initialIssueId,
  onIssueSelect,
}: {
  org: string
  scope: 'project' | 'service'
  projectId?: string
  serviceId?: string
  environmentId: string
  services?: { id: string; name: string }[]
  initialIssueId?: string
  onIssueSelect?: (issueId: string | null) => void
}) {
  const T = useT()
  const lang = useLang()
  const te = useOTelText().errors
  const qc = useQueryClient()
  const effRole = useEffectiveProjectRole(org, projectId ?? '')
  const canTriage = canTriageErrors(effRole)
  const canDelete = canEditArchitecture(effRole)

  const [status, setStatus] = React.useState<OTelErrorStatusFilter>('unresolved')
  const [range, setRange] = React.useState<OTelErrorRange>('14d')
  const [sort, setSort] = React.useState<OTelErrorSort>('last_seen')
  const [serviceFilter, setServiceFilter] = React.useState('')
  const [searchInput, setSearchInput] = React.useState('')
  const [debouncedQ, setDebouncedQ] = React.useState('')
  const [extraItems, setExtraItems] = React.useState<OTelErrorIssue[]>([])
  const [hasPaged, setHasPaged] = React.useState(false)
  const [nextCursor, setNextCursor] = React.useState<string>('')
  const [loadingMore, setLoadingMore] = React.useState(false)
  const loadSeqRef = React.useRef(0)
  const [selectedIssueId, setSelectedIssueId] = React.useState<string | null>(initialIssueId || null)

  const controlledRef = React.useRef(initialIssueId !== undefined || !!onIssueSelect)
  React.useEffect(() => {
    if (initialIssueId) {
      controlledRef.current = true
      setSelectedIssueId(initialIssueId)
    } else if (controlledRef.current && onIssueSelect) {
      setSelectedIssueId(null)
    }
  }, [initialIssueId, onIssueSelect])

  React.useEffect(() => {
    const id = setTimeout(() => setDebouncedQ(searchInput.trim()), 250)
    return () => clearTimeout(id)
  }, [searchInput])

  const selectIssue = React.useCallback(
    (id: string | null) => {
      setSelectedIssueId(id)
      onIssueSelect?.(id)
    },
    [onIssueSelect],
  )

  const queryParams = React.useMemo<OTelErrorQuery>(
    () => ({
      environment_id: environmentId || undefined,
      service_id: scope === 'project' ? serviceFilter || undefined : undefined,
      status,
      q: debouncedQ || undefined,
      range,
      sort,
      limit: 50,
    }),
    [environmentId, scope, serviceFilter, status, debouncedQ, range, sort],
  )
  const queryKeyStr = JSON.stringify(queryParams)

  React.useEffect(() => {
    loadSeqRef.current += 1
    setExtraItems([])
    setHasPaged(false)
    setNextCursor('')
    setLoadingMore(false)
  }, [org, scope, projectId, serviceId, queryKeyStr])

  const listQuery = useQuery({
    queryKey:
      scope === 'service'
        ? qk.otelServiceErrors(org, serviceId!, queryKeyStr)
        : qk.otelProjectErrors(org, projectId!, queryKeyStr),
    queryFn: () =>
      scope === 'service'
        ? otelAPI.serviceErrors(org, serviceId!, queryParams)
        : otelAPI.projectErrors(org, projectId!, queryParams),
    enabled: scope === 'service' ? !!serviceId : !!projectId,
    refetchInterval: 30_000,
  })

  const invalidateErrorLists = React.useCallback(
    (change?: { updated?: OTelErrorIssue; deletedId?: string }) => {
      if (change?.deletedId) {
        setExtraItems((prev) => prev.filter((item) => item.id !== change.deletedId))
      } else if (change?.updated) {
        const up = change.updated
        setExtraItems((prev) =>
          matchesErrorStatusFilter(status, up.status)
            ? prev.map((item) => (item.id === up.id ? { ...item, ...up } : item))
            : prev.filter((item) => item.id !== up.id),
        )
      }
      if (scope === 'service' && serviceId) {
        void qc.invalidateQueries({ queryKey: ['org', org, 'service', serviceId, 'otel', 'errors'] })
      }
      if (projectId) {
        void qc.invalidateQueries({ queryKey: ['org', org, 'project', projectId, 'otel', 'errors'] })
      }
    },
    [qc, org, scope, projectId, serviceId, status],
  )

  const quickUpdate = useMutation({
    mutationFn: ({ id, body }: { id: string; body: OTelErrorUpdateInput }) => otelAPI.updateError(org, id, body),
    onSuccess: (updated, { body }) => {
      qc.setQueryData(qk.otelErrorDetail(org, updated.id), updated)
      invalidateErrorLists({ updated })
      if (body.status) {
        toast(te.updatedToast(te.statuses[body.status] ?? body.status))
      }
    },
    onError: (e) => toastError(T, e),
  })

  const items = React.useMemo(() => {
    const first = listQuery.data?.items ?? []
    if (!extraItems.length) return first
    const seen = new Set(first.map((i) => i.id))
    return [...first, ...extraItems.filter((i) => !seen.has(i.id))]
  }, [listQuery.data?.items, extraItems])

  const effectiveNext = hasPaged ? nextCursor : (listQuery.data?.next ?? '')
  const counts = listQuery.data?.counts
  const unresolvedCount = unresolvedErrorCount(counts)

  const handleLoadMore = async () => {
    if (!effectiveNext || loadingMore) return
    const seq = ++loadSeqRef.current
    setLoadingMore(true)
    try {
      const nextParams: OTelErrorQuery = { ...queryParams, cursor: effectiveNext }
      const page =
        scope === 'service'
          ? await otelAPI.serviceErrors(org, serviceId!, nextParams)
          : await otelAPI.projectErrors(org, projectId!, nextParams)
      if (loadSeqRef.current !== seq) return
      setExtraItems((prev) => {
        const seen = new Set(prev.map((i) => i.id))
        return [...prev, ...page.items.filter((i) => !seen.has(i.id))]
      })
      setHasPaged(true)
      setNextCursor(page.next)
    } catch (e) {
      if (loadSeqRef.current !== seq) return
      toastError(T, e)
    } finally {
      if (loadSeqRef.current === seq) {
        setLoadingMore(false)
      }
    }
  }

  const statusOptions: { value: OTelErrorStatusFilter; label: string }[] = [
    { value: 'unresolved', label: counts ? `${te.statuses.unresolved} (${unresolvedCount})` : te.statuses.unresolved },
    { value: 'regressed', label: counts ? `${te.statuses.regressed} (${counts.regressed})` : te.statuses.regressed },
    { value: 'resolved', label: counts ? `${te.statuses.resolved} (${counts.resolved})` : te.statuses.resolved },
    { value: 'ignored', label: counts ? `${te.statuses.ignored} (${counts.ignored})` : te.statuses.ignored },
    { value: 'all', label: te.statuses.all },
  ]

  const isCleanEmpty = !debouncedQ && !serviceFilter && (status === 'unresolved' || status === 'all')

  return (
    <div className="flex flex-col gap-4" data-testid="otel-errors-view">
      {/* Filter bar */}
      <div className="flex flex-col gap-2.5 lg:flex-row lg:flex-wrap lg:items-center lg:justify-between">
        <div className="-mx-1 overflow-x-auto px-1 scrollbar-none">
          <Segmented<OTelErrorStatusFilter>
            size="sm"
            aria-label={te.statusLabel}
            value={status}
            onChange={setStatus}
            options={statusOptions}
          />
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <IconInput
            type="search"
            inputSize="sm"
            icon={<Search />}
            aria-label={te.searchPlaceholder}
            placeholder={te.searchPlaceholder}
            value={searchInput}
            onChange={(e) => setSearchInput(e.target.value)}
            wrapperClassName="w-full sm:w-64"
            data-testid="otel-errors-search"
          />
          {scope === 'project' && services.length > 0 && (
            <NativeSelect
              inputSize="sm"
              aria-label={te.serviceLabel}
              value={serviceFilter}
              onChange={(e) => setServiceFilter(e.target.value)}
              className="w-40"
            >
              <option value="">{te.allServices}</option>
              {services.map((s) => (
                <option key={s.id} value={s.id}>
                  {s.name}
                </option>
              ))}
            </NativeSelect>
          )}
          <NativeSelect
            inputSize="sm"
            aria-label={te.rangeLabel}
            value={range}
            onChange={(e) => setRange(e.target.value as OTelErrorRange)}
            className="w-28"
          >
            {OTEL_ERROR_RANGES.map((r) => (
              <option key={r} value={r}>
                {te.ranges[r] ?? r}
              </option>
            ))}
          </NativeSelect>
          <NativeSelect
            inputSize="sm"
            aria-label={te.sortLabel}
            value={sort}
            onChange={(e) => setSort(e.target.value as OTelErrorSort)}
            className="w-36"
          >
            {OTEL_ERROR_SORTS.map((s) => (
              <option key={s} value={s}>
                {te.sorts[s] ?? s}
              </option>
            ))}
          </NativeSelect>
        </div>
      </div>

      {/* Flat single-layer issue list (no duplicate heading under active Errors tab) */}
      {listQuery.isError ? (
        <ErrorState error={listQuery.error} onRetry={() => listQuery.refetch()} />
      ) : listQuery.isPending ? (
        <div className="divide-y divide-border-light rounded-lg border border-border-light bg-surface px-4">
          {Array.from({ length: 4 }, (_, i) => (
            <div key={i} className="flex items-center justify-between gap-4 py-3.5">
              <div className="flex-1 space-y-2">
                <Skeleton className="h-4 w-56" />
                <Skeleton className="h-3 w-80 max-w-full" />
              </div>
              <Skeleton className="h-6 w-24" />
            </div>
          ))}
        </div>
      ) : items.length === 0 ? (
        <div className="rounded-lg border border-border-light bg-surface">
          <EmptyState
            icon={Bug}
            title={isCleanEmpty ? te.emptyCleanTitle : te.emptyTitle}
            body={isCleanEmpty ? te.emptyCleanBody : te.emptyBody}
          />
        </div>
      ) : (
        <div className="overflow-hidden rounded-lg border border-border-light bg-surface">
          <ul className="divide-y divide-border-light" data-testid="otel-errors-list">
            {items.map((issue) => {
              const shortLast = shortCommitSha(issue.last_commit_sha)
              const shortFirst = shortCommitSha(issue.first_commit_sha)
              const rowBusy = quickUpdate.isPending && quickUpdate.variables?.id === issue.id
              return (
                <li
                  key={issue.id}
                  data-testid="otel-error-row"
                  data-status={issue.status}
                  className="group flex flex-col gap-3 px-4 py-3 transition-colors hover:bg-fill-weak sm:flex-row sm:items-center sm:justify-between"
                >
                  <button
                    type="button"
                    onClick={() => selectIssue(issue.id)}
                    className="min-w-0 flex-1 rounded-sm text-left outline-none focus-visible:ring-2 focus-visible:ring-focus"
                  >
                    <div className="flex flex-wrap items-center gap-2">
                      <ErrorStatusBadge status={issue.status} />
                      <span className="truncate text-sm font-semibold text-title">{issue.error_type}</span>
                      {scope === 'project' && issue.service_name && <Chip mono>{issue.service_name}</Chip>}
                      {issue.culprit && (
                        <span className="truncate font-mono text-xs text-description">{issue.culprit}</span>
                      )}
                    </div>
                    <p className="mt-1 truncate text-sm text-body">{issue.title}</p>
                    <div className="mt-1.5 flex flex-wrap items-center gap-x-3 gap-y-1 font-desc text-xs text-helper">
                      <span title={fmtDateTime(lang, issue.last_seen_at)}>
                        {te.lastSeen(relTime(lang, issue.last_seen_at))}
                      </span>
                      <span title={fmtDateTime(lang, issue.first_seen_at)}>
                        {te.firstSeen(relTime(lang, issue.first_seen_at))}
                      </span>
                      {(shortFirst || shortLast) && (
                        <span className="inline-flex items-center gap-1 font-mono text-[11px] text-description">
                          <GitCommitHorizontal className="size-3.5 shrink-0" />
                          {shortFirst && shortLast && shortFirst !== shortLast
                            ? `${shortFirst} → ${shortLast}`
                            : shortLast || shortFirst}
                        </span>
                      )}
                      {issue.assignee && (
                        <span className="inline-flex items-center gap-1 text-description">
                          <UserRound className="size-3 shrink-0" />
                          {issue.assignee.name || issue.assignee.email}
                        </span>
                      )}
                    </div>
                  </button>

                  <div className="flex shrink-0 flex-wrap items-center justify-between gap-3 sm:justify-end">
                    <ErrorSparkline24h buckets={issue.buckets} status={issue.status} />

                    <div className="w-16 text-right">
                      <div className="font-mono text-sm font-semibold tabular-nums text-title">
                        {issue.total_count.toLocaleString()}
                      </div>
                      <div className="font-desc text-[11px] text-helper">{te.colEvents}</div>
                    </div>

                    {canTriage && (
                      <div
                        className="flex items-center gap-1"
                        onClick={(e) => e.stopPropagation()}
                      >
                        {issue.status !== 'resolved' ? (
                          <Button
                            size="xs"
                            variant="outline"
                            loading={rowBusy && quickUpdate.variables?.body.status === 'resolved'}
                            disabled={rowBusy}
                            onClick={() => quickUpdate.mutate({ id: issue.id, body: { status: 'resolved' } })}
                          >
                            <Check />
                            {te.resolve}
                          </Button>
                        ) : (
                          <Button
                            size="xs"
                            variant="ghost"
                            loading={rowBusy && quickUpdate.variables?.body.status === 'open'}
                            disabled={rowBusy}
                            onClick={() => quickUpdate.mutate({ id: issue.id, body: { status: 'open' } })}
                          >
                            <RotateCcw />
                            {te.reopen}
                          </Button>
                        )}
                        {issue.status !== 'ignored' && (
                          <Button
                            size="xs"
                            variant="ghost"
                            loading={rowBusy && quickUpdate.variables?.body.status === 'ignored'}
                            disabled={rowBusy}
                            onClick={() => quickUpdate.mutate({ id: issue.id, body: { status: 'ignored' } })}
                          >
                            {te.ignore}
                          </Button>
                        )}
                      </div>
                    )}
                  </div>
                </li>
              )
            })}
          </ul>
          {effectiveNext && (
            <div className="flex justify-center border-t border-border-light p-3">
              <Button size="sm" variant="outline" loading={loadingMore} onClick={handleLoadMore}>
                {te.loadMore}
              </Button>
            </div>
          )}
        </div>
      )}

      <OTelErrorDetailDrawer
        org={org}
        issueId={selectedIssueId}
        canTriage={canTriage}
        canDelete={canDelete}
        onClose={() => selectIssue(null)}
        onMutated={invalidateErrorLists}
      />
    </div>
  )
}

function OTelErrorDetailDrawer({
  org,
  issueId,
  canTriage,
  canDelete,
  onClose,
  onMutated,
}: {
  org: string
  issueId: string | null
  canTriage: boolean
  canDelete: boolean
  onClose: () => void
  onMutated: (change?: { updated?: OTelErrorIssue; deletedId?: string }) => void
}) {
  const T = useT()
  const lang = useLang()
  const te = useOTelText().errors
  const qc = useQueryClient()
  const me = useMe()
  const membership = useOrgMembership(org)
  const isRestricted = normalizeRole(membership?.role) !== 'owner' && membership?.access_scope === 'selected_projects'
  const open = !!issueId

  const [inspectTraceId, setInspectTraceId] = React.useState<string | null>(null)
  const [confirmDelete, setConfirmDelete] = React.useState(false)

  const detailQuery = useQuery({
    queryKey: qk.otelErrorDetail(org, issueId ?? ''),
    queryFn: () => otelAPI.errorDetail(org, issueId!),
    enabled: open,
  })
  const membersQuery = useQuery({
    ...q.members(org),
    enabled: open && !isRestricted,
  })

  const updateMut = useMutation({
    mutationFn: (body: OTelErrorUpdateInput) => otelAPI.updateError(org, issueId!, body),
    onSuccess: (updated, body) => {
      qc.setQueryData<OTelErrorIssueDetail>(qk.otelErrorDetail(org, updated.id), updated)
      onMutated({ updated })
      if (body.status) {
        toast(te.updatedToast(te.statuses[body.status] ?? body.status))
      } else if (body.assigned_to !== undefined) {
        const name = updated.assignee?.name || updated.assignee?.email || ''
        toast(te.assignedToast(name))
      }
    },
    onError: (e) => toastError(T, e),
  })

  const deleteMut = useMutation({
    mutationFn: () => otelAPI.deleteError(org, issueId!),
    onSuccess: () => {
      const deletedId = issueId!
      setConfirmDelete(false)
      qc.removeQueries({ queryKey: qk.otelErrorDetail(org, deletedId) })
      onMutated({ deletedId })
      toast(te.deletedToast)
      onClose()
    },
    onError: (e) => toastError(T, e),
  })

  const detail = detailQuery.data
  const assigneeOptions = React.useMemo(() => {
    const out: { id: string; name?: string; email: string }[] = []
    const seen = new Set<string>()
    const add = (u?: { id: string; name?: string; email: string } | null) => {
      if (!u || !u.id || seen.has(u.id)) return
      seen.add(u.id)
      out.push(u)
    }
    for (const m of membersQuery.data?.items ?? []) add(m.user)
    if (isRestricted) add(me.user)
    add(detail?.assignee)
    return out
  }, [membersQuery.data?.items, isRestricted, me.user, detail?.assignee])
  const sortedAttrs = React.useMemo(
    () => Object.entries(detail?.sample_attrs ?? {}).filter(([k]) => k !== 'berth.breadcrumbs').sort(([a], [b]) => a.localeCompare(b)),
    [detail?.sample_attrs],
  )
  const sentryT = useOTelSentryText()
  const breadcrumbs = React.useMemo(() => {
    const raw = detail?.sample_attrs?.['berth.breadcrumbs']
    if (!raw) return []
    try {
      const arr: unknown = JSON.parse(raw)
      if (!Array.isArray(arr)) return []
      return arr.filter(
        (item): item is { ts?: number; type?: string; cat?: string; lvl?: string; msg?: string; data?: Record<string, unknown> } =>
          !!item && typeof item === 'object' && !Array.isArray(item),
      )
    } catch {
      return []
    }
  }, [detail?.sample_attrs])
  const isSentryIngest = detail?.sample_attrs?.['berth.ingest'] === 'sentry'

  return (
    <>
      <D.Root open={open} onOpenChange={(v) => !v && onClose()}>
        <D.Portal>
          <D.Overlay className="fixed inset-0 z-50 bg-overlay data-[state=open]:animate-fade-in" />
          <D.Content
            aria-describedby={undefined}
            className={cn(
              'fixed inset-y-0 right-0 z-50 flex w-full max-w-3xl flex-col bg-surface shadow-modal outline-none ring-[0.5px] ring-border',
              'max-sm:inset-x-0 max-sm:top-6 max-sm:rounded-t-xl',
            )}
            data-testid="otel-error-detail-drawer"
          >
            {/* Header */}
            <div className="flex items-start justify-between gap-3 border-b border-border-light px-5 py-4">
              <div className="min-w-0 flex-1">
                <div className="flex flex-wrap items-center gap-2">
                  {detail && <ErrorStatusBadge status={detail.status} />}
                  <D.Title className="truncate text-lg font-semibold text-title">
                    {detail?.error_type ?? te.title}
                  </D.Title>
                  {detail?.service_name && <Chip mono>{detail.service_name}</Chip>}
                </div>
                {detail && (
                  <>
                    <p className="mt-1 text-sm text-body [overflow-wrap:anywhere]">{detail.title}</p>
                    {detail.culprit && (
                      <div className="mt-1 font-mono text-xs text-description">{detail.culprit}</div>
                    )}
                  </>
                )}
              </div>

              <D.Close
                aria-label={T.common.close}
                className="grid size-8 shrink-0 place-items-center rounded-full text-subtitle transition-colors hover:bg-tertiary-hover hover:text-title"
              >
                <X className="size-4" />
              </D.Close>
            </div>

            {/* Action bar */}
            {detail && (
              <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border-light bg-fill-weak px-5 py-2.5">
                <div className="flex flex-wrap items-center gap-2">
                  {detail.sample_trace_id && (
                    <Button
                      size="sm"
                      variant="primary"
                      onClick={() => setInspectTraceId(detail.sample_trace_id!)}
                      data-testid="otel-error-inspect-trace"
                    >
                      <Activity />
                      {te.inspectTrace}
                    </Button>
                  )}
                  {canTriage && (
                    <>
                      {detail.status !== 'resolved' ? (
                        <Button
                          size="sm"
                          variant="outline"
                          loading={updateMut.isPending && updateMut.variables?.status === 'resolved'}
                          disabled={updateMut.isPending}
                          onClick={() => updateMut.mutate({ status: 'resolved' })}
                        >
                          <Check />
                          {te.resolve}
                        </Button>
                      ) : (
                        <Button
                          size="sm"
                          variant="outline"
                          loading={updateMut.isPending && updateMut.variables?.status === 'open'}
                          disabled={updateMut.isPending}
                          onClick={() => updateMut.mutate({ status: 'open' })}
                        >
                          <RotateCcw />
                          {te.reopen}
                        </Button>
                      )}
                      {detail.status !== 'ignored' && (
                        <Button
                          size="sm"
                          variant="ghost"
                          loading={updateMut.isPending && updateMut.variables?.status === 'ignored'}
                          disabled={updateMut.isPending}
                          onClick={() => updateMut.mutate({ status: 'ignored' })}
                        >
                          <EyeOff />
                          {te.ignore}
                        </Button>
                      )}
                    </>
                  )}
                </div>

                {canDelete ? (
                  <Button
                    size="sm"
                    variant="ghost"
                    className="text-danger-fg hover:text-danger-fg"
                    onClick={() => setConfirmDelete(true)}
                    data-testid="otel-error-delete"
                  >
                    <Trash2 />
                    {te.delete}
                  </Button>
                ) : !canTriage ? (
                  <span className="font-desc text-xs text-helper">{te.readOnlyHint}</span>
                ) : null}
              </div>
            )}

            {/* Scrollable content (flush hairline sections matching OTelWaterfallDrawer) */}
            <div className="min-h-0 flex-1 overflow-y-auto scrollbar-thin">
              {detailQuery.isError ? (
                <div className="p-5">
                  <ErrorState error={detailQuery.error} onRetry={() => detailQuery.refetch()} />
                </div>
              ) : detailQuery.isPending || !detail ? (
                <div className="space-y-4 p-5">
                  <Skeleton className="h-20 w-full rounded-md" />
                  <Skeleton className="h-24 w-full rounded-md" />
                  <Skeleton className="h-44 w-full rounded-md" />
                </div>
              ) : (
                <>
                  {/* Section 1: Attribution & Triage */}
                  <section className="border-b border-border-light px-5 py-4">
                    <dl className="grid grid-cols-1 gap-4 sm:grid-cols-3">
                      <div className="min-w-0">
                        <dt className="font-desc text-xs text-description">{te.occurrencesLabel}</dt>
                        <dd className="mt-0.5 font-mono text-xl font-medium tracking-[-0.02em] tabular-nums text-title">
                          {detail.total_count.toLocaleString()}
                        </dd>
                      </div>

                      <div className="min-w-0">
                        <dt className="font-desc text-xs text-description">{te.firstSeenLabel}</dt>
                        <dd className="mt-0.5 text-sm font-medium text-title" title={fmtDateTime(lang, detail.first_seen_at)}>
                          {relTime(lang, detail.first_seen_at)}
                        </dd>
                        {(detail.first_commit_sha || detail.first_deployment_id) && (
                          <dd className="mt-0.5 flex items-center gap-1 font-mono text-[11px] text-helper">
                            <GitCommitHorizontal className="size-3 shrink-0" />
                            {detail.first_commit_sha
                              ? te.inCommit(shortCommitSha(detail.first_commit_sha))
                              : detail.first_deployment_id}
                          </dd>
                        )}
                      </div>

                      <div className="min-w-0">
                        <dt className="font-desc text-xs text-description">{te.lastSeenLabel}</dt>
                        <dd className="mt-0.5 text-sm font-medium text-title" title={fmtDateTime(lang, detail.last_seen_at)}>
                          {relTime(lang, detail.last_seen_at)}
                        </dd>
                        {(detail.last_commit_sha || detail.last_deployment_id) && (
                          <dd className="mt-0.5 flex items-center gap-1 font-mono text-[11px] text-helper">
                            <GitCommitHorizontal className="size-3 shrink-0" />
                            {detail.last_commit_sha
                              ? te.inCommit(shortCommitSha(detail.last_commit_sha))
                              : detail.last_deployment_id}
                          </dd>
                        )}
                      </div>
                    </dl>

                    <div className="mt-4 grid grid-cols-1 gap-4 border-t border-border-light pt-4 sm:grid-cols-2">
                      <div className="flex flex-col gap-1.5">
                        <label htmlFor="otel-error-assignee" className="font-desc text-xs font-medium text-description">
                          {te.assigneeLabel}
                        </label>
                        <NativeSelect
                          id="otel-error-assignee"
                          inputSize="sm"
                          disabled={!canTriage || updateMut.isPending}
                          value={detail.assigned_to || ''}
                          onChange={(e) => updateMut.mutate({ assigned_to: e.target.value })}
                        >
                          <option value="">{te.unassigned}</option>
                          {assigneeOptions.map((u) => (
                            <option key={u.id} value={u.id}>
                              {u.name ? `${u.name} (${u.email})` : u.email}
                            </option>
                          ))}
                        </NativeSelect>
                      </div>

                      <dl className="flex flex-col justify-center gap-1.5 text-xs text-description">
                        {detail.sample_route && (
                          <div className="flex items-center gap-1.5">
                            <dt className="shrink-0 font-desc text-helper">{te.routeLabel}:</dt>
                            <dd className="min-w-0 truncate">
                              <Mono className="text-xs text-title">{detail.sample_route}</Mono>
                            </dd>
                          </div>
                        )}
                        <div className="flex items-center gap-1.5">
                          <dt className="shrink-0 font-desc text-helper">{te.fingerprintLabel}:</dt>
                          <dd className="inline-flex items-center gap-1">
                            <Mono className="text-xs text-subtitle">{detail.fingerprint.slice(0, 16)}</Mono>
                            <CopyButton value={detail.fingerprint} />
                          </dd>
                        </div>
                        {detail.resolved_in_deployment_id && (
                          <div className="font-mono text-[11px] text-success-fg">
                            {te.resolvedIn(detail.resolved_in_deployment_id)}
                          </div>
                        )}
                        {detail.regressed_at && (
                          <div className="text-[11px] text-danger-fg" title={fmtDateTime(lang, detail.regressed_at)}>
                            {te.regressedLabel}: {relTime(lang, detail.regressed_at)}
                          </div>
                        )}
                      </dl>
                    </div>
                  </section>

                  {/* Section 2: 14-day trend chart */}
                  <section className="border-b border-border-light px-5 py-4">
                    <ErrorTrendChart14d buckets={detail.buckets_1h} status={detail.status} />
                  </section>

                  {/* Section 3: Exception message (when distinct from title) & stacktrace */}
                  <section className="space-y-4 border-b border-border-light px-5 py-4">
                    {detail.sample_message.trim() && detail.sample_message.trim() !== detail.title.trim() && (
                      <div className="space-y-1.5">
                        <h3 className="font-desc text-xs font-medium text-description">{te.messageTitle}</h3>
                        <p className="border-l-2 border-danger pl-3 font-mono text-xs leading-relaxed text-danger-fg [overflow-wrap:anywhere]">
                          {detail.sample_message}
                        </p>
                      </div>
                    )}

                    <div className="space-y-2">
                      <div className="flex items-center justify-between gap-2">
                        <h3 className="font-desc text-xs font-medium text-description">{te.stacktraceTitle}</h3>
                        {detail.sample_stacktrace && (
                          <CopyButton value={detail.sample_stacktrace} label={te.copyStacktrace} />
                        )}
                      </div>
                      {detail.sample_stacktrace ? (
                        <pre
                          className="max-h-80 overflow-auto rounded-md bg-term-bg p-3.5 font-mono text-xs leading-relaxed text-term-fg scrollbar-thin"
                          data-testid="otel-error-stacktrace"
                        >
                          {detail.sample_stacktrace}
                        </pre>
                      ) : (
                        <p className="font-desc text-xs text-helper">{te.noStacktrace}</p>
                      )}
                    </div>
                  </section>

                  {/* Section 3b: Sentry Breadcrumbs timeline (when present) */}
                  {breadcrumbs.length > 0 && (
                    <section className="border-b border-border-light px-5 py-4" data-testid="otel-error-breadcrumbs">
                      <div className="mb-2.5 flex items-center justify-between gap-2">
                        <h3 className="font-desc text-xs font-medium text-description">{sentryT.breadcrumbsTitle}</h3>
                        <Badge tone="neutral">{sentryT.sourceSentry}</Badge>
                      </div>
                      <ol className="divide-y divide-border-light rounded-lg border border-border-light bg-fill-weak">
                        {breadcrumbs.map((bc, idx) => {
                          const dataEntries =
                            bc.data && typeof bc.data === 'object' && !Array.isArray(bc.data)
                              ? Object.entries(bc.data)
                              : []
                          const tsDate = typeof bc.ts === 'number' && Number.isFinite(bc.ts) ? new Date(bc.ts) : null
                          const tsLabel = tsDate && !Number.isNaN(tsDate.getTime()) ? fmtDateTime(lang, tsDate.toISOString()) : null
                          return (
                            <li key={idx} className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1 px-3 py-2 text-xs">
                              <div className="flex min-w-0 flex-1 flex-wrap items-baseline gap-2">
                                {typeof bc.cat === 'string' && bc.cat && <Chip className="font-mono text-[11px]">{bc.cat}</Chip>}
                                {typeof bc.msg === 'string' && bc.msg && <span className="break-words text-title">{bc.msg}</span>}
                                {dataEntries.length > 0 && (
                                  <Mono className="text-[11px] text-subtitle">
                                    {dataEntries
                                      .map(([dk, dv]) => `${dk}=${String(dv ?? '')}`)
                                      .join(' ')}
                                  </Mono>
                                )}
                              </div>
                              {tsLabel ? (
                                <span className="shrink-0 font-mono text-[11px] tabular-nums text-description">
                                  {tsLabel}
                                </span>
                              ) : null}
                            </li>
                          )
                        })}
                      </ol>
                    </section>
                  )}

                  {/* Section 4: Sample span attributes */}
                  <section className="px-5 py-4">
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-2">
                        <h3 className="font-desc text-xs font-medium text-description">{te.attrsTitle}</h3>
                        {detail && (
                          <Chip className="text-[11px]">
                            {isSentryIngest ? sentryT.sourceSentry : sentryT.sourceOtel}
                          </Chip>
                        )}
                      </div>
                      {sortedAttrs.length > 0 && (
                        <span className="rounded-full bg-fill px-1.5 py-px font-mono text-[11px] tabular-nums text-description">
                          {sortedAttrs.length}
                        </span>
                      )}
                    </div>
                    {sortedAttrs.length > 0 ? (
                      <dl className="mt-2.5 divide-y divide-border-light">
                        {sortedAttrs.map(([k, v]) => {
                          const isBerth = k.startsWith('berth.')
                          return (
                            <div key={k} className="group py-2 first:pt-0 last:pb-0">
                              <dt className="flex items-center justify-between gap-2">
                                <span className="inline-flex min-w-0 items-center gap-1.5 font-mono text-[11px] text-description">
                                  {isBerth && <span className="size-1.5 shrink-0 rounded-full bg-accent" aria-hidden />}
                                  <span className="truncate" title={k}>
                                    {k}
                                  </span>
                                </span>
                                <CopyButton
                                  value={v}
                                  className="opacity-0 transition-opacity group-hover:opacity-100 focus-visible:opacity-100"
                                />
                              </dt>
                              <dd className="mt-0.5 break-words font-mono text-xs leading-relaxed text-title [overflow-wrap:anywhere]">
                                {v}
                              </dd>
                            </div>
                          )
                        })}
                      </dl>
                    ) : (
                      <p className="mt-2 font-desc text-xs text-helper">{te.noAttrs}</p>
                    )}
                  </section>
                </>
              )}
            </div>
          </D.Content>
        </D.Portal>
      </D.Root>

      <OTelWaterfallDrawer
        org={org}
        traceId={inspectTraceId}
        defaultServiceId={detail?.service_id}
        environmentId={detail?.environment_id}
        onClose={() => setInspectTraceId(null)}
      />

      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={setConfirmDelete}
        title={te.deleteConfirmTitle}
        body={te.deleteConfirmBody}
        confirmLabel={te.delete}
        danger
        loading={deleteMut.isPending}
        onConfirm={() => deleteMut.mutate()}
      />
    </>
  )
}
