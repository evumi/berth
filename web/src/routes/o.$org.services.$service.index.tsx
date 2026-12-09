import { useWorkerText } from '@/components/worker/text'
import * as React from 'react'
import { Link, createFileRoute, redirect } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import {
  ArrowRight,
  ArrowUpRight,
  Ban,
  CircleCheck,
  GitBranch,
  GitCommitHorizontal,
  Info,
  Package,
  Radio,
  Rocket,
  Server,
  ShieldCheck,
  TriangleAlert,
  Undo2,
} from 'lucide-react'
import { hasDatabaseMembers } from '@/lib/database-cluster'
import { DatabaseMembers } from '@/components/database-members'
import { q, serviceStatusFor } from '@/lib/queries'
import type { Deployment, Instance } from '@/lib/types'
import { isTerminal } from '@/lib/types'
import { statusKey } from '@/lib/release'
import { cn, shortId, shortSha } from '@/lib/utils'
import { useLang, useT, fmtDateTime, relTime } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { canDeployEnv, shouldQueryReleasePolicy, useEffectiveProjectRole, useMe } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { CopyButton, DeployStatusBadge, Dot, Mono, Segmented, statusTone } from '@/components/common'
import { SourceLine } from '@/components/source'
import { ConfirmDialog } from '@/components/confirm'
import { DeployProgress, deployDuration, useDeploymentDetail, useDeploymentStream } from '@/components/deploy'
import {
  BuildLogViewer,
  DeployTimeline,
  DeploymentRow,
  PrunedNotice,
  cancellable,
  rollbackable,
  useCancelDeployment,
  useRollback,
  useUserName,
} from '@/components/deployment'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { TableSkeleton } from '@/components/ui/data-table'
import { Callout, EmptyState, Skeleton } from '@/components/ui/feedback'
import { SEC_HEAD } from '@/components/project-settings'

export const Route = createFileRoute('/o/$org/services/$service/')({
  // `?tab=logs` (and friends) select that tab: each tab is its own route, so redirect there and
  // keep the environment.
  beforeLoad: ({ search, params }) => {
    const { tab, env } = search
    if (!tab) return
    const keep = env ? { env } : {}
    switch (tab) {
      case 'overview':
        throw redirect({ to: '/o/$org/services/$service', params, search: keep, replace: true })
      case 'deployments':
        throw redirect({ to: '/o/$org/services/$service/deployments', params, search: keep, replace: true })
      case 'logs':
        throw redirect({ to: '/o/$org/services/$service/logs', params, search: keep, replace: true })
      case 'variables':
        throw redirect({ to: '/o/$org/services/$service/variables', params, search: keep, replace: true })
      case 'connection':
        throw redirect({ to: '/o/$org/services/$service/connection', params, search: keep, replace: true })
      case 'backups':
        throw redirect({ to: '/o/$org/services/$service/backups', params, search: keep, replace: true })
      case 'domains':
        throw redirect({ to: '/o/$org/services/$service/domains', params, search: keep, replace: true })
      case 'metrics':
        throw redirect({ to: '/o/$org/services/$service/metrics', params, search: keep, replace: true })
      case 'otel':
        throw redirect({ to: '/o/$org/services/$service/otel', params, search: keep, replace: true })
      case 'terminal':
        throw redirect({ to: '/o/$org/services/$service/terminal', params, search: keep, replace: true })
      case 'settings':
        throw redirect({ to: '/o/$org/services/$service/settings', params, search: keep, replace: true })
    }
  },
  component: OverviewTab,
})

