import * as React from 'react'
import { createFileRoute, Navigate, useNavigate } from '@tanstack/react-router'
import { useIsFetching, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChartNoAxesColumn, RefreshCw } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { EdgeTrafficRange } from '@/lib/types'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { analyticsStateKey } from '@/components/analytics-collection'
import { useServiceEnv } from '@/components/service-ctx'
import { ColdArchivePanel } from '@/components/cold-archive-panel'
import { ErrorState, Segmented } from '@/components/common'
import { AnalyticsSkeleton } from '@/components/loading-skeleton'
import { toastError } from '@/components/toast-error'
import { canEditArchitecture, useEffectiveProjectRole } from '@/components/shell'
import { Button } from '@/components/ui/button'
import { EmptyState, toast } from '@/components/ui/feedback'
import { Tooltip } from '@/components/ui/menu'
import { EDGE_TRAFFIC_RANGES, formatEdgeDomainScope } from '@/lib/edge-traffic'

const EdgeTrafficPanel = React.lazy(() => import('@/components/edge-traffic-panel'))
const AnalyticsPanel = React.lazy(() => import('@/components/analytics-panel'))

type AnalyticsSubTab = 'edge' | 'evumi'

export const Route = createFileRoute('/o/$org/services/$service/analytics')({
  validateSearch: (s: Record<string, unknown>): { tab?: AnalyticsSubTab } => {
    if (s.tab === 'evumi') return { tab: 'evumi' }
    if (s.tab === 'edge') return { tab: 'edge' }
    return {}
  },
  component: AnalyticsTab,
})

