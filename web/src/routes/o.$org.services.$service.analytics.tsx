import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useServiceEnv } from '@/components/service-ctx'

// The SDK and its stylesheet load only on this tab, so the route module stays in the main bundle.
const AnalyticsPanel = React.lazy(() => import('@/components/analytics-panel'))

export const Route = createFileRoute('/o/$org/services/$service/analytics')({
  component: AnalyticsTab,
})

function AnalyticsTab() {
  const { org, svc } = useServiceEnv()
  return <AnalyticsPanel org={org} service={svc.id} />
}