function OverviewTab() {
  const t = useT()
  const w = useWorkerText()
  const { org, svc, env, envs } = useServiceEnv()
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const releasePolicyQ = useQuery({
    ...q.projectReleasePolicy(org, svc.project_id),
    enabled: shouldQueryReleasePolicy(effRole, 'production', svc.source.type === 'worker'),
  })
  const canOperateEnv = (kind?: 'production' | 'preview') =>
    canDeployEnv(effRole, kind ?? 'production', releasePolicyQ.data?.effective)
  const deps = useQuery(q.deployments(org, svc.id, env.id))
  const items = deps.data?.items ?? []
  // What is running now, else the newest. A release held for approval is not running: it only
  // leads the page when it is the newest deployment.
  const current = items.find((d) => !isTerminal(d.status) && !d.awaiting_approval) ?? items[0]
  // The serving version comes from the service summary, not from this page of history: a run of
  // newer failed deployments can push it past the newest 30.
  const summaries = useQuery(q.services(org, svc.project_id))
  const summary = summaries.data?.items.find((x) => x.id === svc.id)
  // A live deployment in the page is fresher than the summary (polled every 15 s).
  const summaryLive = summary ? serviceStatusFor(summary, env.id)?.live_deployment_id : undefined
  const staleSummary = !!summaryLive && items.some((d) => d.id === summaryLive && d.status !== 'live')
  const liveId = items.find((d) => d.status === 'live')?.id ?? (staleSummary ? undefined : summaryLive)
  const liveInPage = items.find((d) => d.id === liveId)
  const liveDetail = useDeploymentDetail(org, liveId && !liveInPage ? liveId : undefined)
  const live = liveInPage ?? (liveDetail.data?.deployment.id === liveId ? liveDetail.data?.deployment : undefined)
  const recent = items.slice(0, 3)

  return (
    <div className="@container/service min-w-0">
      <div className="grid min-w-0 gap-6 @[72rem]/service:grid-cols-[minmax(0,1fr)_300px]">
        <div className="flex min-w-0 flex-col gap-6">
          <Overview org={org} dep={live ?? current} hostname={summary ? serviceStatusFor(summary, env.id)?.internal_hostname : undefined} loading={deps.isPending || (!!liveId && !live && liveDetail.isPending)} />
          {deps.isPending ? (
            <Card className="py-2">
              <Skeleton className="h-5 w-40" />
              <Skeleton className="mt-3 h-4 w-72 max-w-full" />
              <Skeleton className="mt-8 h-10 w-full" />
            </Card>
          ) : current ? (
            <DeploymentCard
              key={current.id}
              org={org}
              dep={current}
              isCurrentLive={current.id === liveId}
              canWrite={canOperateEnv(env.kind)}
              skipBuild={svc.source.type !== 'git'}
            />
          ) : (
            <Card>
              <EmptyState
                icon={env.status === 'pending_approval' ? ShieldCheck : Rocket}
                title={t.deployments.emptyTitle}
                body={env.status === 'pending_approval' ? t.preview.forkWarnTitle : svc.source.type === 'worker' ? w.deployFromWorkspace : t.deployments.emptyBody}
              />
            </Card>
          )}

          {(deps.isPending || recent.length > 0) && (
            <section className="flex min-w-0 flex-col gap-3 border-t border-border-light pt-6">
              <div className="flex items-center justify-between gap-3">
                <h2 className="text-lg font-medium text-title">{t.deployments.recent}</h2>
                <Link
                  to="/o/$org/services/$service/deployments"
                  params={{ org, service: svc.id }}
                  // This environment's deployments (no ?env would list every environment's).
                  search={{ env: env.id }}
                  className="inline-flex items-center gap-1 rounded-full px-1 text-sm font-medium text-subtitle transition-colors hover:text-title"
                >
                  {t.deployments.viewAll}
                  <ArrowRight className="size-3.5" />
                </Link>
              </div>
              <Card>
                {deps.isPending ? (
                  <TableSkeleton rows={3} />
                ) : (
                  <ul className="-mx-2 divide-y divide-border-light border-t border-border-light">
                    {recent.map((d) => {
                      const rowEnv = envs.find((e) => e.id === d.environment_id) ?? env
                      return (
                        <DeploymentRow
                          key={d.id}
                          org={org}
                          dep={d}
                          svc={svc}
                          env={rowEnv}
                          isLive={d.id === liveId}
                          liveId={liveId}
                          canWrite={canOperateEnv(rowEnv.kind)}
                        />
                      )
                    })}
                  </ul>
                )}
              </Card>
            </section>
          )}
        </div>

        <aside className="grid min-w-0 content-start gap-6 @[40rem]/service:grid-cols-2 @[72rem]/service:grid-cols-1 @[72rem]/service:divide-y @[72rem]/service:divide-border-light @[72rem]/service:border-l @[72rem]/service:border-border-light @[72rem]/service:pl-6 @[72rem]/service:[&>*:not(:first-child)]:pt-5">
          <Readiness org={org} service={svc.id} database={svc.source.type === 'database'} worker={svc.source.type === 'worker'} legacyWorkerVolume={svc.source.type === 'worker' && svc.stateful} />
          {hasDatabaseMembers(svc) && <DatabaseMembers org={org} service={svc.id} environment={env.id} kind={svc.source.database_kind} regions={svc.deployment_regions} />}
          <Instances org={org} liveId={liveId} />
        </aside>
      </div>
    </div>
  )
}

