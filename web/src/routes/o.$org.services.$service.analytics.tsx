import * as React from 'react'
import { createFileRoute, Navigate } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import { useServiceEnv } from '@/components/service-ctx'
import { ErrorState } from '@/components/common'
import { AnalyticsSkeleton } from '@/components/loading-skeleton'

// The analytics report and chart library load only on this tab, so the route module stays in the main bundle.
const AnalyticsPanel = React.lazy(() => import('@/components/analytics-panel'))

export const Route = createFileRoute('/o/$org/services/$service/analytics')({
  component: AnalyticsTab,
})

// Analytics shows only for a service its project tracks; any other service goes back to its overview.
function AnalyticsTab() {
  const { org, svc } = useServiceEnv()
  const tracked = useQuery({
    queryKey: qk.analyticsTracked(org, svc.project_id),
    queryFn: () => api.analyticsTracked(org, svc.project_id).then((l) => l.items),
  })
  if (tracked.isError) return <ErrorState error={tracked.error} onRetry={() => tracked.refetch()} />
  if (!tracked.data) return <AnalyticsSkeleton />
  if (!tracked.data.some((s) => s.service_id === svc.id)) {
    return <Navigate to="/o/$org/services/$service" params={{ org, service: svc.id }} replace />
  }
  return <AnalyticsPanel org={org} service={svc.id} />
}
