import { deploymentRequest } from '@/lib/builds'
// Pieces shared by the service overview, the deployment list and the deployment detail page.
import * as React from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Ban,
  Check,
  Download,
  Ellipsis,
  Gauge,
  GitBranch,
  GitCommitHorizontal,
  Hammer,
  HeartPulse,
  Package,
  Play,
  RotateCw,
  ScrollText,
  Search,
  Shuffle,
  Undo2,
  X,
  type LucideIcon,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { isDirectStatic, type Deployment, type DeployEvent, type DeployStatus, type Environment, type List, type Service } from '@/lib/types'
import { cn, fmtBytes, shortId, shortSha } from '@/lib/utils'
import { localeFor, useLang, useT, fmtDateTime, relTime } from '@/i18n'
import { toastError } from '@/components/shell'
import { isFrozenError, isScale, statusKey } from '@/lib/release'
import { useReleaseText } from '@/i18n/release'
import { ReleaseNotice, releaseToast, useReleaseGate } from '@/components/release'
import { CopyButton, Dot, ErrorState, statusTone } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { envLabel } from '@/components/preview'
import { TerminalLog, deployDuration } from '@/components/deploy'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { IconInput, Radio } from '@/components/ui/input'
import { toast } from '@/components/ui/feedback'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, Tooltip } from '@/components/ui/menu'

export function useUserName(org: string) {
  const { data } = useQuery(q.members(org))
  return (id?: string) => (id ? (data?.items.find((m) => m.user.id === id)?.user.name ?? shortId(id)) : '')
}

/** The API cancels only before traffic switches. */
export const cancellable = (s: DeployStatus) => ['queued', 'dispatching', 'waiting_runner', 'building', 'artifact_ready', 'staging', 'starting'].includes(s)

/** Rolling back reuses the image or static bundle of a deployment that once served. */
export const rollbackable = (d: Deployment, liveId?: string) =>
  !isScale(d) && (!!d.image || !!d.static_bundle_id) && d.id !== liveId && (d.status === 'live' || d.status === 'superseded')

/** The branch a deployment came from: the preview's branch, else the service's configured one. */
export function branchFor(svc: Service, env?: Environment, dep?: Deployment): string | undefined {
  if (svc.source.type !== 'git') return undefined
  if (svc.kind === 'static' && (!svc.source.repo_url || (dep && isDirectStatic(dep)))) return undefined
  return env?.kind === 'preview' ? env.branch || undefined : svc.source.branch || undefined
}

/** Status filter groups of the deployments list and the API statuses each one asks for. */
export const STATUS_GROUPS = {
  all: [],
  active: ['queued', 'dispatching', 'waiting_runner', 'artifact_ready', 'building', 'staging', 'starting', 'healthy', 'switching'],
  live: ['live'],
  failed: ['failed'],
  superseded: ['superseded', 'rolled_back'],
  cancelled: ['cancelled'],
} as const satisfies Record<string, readonly DeployStatus[]>
export type StatusGroup = keyof typeof STATUS_GROUPS

export function parseStatusGroup(v: unknown): Exclude<StatusGroup, 'all'> | undefined {
  return typeof v === 'string' && v !== 'all' && Object.hasOwn(STATUS_GROUPS, v) ? (v as Exclude<StatusGroup, 'all'>) : undefined
}

/** The deployments list's own search params (?env comes from the service layout). */
export interface DeploymentsSearch {
  status?: Exclude<StatusGroup, 'all'>
}

/**
 * The detail page's: what its back link restores. `all` = the list showed every environment
 * (else it showed the deployment's), `status` = its status filter.
 */
export interface DeploymentDetailSearch extends DeploymentsSearch {
  all?: true
}

export function parseDetailSearch(s: Record<string, unknown>): DeploymentDetailSearch {
  const status = parseStatusGroup(s.status)
  return { ...(s.all === true || s.all === 'true' || s.all === '1' ? { all: true as const } : {}), ...(status ? { status } : {}) }
}

/** Search params that open a deployment's environment in the service pages (production = none). */
export function envSearch(env?: Environment): { env?: string } {
  return env && env.kind !== 'production' ? { env: env.id } : {}
}