function OverviewItem({ label, children, className }: { label: React.ReactNode; children: React.ReactNode; className?: string }) {
  return (
    <div className={cn('grid min-w-0 grid-cols-1 items-center gap-x-5 gap-y-2 @[26rem]/overview:grid-cols-[5.5rem_minmax(0,1fr)]', className)}>
      <dt className="font-desc text-sm leading-6 text-description">{label}</dt>
      <dd className="min-w-0 text-sm leading-6 text-title [overflow-wrap:anywhere]">{children}</dd>
    </div>
  )
}

/** What is serving right now, where, and from which commit. */
function Overview({ org, dep, loading, hostname }: { org: string; dep?: Deployment; loading: boolean; hostname?: string }) {
  const t = useT()
  const lang = useLang()
  const userName = useUserName(org)
  const { svc, env } = useServiceEnv()
  const db = svc.source.type === 'database'
  const domains = useQuery({ ...q.domains(org, svc.id, env.id), enabled: !db })
  const hosts = dep?.status === 'live' ? (domains.data?.items ?? []).map((d) => d.hostname) : []
  // What the page serves now: the live deployment's status, else the latest one's.
  const status = dep ? statusKey(dep) : 'none'
  const branch = svc.source.type === 'git' ? svc.source.branch : undefined
  return (
    <div className="@container/overview min-w-0 rounded-lg bg-fill-weak p-5">
        <dl className="grid min-w-0 content-start gap-4">
          {dep?.status === 'live' && hostname && svc.port > 0 && <OverviewItem label={t.dbConn.internalHost}>
            <span className="flex max-w-full items-center gap-2">
              <span className="min-w-0 break-all font-mono text-sm">{hostname}:{svc.port}</span>
              <CopyButton value={`${hostname}:${svc.port}`} />
            </span>
          </OverviewItem>}
          <OverviewItem label={t.deployments.current}>
            {loading ? (
              <Skeleton className="h-4 w-40" />
            ) : dep ? (
              <span className="flex min-w-0 flex-wrap items-center gap-2">
                <span title={dep.id} className="min-w-0 max-w-full truncate font-mono text-sm font-medium">{dep.id}</span>
                {dep.status === 'live' && !svc.paused && <Badge tone="ok" className="shrink-0">{t.deployments.live}</Badge>}
              </span>
            ) : (
              <span className="font-desc text-description">{t.status.none}</span>
            )}
          </OverviewItem>
          {!db && (
            <OverviewItem label={t.domains.title}>
              {hosts.length ? (
                <ul className="flex flex-col gap-1">
                  {hosts.slice(0, 3).map((h) => (
                    <li key={h} className="min-w-0">
                      <a
                        href={`https://${h}`}
                        target="_blank"
                        rel="noreferrer"
                        title={h}
                        className="inline-flex max-w-full items-center gap-1 rounded-xs font-mono text-sm text-title underline decoration-border underline-offset-4 hover:decoration-current"
                      >
                        <span className="truncate">{h}</span>
                        <ArrowUpRight className="size-3.5 shrink-0 text-description" />
                      </a>
                    </li>
                  ))}
                  {hosts.length > 3 && <li className="font-desc text-xs text-description">+{hosts.length - 3}</li>}
                </ul>
              ) : (
                <span className="font-desc text-description">{t.deployments.noDomain}</span>
              )}
            </OverviewItem>
          )}
          <OverviewItem label={t.deployments.columns.status}>
            <span className="inline-flex items-center gap-2">
              <Dot tone={statusTone(status)} pulse={statusTone(status) === 'progress'} className="size-2" />
              {t.status[status]}
            </span>
          </OverviewItem>
          <OverviewItem label={t.deployments.created}>
            {dep ? (
              <span className="font-desc">
                <span title={fmtDateTime(lang, dep.created_at)}>{relTime(lang, dep.created_at)}</span>
                {dep.created_by && <span className="text-description"> · {t.deployments.by(userName(dep.created_by))}</span>}
              </span>
            ) : (
              <span className="text-description">—</span>
            )}
          </OverviewItem>
          <OverviewItem label={t.deployments.source}>
            {dep ? (
              <div className="flex min-w-0 flex-col gap-1">
                <span className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 font-mono text-sm">
                  {branch && (
                    <span title={branch} className="inline-flex min-w-0 items-center gap-1.5">
                      <GitBranch className="size-3.5 shrink-0 text-description" />
                      <span className="truncate">{branch}</span>
                    </span>
                  )}
                  {dep.commit_sha ? (
                    <span className="inline-flex items-center gap-1.5">
                      <GitCommitHorizontal className="size-3.5 text-description" />
                      {shortSha(dep.commit_sha)}
                    </span>
                  ) : dep.image ? (
                    <span className="inline-flex min-w-0 items-center gap-1.5">
                      <Package className="size-3.5 shrink-0 text-description" />
                      <span title={dep.image} className="truncate">{dep.image}</span>
                    </span>
                  ) : null}
                </span>
                {dep.commit_message && <span className="truncate font-desc text-sm text-subtitle">{dep.commit_message}</span>}
              </div>
            ) : (
              <SourceLine source={svc.source} className="text-sm" />
            )}
          </OverviewItem>
        </dl>
    </div>
  )
}

