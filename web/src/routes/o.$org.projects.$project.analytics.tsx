import * as React from 'react'
import { createFileRoute, Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ChartColumn, Plus } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { AnalyticsCandidate, AnalyticsTrackedService } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ErrorState, PageHeader } from '@/components/common'
import { CapabilityGate } from '@/components/capabilities'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Badge } from '@/components/ui/badge'

type BadgeTone = 'neutral' | 'ok' | 'warn'

export const Route = createFileRoute('/o/$org/projects/$project/analytics')({
  ...pageDefaults,
  component: AnalyticsProjectPage,
})

function AnalyticsProjectPage() {
  const t = useT()
  const { org, project } = Route.useParams()
  const { data } = useSuspenseQuery(q.project(org, project))
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  return (
    <>
      <PageHeader title={t.projectAnalytics.title} description={t.projectAnalytics.description} />
      <CapabilityGate org={org} project={project} projectName={data.name} tab="analytics" canWrite={canWrite}>
        {() => <TrackedServices org={org} project={project} canWrite={canWrite} />}
      </CapabilityGate>
    </>
  )
}

function status(t: ReturnType<typeof useT>, row: AnalyticsTrackedService): { label: string; tone: BadgeTone } {
  const a = t.projectAnalytics
  if (!row.connection_status) return { label: a.notConnected, tone: 'neutral' }
  if (row.connection_status !== 'active') return { label: a.reauth, tone: 'warn' }
  if (!row.site_id) return { label: a.needsSite, tone: 'warn' }
  const data = (a.dataStatus as Record<string, string>)[row.data_status]
  return data ? { label: data, tone: row.data_status === 'receiving' ? 'ok' : 'neutral' } : { label: a.statusUnknown, tone: 'neutral' }
}

/** Rows shaped like the tracked list: name and domain, status, actions. */
function RowsSkeleton({ rows, actions }: { rows: number; actions: number }) {
  return (
    <div className="divide-y divide-border-light">
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className="flex items-center gap-3 py-3">
          <div className="flex min-w-0 flex-1 flex-col gap-1.5">
            <Skeleton className="h-4 w-32" />
            {actions > 1 && <Skeleton className="h-3.5 w-44" />}
          </div>
          {Array.from({ length: actions }, (_, j) => <Skeleton key={j} className="h-7 w-16 rounded-md" />)}
        </div>
      ))}
    </div>
  )
}

function TrackedServices({ org, project, canWrite }: { org: string; project: string; canWrite: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const [adding, setAdding] = React.useState(false)
  const [removing, setRemoving] = React.useState<AnalyticsTrackedService>()
  const trackedKey = qk.analyticsTracked(org, project)
  const candidatesKey = ['org', org, 'project', project, 'analytics', 'candidates']
  const tracked = useQuery({ queryKey: trackedKey, queryFn: () => api.analyticsTracked(org, project).then((l) => l.items) })
  const candidates = useQuery({ queryKey: candidatesKey, queryFn: () => api.analyticsCandidates(org, project).then((l) => l.items), enabled: adding })
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: trackedKey })
    void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
    void qc.invalidateQueries({ queryKey: candidatesKey })
  }
  const track = useMutation({
    mutationFn: (c: AnalyticsCandidate) => api.trackAnalyticsService(org, project, c.service_id),
    onSuccess: (_, c) => toast(t.projectAnalytics.tracking(c.service_name)),
    onError: (e) => toastError(t, e),
    onSettled: refresh,
  })
  const untrack = useMutation({
    mutationFn: (row: AnalyticsTrackedService) => api.untrackAnalyticsService(org, project, row.service_id),
    onSuccess: (_, row) => {
      setRemoving(undefined)
      toast(t.projectAnalytics.untracked(row.service_name))
    },
    onError: (e) => toastError(t, e),
    onSettled: refresh,
  })

  if (tracked.isError) return <ErrorState error={tracked.error} onRetry={() => tracked.refetch()} />
  const rows = tracked.data ?? []
  return (
    <Card>
      <CardHeader
        className={SEC_HEAD}
        title={t.projectAnalytics.tracked}
        actions={
          canWrite && (
            <Button variant="primary" size="sm" onClick={() => setAdding(true)}>
              <Plus />
              {t.projectAnalytics.add}
            </Button>
          )
        }
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        {!canWrite && <Callout>{t.projectAnalytics.readonly}</Callout>}
        {!tracked.data ? (
          <RowsSkeleton rows={2} actions={3} />
        ) : rows.length === 0 ? (
          <EmptyState icon={ChartColumn} title={t.projectAnalytics.empty} />
        ) : (
          <ul className="divide-y divide-border-light border-y border-border-light" data-testid="analytics-tracked">
            {rows.map((row) => (
              <li key={row.service_id} className="flex flex-wrap items-center gap-3 py-3">
                <div className="min-w-0 flex-1">
                  <div className="font-medium text-title">{row.service_name}</div>
                  <div className="font-desc text-sm text-description">{row.site_domain || row.data_domain}</div>
                </div>
                <Badge tone={status(t, row).tone}>{status(t, row).label}</Badge>
                <Button variant="outline" size="sm" asChild>
                  <Link to="/o/$org/services/$service/analytics" params={{ org, service: row.service_id }} search={{ tab: 'evumi' }}>{t.projectAnalytics.open}</Link>
                </Button>
                {canWrite && (
                  <Button variant="danger-ghost" size="sm" aria-label={`${t.projectAnalytics.remove} ${row.service_name}`} onClick={() => setRemoving(row)}>
                    {t.projectAnalytics.remove}
                  </Button>
                )}
              </li>
            ))}
          </ul>
        )}
      </CardBody>
      <Dialog open={adding} onOpenChange={(o) => !o && setAdding(false)}>
        <DialogContent
          title={t.projectAnalytics.addTitle}
          description={t.projectAnalytics.addBody}
          className="sm:max-w-md"
          footer={<Button onClick={() => setAdding(false)}>{t.common.cancel}</Button>}
        >
          {candidates.isError ? (
            <ErrorState error={candidates.error} onRetry={() => candidates.refetch()} />
          ) : !candidates.data ? (
            <RowsSkeleton rows={2} actions={1} />
          ) : candidates.data.length === 0 ? (
            <p className="font-desc text-sm text-description">{t.projectAnalytics.noCandidates}</p>
          ) : (
            <ul className="divide-y divide-border-light">
              {candidates.data.map((c) => (
                <li key={c.service_id} className="flex items-center justify-between gap-3 py-2">
                  <span className="font-desc text-sm text-title">{c.service_name}</span>
                  <Button size="sm" variant="primary" loading={track.isPending && track.variables?.service_id === c.service_id} onClick={() => track.mutate(c)}>
                    {t.projectAnalytics.add}
                  </Button>
                </li>
              ))}
            </ul>
          )}
        </DialogContent>
      </Dialog>
      <Dialog open={!!removing} onOpenChange={(o) => !o && setRemoving(undefined)}>
        <DialogContent
          title={t.projectAnalytics.removeTitle}
          description={t.projectAnalytics.removeBody}
          className="sm:max-w-md"
          footer={
            <>
              <Button onClick={() => setRemoving(undefined)}>{t.common.cancel}</Button>
              <Button variant="danger" loading={untrack.isPending} onClick={() => removing && untrack.mutate(removing)}>
                {t.projectAnalytics.removeAction}
              </Button>
            </>
          }
        />
      </Dialog>
    </Card>
  )
}
