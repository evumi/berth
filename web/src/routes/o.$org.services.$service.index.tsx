import { useWorkerText } from '@/components/worker/text'
import * as React from 'react'
import { Link, createFileRoute, redirect } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import {
  ArrowRight,
  ArrowUpRight,
  Ban,
  CircleCheck,
  Database,
  GitBranch,
  GitCommitHorizontal,
  Info,
  Lock,
  Package,
  Radio,
  Rocket,
  Server,
  ShieldCheck,
  TriangleAlert,
  Undo2,
} from 'lucide-react'
import { q, serviceStatusFor } from '@/lib/queries'
import type { Deployment, Instance } from '@/lib/types'
import { isTerminal } from '@/lib/types'
import { cn, shortId, shortSha } from '@/lib/utils'
import { useLang, useT, fmtDateTime, relTime } from '@/i18n'
import { can, useMe, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { DeployStatusBadge, Dot, Mono, Segmented, statusTone } from '@/components/common'
import { SourceLine } from '@/components/source'
import type { DeployStatus } from '@/lib/types'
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
  const role = useOrgRole(org)
  const deps = useQuery(q.deployments(org, svc.id, env.id))
  const items = deps.data?.items ?? []
  const current = items.find((d) => !isTerminal(d.status)) ?? items[0]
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
          <Overview org={org} dep={live ?? current} loading={deps.isPending || (!!liveId && !live && liveDetail.isPending)} />
          {deps.isPending ? (
            <Card className="p-4">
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
              canWrite={can(role, 'member')}
              skipBuild={svc.source.type !== 'git'}
            />
          ) : (
            <Card className="rounded-xl">
              <EmptyState icon={Rocket} title={t.deployments.emptyTitle} body={svc.source.type === 'worker' ? w.deployFromWorkspace : t.deployments.emptyBody} />
            </Card>
          )}

          {(deps.isPending || recent.length > 0) && (
            <section className="flex min-w-0 flex-col gap-3">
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
              <Card className="overflow-hidden">
                {deps.isPending ? (
                  <TableSkeleton rows={3} />
                ) : (
                  <ul className="divide-y divide-border-light">
                    {recent.map((d) => (
                      <DeploymentRow
                        key={d.id}
                        org={org}
                        dep={d}
                        svc={svc}
                        env={envs.find((e) => e.id === d.environment_id) ?? env}
                        isLive={d.id === liveId}
                        liveId={liveId}
                        canWrite={can(role, 'member')}
                      />
                    ))}
                  </ul>
                )}
              </Card>
            </section>
          )}
        </div>

        <aside className="grid min-w-0 content-start gap-6 @[40rem]/service:grid-cols-2 @[72rem]/service:grid-cols-1">
          <Readiness org={org} service={svc.id} database={svc.source.type === 'database'} worker={svc.source.type === 'worker'} />
          <Instances org={org} liveId={liveId} />
        </aside>
      </div>
    </div>
  )
}