export function useRollback(org: string, dep: Deployment) {
  const t = useT()
  const qc = useQueryClient()
  return useMutation({
    // `override`: an owner's reason for releasing past a freeze (or the approvals).
    mutationFn: (override?: string) => api.rollback(org, dep.id, override ? { override_reason: override } : undefined),
    onSuccess: (nd) => {
      toast(nd.awaiting_approval ? t.status.awaiting_approval : t.deployments.rollbackOk)
      qc.setQueryData(qk.deployments(org, dep.service_id, dep.environment_id), (old: List<Deployment> | undefined) =>
        old ? { ...old, items: [nd, ...old.items] } : old,
      )
      void qc.invalidateQueries({ queryKey: qk.service(org, dep.service_id) })
      void qc.invalidateQueries({ queryKey: qk.pendingApprovals(org) })
    },
    // A freeze refusal is explained by the dialog, which asks owners for a reason.
    onError: (e) => {
      if (!isFrozenError(e)) releaseToast(t, e)
    },
  })
}

/**
 * Deploys the deployment's code again: a git deployment of production rebuilds its commit; a
 * preview (pinned to its pull request head, rule 7) or an image service deploys as configured.
 */
export function useRedeploy(org: string, dep: Deployment, svc: Service, env?: Environment, mode: 'rebuild' | 'redeploy' = 'rebuild') {
  const t = useT()
  const qc = useQueryClient()
  const body = deploymentRequest(dep, svc, env, mode)
  const m = useMutation({
    mutationFn: (override?: string) => api.deploy(org, dep.service_id, { ...body, ...(override ? { override_reason: override } : {}) }),
    onSuccess: (nd) => {
      toast(nd.awaiting_approval ? t.status.awaiting_approval : t.deployments.redeployOk)
      void qc.invalidateQueries({ queryKey: qk.pendingApprovals(org) })
      void qc.invalidateQueries({ queryKey: qk.service(org, dep.service_id) })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
    },
    onError: (e) => {
      if (!isFrozenError(e)) releaseToast(t, e)
    },
  })
  return { ...m, rebuildsCommit: !!body.ref }
}

export function useCancelDeployment(org: string, dep: Deployment) {
  const t = useT()
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => api.cancelDeployment(org, dep.id),
    onSuccess: () => {
      toast(t.deployments.cancelOk)
      void qc.invalidateQueries({ queryKey: qk.service(org, dep.service_id) })
      void qc.invalidateQueries({ queryKey: qk.deployment(org, dep.id) })
    },
    onError: (e) => toastError(t, e),
  })
}

export function RollbackConfirm({ org, dep, env, onDone }: { org: string; dep: Deployment; env?: Environment; onDone: () => void }) {
  const t = useT()
  const m = useRollback(org, dep)
  const gate = useReleaseGate(org, dep.project_id, !env || env.kind === 'production')
  return (
    <ConfirmDialog
      open
      onOpenChange={(v) => !v && onDone()}
      title={t.deployments.rollback}
      body={
        <>
          {t.deployments.rollbackConfirm}
          <span className="mt-2 block font-mono text-xs text-description">{dep.commit_message || dep.image}</span>
        </>
      }
      loading={m.isPending}
      confirmDisabled={!gate.ready}
      onConfirm={() => m.mutate(gate.override || undefined, { onSuccess: () => onDone(), onError: (e) => { if (!gate.refuse(e)) onDone() } })}
    >
      <ReleaseNotice gate={gate} />
    </ConfirmDialog>
  )
}

