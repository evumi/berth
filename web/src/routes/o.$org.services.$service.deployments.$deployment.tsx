import { CompareVersions } from '@/components/static-site/compare'
import { parseDetailSearch } from '@/lib/deployment-search'
import { StaticFilesCard } from '@/components/static-site/workbench'
import { RemoteBuildInfo } from '@/components/remote-build'
import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { ArrowLeft, ArrowUpRight, Ban, FileQuestion, GitBranch, GitCommitHorizontal, Package, Radio, RotateCw, Undo2 } from 'lucide-react'
import { ApiError } from '@/lib/api'
import { q, serviceStatusFor } from '@/lib/queries'
import { isDirectStatic, isTerminal } from '@/lib/types'
import { registryPullFailure } from '@/lib/registry-check'
import { isScale, statusKey } from '@/lib/release'
import { useReleaseText } from '@/i18n/release'
import { ApprovalsPanel } from '@/components/release'
import { cn, fmtBytes, shortSha } from '@/lib/utils'
import { useLang, useT, fmtDateTime, relTime } from '@/i18n'
import { can, canCancelDeployment, canDeployEnv, shouldQueryReleasePolicy, useEffectiveProjectRole, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { hasDatabaseMembers } from '@/lib/database-cluster'
import { servingAfterFailedDeploy } from '@/lib/release-state'
import { CopyButton, DeployStatusBadge, ErrorState, Segmented } from '@/components/common'
import { envLabel } from '@/components/preview'
import { DeployProgress, deployDuration, useDeploymentStream } from '@/components/deploy'
import {
  BuildLogViewer,
  DeployTimeline,
  PrunedNotice,
  RedeployConfirm,
  RollbackConfirm,
  UserAvatar,
  branchFor,
  cancellable,
  envSearch,
  rollbackable,
  useCancelDeployment,
  useUserName,
} from '@/components/deployment'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Callout, EmptyState, Skeleton } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/deployments/$deployment')({
  validateSearch: parseDetailSearch,
  component: DeploymentPage,
})

function DeploymentPage() {
  const t = useT()
  const { deployment: id } = Route.useParams()
  const { org, svc, env } = useServiceEnv()
  const from = Route.useSearch()
  const detail = useQuery({ ...q.deployment(org, id), refetchInterval: query => query.state.data?.build && !['consumed', 'failed', 'cancelled', 'timed_out', 'superseded'].includes(query.state.data.build.status) ? 5_000 : false })
  // Back to the list as it was: every environment or this one (by id: the list reads no ?env as
  // all), and its status filter.
  const back = (
    <Link
      to="/o/$org/services/$service/deployments"
      params={{ org, service: svc.id }}
      search={{ ...(from.all ? {} : { env: env.id }), ...(from.status ? { status: from.status } : {}) }}
      className="inline-flex items-center gap-1.5 self-start rounded-full px-1 py-0.5 text-sm font-medium text-description transition-colors hover:text-title"
    >
      <ArrowLeft className="size-4" />
      {t.deployments.allDeployments}
    </Link>
  )
  if (detail.isPending) {
    return (
      <div className="flex flex-col gap-4">
        {back}
        <Card className="py-2">
          <Skeleton className="h-6 w-72 max-w-full" />
          <Skeleton className="mt-3 h-4 w-48" />
          <Skeleton className="mt-8 h-24 w-full" />
        </Card>
      </div>
    )
  }
  // A deployment of another service (or org) is "not found": the page never shows it.
  const missing = (detail.error instanceof ApiError && detail.error.status === 404) || (detail.data && detail.data.deployment.service_id !== svc.id)
  if (missing || !detail.data) {
    return (
      <div className="flex flex-col gap-4">
        {back}
        <Card>
          {missing ? (
            <EmptyState icon={FileQuestion} title={t.deployments.notFoundTitle} body={t.deployments.notFoundBody} />
          ) : (
            <ErrorState error={detail.error} onRetry={() => void detail.refetch()} className="my-4" />
          )}
        </Card>
      </div>
    )
  }
  return <Detail key={id} back={back} />
}

function MetaItem({ label, children, className }: { label: React.ReactNode; children: React.ReactNode; className?: string }) {
  return (
    <div className={cn('flex min-w-0 flex-col gap-1', className)}>
      <dt className="font-desc text-sm text-description">{label}</dt>
      <dd className="min-w-0 text-base text-title">{children}</dd>
    </div>
  )
}