/** The page the service serves, drawn (not captured): browser chrome, an abstract layout, the status. */
function PreviewFrame({ host, status, db }: { host?: string; status: DeployStatus | 'none'; db: boolean }) {
  const t = useT()
  const dim = status !== 'live'
  return (
    <div className="overflow-hidden rounded-lg border border-border-light bg-surface shadow-xs">
      <div className="flex h-8 items-center gap-2 border-b border-border-light bg-fill-weak px-3">
        <span className="flex gap-1.5" aria-hidden>
          <span className="size-2.5 rounded-full bg-fill-strong" />
          <span className="size-2.5 rounded-full bg-fill-strong" />
          <span className="size-2.5 rounded-full bg-fill-strong" />
        </span>
        <span className="mx-auto flex h-5 min-w-0 max-w-[75%] items-center gap-1.5 rounded-full bg-surface px-2.5 font-mono text-[11px] text-description ring-1 ring-border-light">
          {db ? <Database className="size-3 shrink-0" /> : <Lock className="size-3 shrink-0" />}
          <span className="truncate">{host || t.service.noAddress}</span>
        </span>
      </div>
      <div className="pearl relative aspect-[16/10] overflow-hidden" aria-hidden>
        <div className="pearl-mesh" />
        <div className="pearl-luster" />
        <div className={cn('absolute inset-0 flex flex-col gap-[7%] p-[7%] transition-opacity', dim && 'opacity-45 grayscale')}>
          {db ? (
            <div className="m-auto grid w-1/2 gap-[10%]">
              {[0, 1, 2].map((i) => (
                <div key={i} className="h-[18%] min-h-5 rounded-[50%] border-2 border-white/80 bg-white/45 shadow-sm" />
              ))}
            </div>
          ) : (
            <>
              <div className="flex items-center justify-between">
                <span className="h-2.5 w-[18%] rounded-full bg-[#1d1d1c]/70" />
                <span className="flex gap-2">
                  <span className="h-2 w-8 rounded-full bg-white/80" />
                  <span className="h-2 w-8 rounded-full bg-white/80" />
                  <span className="h-2 w-10 rounded-full bg-[#1d1d1c]/70" />
                </span>
              </div>
              <div className="flex flex-col gap-2">
                <span className="h-3.5 w-[62%] rounded-full bg-[#1d1d1c]/75" />
                <span className="h-3.5 w-[44%] rounded-full bg-[#1d1d1c]/75" />
                <span className="mt-1 h-2 w-[52%] rounded-full bg-white/85" />
              </div>
              <div className="mt-auto grid grid-cols-3 gap-[4%]">
                {[0, 1, 2].map((i) => (
                  <span key={i} className="aspect-[4/3] rounded-md border border-white/70 bg-white/55 shadow-sm" />
                ))}
              </div>
            </>
          )}
        </div>
        {dim && (
          <div className="absolute inset-0 grid place-items-center">
            <DeployStatusBadge status={status} size="lg" className="shadow-popover" />
          </div>
        )}
      </div>
    </div>
  )
}

function OverviewItem({ label, children, className }: { label: React.ReactNode; children: React.ReactNode; className?: string }) {
  return (
    <div className={cn('grid min-w-0 grid-cols-1 items-start gap-x-5 gap-y-2 @[26rem]/overview:grid-cols-[5.5rem_minmax(0,1fr)]', className)}>
      <dt className="pt-0.5 font-desc text-sm leading-6 text-description">{label}</dt>
      <dd className="min-w-0 text-sm leading-7 text-title [overflow-wrap:anywhere]">{children}</dd>
    </div>
  )
}

