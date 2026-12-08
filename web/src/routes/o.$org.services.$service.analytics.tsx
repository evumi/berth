import * as React from 'react'
import { createFileRoute, Navigate, useNavigate } from '@tanstack/react-router'
import { useIsFetching, useQuery, useQueryClient } from '@tanstack/react-query'
import { RefreshCw } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { EdgeTrafficRange } from '@/lib/types'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { useServiceEnv } from '@/components/service-ctx'
import { ErrorState, Segmented } from '@/components/common'
import { AnalyticsSkeleton } from '@/components/loading-skeleton'
import { canEditArchitecture, useEffectiveProjectRole } from '@/components/shell'
import { Button } from '@/components/ui/button'

const EdgeTrafficPanel = React.lazy(() => import('@/components/edge-traffic-panel'))
const AnalyticsPanel = React.lazy(() => import('@/components/analytics-panel'))

const EDGE_TRAFFIC_RANGES: readonly EdgeTrafficRange[] = ['today', '24h', '7d', '30d']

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
  const { org, svc, env } = useServiceEnv()
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const canEdit = canEditArchitecture(effRole)
  const search = Route.useSearch()
  const navigate = useNavigate()
  const qc = useQueryClient()

  const isDb = svc.source.type === 'database'
  const edgeAvailable = !isDb && Boolean(svc.public) && svc.kind !== 'grpc' && svc.kind !== 'background'

  const tracked = useQuery({
    queryKey: qk.analyticsTracked(org, svc.project_id),
    queryFn: () => api.analyticsTracked(org, svc.project_id).then((l) => l.items),
    enabled: !isDb && !edgeAvailable,
  })
  const domains = useQuery({
    ...q.domains(org, svc.id, env.id),
    enabled: edgeAvailable,
  })

  const [range, setRange] = React.useState<EdgeTrafficRange>('today')
  const isFetchingEdge = useIsFetching({ queryKey: qk.edgeTraffic(org, svc.id, env.id, range) }) > 0
  const tabRefs = React.useRef<Record<AnalyticsSubTab, HTMLButtonElement | null>>({ edge: null, evumi: null })

  const evumiTracked = !!tracked.data?.some((s) => s.service_id === svc.id)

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

  const tabs: AnalyticsSubTab[] = edgeAvailable ? ['edge', 'evumi'] : ['evumi']
  const activeTab: AnalyticsSubTab = !edgeAvailable ? 'evumi' : search.tab === 'evumi' ? 'evumi' : 'edge'
  const primaryDomain = domains.data?.items.find((d) => !d.hostname.endsWith('.sslip.io'))?.hostname ?? domains.data?.items[0]?.hostname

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
            {primaryDomain && (
              <span className="hidden max-w-[240px] truncate font-mono text-xs text-description sm:inline" title={primaryDomain}>
                {primaryDomain}
              </span>
            )}
            <div className="-mx-1 max-w-full overflow-x-auto px-1 scrollbar-none">
              <Segmented
                size="sm"
                value={range}
                onChange={setRange}
                aria-label={et.rangeLabel}
                options={EDGE_TRAFFIC_RANGES.map((r) => ({ value: r, label: et.ranges[r] }))}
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
        <React.Suspense fallback={<AnalyticsSkeleton />}>
          {activeTab === 'edge' ? (
            <EdgeTrafficPanel
              key={`${org}:${svc.id}:${env.id}`}
              org={org}
              service={svc.id}
              envId={env.id}
              range={range}
              canEdit={canEdit}
            />
          ) : (
            <AnalyticsPanel org={org} service={svc.id} />
          )}
        </React.Suspense>
      </div>
    </div>
  )
}
