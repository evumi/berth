import * as React from 'react'
import { createFileRoute, Link, useNavigate } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { Settings2 } from 'lucide-react'
import { useOTelText } from '@/i18n/otel'
import { useTelemetryText } from '@/i18n/telemetry'
import { OTEL_RANGES, serviceOtelActive, type OTelRange } from '@/lib/otel'
import { q } from '@/lib/queries'
import { ColdArchivePanel } from '@/components/cold-archive-panel'
import { Segmented } from '@/components/common'
import { OTelErrorTrackingView } from '@/components/otel-errors'
import { OTelRedDashboard, OTelTraceExplorer } from '@/components/otel-explorer'
import { ServiceSentrySourceMapsPanel } from '@/components/otel-sentry'
import { useServiceEnv } from '@/components/service-ctx'
import { useMe } from '@/components/shell'
import { Button } from '@/components/ui/button'
import { Callout } from '@/components/ui/feedback'

type ServiceOtelTab = 'overview' | 'errors'

export const Route = createFileRoute('/o/$org/services/$service/otel')({
  validateSearch: (s: Record<string, unknown>): { tab?: 'errors'; issue?: string } => {
    const issue = typeof s.issue === 'string' && s.issue.trim() ? s.issue.trim() : undefined
    const tab = s.tab === 'errors' || issue ? 'errors' : undefined
    return { tab, issue }
  },
  loader: async ({ context: { queryClient: qc }, params: { org, service } }) => {
    const svc = await qc.ensureQueryData(q.service(org, service))
    void qc.prefetchQuery(q.capabilities(org, svc.project_id))
  },
  component: ServiceOTelPage,
})

function ServiceOTelPage() {
  const ot = useOTelText()
  const telT = useTelemetryText()
  const me = useMe()
  const navigate = useNavigate({ from: Route.fullPath })
  const search = Route.useSearch()
  const { org, svc, env } = useServiceEnv()
  const caps = useQuery(q.capabilities(org, svc.project_id))
  const [range, setRange] = React.useState<OTelRange>('1h')
  const [operation, setOperation] = React.useState('')

  const tab: ServiceOtelTab = search.tab === 'errors' || search.issue ? 'errors' : 'overview'
  const active = serviceOtelActive(svc, me.otel_plugin_enabled, caps.data?.otel?.enabled, env.kind)
  const slowMs = svc.otel?.slow_threshold_ms || 500
  const envSearch = env.kind === 'production' ? {} : { env: env.id }

  const setTab = (next: ServiceOtelTab) => {
    void navigate({
      search: (prev) => ({
        ...prev,
        tab: next === 'errors' ? ('errors' as const) : undefined,
        issue: next === 'errors' ? prev.issue : undefined,
      }),
      replace: true,
    })
  }

  const handleIssueSelect = (issueId: string | null) => {
    void navigate({
      search: (prev) => ({
        ...prev,
        tab: 'errors' as const,
        issue: issueId || undefined,
      }),
      replace: true,
    })
  }

  return (
    <div className="flex flex-col gap-5" data-testid="service-otel-page">
      {caps.isSuccess && !active && (
        <Callout
          tone="warn"
          title={me.otel_plugin_enabled ? ot.serviceSettings.envPreviewInactive : ot.project.pluginOffTitle}
          action={
            me.otel_plugin_enabled ? (
              <Button size="sm" variant="outline" className="bg-surface" asChild>
                <Link
                  to="/o/$org/services/$service/settings"
                  params={{ org, service: svc.id }}
                  search={{ ...envSearch, tab: 'otel' }}
                >
                  <Settings2 />
                  {ot.project.openSettings}
                </Link>
              </Button>
            ) : me.platform_admin ? (
              <Button size="sm" variant="outline" className="bg-surface" asChild>
                <Link to="/o/$org/plugins" params={{ org }} search={{ plugin: 'otel' }}>
                  {ot.capability.openPlugin}
                </Link>
              </Button>
            ) : undefined
          }
        >
          {me.otel_plugin_enabled ? ot.serviceSettings.description : ot.project.pluginOffBody}
        </Callout>
      )}

      <div className="flex flex-wrap items-center justify-between gap-3">
        <Segmented<ServiceOtelTab>
          aria-label={ot.errors.serviceTabs.label}
          value={tab}
          onChange={setTab}
          options={[
            { value: 'overview', label: ot.errors.serviceTabs.overview },
            { value: 'errors', label: ot.errors.serviceTabs.errors },
          ]}
        />
        {tab === 'overview' && (
          <div className="-mx-1 overflow-x-auto px-1 scrollbar-none">
            <Segmented<OTelRange>
              size="sm"
              aria-label={ot.explorer.rangeLabel}
              value={range}
              onChange={setRange}
              overflowAfter="90d"
              options={OTEL_RANGES.map((r) => ({ value: r, label: ot.ranges[r] ?? r }))}
            />
          </div>
        )}
      </div>

      {tab === 'errors' ? (
        <>
          <OTelErrorTrackingView
            org={org}
            scope="service"
            projectId={svc.project_id}
            serviceId={svc.id}
            environmentId={env.id}
            initialIssueId={search.issue}
            onIssueSelect={handleIssueSelect}
          />
          <ServiceSentrySourceMapsPanel
            org={org}
            projectId={svc.project_id}
            serviceId={svc.id}
            environmentId={env.id}
          />
        </>
      ) : (
        <>
          <OTelRedDashboard
            org={org}
            serviceId={svc.id}
            environmentId={env.id}
            range={range}
            selectedOperation={operation}
            onSelectOperation={setOperation}
          />

          {(range === '180d' || range === '1y' || range === '3y') && (
            <Callout tone="info" title={telT.otelHotTraceRetentionTitle}>
              {telT.otelHotTraceRetentionBody}
            </Callout>
          )}

          <OTelTraceExplorer
            org={org}
            scope="service"
            serviceId={svc.id}
            environmentId={env.id}
            range={range}
            slowThresholdMs={slowMs}
            operationFilter={operation}
            onOperationFilterChange={setOperation}
          />

          <ColdArchivePanel org={org} dataset="otel-traces" />
        </>
      )}
    </div>
  )
}