/** What is serving right now, where, and from which commit. */
function Overview({ org, dep, loading }: { org: string; dep?: Deployment; loading: boolean }) {
  const t = useT()
  const lang = useLang()
  const userName = useUserName(org)
  const { svc, env } = useServiceEnv()
  const db = svc.source.type === 'database'
  const list = useQuery(q.services(org, svc.project_id))
  const summary = list.data?.items.find((x) => x.id === svc.id)
  const st = summary ? serviceStatusFor(summary, env.id) : undefined
  const domains = useQuery({ ...q.domains(org, svc.id, env.id), enabled: !db })
  const hosts = (domains.data?.items ?? []).map((d) => d.hostname)
  const primary = st?.url ? st.url.replace(/^https?:\/\//, '').replace(/\/$/, '') : hosts[0]
  // What the page serves now: the live deployment's status, else the latest one's.
  const status = dep?.status ?? 'none'
  const branch = svc.source.type === 'git' ? svc.source.branch : undefined
  return (
    <Card className="@container/overview rounded-xl p-5">
      <div className="grid min-w-0 items-start gap-7 @[48rem]/overview:grid-cols-[minmax(0,4fr)_minmax(0,6fr)]">
        <PreviewFrame host={primary} status={status} db={db} />
        <dl className="grid min-w-0 content-start gap-5">
          <OverviewItem label={t.deployments.current}>
            {loading ? (
              <Skeleton className="h-4 w-40" />
            ) : dep ? (
              <span className="flex min-w-0 flex-wrap items-center gap-2">
                <span title={dep.id} className="min-w-0 max-w-full truncate font-mono text-sm font-medium">{dep.id}</span>
                {dep.status === 'live' && <Badge tone="ok" className="shrink-0">{t.deployments.live}</Badge>}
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
    </Card>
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
  const { env } = useServiceEnv()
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
    <Card className="@container/deployment overflow-hidden rounded-xl">
      {active && <div className="indeterminate h-0.5 bg-info-bg" aria-hidden />}
      <div className="flex min-w-0 flex-col gap-5 p-5">
        <div className="flex flex-col gap-3 @[36rem]/deployment:flex-row @[36rem]/deployment:items-start @[36rem]/deployment:justify-between">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <DeployStatusBadge status={dep.status} />
              {isCurrentLive && <Badge tone="ok" className="shrink-0">{t.deployments.live}</Badge>}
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
                <div className="h-48 w-full animate-skeleton rounded-md bg-term-bg" />
              ) : logText ? (
                <BuildLogViewer depId={dep.id} text={logText} className="max-h-80" />
              ) : (
                <p className="rounded-md border border-dashed border-border-light px-4 py-6 text-center font-desc text-base text-description">
                  {active ? t.common.loading : t.deployments.noDeployLog}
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

function Readiness({ org, service, database, worker }: { org: string; service: string; database: boolean; worker: boolean }) {
  const t = useT()
  const w = useWorkerText()
  const { data, isPending } = useQuery(q.check(org, service))
  const hints = data?.items ?? []
  return (
    <Card className="rounded-xl">
      <CardHeader icon={<ShieldCheck />} title={worker ? w.runtimeTitle : t.service.readiness} />
      <div className="flex flex-col gap-2.5 px-4 pb-4 pt-3">
        {isPending ? (
          <>
            <Skeleton className="h-4 w-full" />
            <Skeleton className="h-4 w-3/4" />
          </>
        ) : hints.length === 0 ? (
          <div className="flex items-start gap-2 font-desc text-base text-subtitle">
            <CircleCheck className="mt-0.5 size-4 shrink-0 text-success" />
            {t.service.readinessOk}
          </div>
        ) : (
          hints.map((h) => (
            <div key={h.code} className="flex items-start gap-2 font-desc text-base">
              {h.level === 'warn' ? (
                <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warning-fg" />
              ) : (
                <Info className="mt-0.5 size-4 shrink-0 text-description" />
              )}
              <span className={h.level === 'warn' ? 'text-body' : 'text-description'}>{(worker && ['stateful_recreate', 'single_replica_recreate', 'recreate_downtime'].includes(h.code) && w.runtimeHint) || (database && t.hints[`${h.code}_db`]) || t.hints[h.code] || h.message}</span>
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
    <Card className="rounded-xl">
      <CardHeader icon={<Server />} title={t.deployments.instances} />
      <div className="px-2 pb-2 pt-1.5">
        {!liveId ? (
          <p className="px-2 pb-2 font-desc text-base text-description">{t.deployments.noInstances}</p>
        ) : isPending ? (
          <div className="space-y-2 p-2">
            <Skeleton className="h-4 w-full" />
            <Skeleton className="h-4 w-2/3" />
          </div>
        ) : (
          <ul>
            {list.map((i) => (
              <li key={i.id} className="flex items-center gap-2.5 rounded-md px-2 py-2 text-sm text-title hover:bg-fill-weak">
                <Dot tone={i.state === 'healthy' ? 'ok' : i.state === 'failed' ? 'danger' : i.state === 'starting' ? 'progress' : 'neutral'} />
                <span title={i.id} className="min-w-0 truncate font-mono">{shortId(i.id)}</span>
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

