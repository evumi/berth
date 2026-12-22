import * as React from 'react'
import { createFileRoute, Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Activity, ArrowRight, Settings2 } from 'lucide-react'
import { relTime, useLang, useT } from '@/i18n'
import { useOTelText } from '@/i18n/otel'
import { api } from '@/lib/api'
import {
  OTEL_RANGES,
  fmtDurationMs,
  fmtErrorRate,
  otelAPI,
  otelRangeWindow,
  type OTelOverviewItem,
  type OTelRange,
} from '@/lib/otel'
import { q, qk } from '@/lib/queries'
import { normalizeRole, type OTelMode } from '@/lib/types'
import { cn } from '@/lib/utils'
import { CapabilityGate } from '@/components/capabilities'
import { ErrorState, PageHeader, Segmented } from '@/components/common'
import { OTelDestinations } from '@/components/otel-destinations'
import { OTelErrorTrackingView } from '@/components/otel-errors'
import { OTelDataStatusBadge, OTelSdkQuickstart, OTelServiceMapView, OTelTraceExplorer } from '@/components/otel-explorer'
import { ColdArchivePanel } from '@/components/cold-archive-panel'
import { pageDefaults } from '@/components/route-defaults'
import { toastError } from '@/components/toast-error'
import { canEditArchitecture, useEffectiveProjectRole, useMe, useOrgMembership } from '@/components/shell'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { NativeSelect } from '@/components/ui/input'
import { tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'

export const Route = createFileRoute('/o/$org/projects/$project/otel')({
  loader: ({ context: { queryClient: qc }, params: { org, project } }) => {
    // Warm capabilities, environments, and overview in parallel without blocking route entry on /services.
    void qc.prefetchQuery(q.capabilities(org, project))
    void qc.prefetchQuery(q.environments(org, project))
    void qc.prefetchQuery({
      queryKey: qk.otelOverview(org, project, ''),
      queryFn: () => otelAPI.projectOverview(org, project),
    })
    return qc.ensureQueryData(q.project(org, project))
  },
  ...pageDefaults,
  component: ProjectOTelPage,
})

type ProjectOtelTab = 'services' | 'errors' | 'traces' | 'map' | 'destinations' | 'quickstart'

const overviewCol = columnHelper<OTelOverviewItem>()

function ProjectOTelPage() {
  const ot = useOTelText()
  const { org, project } = Route.useParams()
  const { data } = useSuspenseQuery(q.project(org, project))
  const effRole = useEffectiveProjectRole(org, project)
  const membership = useOrgMembership(org)
  const canWrite = canEditArchitecture(effRole)
  const canSeeDestinations =
    normalizeRole(membership?.role) === 'owner' ||
    (membership?.access_scope !== 'selected_projects' && canEditArchitecture(normalizeRole(membership?.role)))
  return (
    <>
      <PageHeader title={ot.project.title} description={ot.project.description} />
      <CapabilityGate org={org} project={project} projectName={data.name} tab="otel" canWrite={canWrite}>
        {() => (
          <ProjectOTelBody
            org={org}
            project={project}
            projectId={data.id}
            projectName={data.name}
            canWrite={canWrite}
            canSeeDestinations={canSeeDestinations}
          />
        )}
      </CapabilityGate>
    </>
  )
}

function ProjectOTelBody({
  org,
  project,
  projectId,
  projectName,
  canWrite,
  canSeeDestinations,
}: {
  org: string
  project: string
  projectId: string
  projectName: string
  canWrite: boolean
  canSeeDestinations: boolean
}) {
  const T = useT()
  const lang = useLang()
  const ot = useOTelText()
  const t = ot.project
  const me = useMe()
  const qc = useQueryClient()

  const envs = useQuery(q.environments(org, project))
  const activeEnvs = React.useMemo(
    () => (envs.data?.items ?? []).filter((e) => e.status !== 'deleted' && e.status !== 'archived' && !e.capability_scope),
    [envs.data],
  )
  const prodEnv = activeEnvs.find((e) => e.kind === 'production') ?? activeEnvs[0]
  const [pickedEnv, setPickedEnv] = React.useState('')
  const envId = pickedEnv || prodEnv?.id || ''
  const selectedEnv = activeEnvs.find((e) => e.id === envId) ?? prodEnv
  const envSearch = envId && envId !== prodEnv?.id ? { env: envId } : {}

  const [tab, setTab] = React.useState<ProjectOtelTab>('services')
  const tabRef = useActiveTabScroll(tab)
  const [range, setRange] = React.useState<OTelRange>('1h')
  const [nowTick, setNowTick] = React.useState(Date.now)
  React.useEffect(() => {
    const timer = setInterval(() => setNowTick(Date.now()), 30_000)
    return () => clearInterval(timer)
  }, [])
  const { from, to } = React.useMemo(() => otelRangeWindow(range, nowTick), [range, nowTick])

  const overview = useQuery({
    queryKey: qk.otelOverview(org, project, envId),
    queryFn: () => otelAPI.projectOverview(org, project, envId || undefined),
    refetchInterval: 15_000,
  })
  const serviceMap = useQuery({
    queryKey: qk.otelServiceMap(org, project, envId, from, to),
    queryFn: () => otelAPI.projectServiceMap(org, project, { environment_id: envId || undefined, from, to }),
    enabled: tab === 'map',
  })

  const servicesList = useQuery(q.services(org, project))
  const capabilities = useQuery({
    ...q.capabilities(org, project),
    enabled: tab === 'map',
  })
  const destinations = useQuery({
    queryKey: qk.otelDestinations(org),
    queryFn: () => otelAPI.destinations(org),
    enabled: tab === 'map' && canSeeDestinations,
    gcTime: 0,
  })

  const toggleService = useMutation({
    mutationFn: async ({ item, mode, includePreviews }: { item: OTelOverviewItem; mode: OTelMode; includePreviews?: boolean }) => {
      const existing = servicesList.data?.items.find((s) => s.id === item.service_id)?.otel
      return api.updateService(org, item.service_id, {
        otel: {
          ...(existing ?? {}),
          mode,
          ...(includePreviews ? { include_previews: true } : {}),
        },
      })
    },
    onSuccess: (updated, { item, mode }) => {
      qc.setQueryData(qk.service(org, item.service_id), updated)
      void qc.invalidateQueries({ queryKey: qk.otelOverview(org, project, envId) })
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      toast(t.toggled(item.service_name, ot.modes[mode] ?? mode))
    },
    onError: (e) => toastError(T, e),
  })

  const items = overview.data?.items ?? []
  const pluginEnabled = overview.data?.plugin_enabled ?? me.otel_plugin_enabled ?? false
  const envSearchKey = envSearch.env ?? ''

  const overviewColumns = React.useMemo(
    () => [
      overviewCol.accessor('service_name', {
        id: 'service',
        header: () => t.colService,
        cell: (c) => {
          const item = c.row.original
          return (
            <div className="min-w-0">
              <div className="truncate text-sm font-medium text-title">{item.service_name}</div>
              <div className="truncate font-mono text-xs text-description">{item.service_slug}</div>
            </div>
          )
        },
      }),
      overviewCol.accessor('mode', {
        id: 'mode',
        header: () => t.colMode,
        cell: (c) => {
          const mode = c.getValue()
          return (
            <Badge tone={mode === 'off' ? 'outline' : mode === 'on' ? 'accent' : 'neutral'}>
              {ot.modes[mode] ?? mode}
            </Badge>
          )
        },
      }),
      overviewCol.accessor('data_status', {
        id: 'status',
        header: () => t.colStatus,
        cell: (c) => {
          const item = c.row.original
          return (
            <div className="flex flex-col items-start gap-0.5">
              <OTelDataStatusBadge status={item.data_status} />
              {item.last_received_at && (
                <span className="font-desc text-[11px] text-helper">
                  {t.lastReceived(relTime(lang, item.last_received_at))}
                </span>
              )}
            </div>
          )
        },
      }),
      overviewCol.accessor('requests_1h', {
        id: 'requests',
        header: () => t.colRequests,
        cell: (c) => <span className="font-mono text-sm tabular-nums text-body">{c.getValue().toLocaleString()}</span>,
      }),
      overviewCol.accessor('error_rate_1h', {
        id: 'error_rate',
        header: () => t.colErrors,
        cell: (c) => {
          const r = c.getValue()
          return (
            <span
              className={cn(
                'font-mono text-sm tabular-nums',
                r >= 0.05 ? 'font-semibold text-danger-fg' : r > 0.01 ? 'text-warning-fg' : 'text-description',
              )}
            >
              {fmtErrorRate(r)}
            </span>
          )
        },
      }),
      overviewCol.accessor('p95_ms_1h', {
        id: 'p95',
        header: () => t.colP95,
        cell: (c) => {
          const item = c.row.original
          return (
            <span className="font-mono text-sm tabular-nums text-body">
              {item.requests_1h > 0 ? fmtDurationMs(item.p95_ms_1h) : '—'}
            </span>
          )
        },
      }),
      overviewCol.display({
        id: 'actions',
        header: () => <span className="sr-only">{t.colActions}</span>,
        cell: (c) => {
          const item = c.row.original
          const nextMode: OTelMode = item.active ? 'off' : 'on'
          const includePreviews = !item.active && selectedEnv?.kind === 'preview'
          const pendingRow = toggleService.isPending && toggleService.variables?.item.service_id === item.service_id
          const rowSearch = envSearchKey ? { env: envSearchKey } : {}
          return (
            <div className="inline-flex items-center justify-end gap-1.5" onClick={(e) => e.stopPropagation()}>
              {canWrite && (
                <Button
                  size="xs"
                  variant="ghost"
                  loading={pendingRow}
                  disabled={servicesList.isPending || !servicesList.isSuccess}
                  onClick={() => toggleService.mutate({ item, mode: nextMode, includePreviews })}
                >
                  {item.active ? t.turnOff : t.turnOn}
                </Button>
              )}
              <Button size="xs" variant="ghost" asChild>
                <Link
                  to="/o/$org/services/$service/settings"
                  params={{ org, service: item.service_id }}
                  search={{ ...rowSearch, tab: 'otel' }}
                >
                  <Settings2 />
                  {t.openSettings}
                </Link>
              </Button>
              {item.active && (
                <Button size="xs" variant="outline" asChild>
                  <Link
                    to="/o/$org/services/$service/otel"
                    params={{ org, service: item.service_id }}
                    search={rowSearch}
                  >
                    {t.openOtel}
                    <ArrowRight />
                  </Link>
                </Button>
              )}
            </div>
          )
        },
      }),
    ],
    [t, ot.modes, lang, canWrite, org, envSearchKey, selectedEnv?.kind, servicesList.isPending, servicesList.isSuccess, toggleService],
  )

  return (
    <div className="flex flex-col gap-5" data-testid="project-otel-page">
      {!overview.isPending && !pluginEnabled && (
        <Callout
          tone="warn"
          title={t.pluginOffTitle}
          action={
            me.platform_admin ? (
              <Button size="sm" variant="outline" asChild>
                <Link to="/o/$org/plugins" params={{ org }} search={{ plugin: 'otel' }}>
                  {ot.capability.openPlugin}
                </Link>
              </Button>
            ) : undefined
          }
        >
          {t.pluginOffBody}
        </Callout>
      )}

      {/* Sub-navigation + Environment & Range selectors */}
      <div className="flex min-w-0 flex-wrap items-end justify-between gap-x-4 gap-y-2 border-b border-border-light">
        <div
          ref={tabRef as React.RefObject<HTMLDivElement>}
          role="tablist"
          aria-label={t.views.label}
          className={cn(tabListCls, 'w-auto flex-1 border-b-0')}
        >
          {(
            [
              { value: 'services', label: t.views.services },
              { value: 'errors', label: t.views.errors },
              { value: 'traces', label: t.views.traces },
              { value: 'map', label: t.views.map },
              ...(canSeeDestinations ? [{ value: 'destinations' as const, label: t.views.destinations }] : []),
              { value: 'quickstart', label: t.views.quickstart },
            ] as const
          ).map((item) => (
            <button
              key={item.value}
              type="button"
              role="tab"
              aria-selected={tab === item.value}
              className={tabCls(tab === item.value)}
              onClick={() => setTab(item.value)}
            >
              {item.label}
            </button>
          ))}
        </div>

        {(activeEnvs.length > 1 || tab === 'traces' || tab === 'map') && (
          <div className="flex shrink-0 flex-wrap items-center gap-2 pb-1.5">
            {activeEnvs.length > 1 && (
              <NativeSelect
                appearance="chip"
                aria-label={T.service.environment}
                value={envId}
                onChange={(e) => setPickedEnv(e.target.value)}
              >
                {activeEnvs.map((e) => (
                  <option key={e.id} value={e.id}>
                    {e.name}
                  </option>
                ))}
              </NativeSelect>
            )}
            {(tab === 'traces' || tab === 'map') && (
              <Segmented<OTelRange>
                size="sm"
                aria-label={ot.explorer.rangeLabel}
                value={range}
                onChange={setRange}
                options={OTEL_RANGES.slice(0, 5).map((r) => ({ value: r, label: ot.ranges[r] ?? r }))}
              />
            )}
          </div>
        )}
      </div>

      {/* View 1: Service OTel Overview Table */}
      {tab === 'services' && (
        overview.isError ? (
          <ErrorState error={overview.error} onRetry={() => overview.refetch()} />
        ) : overview.isPending ? (
          <TableSkeleton rows={3} cols={6} />
        ) : items.length === 0 ? (
          <EmptyState icon={Activity} title={t.emptyServices} />
        ) : (
          <div data-testid="otel-overview-table">
            <DataTable
              columns={overviewColumns}
              data={items}
              getRowId={(item) => item.service_id}
              meta={{
                service: { className: 'w-full max-w-0' },
                mode: { hideOnMobile: true, className: 'whitespace-nowrap' },
                status: { className: 'whitespace-nowrap' },
                requests: { hideOnMobile: true, className: 'text-right whitespace-nowrap' },
                error_rate: { hideOnMobile: true, className: 'text-right whitespace-nowrap' },
                p95: { hideOnMobile: true, className: 'text-right whitespace-nowrap' },
                actions: { className: 'w-0 text-right whitespace-nowrap' },
              }}
            />
          </div>
        )
      )}

      {/* View 2: Built-in Error Tracking */}
      {tab === 'errors' && (
        <OTelErrorTrackingView
          org={org}
          scope="project"
          projectId={project}
          environmentId={envId}
          services={items.map((x) => ({ id: x.service_id, name: x.service_name }))}
        />
      )}

      {/* View 3: Cross-service Trace Search & Waterfall */}
      {tab === 'traces' && (
        <div className="flex flex-col gap-5">
          <OTelTraceExplorer
            org={org}
            scope="project"
            projectId={project}
            environmentId={envId || undefined}
            range={range}
            services={items.map((x) => ({ id: x.service_id, name: x.service_name }))}
            hideTitle
          />
          <ColdArchivePanel org={org} dataset="otel-traces" />
        </div>
      )}

      {/* View 3: Phase 3 Service Dependency Map & Auto-Mounted Resource Canvas */}
      {tab === 'map' && (
        serviceMap.isError ? (
          <ErrorState error={serviceMap.error} onRetry={() => serviceMap.refetch()} />
        ) : serviceMap.isPending && servicesList.isPending ? (
          <Skeleton className="h-96 w-full rounded-xl" />
        ) : (
          <OTelServiceMapView
            org={org}
            project={project}
            projectId={projectId}
            environmentId={envId || undefined}
            envKind={selectedEnv?.kind}
            edges={serviceMap.data?.edges ?? []}
            services={servicesList.data?.items}
            overviewItems={items}
            capabilities={capabilities.data}
            destinations={destinations.data?.items}
            envSearch={envSearch}
          />
        )
      )}

      {/* View 4: Project-scoped Export Targets */}
      {tab === 'destinations' && canSeeDestinations && (
        <OTelDestinations org={org} projectId={projectId} projectName={projectName} />
      )}

      {/* View 5: Zero-config SDK Quickstart */}
      {tab === 'quickstart' && <OTelSdkQuickstart />}
    </div>
  )
}