function DeploymentCard({
  org,
  dep: summary,
  isCurrentLive,
  canWrite,
  skipBuild,
}: {
  org: string
  dep: Deployment
  isCurrentLive: boolean
  canWrite: boolean
  skipBuild: boolean
}) {
  const t = useT()
  const lang = useLang()
  const rel = useReleaseText()
  const { env, svc } = useServiceEnv()
  const userName = useUserName(org)
  const detail = useDeploymentDetail(org, summary.id)
  const dep = detail.data?.deployment ?? summary
  const events = detail.data?.events ?? []
  const { log, conn, active } = useDeploymentStream(org, dep)
  const [view, setView] = React.useState<'log' | 'events'>('log')
  // Open while the deployment runs (its log streams) and after a failure (the log has the crash
  // output); a finished deployment keeps the card compact.
  const [showLog, setShowLog] = React.useState(active || dep.status === 'failed')
  const viewOptions = [
    { value: 'log' as const, label: t.deployments.deployLog },
    { value: 'events' as const, label: t.deployments.timeline },
  ]
  const stored = useQuery({ ...q.buildLog(org, dep.id), enabled: showLog && !active && !dep.logs_pruned })
  const logText = active ? log : (stored.data ?? '')
  const [confirmRollback, setConfirmRollback] = React.useState(false)

  const cancel = useCancelDeployment(org, dep)
  const rollback = useRollback(org, dep)

  React.useEffect(() => {
    if (dep.status === 'building' || dep.status === 'starting') setShowLog(true)
  }, [dep.status])

  const canCancel = canWrite && cancellable(dep.status)
  const canRollback = canWrite && !isCurrentLive && rollbackable(dep)
  const duration = deployDuration(t, dep)

  return (
    <Card className="@container/deployment">
      {active && <div className="indeterminate mb-4 h-0.5 rounded-full bg-info-bg" aria-hidden />}
      <div className="flex min-w-0 flex-col gap-5">
        <div className="flex flex-col gap-3 @[36rem]/deployment:flex-row @[36rem]/deployment:items-start @[36rem]/deployment:justify-between">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <DeployStatusBadge status={statusKey(dep)} />
              {isCurrentLive && !svc.paused && <Badge tone="ok" className="shrink-0">{t.deployments.live}</Badge>}
              {active && (
                <span className="inline-flex items-center gap-1.5 font-desc text-xs text-info-fg">
                  <Radio className="size-3.5" />
                  {conn === 'lost' ? t.deployments.reconnecting : conn === 'polling' ? t.deployments.polling : t.deployments.streaming}
                </span>
              )}
            </div>
            <div className="mt-2.5 flex min-w-0 items-center gap-2">
              {dep.commit_sha ? (
                <GitCommitHorizontal className="size-4 shrink-0 text-description" />
              ) : (
                <Package className="size-4 shrink-0 text-description" />
              )}
              <span title={dep.commit_message || dep.image || dep.id} className="truncate text-lg font-medium text-title">{dep.commit_message || dep.image || shortId(dep.id)}</span>
            </div>
            <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 font-desc text-sm text-description">
              {dep.commit_sha && <Mono className="text-xs font-medium text-title">{shortSha(dep.commit_sha)}</Mono>}
              <span>{t.trigger[dep.trigger] ?? dep.trigger}</span>
              {dep.created_by && <span>{t.deployments.by(userName(dep.created_by))}</span>}
              <span title={fmtDateTime(lang, dep.created_at)}>{relTime(lang, dep.created_at)}</span>
              {duration && <span>{t.deployments.duration} {duration}</span>}
            </div>
          </div>
          <div className="flex shrink-0 gap-2">
            {canCancel && (
              <Button size="sm" variant="secondary" loading={cancel.isPending} onClick={() => cancel.mutate()} title={t.deployments.cancelHint}>
                <Ban />
                {t.deployments.cancel}
              </Button>
            )}
            {canRollback && (
              <Button size="sm" onClick={() => setConfirmRollback(true)}>
                <Undo2 />
                {t.deployments.rollback}
              </Button>
            )}
          </div>
        </div>

        <div className="py-1"><DeployProgress deployment={dep} events={events} skipBuild={skipBuild} /></div>

        {dep.status === 'failed' && (
          <Callout tone="danger" title={t.deployments.failedReason}>
            <span className="block text-title [overflow-wrap:anywhere]">{dep.error || t.statusHelp.failed}</span>
            <span className="mt-1 block">{t.deployments.oldStillServing}</span>
          </Callout>
        )}

        <div>
          <div className="flex flex-wrap items-center justify-between gap-3">
            <Segmented
              size="sm"
              value={showLog ? view : ('none' as const)}
              onChange={(v) => {
                if (v === 'none') return
                if (showLog && v === view) setShowLog(false)
                else {
                  setView(v)
                  setShowLog(true)
                }
              }}
              options={viewOptions}
            />
            {showLog && (
              <Button size="sm" variant="ghost" onClick={() => setShowLog(false)}>
                {t.deployments.hideBuildLog}
              </Button>
            )}
          </div>
          {showLog && dep.logs_pruned && <PrunedNotice className="mt-3" />}
          {showLog && !dep.logs_pruned && view === 'log' && (
            <div className="mt-3 animate-fade-in">
              {!active && stored.isPending ? (
                <Skeleton className="h-48 w-full rounded-md" />
              ) : logText ? (
                <BuildLogViewer depId={dep.id} text={logText} className="max-h-80" />
              ) : (
                <p className="rounded-lg bg-fill-weak px-4 py-6 text-center font-desc text-sm text-description">
                  {dep.awaiting_approval ? rel.approvals.hint : active ? t.common.loading : t.deployments.noDeployLog}
                </p>
              )}
            </div>
          )}
          {showLog && !dep.logs_pruned && view === 'events' && (
            <DeployTimeline className="mt-2" events={events} loading={detail.isFetching} error={detail.error} onRetry={() => void detail.refetch()} />
          )}
          <div className="mt-3 flex justify-end">
            <Link
              to="/o/$org/services/$service/deployments/$deployment"
              params={{ org, service: dep.service_id, deployment: dep.id }}
              search={dep.environment_id === env.id && env.kind !== 'production' ? { env: env.id } : {}}
              className="inline-flex items-center gap-1 rounded-full px-1 text-sm font-medium text-subtitle transition-colors hover:text-title"
            >
              {t.deployments.open}
              <ArrowRight className="size-3.5" />
            </Link>
          </div>
        </div>
      </div>
      <ConfirmDialog
        open={confirmRollback}
        onOpenChange={setConfirmRollback}
        title={t.deployments.rollback}
        body={t.deployments.rollbackConfirm}
        loading={rollback.isPending}
        onConfirm={() => rollback.mutate(undefined, { onSettled: () => setConfirmRollback(false) })}
      />
    </Card>
  )
}