export function RedeployConfirm({
  org,
  dep,
  svc,
  env,
  onDone,
}: {
  org: string
  dep: Deployment
  svc: Service
  env?: Environment
  onDone: (created?: Deployment) => void
}) {
  const t = useT()
  const [mode, setMode] = React.useState<'rebuild' | 'redeploy'>('rebuild')
  const m = useRedeploy(org, dep, svc, env, mode)
  const gate = useReleaseGate(org, dep.project_id, !env || env.kind === 'production')
  return (
    <ConfirmDialog
      open
      onOpenChange={(v) => !v && onDone()}
      title={t.deployments.redeploy}
      body={
        <>
          <span>{mode === 'redeploy' ? t.remoteBuild.reuseHint : m.rebuildsCommit ? t.remoteBuild.rebuildHint : t.deployments.redeployConfirmImage}</span>
          {(dep.commit_message || dep.commit_sha) && (
            <span className="mt-2 block font-mono text-xs text-description">
              {dep.commit_sha ? `${shortSha(dep.commit_sha)} · ` : ''}
              {dep.commit_message}
            </span>
          )}
        </>
      }
      loading={m.isPending}
      confirmDisabled={!gate.ready}
      onConfirm={() => m.mutate(gate.override || undefined, { onSuccess: (nd) => onDone(nd), onError: (e) => { if (!gate.refuse(e)) onDone() } })}
    >
      <div className="flex flex-col gap-3">
        {svc.kind !== 'static' && <div role="radiogroup" aria-label={t.deployments.redeploy} className="flex flex-col gap-2">
          <label className="flex cursor-pointer items-center gap-2.5 rounded-lg border border-transparent bg-fill-weak px-3 py-2.5 text-base font-medium text-title transition-[border-color,background-color] duration-100 hover:border-border has-[:checked]:border-primary has-[:checked]:bg-surface has-[:checked]:shadow-xs">
            <Radio name="deploy-mode" checked={mode === 'rebuild'} onChange={() => setMode('rebuild')} />
            <span>{t.remoteBuild.rebuild}</span>
          </label>
          <label className="flex cursor-pointer items-center gap-2.5 rounded-lg border border-transparent bg-fill-weak px-3 py-2.5 text-base font-medium text-title transition-[border-color,background-color] duration-100 hover:border-border has-[:checked]:border-primary has-[:checked]:bg-surface has-[:checked]:shadow-xs">
            <Radio name="deploy-mode" checked={mode === 'redeploy'} onChange={() => setMode('redeploy')} />
            <span>{t.remoteBuild.reuse}</span>
          </label>
        </div>}
        <ReleaseNotice gate={gate} />
      </div>
    </ConfirmDialog>
  )
}

const stepIcon: Partial<Record<DeployStatus, LucideIcon>> = {
  queued: Ellipsis,
  building: Hammer,
  staging: Package,
  starting: Play,
  healthy: HeartPulse,
  switching: Shuffle,
  superseded: Ellipsis,
}

/** The deployment's timeline (过程): one row per event. */
export function DeployTimeline({ events, loading, error, onRetry, className }: {
  events: DeployEvent[]; loading?: boolean; error?: unknown; onRetry?: () => void; className?: string
}) {
  const t = useT()
  const lang = useLang()
  if (error && events.length === 0) return <ErrorState error={error} onRetry={onRetry} className={className} />
  return (
    <ol aria-label={t.deployments.timeline} className={cn('animate-fade-in', className)}>
      {events.length === 0 && <li className="py-3 font-desc text-base text-description">{loading ? t.common.loading : t.deployments.noEvents}</li>}
      {events.map((e, i) => {
        const tone = e.status === 'failed' || e.status === 'cancelled' ? 'bad' : e.status === 'live' ? 'ok' : e.status === 'rolled_back' ? 'warn' : ''
        const Icon = tone === 'bad' ? X : tone === 'ok' ? Check : tone === 'warn' ? Undo2 : e.status ? (stepIcon[e.status] ?? Ellipsis) : Ellipsis
        return (
          <li key={i} className="grid grid-cols-[28px_minmax(0,1fr)_auto] items-start gap-2.5 border-b border-border-light py-2.5 last:border-b-0">
            <span
              className={cn(
                'grid size-7 place-items-center rounded-full bg-fill-weak text-subtitle [&_svg]:size-3.5',
                tone === 'ok' && 'bg-success-bg text-success-fg',
                tone === 'bad' && 'bg-danger-bg text-danger-fg',
                tone === 'warn' && 'bg-warning-bg text-warning-fg',
              )}
              aria-hidden
            >
              <Icon />
            </span>
            <span className="min-w-0 pt-1 font-desc text-base text-body [overflow-wrap:anywhere]">
              {e.status ? <span className="font-sans font-medium text-title">{t.status[e.status]} · </span> : ''}
              {e.message}
            </span>
            <span className="whitespace-nowrap pt-1.5 font-mono text-xs tabular-nums text-description">
              {new Date(e.at).toLocaleTimeString(localeFor(lang), { hour12: false })}
            </span>
          </li>
        )
      })}
    </ol>
  )
}