function Detail({ back }: { back: React.ReactNode }) {
  const t = useT()
  const lang = useLang()
  const navigate = useNavigate()
  const { deployment: id } = Route.useParams()
  const { org, svc } = useServiceEnv()
  const role = useOrgRole(org)
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const isOwner = can(role, 'owner')
  const userName = useUserName(org)
  const detail = useQuery({ ...q.deployment(org, id), refetchInterval: query => query.state.data?.build && !['consumed', 'failed', 'cancelled', 'timed_out', 'superseded'].includes(query.state.data.build.status) ? 5_000 : query.state.data?.deployment.awaiting_approval ? 10_000 : false })
  const dep = detail.data!.deployment
  const registryFailure = dep.status === 'failed' ? registryPullFailure(dep.error) : null
  const events = detail.data?.events ?? []
  const envs = useQuery(q.environments(org, svc.project_id)).data?.items ?? []
  const env = envs.find((e) => e.id === dep.environment_id)
  const envKind = env?.kind ?? 'production'
  const releasePolicyQ = useQuery({
    ...q.projectReleasePolicy(org, svc.project_id),
    enabled: shouldQueryReleasePolicy(effRole, envKind, svc.source.type === 'worker'),
  })
  const canDeploy = canDeployEnv(effRole, envKind, releasePolicyQ.data?.effective)
  const canCancelDeploy = canCancelDeployment(effRole, envKind, releasePolicyQ.data?.effective)
  const summaries = useQuery(q.services(org, svc.project_id))
  const summary = summaries.data?.items.find((x) => x.id === svc.id)
  const st = summary ? serviceStatusFor(summary, dep.environment_id) : undefined
  const isLive = dep.status === 'live' || st?.live_deployment_id === dep.id
  const db = svc.source.type === 'database'
  const domains = useQuery({ ...q.domains(org, svc.id, dep.environment_id), enabled: isLive && !db })
  const hosts = (domains.data?.items ?? []).map((d) => d.hostname)
  const { log, conn, active } = useDeploymentStream(org, dep)
  const skipBuild = svc.source.type !== 'git' || dep.trigger === 'rollback' || (svc.kind === 'static' && isDirectStatic(dep))
  // Every deployment has a log (build output for git, then pull, start-up output and the route
  // switch for every source), and for a failure it holds the crash output, so it is the default.
  const [view, setView] = React.useState<'log' | 'events'>('log')
  const stored = useQuery({ ...q.buildLog(org, dep.id), enabled: !active && !dep.logs_pruned && view === 'log' })
  const logText = active ? log : (stored.data ?? '')
  const [dialog, setDialog] = React.useState<'rollback' | 'redeploy' | null>(null)
  const cancel = useCancelDeployment(org, dep)
  const deployable = !env || (env.status !== 'pending_approval' && env.status !== 'deleted')
  const canCancel = canCancelDeploy && cancellable(dep.status)
  const canRollback = canDeploy && deployable && !isLive && rollbackable(dep)
  const canRedeploy = (svc.kind !== 'static' || !!(svc.source.repo_url && dep.commit_sha)) && canDeploy && deployable && isTerminal(dep.status) && !isScale(dep)
  const rt = useReleaseText().dep
  const duration = deployDuration(t, dep)
  const branch = branchFor(svc, env, dep)
  const who = dep.created_by ? userName(dep.created_by) : ''
  const finished = dep.finished_at && Date.parse(dep.finished_at) > 0 ? dep.finished_at : undefined
  const from = Route.useSearch()
  const search = { ...envSearch(env), ...from }
  const viewOptions = [
    { value: 'log' as const, label: t.deployments.deployLog },
    { value: 'events' as const, label: t.deployments.timeline },
  ]

  return (
    <div className="flex flex-col gap-4">
      {back}
      {detail.data?.build && <RemoteBuildInfo build={detail.data.build} />}
      <Card>
        {active && <div className="indeterminate mb-4 h-0.5 rounded-full bg-info-bg" aria-hidden />}
        <div className="flex flex-col gap-5">
          <div className="flex flex-col gap-4 lg:flex-row lg:items-start lg:justify-between">
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-2">
                <DeployStatusBadge status={statusKey(dep)} />
                {isLive && <Badge tone="ok">{t.deployments.live}</Badge>}
                {env && <Badge tone="neutral">{envLabel(t, env)}</Badge>}
                {active && (
                  <span className="inline-flex items-center gap-1.5 font-desc text-xs text-info-fg">
                    <Radio className="size-3.5" />
                    {conn === 'lost' ? t.deployments.reconnecting : conn === 'polling' ? t.deployments.polling : t.deployments.streaming}
                  </span>
                )}
              </div>
              <h2 className="mt-3 flex min-w-0 items-center gap-2 text-2xl font-medium tracking-[-0.01em] text-title max-sm:text-xl">
                {dep.commit_sha ? (
                  <GitCommitHorizontal className="size-5 shrink-0 text-description" />
                ) : (
                  <Package className="size-5 shrink-0 text-description" />
                )}
                <span className="min-w-0 [overflow-wrap:anywhere]">{dep.commit_message || dep.image || dep.id}</span>
              </h2>
            </div>
            <div className="flex shrink-0 flex-wrap gap-2 max-sm:[&>*]:flex-1">
              {dep.static_bundle_id && <CompareVersions deployment={dep} />}
              {isLive && st?.url && (
                <Button asChild variant="outline" className="bg-surface">
                  <a href={st.url} target="_blank" rel="noreferrer">
                    <ArrowUpRight />
                    {t.service.open}
                  </a>
                </Button>
              )}
              {canCancel && (
                <Button variant="secondary" loading={cancel.isPending} onClick={() => cancel.mutate()} title={t.deployments.cancelHint}>
                  <Ban />
                  {t.deployments.cancel}
                </Button>
              )}
              {canRollback && (
                <Button variant="secondary" onClick={() => setDialog('rollback')}>
                  <Undo2 />
                  {t.deployments.rollbackShort}
                </Button>
              )}
              {canRedeploy && (
                <Button variant="primary" onClick={() => setDialog('redeploy')}>
                  <RotateCw />
                  {t.deployments.redeploy}
                </Button>
              )}
            </div>
          </div>

          <dl className="grid grid-cols-2 gap-x-6 gap-y-4 border-t border-border-light pt-4 sm:grid-cols-3 lg:grid-cols-4">
            <MetaItem label={t.deployments.deploymentId} className="col-span-2 sm:col-span-1">
              <span className="flex min-w-0 items-center gap-1">
                <span className="truncate font-mono text-sm">{dep.id}</span>
                <CopyButton value={dep.id} className="-my-1 shrink-0" />
              </span>
            </MetaItem>
            <MetaItem label={t.deployments.source} className="col-span-2 sm:col-span-1">
              <span className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 font-mono text-sm">
                {branch && (
                  <span className="inline-flex min-w-0 items-center gap-1.5">
                    <GitBranch className="size-3.5 shrink-0 text-description" />
                    <span className="truncate">{branch}</span>
                  </span>
                )}
                {dep.commit_sha && (
                  <span className="inline-flex items-center gap-1.5" title={dep.commit_sha}>
                    <GitCommitHorizontal className="size-3.5 text-description" />
                    {shortSha(dep.commit_sha)}
                  </span>
                )}
                {!dep.commit_sha && dep.image && (
                  <span className="inline-flex min-w-0 items-center gap-1.5">
                    <Package className="size-3.5 shrink-0 text-description" />
                    <span className="truncate">{dep.image}</span>
                  </span>
                )}
                {!branch && !dep.commit_sha && !dep.image && <span className="font-desc text-description">—</span>}
              </span>
            </MetaItem>
            <MetaItem label={t.deployments.trigger}>
              <span className="font-desc">{t.trigger[dep.trigger] ?? dep.trigger}</span>
            </MetaItem>
            <MetaItem label={t.deployments.creator}>
              {who ? (
                <span className="flex min-w-0 items-center gap-2 font-desc">
                  <UserAvatar name={who} className="size-5 text-[10px]" />
                  <span className="truncate">{who}</span>
                </span>
              ) : (
                <span className="font-desc text-description">—</span>
              )}
            </MetaItem>
            <MetaItem label={t.deployments.createdAt}>
              <span className="font-desc" title={fmtDateTime(lang, dep.created_at)}>
                {fmtDateTime(lang, dep.created_at)}
                <span className="text-description"> · {relTime(lang, dep.created_at)}</span>
              </span>
            </MetaItem>
            <MetaItem label={t.deployments.finishedAt}>
              <span className="font-desc">{finished ? fmtDateTime(lang, finished) : <span className="text-description">{t.deployments.notFinished}</span>}</span>
            </MetaItem>
            <MetaItem label={t.deployments.duration}>
              <span className="font-desc tabular-nums">{duration ?? '—'}</span>
            </MetaItem>
            {dep.static_bundle_id && (
              <>
                <MetaItem label={t.staticSite.deployment.bundle}>
                  <span className="font-desc tabular-nums">
                    {dep.static_file_count != null ? t.staticSite.deployment.files(dep.static_file_count) : '—'}
                    {dep.static_bundle_size ? ` · ${fmtBytes(dep.static_bundle_size)}` : ''}
                  </span>
                </MetaItem>
                {dep.static_storage_backend && (
                  <MetaItem label={t.staticSite.deployment.backend}>
                    <Badge tone="neutral">{t.staticSite.deployment.backendNames[dep.static_storage_backend]}</Badge>
                  </MetaItem>
                )}
                {dep.static_bundle_sha256 && (
                  <MetaItem label={t.staticSite.deployment.sha256}>
                    <span className="flex min-w-0 items-center gap-1">
                      <span className="truncate font-mono text-sm" title={dep.static_bundle_sha256}>
                        {dep.static_bundle_sha256.slice(0, 12)}
                      </span>
                      <CopyButton value={dep.static_bundle_sha256} className="-my-1 shrink-0" />
                    </span>
                  </MetaItem>
                )}
              </>
            )}
            {isLive && !db && (
              <MetaItem label={t.deployments.domainsServed} className="col-span-2 sm:col-span-3 lg:col-span-4">
                {hosts.length ? (
                  <ul className="flex flex-wrap gap-x-4 gap-y-1">
                    {hosts.map((h) => (
                      <li key={h} className="min-w-0">
                        <a
                          href={`https://${h}`}
                          target="_blank"
                          rel="noreferrer"
                          className="inline-flex max-w-full items-center gap-1 rounded-xs font-mono text-sm text-title underline decoration-border underline-offset-4 hover:decoration-current"
                        >
                          <span className="truncate">{h}</span>
                          <ArrowUpRight className="size-3.5 shrink-0 text-description" />
                        </a>
                      </li>
                    ))}
                  </ul>
                ) : (
                  <span className="font-desc text-description">{t.deployments.noDomain}</span>
                )}
              </MetaItem>
            )}
          </dl>
        </div>
      </Card>

      {dep.override_reason && (
        <Callout tone="warn" title={rt.overrideLabel}>
          {rt.overridden(dep.override_reason)}
        </Callout>
      )}

      <ApprovalsPanel org={org} dep={dep} />

      {dep.status === 'failed' && (
        <Callout tone="danger" title={t.deployments.failedReason}>
          <span className="block text-title [overflow-wrap:anywhere]">{dep.error || t.statusHelp.failed}</span>
          {registryFailure && (
            <span className="mt-1 block" data-testid="registry-pull-help">
              {isOwner ? (
                <Link to="/o/$org/settings/registry-credentials" params={{ org }} className="font-medium text-primary underline underline-offset-4">{t.registryHelp.pullFailedAction}</Link>
              ) : t.registryHelp.pullFailedOwner}
            </span>
          )}
          {servingAfterFailedDeploy(st, svc.kind === 'static') && !hasDatabaseMembers(svc) && <span className="mt-1 block">{t.deployments.oldStillServing}</span>}
        </Callout>
      )}

      <Card className="flex flex-col gap-4 border-t border-border-light pt-6">
        {dep.logs_pruned ? (
          <PrunedNotice />
        ) : (
          <>
            <div className="py-1"><DeployProgress staticSite={svc.kind === 'static'} deployment={dep} events={events} skipBuild={skipBuild} /></div>
            <div className="flex flex-col gap-3">
              <Segmented size="sm" value={view} onChange={setView} options={viewOptions} className="self-start" />
              {view === 'log' ? (
                !active && stored.error ? <ErrorState error={stored.error} onRetry={() => void stored.refetch()} /> : !active && stored.isPending ? (
                  <Skeleton className="h-64 w-full rounded-md" />
                ) : logText ? (
                  <BuildLogViewer depId={dep.id} text={logText} className="max-h-[60vh] min-h-40" />
                ) : (
                  <p className="rounded-lg bg-fill-weak px-4 py-6 text-center font-desc text-sm text-description">
                    {active ? t.common.loading : t.deployments.noDeployLog}
                  </p>
                )
              ) : (
                <DeployTimeline events={events} loading={detail.isFetching} error={detail.error} onRetry={() => void detail.refetch()} />
              )}
            </div>
          </>
        )}
      </Card>

      {dep.static_bundle_id && <StaticFilesCard snapshot key={dep.id} org={org} deployment={dep.id} />}
      {dialog === 'rollback' && <RollbackConfirm org={org} dep={dep} env={env} onDone={() => setDialog(null)} />}
      {dialog === 'redeploy' && (
        <RedeployConfirm
          org={org}
          dep={dep}
          svc={svc}
          env={env}
          onDone={(nd) => {
            setDialog(null)
            if (nd) navigate({ to: '/o/$org/services/$service/deployments/$deployment', params: { org, service: svc.id, deployment: nd.id }, search })
          }}
        />
      )}
    </div>
  )
}