/** legacyWorkerVolume: a Worker still carrying its old /data volume, which keeps it on one replica with recreate deploys. */
function Readiness({ org, service, database, worker, legacyWorkerVolume }: { org: string; service: string; database: boolean; worker: boolean; legacyWorkerVolume: boolean }) {
  const t = useT()
  const w = useWorkerText()
  const { data, isPending } = useQuery(q.check(org, service))
  const hints = data?.items ?? []
  return (
    <Card>
      <CardHeader className={SEC_HEAD} icon={<ShieldCheck />} title={worker ? w.runtimeTitle : t.service.readiness} />
      <div className="flex flex-col gap-2.5 pt-3">
        {isPending ? (
          <>
            <Skeleton className="h-4 w-full" />
            <Skeleton className="h-4 w-3/4" />
          </>
        ) : hints.length === 0 ? (
          <div className="flex items-start gap-2 font-desc text-sm text-subtitle">
            <CircleCheck className="mt-0.5 size-4 shrink-0 text-success" />
            {t.service.readinessOk}
          </div>
        ) : (
          hints.map((h) => (
            <div key={h.code} className="flex items-start gap-2 font-desc text-sm">
              {h.level === 'warn' ? (
                <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warning-fg" />
              ) : (
                <Info className="mt-0.5 size-4 shrink-0 text-description" />
              )}
              <span className={h.level === 'warn' ? 'text-body' : 'text-description'}>{(legacyWorkerVolume && ['stateful_recreate', 'single_replica_recreate', 'recreate_downtime'].includes(h.code) && w.runtimeHint) || (database && t.hints[`${h.code}_db`]) || t.hints[h.code] || h.message}</span>
            </div>
          ))
        )}
      </div>
    </Card>
  )
}

