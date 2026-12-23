import { CompareVersions } from '@/components/static-site/compare'
import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { type InfiniteData, useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query'
import { Archive, Rocket, SearchX } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk, serviceStatusFor } from '@/lib/queries'
import { type DeployStatus, type Deployment, type List } from '@/lib/types'
import { foldHead } from '@/lib/pages'
import { useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { isScale } from '@/lib/release'
import { canDeployEnv, shouldQueryReleasePolicy, useEffectiveProjectRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { ErrorState } from '@/components/common'
import { envLabel } from '@/components/preview'
import { DeploymentRow } from '@/components/deployment'
import { type DeploymentsSearch, STATUS_GROUPS, type StatusGroup, parseStatusGroup } from '@/lib/deployment-search'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { TableSkeleton } from '@/components/ui/data-table'
import { EmptyState } from '@/components/ui/feedback'
import { Checkbox, NativeSelect } from '@/components/ui/input'
import { useWorkerText } from '@/components/worker/text'

// The filters live in the URL: ?env (the layout's environment, which the header picker sets;
// absent = all environments) and ?status. Links, Back and the detail page's back link keep them.
export const Route = createFileRoute('/o/$org/services/$service/deployments/')({
  validateSearch: (s: Record<string, unknown>): DeploymentsSearch => {
    const status = parseStatusGroup(s.status)
    return status ? { status } : {}
  },
  component: DeploymentsList,
})

const PAGE = 20
const POLL_MS = 5_000
const ACTIVE: readonly DeployStatus[] = STATUS_GROUPS.active

function DeploymentsList() {
  const t = useT()
  const rt = useReleaseText().dep
  const w = useWorkerText()
  const { org, svc, envs } = useServiceEnv()
  // Scale bookkeeping would crowd out the releases people look for; it is one click away.
  const [showScale, setShowScale] = React.useState(false)
  // Deployments of closed previews stay listed; label them from the full environment list.
  const allEnvs = useQuery(q.environments(org, svc.project_id)).data?.items ?? envs
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const releasePolicyQ = useQuery({
    ...q.projectReleasePolicy(org, svc.project_id),
    enabled: shouldQueryReleasePolicy(effRole, 'production', svc.source.type === 'worker'),
  })
  const canOperateEnv = (kind?: 'production' | 'preview') =>
    canDeployEnv(effRole, kind ?? 'production', releasePolicyQ.data?.effective)
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const qc = useQueryClient()
  // A link to a preview that is gone still filters on it (it is labelled from the full list).
  const envFilter = search.env && allEnvs.some((e) => e.id === search.env) ? search.env : 'all'
  const status: StatusGroup = search.status ?? 'all'
  const environment = envFilter === 'all' ? '' : envFilter
  const setFilters = (f: { env?: string; status?: StatusGroup }) =>
    navigate({
      search: (s) => {
        const env = 'env' in f ? f.env : s.env
        const st = 'status' in f ? f.status : s.status
        return { ...(env && env !== 'all' ? { env } : {}), ...(st && st !== 'all' ? { status: st } : {}) }
      },
      replace: true,
    })
  const key = qk.deploymentPages(org, svc.id, environment, status)
  const fetchPage = (before?: string) =>
    api.deploymentPage(org, svc.id, { environment: environment || undefined, status: STATUS_GROUPS[status], before: before || undefined, limit: PAGE })
  const pages = useInfiniteQuery({
    queryKey: key,
    queryFn: ({ pageParam }) => fetchPage(pageParam),
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
  })
  // Running deployments move on their own; keep the list roughly current without a stream. Only
  // the first page is re-read (running deployments are the newest) and folded into the others,
  // so a long list is not refetched page by page every few seconds.
  const polling = !!pages.data?.pages[0]?.items.some((d) => ACTIVE.includes(d.status))
  const fetching = pages.isFetching
  const keyStr = JSON.stringify(key)
  React.useEffect(() => {
    if (!polling || fetching) return
    let live = true
    let inFlight = false
    const id = setInterval(() => {
      if (document.hidden || inFlight) return
      inFlight = true
      void fetchPage()
        .then((head) => {
          if (!live) return
          qc.setQueryData<InfiniteData<List<Deployment>, string>>(key, (old) => {
            if (!old) return old
            const folded = foldHead(old.pages, head)
            return { pages: folded, pageParams: folded.map((_, i) => (i === 0 ? '' : head.next)) }
          })
        })
        .catch(() => {})
        .finally(() => {
          inFlight = false
        })
    }, POLL_MS)
    return () => {
      live = false
      clearInterval(id)
    }
    // Re-armed per list (key), and paused while the list itself is being fetched.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [polling, fetching, keyStr])
  const all = pages.data?.pages.flatMap((p) => p.items) ?? []
  const items = showScale ? all : all.filter((d) => !isScale(d))
  const hasScale = all.some(isScale)
  // Which deployment serves each environment: the service summary knows, whatever page it is on.
  const summaries = useQuery(q.services(org, svc.project_id))
  const summary = summaries.data?.items.find((x) => x.id === svc.id)
  const liveIds = new Set(
    envs.map((e) => (summary ? serviceStatusFor(summary, e.id)?.live_deployment_id : undefined)).filter((x): x is string => !!x),
  )
  for (const d of items) if (d.status === 'live') liveIds.add(d.id)
  const filtered = envFilter !== 'all' || status !== 'all'

  return (
    <div className="flex flex-col gap-4">
      {/* Like the service header: the filters sit beside the title only when the page has room. */}
      <div className="flex flex-col gap-3 @2xl:flex-row @2xl:items-end @2xl:justify-between">
        <div className="min-w-0">
          <h2 className="text-xl font-medium text-title">{t.deployments.listTitle}</h2>
          <p className="mt-1 max-w-2xl text-pretty font-desc text-sm text-description">{t.deployments.listSubtitle}</p>
        </div>
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          {svc.kind === 'static' && <CompareVersions />}
          {envs.length > 1 && (
            <NativeSelect
              inputSize="md"
              aria-label={t.deployments.filterEnvironment}
              value={envFilter}
              onChange={(e) => setFilters({ env: e.target.value })}
              className="min-w-0 flex-1 @2xl:w-44 @2xl:flex-none"
            >
              <option value="all">{t.deployments.allEnvironments}</option>
              {(envs.some((e) => e.id === envFilter) ? envs : [...envs, ...allEnvs.filter((e) => e.id === envFilter)]).map((e) => (
                <option key={e.id} value={e.id}>
                  {envLabel(t, e)}
                </option>
              ))}
            </NativeSelect>
          )}
          {(hasScale || showScale) && (
            <label className="flex shrink-0 cursor-pointer items-center gap-2 whitespace-nowrap font-desc text-sm text-subtitle" title={rt.showScaleHint}>
              <Checkbox checked={showScale} onChange={(e) => setShowScale(e.target.checked)} />
              {rt.showScale}
            </label>
          )}
          <NativeSelect
            inputSize="md"
            aria-label={t.deployments.filterStatus}
            value={status}
            onChange={(e) => setFilters({ status: parseStatusGroup(e.target.value) ?? 'all' })}
            className="min-w-0 flex-1 @2xl:w-40 @2xl:flex-none"
          >
            {(Object.keys(STATUS_GROUPS) as StatusGroup[]).map((k) => (
              <option key={k} value={k}>
                {t.deployments.statusFilter[k]}
              </option>
            ))}
          </NativeSelect>
        </div>
      </div>

      <Card>
        {pages.isPending ? (
          <TableSkeleton rows={6} />
        ) : pages.isError ? (
          <ErrorState error={pages.error} onRetry={() => void pages.refetch()} className="my-4" />
        ) : items.length === 0 ? (
          filtered ? (
            <EmptyState
              icon={SearchX}
              title={t.deployments.noMatchTitle}
              body={t.deployments.noMatchBody}
              action={
                <Button
                  size="sm"
                  variant="secondary"
                  onClick={() => setFilters({ env: 'all', status: 'all' })}
                >
                  {t.deployments.clearFilters}
                </Button>
              }
            />
          ) : (
            <EmptyState icon={Rocket} title={t.deployments.emptyTitle} body={svc.source.type === 'worker' ? w.deployFromWorkspace : t.deployments.emptyBody} />
          )
        ) : (
          <ul className="-mx-2 divide-y divide-border-light border-t border-border-light">
            {items.map((d) => {
              const env = allEnvs.find((e) => e.id === d.environment_id)
              return (
                <DeploymentRow
                  key={d.id}
                  org={org}
                  dep={d}
                  svc={svc}
                  env={env}
                  isLive={liveIds.has(d.id)}
                  liveId={liveIds.has(d.id) ? d.id : undefined}
                  canWrite={canOperateEnv(env?.kind)}
                  back={{ ...(envFilter === 'all' ? { all: true as const } : {}), ...(search.status ? { status: search.status } : {}) }}
                />
              )
            })}
          </ul>
        )}
      </Card>

      {pages.hasNextPage && (
        <div className="flex justify-center">
          <Button variant="secondary" loading={pages.isFetchingNextPage} onClick={() => void pages.fetchNextPage()}>
            {t.deployments.loadMore}
          </Button>
        </div>
      )}

      <p className="flex items-start gap-2 font-desc text-sm text-description">
        <Archive className="mt-0.5 size-4 shrink-0" />
        <span className="text-pretty">{t.deployments.retentionNote}</span>
      </p>
    </div>
  )
}
