import * as React from 'react'
import { createFileRoute, Navigate, useNavigate } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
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

  const isDb = svc.source.type === 'database'
  const edgeAvailable = !isDb && Boolean(svc.public)

  const tracked = useQuery({
    queryKey: qk.analyticsTracked(org, svc.project_id),
    queryFn: () => api.analyticsTracked(org, svc.project_id).then((l) => l.items),
    enabled: !isDb,
  })
  const domains = useQuery({
    ...q.domains(org, svc.id, env.id),
    enabled: edgeAvailable,
  })

  const [range, setRange] = React.useState<EdgeTrafficRange>('today')
  const [refreshKey, setRefreshKey] = React.useState(0)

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

  return (
    <div className="min-w-0">
      {/* Berth native underline sub-tabs: Edge | Evumi */}
      <div className="mb-5 flex flex-wrap items-end justify-between gap-x-4 gap-y-2.5 border-b border-border-light">
        <div role="tablist" aria-label={t.service.tabs.analytics} className="flex items-center gap-5.5">
          {edgeAvailable && (
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === 'edge'}
              onClick={() => selectTab('edge')}
              className={cn(
                'relative inline-flex items-center gap-1.5 pb-2.5 pt-1.5 text-sm font-medium transition-colors',
                activeTab === 'edge'
                  ? 'text-title after:absolute after:-bottom-px after:left-1/2 after:h-0.5 after:w-5.5 after:-translate-x-1/2 after:rounded-full after:bg-primary'
                  : 'text-description hover:text-title',
              )}
            >
              {et.tabs.edge}
            </button>
          )}
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'evumi'}
            onClick={() => selectTab('evumi')}
            className={cn(
              'relative inline-flex items-center gap-1.5 pb-2.5 pt-1.5 text-sm font-medium transition-colors',
              activeTab === 'evumi'
                ? 'text-title after:absolute after:-bottom-px after:left-1/2 after:h-0.5 after:w-5.5 after:-translate-x-1/2 after:rounded-full after:bg-primary'
                : 'text-description hover:text-title',
            )}
          >
            {et.tabs.evumi}
          </button>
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
              onClick={() => setRefreshKey((k) => k + 1)}
            >
              <RefreshCw className="size-3.5" />
            </Button>
          </div>
        )}
      </div>

      <React.Suspense fallback={<AnalyticsSkeleton />}>
        {activeTab === 'edge' ? (
          <EdgeTrafficPanel
            org={org}
            service={svc.id}
            envId={env.id}
            range={range}
            canEdit={canEdit}
            refreshKey={refreshKey}
          />
        ) : (
          <AnalyticsPanel org={org} service={svc.id} />
        )}
      </React.Suspense>
    </div>
  )
}