function Instances({ org, liveId }: { org: string; liveId?: string }) {
  const t = useT()
  const { data, isPending } = useDeploymentDetail(org, liveId)
  // Node names are a platform-admin view; others see the short id without polling /nodes.
  const me = useMe()
  const nodes = useQuery({ ...q.nodes(), retry: false, enabled: me.platform_admin })
  const nodeName = (id: string) => nodes.data?.items.find((n) => n.id === id)?.name ?? shortId(id)
  const list: Instance[] = data?.instances ?? []
  return (
    <Card>
      <CardHeader className={SEC_HEAD} icon={<Server />} title={t.deployments.instances} />
      <div className="pt-3">
        {!liveId ? (
          <p className="font-desc text-sm text-description">{t.deployments.noInstances}</p>
        ) : isPending ? (
          <div className="space-y-2">
            <Skeleton className="h-4 w-full" />
            <Skeleton className="h-4 w-2/3" />
          </div>
        ) : (
          <ul className="-mx-2">
            {list.map((i) => (
              <li key={i.id} className="flex items-center gap-2.5 rounded-md px-2 py-2 text-sm text-title transition-colors hover:bg-fill-weak">
                <Dot tone={i.state === 'healthy' ? (i.health_reason ? 'danger' : 'ok') : i.state === 'failed' ? 'danger' : i.state === 'starting' ? 'progress' : 'neutral'} />
                <span title={i.id} className="min-w-0 truncate font-mono">{shortId(i.id)}</span>
                {i.state === 'healthy' && i.health_reason ? (
                  <span title={i.health_reason} className="min-w-0 truncate font-desc text-xs text-danger-fg">{t.deployments.instanceUnhealthy}: {i.health_reason}</span>
                ) : null}
                <span className="ml-auto inline-flex items-center gap-1 truncate font-desc text-xs text-description">
                  <Server className="size-3 shrink-0" />
                  <span className="truncate" title={nodeName(i.node_id)}>{nodeName(i.node_id)}</span>
                </span>
              </li>
            ))}
          </ul>
        )}
      </div>
    </Card>
  )
}