/** The build log with a search box (filters lines, keeps their numbers), copy and download. */
export function BuildLogViewer({ depId, text, className }: { depId: string; text: string; className?: string }) {
  const t = useT()
  const [filter, setFilter] = React.useState('')
  const needle = filter.trim().toLowerCase()
  const matches = React.useMemo(
    () => (needle ? text.replace(/\n$/, '').split('\n').filter((l) => l.toLowerCase().includes(needle)).length : 0),
    [text, needle],
  )
  const download = () => {
    const url = URL.createObjectURL(new Blob([text], { type: 'text/plain;charset=utf-8' }))
    const a = document.createElement('a')
    a.href = url
    a.download = `deployment-${depId}.log`
    document.body.appendChild(a)
    a.click()
    a.remove()
    setTimeout(() => URL.revokeObjectURL(url), 1000)
  }
  return (
    <div className="flex min-w-0 flex-col gap-2">
      <div className="flex min-w-0 items-center gap-1.5">
        <IconInput
          icon={<Search />}
          inputSize="sm"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          placeholder={t.deployments.searchLog}
          aria-label={t.deployments.searchLog}
          wrapperClassName="min-w-0 flex-1 sm:max-w-72"
          className="pl-9 text-sm"
        />
        {needle && <span className="hidden whitespace-nowrap font-desc text-xs text-description sm:inline">{t.deployments.logMatches(matches)}</span>}
        <span className="ml-auto flex shrink-0 items-center gap-0.5">
          <CopyButton value={text} ariaLabel={t.deployments.copyLog} />
          <Tooltip content={t.deployments.downloadLog}>
            <Button size="icon-sm" variant="ghost" onClick={download} aria-label={t.deployments.downloadLog}>
              <Download />
            </Button>
          </Tooltip>
        </span>
      </div>
      <TerminalLog text={text} filter={filter} emptyText={t.deployments.noLogMatch} className={className} />
    </div>
  )
}

/** Log retention removed this deployment's log and timeline; the record stays. */
export function PrunedNotice({ className }: { className?: string }) {
  const t = useT()
  return (
    <div className={cn('flex flex-col items-center gap-2 rounded-lg bg-fill-weak px-5 py-8 text-center', className)}>
      <span className="grid size-9 place-items-center rounded-full bg-fill-weak text-description [&_svg]:size-4" aria-hidden>
        <ScrollText />
      </span>
      <p className="text-base font-medium text-title">{t.deployments.pruned}</p>
      <p className="max-w-md text-pretty font-desc text-sm text-description">{t.deployments.prunedBody}</p>
    </div>
  )
}

export function UserAvatar({ name, className }: { name: string; className?: string }) {
  return (
    <span
      className={cn(
        'grid size-6 shrink-0 place-items-center rounded-full bg-surface font-sans text-[11px] font-medium text-title shadow-[var(--shadow-default),0_0_0_1px_var(--border-light)]',
        className,
      )}
      aria-hidden
    >
      {name.slice(0, 1).toUpperCase()}
    </span>
  )
}

/**
 * One deployment in a Vercel-style list. The whole row opens the detail page (a stretched
 * link); the row menu sits above it.
 */
