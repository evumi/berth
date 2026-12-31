import { StaticActions } from '@/components/static-site/workbench'
import { StaticUploadArea } from '@/components/static-site/upload'
import { Suspense, useEffect, useState } from 'react'
import { Link, Outlet, createFileRoute, useNavigate, useRouterState } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ArrowLeft, ArrowUpRight, Braces, Layers, Rocket } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk, serviceStatusFor } from '@/lib/queries'
import { envStatusKey } from '@/lib/release'
import { useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { PageSkeleton } from '@/components/page-skeleton'
import { canDeployEnv, canEditArchitecture, canWriteEnv, shouldQueryReleasePolicy, useEffectiveProjectRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { parseStatusGroup } from '@/lib/deployment-search'
import { ConfirmDialog } from '@/components/confirm'
import { FrozenBanner, ReleaseNotice, releaseToast, useReleaseGate } from '@/components/release'
import { useServiceEnv } from '@/components/service-ctx'
import { PreviewBanner, envLabel, pullRequestUrl } from '@/components/preview'
import { DeployStatusBadge, IngressOutageNotice } from '@/components/common'
import { ReleaseFailureNotice } from '@/components/release-failure'
import { servingAfterFailedDeploy } from '@/lib/release-state'
import { ResumeServiceButton } from '@/components/service-pause'
import { WakeServiceButton } from '@/components/scale-to-zero'
import { SourceIcon, SourceLine } from '@/components/source'
import { Button } from '@/components/ui/button'
import { NativeSelect } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { useWorkerText } from '@/components/worker/text'
import type { ServiceSettingsTab } from '@/components/service-settings-tabs'
import type { ServiceBackupTab } from '@/components/service-backup-tabs'

const SERVICE_TABS = ['overview', 'deployments', 'files', 'logs', 'connection', 'data', 'variables', 'domains', 'backups', 'metrics', 'analytics', 'otel', 'terminal', 'settings'] as const
export type ServiceTab = (typeof SERVICE_TABS)[number]

export interface ServiceSearch {
  /** Environment id; absent = production. */
  env?: string
  /**
   * Deep link to a tab (`?tab=logs`, e.g. from GitHub commit statuses); the index route redirects.
   * The settings, backups, and otel routes reuse the key for their own sections, so the type admits them.
   */
  tab?: ServiceTab | ServiceSettingsTab | ServiceBackupTab | 'errors' | 'edge' | 'evumi'
}

export const Route = createFileRoute('/o/$org/services/$service')({
  validateSearch: (s: Record<string, unknown>): ServiceSearch => ({
    ...(typeof s.env === 'string' && s.env ? { env: s.env } : {}),
    ...(typeof s.tab === 'string' && (SERVICE_TABS as readonly string[]).includes(s.tab) ? { tab: s.tab as ServiceTab } : {}),
  }),
  loader: async ({ context: { queryClient: qc }, params: { org, service } }) => {
    const svc = await qc.ensureQueryData(q.service(org, service))
    await Promise.all([
      qc.ensureQueryData(q.project(org, svc.project_id)),
      qc.ensureQueryData(q.environments(org, svc.project_id)),
    ])
  },
  ...pageDefaults,
  component: ServiceLayout,
})

function ServiceLayout() {
  const t = useT()
  const rr = useReleaseText()
  const w = useWorkerText()
  const { org, service } = Route.useParams()
  const search = Route.useSearch()
  const envSearch = search.env ? { env: search.env } : {}
  const navigate = useNavigate()
  const qc = useQueryClient()
  const { data: svc } = useSuspenseQuery(q.service(org, service))
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const { data: project } = useSuspenseQuery(q.project(org, svc.project_id))
  const { env, envs } = useServiceEnv()
  const { data: list } = useQuery(q.services(org, svc.project_id))
  const summary = list?.items.find((s) => s.id === svc.id)
  const st = summary ? serviceStatusFor(summary, env.id) : undefined
  const path = useRouterState({ select: (s) => s.location.pathname })
  const onDeploymentList = /\/deployments\/?$/.test(path)
  const onSettings = /\/settings\/?$/.test(path)
  const onBackups = /\/backups\/?$/.test(path)
  const onOtel = /\/otel\/?$/.test(path)
  const onAnalytics = /\/analytics\/?$/.test(path)
  // A deployment's own page carries its actions (open, cancel, rollback, redeploy this version)
  // and its environment, so the service-level picker and buttons would only repeat them.
  const onDeploymentDetail = /\/deployments\/[^/]+\/?$/.test(path)
  const isWorker = svc.source.type === 'worker'
  const isStatic = svc.kind === 'static'
  // The overview and a deployment's own page show the failed deployment and its error already.
  const showReleaseFailure = !onDeploymentDetail && !/\/services\/[^/]+\/?$/.test(path) && !svc.paused
  const staticGit = isStatic && svc.source.type === 'git' && !!svc.source.repo_url

  // A CLI or MCP publish does not run a browser mutation. Pick up the new log stream
  // once the polled service summary announces a new version.
  useEffect(() => {
    if (!isStatic || !st?.deployment_id) return
    const key = qk.deployments(org, svc.id, env.id)
    const list = qc.getQueryData<{items: {id: string}[]}>(key)
    if (list && !list.items.some(d => d.id === st.deployment_id)) void qc.invalidateQueries({queryKey: key})
  }, [qc, org, svc.id, env.id, isStatic, st?.deployment_id])

  const production = useQuery({ queryKey: qk.production(org, svc.id), queryFn: () => api.production(org, svc.id), enabled: svc.source.type === 'git' && !!svc.source.repo_url && env.kind === 'production', refetchInterval: 30_000 })
  const pendingSHA = env.kind === 'production' ? production.data?.pending_sha : undefined
  // The release policy governs production only; an owner may release past a freeze with a reason.
  const canArch = canEditArchitecture(effRole)
  const gate = useReleaseGate(org, svc.project_id, shouldQueryReleasePolicy(effRole, env.kind, isWorker))
  const canDeploy = canDeployEnv(effRole, env.kind, gate.effectivePolicy)
  const [overrideOpen, setOverrideOpen] = useState(false)
  const deploy = useMutation({
    mutationFn: (override?: string) => api.deploy(org, svc.id, { environment_id: env.id, mode: 'rebuild', ...(pendingSHA ? { ref: pendingSHA } : {}), ...(override ? { override_reason: override } : {}) }),
    onSuccess: (d) => {
      setOverrideOpen(false)
      toast(d.awaiting_approval ? t.status.awaiting_approval : t.deployments.deployOk)
      void qc.invalidateQueries({ queryKey: qk.pendingApprovals(org) })
      void qc.invalidateQueries({ queryKey: qk.production(org, svc.id) })
      void qc.invalidateQueries({ queryKey: qk.deployments(org, svc.id, env.id) })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      // POST returns only a summary; the detail query must load its persisted events.
      // On the deployments pages, follow the new deployment; elsewhere the overview shows it.
      if (path.includes('/deployments'))
        navigate({ to: '/o/$org/services/$service/deployments/$deployment', params: { org, service, deployment: d.id }, search: envSearch })
      else navigate({ to: '/o/$org/services/$service', params: { org, service }, search: envSearch })
    },
    onError: (e) => {
      // "unavailable" gets a lasting explanation below the header instead of a toast.
      if (gate.owner && gate.refuse(e)) {
        setOverrideOpen(true)
        return
      }
      if (!(e instanceof ApiError && e.code === 'unavailable')) releaseToast(t, e)
    },
  })
  const deployUnavailable = deploy.error instanceof ApiError && deploy.error.code === 'unavailable'

  // Studio owns the full work area, just like the Worker editor. Keep the
  // service sidebar and environment context, but only one publish toolbar.
  const onFiles = isStatic && /\/files\/?$/.test(path)
  if (onFiles && st?.live_deployment_id) return <Suspense fallback={<PageSkeleton />}><Outlet /></Suspense>

  const content = (
    <>
      {/* Below md the header has no project crumb: the way back is here. */}
      <Link
        to="/o/$org/projects/$project"
        params={{ org, project: svc.project_id }}
        search={envSearch}
        aria-label={t.nav.backTo(project.name)}
        className="-mb-3 -ml-1 inline-flex max-w-full items-center gap-1.5 self-start rounded-full px-1 py-0.5 text-sm font-medium text-description transition-colors hover:text-title md:hidden"
      >
        <ArrowLeft className="size-4 shrink-0" />
        <span className="truncate">{project.name}</span>
      </Link>
      {/* The row follows the room the page has (the sidebar takes some of the window), not the
          window: the actions sit beside the title only when both fit. */}
      <div className="flex flex-col gap-4 @2xl:flex-row @2xl:items-center @2xl:justify-between">
        <div className="flex min-w-0 flex-1 items-center gap-3.5">
          <SourceIcon service={svc} className="size-11 rounded-full bg-surface shadow-xs [&_svg]:size-5" />
          <div className="flex min-w-0 flex-col gap-1">
            <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1.5">
              <h1 className="min-w-0 truncate text-3xl font-medium tracking-[-0.02em] text-title max-sm:text-2xl">{svc.name}</h1>
              <DeployStatusBadge paused={svc.paused} sleeping={env.kind === 'production' && !!svc.sleeping} runtimeStatus={st?.runtime_status} servingAfterFailure={servingAfterFailedDeploy(st, isStatic)} status={envStatusKey(st)} />
            </div>
            <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 font-desc text-sm text-description">
              <SourceLine kind={svc.kind} source={svc.source} className="text-sm text-description [&_svg]:size-3.5" />
              <span className="inline-flex min-w-0 max-w-full items-center gap-1.5">
                <Layers className="size-3.5 shrink-0" />
                <span className="truncate" title={envLabel(t, env)}>{envLabel(t, env)}</span>
              </span>
            </div>
          </div>
        </div>
        {!onDeploymentDetail && (
          <div className="flex min-w-0 max-w-full shrink flex-wrap items-center gap-2">
            {envs.length > 1 && (
              <NativeSelect
                inputSize="md"
                aria-label={t.service.environment}
                value={env.id}
                onChange={(e) => {
                  const id = e.target.value
                  // On the deployments list the picker drives its filter (no ?env there means all
                  // environments, so production goes by id) and keeps the status filter.
                  if (onDeploymentList) {
                    const status = parseStatusGroup((search as { status?: unknown }).status)
                    navigate({ to: '/o/$org/services/$service/deployments', params: { org, service }, search: { env: id, ...(status ? { status } : {}) }, replace: true })
                    return
                  }
                  const envPart = id === envs.find((x) => x.kind === 'production')?.id ? {} : { env: id }
                  // Settings and backups keep their section; OTel keeps ?tab=errors (dropping the old env's ?issue=);
                  // Analytics keeps ?tab=evumi when switching environments.
                  const keepTab =
                    ((onSettings || onBackups) && search.tab) ||
                    (onOtel && search.tab === 'errors') ||
                    (onAnalytics && search.tab === 'evumi')
                      ? { tab: search.tab }
                      : {}
                  navigate({ to: '.', search: { ...keepTab, ...envPart }, replace: true })
                }}
                className="w-40 min-w-0 shrink md:w-48"
              >
                {envs.map((e) => (
                  <option key={e.id} value={e.id}>
                    {envLabel(t, e)}
                    {e.kind === 'preview' && e.status !== 'active' ? ` · ${t.envStatus[e.status]}` : ''}
                  </option>
                ))}
              </NativeSelect>
            )}
            {st?.url && (
              <Button asChild variant="outline" className="bg-surface max-sm:w-9 max-sm:!px-0" aria-label={t.service.open}>
                <a href={st.url} target="_blank" rel="noreferrer">
                  <ArrowUpRight />
                  <span className="hidden sm:inline">{t.service.open}</span>
                </a>
              </Button>
            )}
            {isStatic && <StaticActions git={staticGit} />}
            {isWorker ? (
              <Button asChild variant="primary">
                <Link to="/o/$org/projects/$project/functions" params={{ org, project: svc.project_id }}>
                  <Braces />
                  {w.openWorkspace}
                </Link>
              </Button>
            ) : canArch && svc.paused ? (
              <ResumeServiceButton org={org} svc={svc} />
            ) : (
              <>
                {canArch && !svc.paused && env.kind === 'production' && svc.sleeping && (
                  <WakeServiceButton org={org} svc={svc} />
                )}
                {canDeploy && !svc.paused && (!isStatic || staticGit) && (
                  <Button variant="primary" loading={deploy.isPending && !overrideOpen} onClick={() => (gate.owner && gate.frozen ? setOverrideOpen(true) : deploy.mutate(undefined))} disabled={env.status === 'pending_approval'}>
                    {!deploy.isPending && <Rocket />}
                    {pendingSHA ? `${t.remoteBuild.pending} ${pendingSHA.slice(0, 7)}` : staticGit || (svc.source.type === 'git' && st?.status) ? t.remoteBuild.rebuild : t.service.deploy}
                  </Button>
                )}
              </>
            )}
          </div>
        )}
      </div>
      {env.kind === 'preview' && (
        <PreviewBanner
          org={org}
          project={svc.project_id}
          env={env}
          canWrite={canWriteEnv(effRole, 'preview')}
          prUrl={pullRequestUrl(list?.items ?? [svc], env.pr_number)}
          idleHours={project.preview_idle_hours}
          services={list?.items}
        />
      )}
      {gate.frozen && !onDeploymentDetail && <FrozenBanner frozen={gate.frozen} />}
      {!onDeploymentDetail && <IngressOutageNotice outages={st?.ingress_outages} />}
      {showReleaseFailure && <ReleaseFailureNotice org={org} service={svc.id} env={st} envSearch={envSearch} isStatic={isStatic} sleeping={env.kind === 'production' && !!svc.sleeping} />}
      <ConfirmDialog
        open={overrideOpen}
        onOpenChange={setOverrideOpen}
        title={rr.gate.overrideTitle}
        confirmLabel={rr.gate.overrideConfirm}
        confirmDisabled={!gate.ready}
        loading={deploy.isPending}
        onConfirm={() => deploy.mutate(gate.override || undefined)}
      >
        <ReleaseNotice gate={gate} />
      </ConfirmDialog>
      {deployUnavailable && (
        <div role="alert">
          <Callout
            tone="warn"
            title={t.service.deployUnavailableTitle}
            action={
              <Button size="sm" variant="ghost" onClick={() => deploy.reset()}>
                {t.common.close}
              </Button>
            }
          >
            {t.service.deployUnavailableBody}
          </Callout>
        </div>
      )}

      <div className="min-w-0">
        {/* A cold tab chunk must leave the service header mounted too. */}
        <Suspense fallback={<PageSkeleton />}><Outlet /></Suspense>
      </div>
    </>
  )
  const body = onFiles ? <div className="flex min-h-0 flex-1 flex-col gap-6 overflow-auto p-5">{content}</div> : content
  return isStatic ? <StaticUploadArea key={svc.id + env.id} enabled={canDeploy && !svc.paused && env.status !== 'pending_approval'} liveId={st?.live_deployment_id}>{body}</StaticUploadArea> : content
}