function AnalyticsTab() {
  const t = useT()
  const et = t.edgeTraffic
  const r = t.analyticsReport
  const { org, svc, env } = useServiceEnv()
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const canEdit = canEditArchitecture(effRole)
  const search = Route.useSearch()
  const navigate = useNavigate()
  const qc = useQueryClient()

  const isDb = svc.source.type === 'database'
  const isStatic = svc.kind === 'static'
  const edgeAvailable = !isDb && (isStatic || Boolean(svc.public)) && svc.kind !== 'grpc' && svc.kind !== 'background'
  const isWebEligible =
    !isDb &&
    !svc.d2 &&
    svc.source.type !== 'worker' &&
    (svc.port > 0 || svc.kind === 'static') &&
    Boolean(svc.public)

  const artifacts = useQuery({ ...q.artifacts(org, svc.project_id), enabled: isStatic })
  const tracked = useQuery({
    queryKey: qk.analyticsTracked(org, svc.project_id),
    queryFn: () => api.analyticsTracked(org, svc.project_id).then((l) => l.items),
    enabled: !isDb && !isStatic,
  })
  const evumiTracked = isStatic
    ? !!artifacts.data?.items.find((s) => s.id === svc.id)?.evumi.tracked
    : !!tracked.data?.some((s) => s.service_id === svc.id)
  const domains = useQuery({
    ...q.domains(org, svc.id, env.id),
    enabled: edgeAvailable,
  })

  const enableEvumi = useMutation({
    mutationFn: async () => {
      // Fetch fresh project capabilities on click so a stale cache never causes a 404 on track.
      const currentCaps = await api.capabilities(org, svc.project_id)
      if (!currentCaps.analytics?.enabled) {
        await api.setCapability(org, svc.project_id, 'analytics', true)
      }
      await api.trackAnalyticsService(org, svc.project_id, svc.id)
    },
    onSuccess: async () => {
      toast(t.projectAnalytics.tracking(svc.name))
      await Promise.all([
        qc.invalidateQueries({ queryKey: qk.analyticsTracked(org, svc.project_id) }),
        qc.invalidateQueries({ queryKey: qk.artifacts(org) }),
        qc.invalidateQueries({ queryKey: ['org', org, 'project', svc.project_id, 'analytics', 'candidates'] }),
        qc.invalidateQueries({ queryKey: analyticsStateKey(org, svc.id) }),
      ])
    },
    onError: (e) => toastError(t, e),
    onSettled: () => {
      // Keep capabilities in sync even if setCapability succeeded and tracking failed.
      void qc.invalidateQueries({ queryKey: qk.capabilities(org, svc.project_id) })
    },
  })

  const [range, setRange] = React.useState<EdgeTrafficRange>(isStatic ? '7d' : 'today')
  const isFetchingEdge = useIsFetching({ queryKey: qk.edgeTraffic(org, svc.id, env.id, range) }) > 0
  const tabRefs = React.useRef<Record<AnalyticsSubTab, HTMLButtonElement | null>>({ edge: null, evumi: null })

  if (isDb) {
    return <Navigate to="/o/$org/services/$service" params={{ org, service: svc.id }} replace />
  }
  if (!edgeAvailable) {
    if (tracked.isError) return <ErrorState error={tracked.error} onRetry={() => tracked.refetch()} />
    if (!tracked.data) return <AnalyticsSkeleton />
    if (!evumiTracked) {
      return <Navigate to="/o/$org/services/$service" params={{ org, service: svc.id }} replace />
    }
  }

  const evumiAvailable = isStatic
    ? isWebEligible && !!artifacts.data?.evumi_available
    : isWebEligible || evumiTracked
  const tabs: AnalyticsSubTab[] = edgeAvailable ? (evumiAvailable ? ['edge', 'evumi'] : ['edge']) : ['evumi']
  const activeTab: AnalyticsSubTab = !edgeAvailable ? 'evumi' : search.tab === 'evumi' && evumiAvailable ? 'evumi' : 'edge'
  const domainScope = formatEdgeDomainScope(domains.data?.items ?? [])
  const domainScopeTooltip = domainScope
    ? domainScope.extraCount > 0
      ? et.domainsScopeTitle(domainScope.title)
      : domainScope.title
    : ''

  const selectTab = (next: AnalyticsSubTab) => {
    void navigate({
      to: '/o/$org/services/$service/analytics',
      params: { org, service: svc.id },
      search: (prev) => ({
        ...(prev.env ? { env: prev.env } : {}),
        ...(next === 'evumi' ? { tab: 'evumi' as const } : {}),
      }),
      replace: true,
    })
  }

  const onTabKeyDown = (e: React.KeyboardEvent<HTMLButtonElement>, cur: AnalyticsSubTab) => {
    if (tabs.length < 2) return
    const idx = tabs.indexOf(cur)
    let nextIdx = -1
    if (e.key === 'ArrowRight') nextIdx = (idx + 1) % tabs.length
    else if (e.key === 'ArrowLeft') nextIdx = (idx - 1 + tabs.length) % tabs.length
    else if (e.key === 'Home') nextIdx = 0
    else if (e.key === 'End') nextIdx = tabs.length - 1
    if (nextIdx >= 0) {
      e.preventDefault()
      const target = tabs[nextIdx]!
      selectTab(target)
      tabRefs.current[target]?.focus()
    }
  }

  return (
    <div className="min-w-0">
      {/* Berth native underline sub-tabs: Edge | Evumi */}
      <div className="mb-5 flex flex-wrap items-end justify-between gap-x-4 gap-y-2.5 border-b border-border-light">
        <div role="tablist" aria-label={t.service.tabs.analytics} className="flex items-center gap-5.5">
          {tabs.map((tab) => {
            const selected = activeTab === tab
            return (
              <button
                key={tab}
                ref={(el) => { tabRefs.current[tab] = el }}
                id={`analytics-tab-${tab}`}
                type="button"
                role="tab"
                aria-selected={selected}
                aria-controls={`analytics-panel-${tab}`}
                tabIndex={selected ? 0 : -1}
                onClick={() => selectTab(tab)}
                onKeyDown={(e) => onTabKeyDown(e, tab)}
                className={cn(
                  'relative inline-flex items-center gap-1.5 pb-2.5 pt-1.5 text-sm font-medium transition-colors',
                  selected
                    ? 'text-title after:absolute after:-bottom-px after:left-1/2 after:h-0.5 after:w-5.5 after:-translate-x-1/2 after:rounded-full after:bg-primary'
                    : 'text-description hover:text-title',
                )}
              >
                {tab === 'edge' ? et.tabs.edge : et.tabs.evumi}
              </button>
            )
          })}
        </div>

        {activeTab === 'edge' && (
          <div className="flex max-w-full flex-wrap items-center gap-2 pb-2">
            {domainScope && (
              <Tooltip content={domainScopeTooltip} side="bottom">
                <button
                  type="button"
                  aria-label={domainScopeTooltip}
                  className="inline-flex max-w-[260px] cursor-default items-center gap-1 rounded-sm font-mono text-xs text-description transition-colors hover:text-subtitle focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-primary"
                >
                  <span className="min-w-0 truncate">{domainScope.primary}</span>
                  {domainScope.extraCount > 0 && <span className="shrink-0">+{domainScope.extraCount}</span>}
                </button>
              </Tooltip>
            )}
            <div className="-mx-1 max-w-full overflow-x-auto px-1 scrollbar-none">
              <Segmented
                size="sm"
                value={range}
                onChange={setRange}
                overflowAfter="90d"
                aria-label={et.rangeLabel}
                options={EDGE_TRAFFIC_RANGES.map((rng) => ({ value: rng, label: et.ranges[rng] }))}
              />
            </div>
            <Button
              size="icon-sm"
              variant="ghost"
              aria-label={et.refresh}
              title={et.refresh}
              disabled={isFetchingEdge}
              onClick={() => void qc.invalidateQueries({ queryKey: qk.edgeTraffic(org, svc.id, env.id, range) })}
            >
              <RefreshCw aria-hidden className={cn('size-3.5', isFetchingEdge && 'animate-spin')} />
            </Button>
          </div>
        )}
      </div>

      <div
        role="tabpanel"
        id={`analytics-panel-${activeTab}`}
        aria-labelledby={`analytics-tab-${activeTab}`}
      >
        {activeTab === 'edge' ? (
          <div className="flex flex-col gap-5">
            <React.Suspense fallback={<AnalyticsSkeleton />}>
              <EdgeTrafficPanel
                key={`${org}:${svc.id}:${env.id}`}
                org={org}
                service={svc.id}
                envId={env.id}
                range={range}
                canEdit={canEdit}
              />
            </React.Suspense>
            <ColdArchivePanel org={org} dataset="edge-events" serviceId={svc.id} />
          </div>
        ) : !isStatic && tracked.isPending ? (
          <AnalyticsSkeleton />
        ) : !isStatic && tracked.isError ? (
          <ErrorState error={tracked.error} onRetry={() => void tracked.refetch()} />
        ) : !evumiTracked ? (
          <EmptyState
            icon={ChartNoAxesColumn}
            title={r.enableTitle}
            body={r.enableBody}
            action={
              canEdit ? (
                <Button variant="primary" loading={enableEvumi.isPending} onClick={() => enableEvumi.mutate()}>
                  {r.enableAction}
                </Button>
              ) : (
                <p className="font-desc text-sm text-description">{r.enableViewerHint}</p>
              )
            }
          />
        ) : (
          <React.Suspense fallback={<AnalyticsSkeleton />}>
            <AnalyticsPanel org={org} service={svc.id} />
          </React.Suspense>
        )}
      </div>
    </div>
  )
}