export function DeploymentRow({
  org,
  dep,
  svc,
  env,
  isLive,
  canWrite,
  liveId,
  back,
}: {
  org: string
  dep: Deployment
  svc: Service
  env?: Environment
  isLive: boolean
  canWrite: boolean
  liveId?: string
  /** The list's filters, for the detail page's back link. */
  back?: DeploymentDetailSearch
}) {
  const t = useT()
  const lang = useLang()
  const userName = useUserName(org)
  const navigate = useNavigate()
  const [dialog, setDialog] = React.useState<'rollback' | 'redeploy' | null>(null)
  const cancel = useCancelDeployment(org, dep)
  const sk = statusKey(dep)
  const tone = statusTone(sk)
  const dur = deployDuration(t, dep)
  const branch = branchFor(svc, env, dep)
  const autoscaler = useReleaseText().events.autoscaler
  const who = dep.created_by === 'autoscale' ? autoscaler : dep.created_by ? userName(dep.created_by) : (t.trigger[dep.trigger] ?? dep.trigger)
  const title = dep.commit_message || dep.image || shortId(dep.id)
  const deployable = !env || (env.status !== 'pending_approval' && env.status !== 'deleted')
  const canRollback = canWrite && deployable && rollbackable(dep, liveId)
  // A pause keeps the live deployment row but stops what it ran: nothing is serving.
  const serving = isLive && !svc.paused
  const canRedeploy = (svc.kind !== 'static' || !!(svc.source.repo_url && dep.commit_sha)) && canWrite && deployable && dep.status !== 'queued'
  const canCancel = canWrite && cancellable(dep.status)
  const search = { ...envSearch(env), ...back }
  if (isScale(dep)) return <ScaleRow org={org} dep={dep} env={env} who={who} tone={tone} search={search} />
  return (
    <li className="group relative grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 rounded-md px-2 py-3 transition-colors hover:bg-fill-weak lg:grid-cols-[minmax(0,10rem)_minmax(0,9rem)_minmax(0,1fr)_minmax(0,11rem)_auto] lg:gap-x-5">
      <Link
        to="/o/$org/services/$service/deployments/$deployment"
        params={{ org, service: dep.service_id, deployment: dep.id }}
        search={search}
        className="absolute inset-0 rounded-[inherit] focus-visible:outline-offset-[-2px]"
        aria-label={`${t.deployments.open}: ${title}`}
      />
      {/* id + environment */}
      <div className="hidden min-w-0 flex-col gap-1 lg:flex">
        <span className="truncate font-mono text-sm font-medium text-title">{shortId(dep.id)}</span>
        <span className="flex min-w-0 flex-wrap items-center gap-1.5">
          {env && <Badge tone="neutral">{envLabel(t, env)}</Badge>}
          {serving && <Badge tone="ok">{t.deployments.live}</Badge>}
        </span>
      </div>
      {/* status */}
      <Tooltip content={t.statusHelp[sk]}>
        <div className="hidden w-max min-w-0 lg:block">
          <span className="inline-flex items-center gap-2 whitespace-nowrap text-base text-title">
            <Dot tone={tone} pulse={tone === 'progress'} className="size-2" />
            {t.status[sk]}
          </span>
          <div className="pl-4 font-desc text-xs text-description">
            {dur ?? (tone === 'progress' ? '…' : '—')}
          </div>
        </div>
      </Tooltip>
      {/* commit */}
      <div className="min-w-0">
        <div className="flex min-w-0 items-center gap-2">
          <Dot tone={tone} pulse={tone === 'progress'} className="size-2 lg:hidden" />
          <span className="truncate text-base font-medium text-title">{title}</span>
        </div>
        <div className="mt-0.5 flex min-w-0 items-center gap-x-2.5 gap-y-0.5 overflow-hidden font-mono text-xs text-description max-lg:pl-4">
          {branch && (
            <span className="inline-flex min-w-0 items-center gap-1">
              <GitBranch className="size-3 shrink-0" />
              <span className="truncate">{branch}</span>
            </span>
          )}
          {dep.commit_sha ? (
            <span className="inline-flex shrink-0 items-center gap-1">
              <GitCommitHorizontal className="size-3" />
              {shortSha(dep.commit_sha)}
            </span>
          ) : dep.image && dep.commit_message ? (
            <span className="inline-flex min-w-0 items-center gap-1">
              <Package className="size-3 shrink-0" />
              <span className="truncate">{dep.image}</span>
            </span>
          ) : dep.static_bundle_id ? (
            <span className="inline-flex shrink-0 items-center gap-1 font-desc">
              <Package className="size-3 shrink-0" />
              {dep.static_file_count ? t.staticSite.deployment.files(dep.static_file_count) : ''}
              {dep.static_file_count && dep.static_bundle_size ? ' · ' : ''}
              {dep.static_bundle_size ? fmtBytes(dep.static_bundle_size) : ''}
              {dep.static_storage_backend ? ` · ${t.staticSite.deployment.backendNames[dep.static_storage_backend]}` : ''}
            </span>
          ) : null}
          <span className="shrink-0 font-desc">{t.trigger[dep.trigger] ?? dep.trigger}</span>
          {/* Phones: environment, live and time here, the desktop columns are hidden. */}
          <span className="shrink-0 font-desc lg:hidden">{relTime(lang, dep.created_at)}</span>
        </div>
        {(env || serving) && (
          <div className="mt-1 flex flex-wrap items-center gap-1.5 pl-4 lg:hidden">
            {env && <Badge tone="neutral">{envLabel(t, env)}</Badge>}
            {serving && <Badge tone="ok">{t.deployments.live}</Badge>}
            <span className="font-desc text-xs text-description">
              {t.status[sk]}
            </span>
          </div>
        )}
      </div>
      {/* when + who */}
      <div className="hidden min-w-0 items-center justify-end gap-2.5 lg:flex">
        <span className="min-w-0 text-right">
          <span className="block truncate text-sm text-subtitle" title={fmtDateTime(lang, dep.created_at)}>
            {relTime(lang, dep.created_at)}
          </span>
          <span className="block truncate text-xs text-description">{who}</span>
        </span>
        <UserAvatar name={who} />
      </div>
      <div className="relative z-10 self-center">
        <Menu>
          <MenuTrigger asChild>
            <Button size="icon-sm" variant="ghost" aria-label={t.deployments.more} title={t.deployments.more}>
              <Ellipsis />
            </Button>
          </MenuTrigger>
          <MenuContent align="end">
            <MenuItem
              onSelect={() =>
                navigate({ to: '/o/$org/services/$service/deployments/$deployment', params: { org, service: dep.service_id, deployment: dep.id }, search })
              }
            >
              <ScrollText />
              {t.deployments.showDetails}
            </MenuItem>
            {(canRedeploy || canRollback || canCancel) && <MenuSeparator />}
            {canRedeploy && (
              <MenuItem onSelect={() => setDialog('redeploy')}>
                <RotateCw />
                {t.deployments.redeploy}
              </MenuItem>
            )}
            {canRollback && (
              <MenuItem onSelect={() => setDialog('rollback')}>
                <Undo2 />
                {t.deployments.rollback}
              </MenuItem>
            )}
            {canCancel && (
              <MenuItem onSelect={() => cancel.mutate()}>
                <Ban />
                {t.deployments.cancel}
              </MenuItem>
            )}
          </MenuContent>
        </Menu>
      </div>
      {dialog === 'rollback' && <RollbackConfirm org={org} dep={dep} env={env} onDone={() => setDialog(null)} />}
      {dialog === 'redeploy' && (
        <RedeployConfirm
          org={org}
          dep={dep}
          svc={svc}
          env={env}
          onDone={(nd) => {
            setDialog(null)
            if (nd) navigate({ to: '/o/$org/services/$service/deployments/$deployment', params: { org, service: nd.service_id, deployment: nd.id }, search })
          }}
        />
      )}
    </li>
  )
}

/**
 * A scale is bookkeeping for a replica change, not a release: one quiet line that still opens the
 * detail page. `superseded` is its normal end, shown as "Done".
 */
function ScaleRow({ org, dep, env, who, tone, search }: { org: string; dep: Deployment; env?: Environment; who: string; tone: ReturnType<typeof statusTone>; search: Record<string, unknown> }) {
  const t = useT()
  const lang = useLang()
  const r = useReleaseText().dep
  return (
    <li className="group relative flex min-w-0 items-center gap-3 rounded-md px-2 py-2.5 text-description transition-colors hover:bg-fill-weak" data-testid="scale-row">
      <Link
        to="/o/$org/services/$service/deployments/$deployment"
        params={{ org, service: dep.service_id, deployment: dep.id }}
        search={search}
        className="absolute inset-0 rounded-[inherit] focus-visible:outline-offset-[-2px]"
        aria-label={`${t.deployments.open}: ${t.trigger.scale}`}
      />
      <Gauge className="size-3.5 shrink-0" aria-hidden />
      <span className="shrink-0 text-sm font-medium">{t.trigger.scale}</span>
      {env && <Badge tone="neutral">{envLabel(t, env)}</Badge>}
      <span className="inline-flex shrink-0 items-center gap-1.5 text-sm">
        <Dot tone={tone} className="size-1.5" />
        {t.status[statusKey(dep)]}
      </span>
      <span className="hidden min-w-0 flex-1 truncate font-desc text-xs sm:block">{r.scaledBy(who)}</span>
      <span className="ml-auto shrink-0 font-desc text-xs" title={fmtDateTime(lang, dep.created_at)}>
        {relTime(lang, dep.created_at)}
      </span>
    </li>
  )
}
